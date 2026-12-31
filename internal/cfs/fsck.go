// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// The check of an unmounted cache (DESIGN.md, "fsck"). It only reads. What
// it finds are Findings. After Run, the Fsck still holds what it knows of
// the cache, for a program that is to repair it.
//
// Nothing in the cache is believed: sizes and counts can be anything, and
// a link can be where a file or directory was. So whatever is read is
// opened with openRead, and never read into memory as a whole unless it
// is small.

// FsckClass tells how bad a finding is.
type FsckClass int

const (
	FsckInfo  FsckClass = iota // normal, or what a crash leaves
	FsckClean                  // at worst, data is fetched again
	FsckDirty                  // changes that are not in backing yet are in danger
	FsckFatal                  // a part of the cache could not be checked
)

func (c FsckClass) String() string { return [...]string{"INFO", "CLEAN", "DIRTY", "FATAL"}[c] }

func (c FsckClass) MarshalText() ([]byte, error) { return []byte(c.String()), nil }

// Finding is something that is not as it should be.
type Finding struct {
	Code  string    `json:"code"`
	Class FsckClass `json:"class"`
	// Ino is the inode in data/, and Path one of its names there, relative
	// to data/ ("" if it is not known, or for the root). PathB is Path if
	// that is not UTF-8, which JSON cannot hold.
	Ino   uint64 `json:"ino,omitempty"`
	Path  string `json:"path,omitempty"`
	PathB []byte `json:"path_bytes,omitempty"`
	// File is the file of the cache itself, relative to CACHE.
	File string `json:"file,omitempty"`
	// Line is the line in the journal, Seq the number of the record.
	Line int    `json:"line,omitempty"`
	Seq  uint64 `json:"seq,omitempty"`
	// Blocks are the first of the blocks it is about, NBlocks is the
	// number of all of them.
	Blocks  []BlockRun `json:"blocks,omitempty"`
	NBlocks int64      `json:"nblocks,omitempty"`
	// Count is the number of files or records, if there is one finding for
	// all of them.
	Count  int64  `json:"count,omitempty"`
	Detail string `json:"detail"`
	// Repair tells what is done about it, if it is to be repaired. After:
	// it was found after the repair.
	Repair string `json:"repair,omitempty"`
	After  bool   `json:"after_repair,omitempty"`
	left   bool   // it was not repaired
}

// BlockRun is N blocks from From on.
type BlockRun struct {
	From int64 `json:"from"`
	N    int64 `json:"n"`
}

// String returns the finding as a line of text.
func (f *Finding) String() string {
	var where []string
	if f.File != "" && f.Line == 0 && f.Ino == 0 {
		where = append(where, logName(f.File))
	}
	if f.Line > 0 {
		where = append(where, fmt.Sprintf("journal line %d", f.Line))
	}
	if f.Path != "" {
		where = append(where, logName(f.Path))
	} else if f.Ino != 0 {
		where = append(where, fmt.Sprintf("inode %d", f.Ino))
	}
	s := fmt.Sprintf("%-11s %-5s ", f.Code, f.Class)
	if len(where) > 0 {
		s += strings.Join(where, ": ") + ": "
	}
	s += f.Detail
	if f.Repair != "" {
		s += "\n    -> " + f.Repair
	}
	if f.After {
		s = "After the repair: " + s
	}
	return s
}

// blockList collects blocks in ascending order. It keeps the first runs of
// them only: a damaged file can have any number.
type blockList struct {
	runs []BlockRun
	n    int64
	all  bool // keep all
}

const maxRuns = 1000

func (l *blockList) add(b, n int64) {
	l.n += n
	if k := len(l.runs) - 1; k >= 0 && l.runs[k].From+l.runs[k].N == b {
		l.runs[k].N += n
	} else if l.all || len(l.runs) < maxRuns {
		l.runs = append(l.runs, BlockRun{b, n})
	}
}

// FsckConfig is for NewFsck.
type FsckConfig struct {
	CacheDir string
	ReadData bool // compare the cached data with its checksums
	// Jobs is the number of files that are checked at the same time. 0: 8,
	// and the data of one file.
	Jobs int
	// Found is called for each finding, by one goroutine at a time. Those
	// about a file come last, when its name is known.
	Found func(*Finding)
	// Repair: Repair is called instead of Run.
	Repair bool
}

// Fsck checks a cache.
type Fsck struct {
	cfg FsckConfig
	// fs is never started or mounted. It has the paths and the block size.
	fs      *FS
	lockFd  int  // -1: there is no lock
	hadLock bool // the file is there
	newLock bool // this made it
	allSeen bool // the processes that can have the cache mounted

	format    int       // of the cache, 0: older than the note of it
	ident     *identity // nil: none, or not readable
	moved     string    // why the inode numbers do not fit, "": they do
	unchecked string    // why the files cannot be checked, "": they can
	// strict: the last unmount was clean, so everything must fit. marked:
	// the same, but the cache may have been moved since. cleanOK: the
	// marker that the next mount looks at says so.
	strict, marked, cleanOK bool
	man                     *manifest // nil: none that can be used

	scan  *journalScan
	lines map[uint64]int // the line of each record
	j     *Journal       // the pending records, as after a mount
	recs  map[uint64]*fsckRec
	inos  map[uint64]bool // inodes that pending records are about
	// lastDir is the last directory that lstat found to be one.
	lastDir string

	shards  [4096]fsckShard // by the lower 12 bits of the inode number, as meta/
	dirs    []int           // the shards that have a directory in meta/
	oldDirs bool            // meta/ has directories of the old layout
	noHoles bool            // zeros in a file can be a hole here

	names, files, bytes atomic.Int64 // looked at so far
	clean, dirty        atomic.Int64 // cached blocks
	nosum               atomic.Int64 // files with blocks without a checksum
	nosumBlocks         atomic.Int64
	v2, v3              atomic.Int64 // meta files by version
	reading             chan struct{}
	zeroMu              sync.Mutex
	zeros               [2]zeroCRC
	phase               atomic.Value
	mu                  sync.Mutex
	held                []*Finding // about files whose name is not known yet
	count               [4]int64

	// For a repair (fsckrepair.go).
	after    atomic.Pointer[Fsck] // the check after it
	all      []*Finding           // what was found
	codes    map[uint64][]string  // the codes of the errors of each inode
	replays  []replayProblem
	strange  []string // files in meta/ that are not where they belong
	badMeta  map[uint64]error
	lost     bool  // lines of the journal are lost
	missing  int64 // changed blocks since the last unmount
	redone   bool  // which records are done is not known for sure
	resealed bool  // the files of the journal must be written anew
}

// fsckRec is about a file with pending data records.
type fsckRec struct {
	name string // it has now, by the journal
	gen  uint64
	last *Record
	// blocks and bytes are what is changed, by its meta file.
	blocks, bytes int64
	stale         bool // the meta file is older than the data
	// gone: the name is removed. If the file has others, they are not
	// known, or another file has its inode number now: gen tells.
	gone bool
}

// fsckEnt is an inode in data/. There is one for each, so it is small.
type fsckEnt struct {
	ino   uint64
	born  int64
	nlink uint32
	names uint32 // in data/
	other uint32 // names elsewhere in the cache, besides "<ino>.d"
	flags uint32
}

const (
	entReg     = 1 << iota // a regular file
	entDir                 // a directory
	entEmpty               // of size 0
	entMeta                // it has a meta file that can be used
	entBadMeta             // it has one that cannot
	entData                // it has cached data
	entLink                // it has a good "<ino>.d"
	entListed              // a directory whose entries are all in the cache
	entNew                 // a file or directory that was made here
)

type fsckShard struct {
	mu   sync.Mutex
	ents []fsckEnt // sorted by inode, when all are there
	// others are the inodes of names in links/, tmp/ and unplaced/. Then
	// those that are not in data/.
	others []uint64
}

func (s *fsckShard) find(ino uint64) *fsckEnt {
	i, ok := slices.BinarySearchFunc(s.ents, ino, func(e fsckEnt, ino uint64) int {
		return cmp.Compare(e.ino, ino)
	})
	if !ok {
		return nil
	}
	return &s.ents[i]
}

// NewFsck locks the cache, and reads what it needs to know to check it. It
// fails if the cache is in use.
func NewFsck(cfg FsckConfig) (*Fsck, error) {
	c, err := lockForFsck(cfg)
	if err != nil {
		return nil, err
	}
	if !cfg.Repair { // Repair may have to finish the last one first
		if err := c.start(); err != nil {
			c.Close()
			return nil, err
		}
	}
	return c, nil
}

// lockForFsck makes the Fsck of a cache, and locks it.
func lockForFsck(cfg FsckConfig) (*Fsck, error) {
	dir, err := filepath.Abs(cfg.CacheDir)
	if err != nil {
		return nil, err
	}
	// CACHE itself may be a link, as for a mount.
	if dir, err = filepath.EvalSymlinks(dir); err != nil {
		return nil, err
	}
	if fi, err := os.Lstat(dir); err != nil {
		return nil, err
	} else if !fi.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", logName(dir))
	}
	known := 0
	for _, name := range []string{"data", "meta", "journal", "blocksize", "identity"} {
		if pathExists(filepath.Join(dir, name)) {
			known++
		}
	}
	if known < 2 {
		return nil, fmt.Errorf("%s is not the cache directory of a cachefs", logName(dir))
	}
	cfg.CacheDir = dir
	c := newFsck(cfg)
	if err := c.lock(); err != nil {
		return nil, err
	}
	return c, nil
}

func newFsck(cfg FsckConfig) *Fsck {
	dir := cfg.CacheDir
	c := &Fsck{
		cfg:    cfg,
		lockFd: -1,
		recs:   map[uint64]*fsckRec{},
		inos:   map[uint64]bool{},
		lines:  map[uint64]int{},

		codes:   map[uint64][]string{},
		badMeta: map[uint64]error{},
		fs: &FS{
			cfg:      Config{CacheDir: dir},
			dataDir:  filepath.Join(dir, "data"),
			metaDir:  filepath.Join(dir, "meta"),
			linksDir: filepath.Join(dir, "links"),
			tmpDir:   filepath.Join(dir, "tmp"),
			isRoot:   os.Geteuid() == 0,
			euid:     os.Geteuid(),
			egid:     os.Getegid(),
			log:      log.New(io.Discard, "", 0),
		},
	}
	jobs := cfg.Jobs
	if c.cfg.Jobs <= 0 {
		c.cfg.Jobs, jobs = 8, 1
	}
	c.reading = make(chan struct{}, jobs)
	return c
}

// start reads what Run needs to know of the cache.
func (c *Fsck) start() error {
	c.readMetaDirs()
	if err := c.readBlockSize(); err != nil {
		return err
	}
	switch {
	case c.lockFd < 0 && c.allSeen:
		c.found(Finding{Code: "U-LOCK", File: "lock", Detail: "the cache has no lock file, or it cannot be locked: do not mount the cache while it is checked"})
	case c.lockFd < 0:
		c.found(Finding{Code: "U-LOCK", File: "lock", Detail: "the cache has no lock file, or it cannot be locked, and not all processes can be seen: make sure that the cache is not mounted"})
	case !c.allSeen && c.format < cacheFormat:
		// Versions that take no lock refuse a cache of this format.
		c.found(Finding{Code: "U-LOCK", File: "lock", Detail: "not all processes can be seen: make sure that the cache is not mounted by a version before 20261255, which takes no lock"})
	}
	return nil
}

// Close releases the lock on the cache.
func (c *Fsck) Close() {
	if c.lockFd >= 0 {
		unix.Close(c.lockFd)
	}
	c.lockFd = -1
}

// ErrInUse: the cache is mounted, or checked by another process.
var ErrInUse = errors.New("unmount it first")

// lock takes the lock of the cache, if there is one: it makes no file.
func (c *Fsck) lock() error {
	inUse := func(how string) error {
		return fmt.Errorf("the cache %s is in use by another cachefs%s: %w", logName(c.cfg.CacheDir), how, ErrInUse)
	}
	c.hadLock = pathExists(filepath.Join(c.cfg.CacheDir, "lock"))
	for _, mode := range []int{unix.O_RDONLY, unix.O_RDWR} { // NFS wants O_RDWR
		fd, err := unix.Open(filepath.Join(c.cfg.CacheDir, "lock"), mode|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if err != nil {
			break
		}
		if err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err == nil {
			c.lockFd = fd
			break
		}
		unix.Close(fd)
		if err == unix.EWOULDBLOCK {
			return inUse("")
		}
	}
	// Versions before the lock.
	pid, all := journalUser(filepath.Join(c.cfg.CacheDir, "journal"))
	if pid != "" {
		return inUse(" (process " + pid + " has its journal open)")
	}
	c.allSeen = all // start tells what this cannot make sure
	return nil
}

// makeLock makes the lock of a cache that has none: from now on, nobody may
// mount it.
func (c *Fsck) makeLock() error {
	if c.lockFd >= 0 || c.hadLock {
		return nil // as LockCache on a file system without locks
	}
	p := filepath.Join(c.cfg.CacheDir, "lock")
	fd, err := unix.Open(p, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err == unix.EEXIST {
		return errors.New("the cache was mounted while it was checked: unmount it and check it again")
	} else if err != nil {
		return &os.PathError{Op: "open", Path: p, Err: err}
	}
	c.hadLock, c.newLock = true, true
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		unix.Close(fd)
		if err == unix.EWOULDBLOCK {
			return errors.New("the cache was mounted while it was checked: unmount it and check it again")
		}
		return nil
	}
	c.lockFd = fd
	return nil
}

// journalUser returns the id of a process that has the file open, "" if
// there is none. all: it could look at all processes.
func journalUser(p string) (pid string, all bool) {
	var j unix.Stat_t
	if unix.Lstat(p, &j) != nil {
		j.Ino = 0
	}
	all = os.Geteuid() == 0
	procs, err := os.ReadDir("/proc")
	if err != nil {
		return "", false
	}
	self := strconv.Itoa(os.Getpid())
	for _, d := range procs {
		if _, err := strconv.Atoi(d.Name()); err != nil {
			continue
		}
		dir := filepath.Join("/proc", d.Name(), "fd")
		fds, err := os.ReadDir(dir)
		if err != nil {
			all = all && os.IsNotExist(err)
			continue
		}
		for _, fd := range fds {
			fd := filepath.Join(dir, fd.Name())
			to, err := os.Readlink(fd)
			if err != nil || filepath.Base(strings.TrimSuffix(to, " (deleted)")) != "journal" {
				continue
			}
			// The path can be another one in its mount namespace.
			var st unix.Stat_t
			if to == p && d.Name() != self || j.Ino != 0 && unix.Stat(fd, &st) == nil && st.Ino == j.Ino && st.Dev == j.Dev {
				return d.Name(), all
			}
		}
	}
	return "", all
}

// Run checks the cache. It returns an error if ctx ended before it was
// done.
func (c *Fsck) Run(ctx context.Context) error {
	for _, s := range []struct {
		name string
		do   func(context.Context)
	}{
		{"reading the state of the cache", c.checkState},
		{"reading the journal", c.checkJournal},
		{"reading the names", c.readNames},
		{"comparing the names with the journal", c.checkReplay},
		{"checking the files", c.checkFiles},
		{"checking the list of recently used data", c.checkLRU},
		{"finishing", c.checkEnd},
	} {
		c.phase.Store(s.name)
		if ctx.Err() != nil {
			break
		}
		s.do(ctx)
	}
	c.phase.Store("looking for the names of the files found")
	c.nameHeld(ctx)
	return ctx.Err()
}

// Progress tells what Run or Repair is doing.
func (c *Fsck) Progress() string {
	if n := c.after.Load(); n != nil {
		return "after the repair: " + n.Progress()
	}
	s, _ := c.phase.Load().(string)
	if n := c.files.Load(); n > 0 {
		s += fmt.Sprintf(", %d meta files", n)
	} else if n := c.names.Load(); n > 0 {
		s += fmt.Sprintf(", %d names", n)
	}
	if n := c.bytes.Load(); n > 0 {
		s += fmt.Sprintf(", %s of data", humanSize(float64(n)))
	}
	return s
}

// Files is the number of names in the cache (of files, directories, ...).
func (c *Fsck) Files() int64 { return c.names.Load() }

// Count is the number of findings of a class.
func (c *Fsck) Count(class FsckClass) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count[class]
}

// maxHeld is how many findings can wait for the names of their files. The
// others are shown with the inode number only.
const maxHeld = 1 << 20

// found notes a finding, and calls Found when the name of the file is
// known.
func (c *Fsck) found(f Finding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.count[f.Class]++
	if c.cfg.Repair {
		c.all = append(c.all, &f)
		if f.Ino != 0 && f.Class != FsckInfo {
			c.codes[f.Ino] = append(c.codes[f.Ino], f.Code)
		}
		return
	}
	if f.Ino != 0 && f.Path == "" && len(c.held) < maxHeld {
		c.held = append(c.held, &f)
		return
	}
	c.showLocked(&f)
}

func (c *Fsck) showLocked(f *Finding) {
	if !utf8.ValidString(f.Path) {
		f.PathB = []byte(f.Path)
	}
	if c.cfg.Found != nil {
		c.cfg.Found(f)
	}
}

// class returns the class of a finding that a crash can leave (leftover),
// for a file with changes that are not in backing yet (dirty).
func (c *Fsck) class(leftover, dirty bool) FsckClass {
	switch {
	case leftover && !c.strict:
		return FsckInfo
	case dirty:
		return FsckDirty
	}
	return FsckClean
}

// unread notes that something in the cache could not be read.
func (c *Fsck) unread(p string, err error) {
	rel, _ := filepath.Rel(c.cfg.CacheDir, p)
	var pe *os.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	c.found(Finding{Code: "U-READ", Class: FsckFatal, File: rel, Detail: fmt.Sprintf("it cannot be read: %v", err)})
}

// unreadMeta notes that the meta file p of an inode cannot be read.
func (c *Fsck) unreadMeta(ino uint64, p string, err error) {
	if e := errnoOf(err); e == unix.EACCES || e == unix.EPERM {
		c.unread(p, err) // it may be a good one
		return
	}
	c.mu.Lock()
	c.badMeta[ino] = err
	c.mu.Unlock()
	rel, _ := filepath.Rel(c.cfg.CacheDir, p)
	var pe *os.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	c.found(Finding{Code: "U-READ", Class: FsckFatal, Ino: ino, File: rel, Detail: fmt.Sprintf("its meta file %s cannot be read: %v", rel, err)})
}

// nameHeld finds the names of the files that findings wait for, and shows
// them.
func (c *Fsck) nameHeld(ctx context.Context) {
	c.mu.Lock()
	held := c.held
	c.held = nil
	c.mu.Unlock()
	names := map[uint64]string{}
	for _, f := range held {
		names[f.Ino] = ""
	}
	if len(names) > 0 && c.unchecked == "" {
		var mu sync.Mutex
		c.walk(ctx, c.fs.dataDir, func(rel string, st *unix.Stat_t, _ btime) {
			mu.Lock()
			defer mu.Unlock()
			if n, ok := names[st.Ino]; ok && (n == "" || rel < n) {
				names[st.Ino] = rel
			}
		}, func(string, error) {}) // it was told in the first walk
	}
	for _, f := range held {
		f.Path = names[f.Ino]
	}
	slices.SortStableFunc(held, func(a, b *Finding) int {
		if d := strings.Compare(a.Path, b.Path); d != 0 {
			return d
		}
		return cmp.Compare(a.Ino, b.Ino)
	})
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range held {
		c.showLocked(f)
	}
}

// readMetaDirs lists the directories in meta/.
func (c *Fsck) readMetaDirs() {
	if !isDir(c.fs.metaDir) {
		return // checkState tells
	}
	err := c.eachName(c.fs.metaDir, func(name string) bool {
		i, err := strconv.ParseUint(name, 16, 12)
		switch {
		case err != nil || !isDir(filepath.Join(c.fs.metaDir, name)):
		case name == fmt.Sprintf("%03x", i):
			c.dirs = append(c.dirs, int(i))
			return true
		case name == fmt.Sprintf("%02x", i):
			c.oldDirs = true
			return true
		}
		f := Finding{Code: "M-NAME", Class: FsckClean, File: "meta/" + name, Detail: "it is not a directory of meta files"}
		c.found(f)
		c.noteStrange(f)
		return true
	})
	if err != nil {
		c.unread(c.fs.metaDir, err)
	}
	slices.Sort(c.dirs)
}

func (c *Fsck) noteStrange(f Finding) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cfg.Repair && f.Class != FsckInfo {
		c.strange = append(c.strange, f.File)
	}
}

func isDir(p string) bool {
	var st unix.Stat_t
	return unix.Lstat(p, &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFDIR
}

// sizeNote is what checkFormat, or the one of an older version, wrote.
var sizeNote = regexp.MustCompile(`^([1-9][0-9]*)( \(cache format ([0-9]+): needs cachefs [0-9]{8} or newer\))?\n?$`)

// readBlockSize finds the block size, and refuses a cache of a newer
// format.
func (c *Fsck) readBlockSize() error {
	p := filepath.Join(c.cfg.CacheDir, "blocksize")
	noted := int64(0)
	why := ""
	b, err := readSmall(p)
	switch m := sizeNote.FindSubmatch(b); {
	case os.IsNotExist(err):
		why = "it is lost"
	case err != nil:
		why = fmt.Sprintf("it cannot be read: %v", err)
	case m == nil:
		why = fmt.Sprintf("it is damaged: %.100q", b)
	default:
		noted, _ = strconv.ParseInt(string(m[1]), 10, 64)
		c.format, _ = strconv.Atoi(string(m[3]))
		if c.format > cacheFormat {
			return fmt.Errorf("the cache has format %d, but this cachefs (version %s) supports at most format %d: use a newer cachefs", c.format, VersionString(), cacheFormat)
		}
		if noted < 512 || noted > 1<<32 {
			why, noted = fmt.Sprintf("the block size cannot be %s", m[1]), 0
		}
		if c.format == cacheFormat && !strings.Contains(string(b), strconv.Itoa(formatSince)) || c.format == 0 && len(m[3]) > 0 {
			why = fmt.Sprintf("it is damaged: %.100q", b)
		}
	}
	most, n, of := c.usualBlockSize()
	switch {
	case most == 0:
	case noted == 0:
		noted = most
		why += fmt.Sprintf(": the block size is taken from the meta files: %d", most)
	case most != noted && n > of/2:
		why = fmt.Sprintf("it says that the block size is %d, but %d of %d meta files have %d", noted, n, of, most)
		noted = most
	}
	if noted == 0 {
		noted = 1 << 20
	}
	if why != "" {
		c.found(Finding{Code: "U-SIZE", Class: FsckClean, File: "blocksize", Detail: why})
	}
	c.fs.bs = noted
	return nil
}

// usualBlockSize returns the block size that most of the first meta files
// have, and how many of them.
func (c *Fsck) usualBlockSize() (most int64, n, of int) {
	seen := map[int64]int{}
	for _, i := range c.dirs {
		if of >= 200 {
			break
		}
		c.eachName(filepath.Join(c.fs.metaDir, fmt.Sprintf("%03x", i)), func(name string) bool {
			ino, err := strconv.ParseUint(name, 16, 64)
			if err != nil {
				return true
			}
			buf, err := c.readHeader(c.fs.metaPath(ino))
			if err != nil {
				return true
			}
			// If the header is right for the block size it names.
			bs := int64(binary.LittleEndian.Uint32(buf[8:]))
			if _, err := decodeHeader(buf, ino, bs); err == nil && bs >= 512 {
				seen[bs]++
				of++
			}
			return of < 200
		})
	}
	for bs, k := range seen {
		if k > n {
			most, n = bs, k
		}
	}
	return most, n, of
}

func (c *Fsck) readHeader(p string) ([]byte, error) {
	f, err := openRead(p, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, metaHeaderSize)
	_, err = io.ReadFull(f, buf)
	return buf, err
}

// eachName calls fn for each name in a directory, until it returns false.
// A directory that is not there has no names.
func (c *Fsck) eachName(dir string, fn func(name string) bool) error {
	f, err := openRead(dir, unix.O_DIRECTORY)
	if os.IsNotExist(err) {
		return nil
	} else if err != nil {
		return err
	}
	defer f.Close()
	for {
		names, err := f.Readdirnames(1000)
		for _, n := range names {
			if !fn(n) {
				return nil
			}
		}
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
	}
}

// ownFiles are the names in CACHE, besides the names with .tmp.
var ownFiles = []string{"data", "meta", "links", "tmp", "journal", "journal.pos", "journal.done",
	"manifest", "identity", "blocksize", "cacheid", "lock", "clean", "lru.snap", "hold", "paused",
	"rekey", "backing-probe", "fsck"}

// checkState looks at the small files of the cache, and finds out how
// strict the rest is to be judged.
func (c *Fsck) checkState(context.Context) {
	dir := c.cfg.CacheDir
	fs := c.fs
	err := c.eachName(dir, func(name string) bool {
		switch {
		case strings.HasPrefix(name, "journal.damaged-"):
			c.found(Finding{Code: "U-KEPT", File: name, Detail: "the damaged journal that a mount with --force kept: remove it when it is not needed"})
		case name == "unplaced", strings.Contains(name, ".unused-"):
			c.found(Finding{Code: "U-KEPT", File: name, Detail: "files that a moved cache had no place for: remove it when it is not needed"})
		case !slices.Contains(ownFiles, strings.TrimSuffix(name, ".tmp")):
			c.found(Finding{Code: "U-EXTRA", File: name, Detail: "cachefs does not know this file"})
		}
		return true
	})
	if err != nil {
		c.unread(dir, err)
	}

	c.checkRekey()
	c.checkRepaired()
	c.checkIdentity()

	if c.unchecked == "" {
		for _, d := range []string{"data", "meta"} {
			var st unix.Stat_t
			err := unix.Lstat(filepath.Join(dir, d), &st)
			if err == nil && st.Mode&unix.S_IFMT != unix.S_IFDIR {
				err = unix.ENOTDIR
			}
			if err != nil {
				c.unread(filepath.Join(dir, d), err)
				c.unchecked = d + "/ cannot be read"
			}
		}
	}

	if b, err := readSmall(fs.manifestPath()); err == nil {
		m := parseManifest(b)
		switch {
		case m == nil:
			c.found(Finding{Code: "J-MANIFEST", Class: FsckClean, File: "manifest", Detail: "it does not fit its checksum: the end of the journal may be lost unseen"})
		case c.ident != nil && m.Session != c.ident.Session:
			if c.marked {
				c.found(Finding{Code: "J-MANIFEST", Class: FsckClean, File: "manifest", Detail: "it is of another mount than the last"})
			}
		case c.strict:
			c.man = m
		}
	} else if !os.IsNotExist(err) {
		c.unread(fs.manifestPath(), err)
	}
	if c.man != nil && c.man.Paused && !pathExists(fs.pausePath()) {
		c.found(Finding{Code: "U-PAUSED", Class: FsckClean, File: "paused", Detail: "it is lost: writing to backing was paused at the last unmount (the next mount pauses it again)"})
	}
}

// sameJSON reports whether v written as cachefs writes it gives b: if not,
// a name in it is not one that we know, for instance.
func sameJSON(b []byte, v any, indent string) bool {
	out, err := json.MarshalIndent(v, "", indent)
	if indent == "" {
		out, err = json.Marshal(v)
	}
	return err == nil && bytes.Equal(bytes.TrimSuffix(b, []byte("\n")), out)
}

// checkIdentity finds out whether the cache is where it was made, and
// whether the last unmount was clean, as findPlace does.
func (c *Fsck) checkIdentity() {
	fs := c.fs
	bad := func(what string) {
		c.found(Finding{Code: "U-IDENT", Class: FsckClean, File: "identity", Detail: what})
	}
	marker := func(p string) (string, bool) {
		b, err := readSmall(p)
		return strings.TrimSpace(string(b)), !os.IsNotExist(err)
	}
	now, hasNow := marker(fs.cleanPath())
	late, hasLate := marker(fs.lateCleanPath())

	b, err := readSmall(fs.identityPath())
	damaged := err != nil && !os.IsNotExist(err)
	if err == nil {
		if c.ident, err = parseIdentity(b); err != nil {
			c.ident, damaged = nil, true
		} else if !sameJSON(b, c.ident, " ") {
			bad("it is not as cachefs wrote it")
		}
	}
	fits, links, why := c.linksFit()
	switch {
	case c.ident != nil:
		if c.moved = c.placeDiffers(); c.moved != "" && fits && links > 0 {
			bad(fmt.Sprintf("it does not fit the cache, but the files do: the next mount looks at all files (%s)", c.moved))
			c.moved = ""
		} else if c.moved == "" && c.ident.Self.Born == 0 && !fits {
			c.moved = why // inode numbers can be the same by chance
		}
	case !fits:
		c.moved = why
	}
	want := now
	if c.ident != nil {
		want = c.ident.Session
	} else if hasNow && now != "" && now != late {
		want = "?"
	}
	c.cleanOK = hasNow && now == want
	lateOK := hasLate && late != "" && late == want
	c.marked = c.cleanOK || lateOK
	c.strict = c.marked && c.moved == ""
	switch {
	case damaged:
		bad(fmt.Sprintf("it is damaged: %v", err))
	case c.ident == nil && c.format >= 3:
		// Or this was killed in its first mount.
		if c.marked && now != "" {
			bad("it is lost")
		} else {
			c.found(Finding{Code: "U-IDENT", File: "identity", Detail: "there is none: the first mount of the cache was not finished, or it is lost"})
		}
	}
	marked := func(class FsckClass, file, what string) {
		c.found(Finding{Code: "U-CLEAN", Class: class, File: file, Detail: what})
	}
	switch {
	case hasNow && !c.cleanOK:
		marked(FsckClean, "clean", "it is not from the last mount: the next mount reads all meta files")
	case !hasNow && lateOK:
		marked(FsckInfo, "clean", "it is not there: the last unmount was not finished, or it is lost")
	case c.cleanOK && !lateOK && (hasLate || c.format == cacheFormat && c.ident != nil):
		marked(FsckClean, "tmp/clean", "it is lost or damaged: a copy of the cache cannot be trusted")
	}
	if !c.marked {
		c.found(Finding{Code: "U-CLEAN", Detail: "the last unmount was not clean: what a crash leaves is no error"})
	}
	if c.moved != "" {
		c.found(Finding{Code: "U-MOVED", Detail: fmt.Sprintf("the cache was moved, copied or restored (%s): the next mount finds the files again; until then only the checksums can be checked", c.moved)})
	}
}

// placeDiffers is movedReason for a cache with an identity file.
func (c *Fsck) placeDiffers() string {
	fs := c.fs
	for _, x := range []struct {
		path string
		was  fileID
	}{{fs.identityPath(), c.ident.Self}, {fs.dataDir, c.ident.Data}, {fs.metaDir, c.ident.Meta}} {
		if now, err := idOf(x.path); err == nil && now != x.was {
			return fmt.Sprintf("%s was %v and is %v", filepath.Base(x.path), x.was, now)
		}
	}
	var st unix.Stat_t
	if unix.Lstat(fs.identityPath(), &st) == nil &&
		unix.TimespecToNsec(st.Ctim)-unix.TimespecToNsec(st.Mtim) > int64(2*time.Second) {
		return "another program has written or changed the identity file"
	}
	return ""
}

// linksFit is linksMoved with a limit, but one bad link or header is not
// enough: it can be damage. links is how many it looked at.
func (c *Fsck) linksFit() (fits bool, links int, why string) {
	metas, good := 0, 0
	for _, i := range c.dirs {
		if links >= linksChecked {
			break
		}
		dir := filepath.Join(c.fs.metaDir, fmt.Sprintf("%03x", i))
		c.eachName(dir, func(name string) bool {
			num, link := strings.CutSuffix(name, ".d")
			ino, err := strconv.ParseUint(num, 16, 64)
			if err != nil {
				return true
			}
			if !link {
				metas++
				return true
			}
			now, err := idOf(filepath.Join(dir, name))
			if err != nil {
				return true
			}
			links++
			if now.Ino != ino {
				why = fmt.Sprintf("the file that was inode %d is inode %d", ino, now.Ino)
				return links < linksChecked
			}
			buf, err := c.readHeader(filepath.Join(dir, num))
			if err == nil {
				if h, err := decodeHeader(buf, ino, c.fs.bs); err == nil && h.bt.ns() != now.Born {
					why = fmt.Sprintf("inode %d is another file than before", ino)
					return links < linksChecked
				}
			}
			good++
			return links < linksChecked
		})
	}
	if links > 0 || metas == 0 {
		return good*2 >= links, links, why
	}
	if data, err := idOf(c.fs.dataDir); err == nil {
		if buf, err := c.readHeader(c.fs.metaPath(data.Ino)); err == nil {
			if h, err := decodeHeader(buf, data.Ino, c.fs.bs); err == nil && h.bt.ns() == data.Born {
				return true, 0, ""
			}
		}
	}
	return false, 0, "the meta files do not know the data directory"
}

// checkRekey looks for a rekey that is not finished.
func (c *Fsck) checkRekey() {
	fs := c.fs
	if !pathExists(fs.rekeyPath("")) {
		return
	}
	f := Finding{Code: "U-REKEY", File: "rekey"}
	b, err := readUpTo(fs.rekeyPath("commit"), 1<<28)
	var commit rekeyCommit
	switch {
	case os.IsNotExist(err) && pathExists(fs.metaDir):
		f.Detail = "left by a mount that was killed: the next one removes it"
	case err == nil && json.Unmarshal(b, &commit) == nil && sameJSON(b, &commit, ""):
		f.Detail = "a mount was killed while it gave the files of a moved cache their new places: the next one finishes that; the files cannot be checked before"
		c.unchecked = "a rekey is not finished"
	case pathExists(fs.metaDir):
		f.Class = FsckDirty
		f.Detail = "its commit is damaged: the next mount forgets it, or does it wrong"
		c.unchecked = "a rekey is damaged"
	default:
		f.Class = FsckDirty
		f.Detail = "its commit is lost or damaged, and the old meta files are gone"
		c.unchecked = "a rekey is damaged"
	}
	c.found(f)
}

// checkRepaired tells of repairs before this one.
func (c *Fsck) checkRepaired() {
	ds, err := repairs(c.cfg.CacheDir)
	if err != nil {
		c.unread(repairsDir(c.cfg.CacheDir), err)
	}
	for _, d := range ds {
		f := Finding{Code: "U-REPAIR", File: "fsck/" + d.id}
		switch what := d.unfinished(); {
		case what != "":
			f.Class = FsckDirty
			f.Detail = fmt.Sprintf("the %s was interrupted: cachefs fsck --repair finishes it; the files cannot be checked before", what)
			c.unchecked = "a repair is not finished"
		case !d.planned():
			f.Detail = "left by a repair that was killed before it changed anything: the next one removes it"
		case d.has("undone") || d.has("given-up"):
			f.Detail = "left by a repair that was undone, or never finished: remove it when it is not needed"
		default:
			f.Detail = "what is needed to undo a repair: remove it when it is not needed"
		}
		c.found(f)
	}
	for _, dir := range lostFiles(c.cfg.CacheDir) {
		rel, _ := filepath.Rel(c.cfg.CacheDir, dir)
		c.found(Finding{Code: "U-KEPT", File: rel, Detail: "changes that a repair set aside (see list.txt there): remove it when they are not needed"})
	}
}

// checkHold looks at CACHE/hold. It needs the journal.
func (c *Fsck) checkHold() {
	b, err := readSmall(c.fs.holdPath())
	if os.IsNotExist(err) {
		return
	}
	f := Finding{Code: "U-HOLD", File: "hold"}
	h := &hold{}
	if err == nil {
		err = json.Unmarshal(b, h)
	}
	switch {
	case err != nil || !sameJSON(b, h, " "):
		f.Class = FsckClean
		if len(c.j.pending) > 0 {
			f.Class = FsckDirty
		}
		f.Detail = "it is damaged: why the pending changes are held is not known"
	case len(c.j.pending) == 0:
		f.Detail = "changes were held, but none is pending any more"
	default:
		f.Detail = h.Error()
	}
	c.found(f)
}

// checkEnd is the last look.
func (c *Fsck) checkEnd(context.Context) {
	if n := c.nosum.Load(); n > 0 {
		c.found(Finding{Code: "B-NOSUM", Count: n, NBlocks: c.nosumBlocks.Load(),
			Detail: fmt.Sprintf("%d files have blocks without a checksum (from an older version, or a crash): damage in them cannot be seen", n)})
	}
	if n := c.v2.Load(); n > 0 {
		c.found(Finding{Code: "M-OLD", Count: n,
			Detail: fmt.Sprintf("%d meta files are of an older version, without a checksum: not all damage in them can be seen", n)})
	}
	if c.strict && c.format == cacheFormat && c.v3.Load() > 0 && !pathExists(c.fs.manifestPath()) {
		c.found(Finding{Code: "J-MANIFEST", Class: FsckClean, File: "manifest", Detail: "it is lost: the end of the journal may be lost unseen"})
	}
	if c.unchecked != "" {
		c.found(Finding{Code: "U-UNCHECKED", Detail: "the files were not checked: " + c.unchecked})
	}
	if c.lockFd < 0 {
		if pid, _ := journalUser(filepath.Join(c.cfg.CacheDir, "journal")); pid != "" || pathExists(filepath.Join(c.cfg.CacheDir, "lock")) != c.hadLock {
			c.found(Finding{Code: "U-LOCK", Class: FsckFatal, Detail: "the cache was mounted while it was checked: unmount it and check it again"})
		}
	}
}
