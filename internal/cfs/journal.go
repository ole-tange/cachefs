// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// Journal operations. Namespace ops are replayed against the backing
// directory in order. OpData means "upload the dirty blocks (and size)
// of the file that, at this point in the journal, lives at P".
const (
	OpMkdir    = "mkdir"
	OpMknod    = "mknod" // regular files (create), fifos, devices, sockets
	OpSymlink  = "symlink"
	OpLink     = "link"
	OpUnlink   = "unlink"
	OpRmdir    = "rmdir"
	OpRename   = "rename"
	OpChmod    = "chmod"
	OpChown    = "chown"
	OpUtimes   = "utimes"
	OpSetxattr = "setxattr"
	OpRmxattr  = "rmxattr"
	OpData     = "data"
	OpNoop     = "noop" // a record cancelled by compaction
)

// Record is one journal entry. Paths are relative to the root of the
// file system ("" is the root itself).
type Record struct {
	Seq   uint64 `json:"s"`
	Time  int64  `json:"t"`
	Op    string `json:"o"`
	P     string `json:"p"`
	P2    string `json:"p2,omitempty"`
	Mode  uint32 `json:"m,omitempty"`
	Rdev  uint64 `json:"r,omitempty"`
	Uid   int    `json:"u,omitempty"`
	Gid   int    `json:"g,omitempty"`
	Flags uint32 `json:"f,omitempty"`
	Ino   uint64 `json:"i,omitempty"`
	Gen   uint64 `json:"gn,omitempty"`
	// Pd and P2d are the cache inodes of the directories holding P and
	// P2, so the flusher can update their backing snapshots.
	Pd    uint64 `json:"pd,omitempty"`
	P2d   uint64 `json:"p2d,omitempty"`
	Name  string `json:"n,omitempty"`
	Val   []byte `json:"v,omitempty"`
	Atime int64  `json:"at,omitempty"`
	Mtime int64  `json:"mt,omitempty"`
	AOmit bool   `json:"ao,omitempty"`
	MOmit bool   `json:"mo,omitempty"`
	// NW: the rename target did not exist (a new name). Only then can
	// the rename be merged with a later one.
	NW bool `json:"nw,omitempty"`
	// RIno is the cache inode of the object a rename replaced (0: none,
	// unknown, or not a regular file or directory).
	RIno uint64 `json:"ri,omitempty"`
	// RSize and RMtime are the size and mtime (ns) in backing of the
	// regular file that this unlink or rename removes there; no RMtime:
	// not known, then RSize is that in the cache. Mtime is the one it had
	// in the cache: that of backing, if our own last change of the times
	// has got there. Name is the target if it is a symlink. Only hold.go
	// looks at them.
	RSize  int64 `json:"rs,omitempty"`
	RMtime int64 `json:"rm,omitempty"`
	// Cancel and X are records compaction cancelled (they become noops)
	// and rewrote together with this one: written in the same line, so
	// a torn write keeps all of it or none. Only on disk.
	Cancel []uint64  `json:"c,omitempty"`
	X      []*Record `json:"x,omitempty"`

	// In memory only, for the parallel flusher.
	state     int       // recIdle, recRunning or recApplied
	notBefore time.Time // retry after an error
	retries   int
}

const (
	recIdle = iota
	recRunning
	recApplied // applied, waiting for older records before it is popped
)

// JSON cannot hold strings that are not UTF-8, but file names can be any
// bytes (Latin-1, for instance). Such names are also written as bytes, in
// fields that older versions ignore.
type recordJSON struct {
	*plainRecord
	PB    []byte `json:"pb,omitempty"`
	P2B   []byte `json:"p2b,omitempty"`
	NameB []byte `json:"nb,omitempty"`
}

type plainRecord Record // without the methods

func (r *Record) MarshalJSON() ([]byte, error) {
	x := recordJSON{plainRecord: (*plainRecord)(r)}
	raw := func(s string) []byte {
		if utf8.ValidString(s) {
			return nil
		}
		return []byte(s)
	}
	x.PB, x.P2B, x.NameB = raw(r.P), raw(r.P2), raw(r.Name)
	return json.Marshal(x)
}

func (r *Record) UnmarshalJSON(b []byte) error {
	x := recordJSON{plainRecord: (*plainRecord)(r)}
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	for _, f := range []struct {
		s *string
		b []byte
	}{{&r.P, x.PB}, {&r.P2, x.P2B}, {&r.Name, x.NameB}} {
		if f.b != nil {
			*f.s = string(f.b)
		}
	}
	return nil
}

// Journal is an append-only log of operations that still have to be
// applied to the backing directory. Records with Seq <= applied have
// been applied. The pending records are kept in memory as well; they
// are needed to translate current paths to backing paths.
type Journal struct {
	mu      sync.Mutex
	cond    *sync.Cond
	f       *os.File // nil: only loaded
	posPath string
	path    string
	nextSeq uint64
	applied uint64
	pending []*Record
	// renames counts pending rename records, so translation can be
	// skipped in the common case.
	renames int
	// dataPend counts the data records per inode not popped yet.
	dataPend map[uint64]int
	dirtyW   bool         // lines not yet fsynced
	writes   atomic.Int64 // changes of the journal files
	closing  bool         // WaitChange returns at once
	merged   int64        // records saved by compaction
	// applying holds the backing paths of the namespace record the
	// flusher is applying; readers holds the backing paths in use by
	// readers. A reader and the flusher never work on related paths at
	// the same time, unrelated ones proceed in parallel.
	applying map[uint64][]string
	readers  map[string]int
	// done holds seqs applied out of order (journal.done), so they are
	// not applied again after a restart.
	doneF    *os.File
	donePath string

	// chain is the checksum of the last line, size that of the file. torn:
	// there is half a line after it, from a write that failed. late: lines
	// that could not be written yet (seal.go). room: there is space on the
	// disk for the file up to here (Reserve).
	chain uint32
	size  int64
	torn  bool
	late  [][]byte
	room  int64
	// lost: the disk did not take some of the lines. The kernel tells that
	// once. The next Sync writes all of them to a new file.
	lost bool

	// unnoted: applied records of which the disk does not have that yet. It
	// was last tried at noteTry. posErr: why journal.pos cannot be written,
	// since posFailed.
	unnoted            []*Record
	posErr             error
	posFailed, noteTry time.Time
}

// OpenJournal loads the journal in dir and makes it ready for appending.
func OpenJournal(dir string) (*Journal, error) {
	j, err := loadJournal(dir)
	if err != nil {
		return nil, err
	}
	// Rewrite the journal with only the pending records so a torn
	// tail is removed before we start appending.
	if err := j.openNew(); isFull(err) {
		// Not with what compaction made of the records in memory.
		j = newJournal(dir)
		if e := j.read(false); e != nil {
			return nil, e
		}
		if e := j.openOld(); e != nil {
			return nil, err
		}
	} else if err != nil {
		return nil, err
	}
	if !pathExists(j.posPath) {
		// So that it has its place on a disk that gets full.
		j.writePos(j.applied)
	}
	j.allocate(journalRoom)
	return j, nil
}

// openNew writes the pending records to a new file and opens that.
func (j *Journal) openNew() (err error) {
	tmp := j.path + ".tmp"
	if j.chain, j.size, err = j.writeTo(tmp); err == nil {
		err = os.Rename(tmp, j.path)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	// The records it listed are gone from the rewritten journal.
	if err := os.Truncate(j.donePath, 0); err != nil && !os.IsNotExist(err) {
		return err
	}
	j.f, err = os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0600)
	return err
}

// openOld opens the file as it is, for a disk without space for a new one. It
// removes half a line at the end. The lines must have checksums.
func (j *Journal) openOld() error {
	b, err := os.ReadFile(j.path)
	if err != nil {
		return err
	}
	for {
		line, rest, whole := bytes.Cut(b, []byte("\n"))
		if !whole {
			break
		}
		_, ck := openLine(line)
		if !ck.good || ck.link != j.chain {
			return errors.New("a line without a good checksum")
		}
		j.chain, j.size, b = ck.own, j.size+int64(len(line))+1, rest
	}
	if j.f, err = os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0600); err != nil {
		return err
	}
	if err := j.f.Truncate(j.size); err != nil {
		j.f.Close()
		return err
	}
	return nil
}

// newJournal returns a journal without records.
func newJournal(dir string) *Journal {
	j := &Journal{
		path:     filepath.Join(dir, "journal"),
		posPath:  filepath.Join(dir, "journal.pos"),
		donePath: filepath.Join(dir, "journal.done"),
		nextSeq:  1,
	}
	j.cond = sync.NewCond(&j.mu)
	return j
}

// loadJournal reads the pending records of the journal in dir. It
// changes nothing on disk.
func loadJournal(dir string) (*Journal, error) {
	j := newJournal(dir)
	if err := j.read(true); err != nil {
		return nil, err
	}
	return j, nil
}

// read reads the records. compact: they are compacted.
func (j *Journal) read(compact bool) error {
	if b, err := readSmall(j.posPath); err == nil {
		v, _, err := openNum(strings.TrimSpace(string(b)), " ")
		if err != nil {
			return fmt.Errorf("bad journal.pos: %v", err)
		}
		j.applied = v
	} else if !os.IsNotExist(err) {
		return err
	}
	j.nextSeq = j.applied + 1

	// Load records not yet applied. A torn last line (crash in the
	// middle of an append) is ignored.
	bySeq := map[uint64]int{}
	sealed := false // the lines have checksums
	if f, err := os.Open(j.path); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), maxLine)
		for sc.Scan() {
			var r Record
			line, ck := openLine(sc.Bytes())
			sealed = sealed || ck.sealed
			if sealed && !ck.good || json.Unmarshal(line, &r) != nil {
				break
			}
			j.load(&r, bySeq)
		}
		f.Close()
	}
	b, err := os.ReadFile(j.donePath)
	if err != nil {
		b = nil
	}
	j.loaded(doneSeqs(b, sealed), compact)
	return nil
}

// load adds record r, the next one in the file, while the journal is
// loaded. bySeq has the places of the records in j.pending.
func (j *Journal) load(r *Record, bySeq map[uint64]int) {
	if r.Seq >= j.nextSeq {
		j.nextSeq = r.Seq + 1
	}
	// Done whatever the seq of the line itself: the records it names may
	// be younger than what is applied.
	for _, s := range r.Cancel {
		if i, ok := bySeq[s]; ok {
			j.pending[i] = &Record{Seq: s, Op: OpNoop}
		}
	}
	for _, x := range r.X {
		if i, ok := bySeq[x.Seq]; ok {
			j.pending[i] = x
		}
	}
	r.Cancel, r.X = nil, nil
	if r.Seq <= j.applied {
		return
	}
	if i, ok := bySeq[r.Seq]; ok {
		// A compacted record replaces its first version.
		j.pending[i] = r
		return
	}
	bySeq[r.Seq] = len(j.pending)
	j.pending = append(j.pending, r)
}

// loaded ends the loading of the journal: seqs are the records in
// journal.done.
func (j *Journal) loaded(seqs map[uint64]bool, compact bool) {
	done := j.whichDone(seqs)
	// Compact what is left from the last run.
	recs := j.pending
	j.pending = nil
	for i, r := range recs {
		if r.Op == OpNoop || done[i] {
			continue
		}
		if !compact || !j.compact(r) {
			j.pending = append(j.pending, r)
		}
	}
	j.renames = 0
	j.dataPend = map[uint64]int{}
	for _, r := range j.pending {
		if r.Op == OpRename {
			j.renames++
		}
		if r.Op == OpData {
			j.dataPend[r.Ino]++
		}
	}
}

// doneSeqs reads the numbers in b, the contents of journal.done. sealed:
// its lines have checksums. Then one without was torn in a crash.
func doneSeqs(b []byte, sealed bool) map[uint64]bool {
	seqs := map[uint64]bool{}
	for _, l := range strings.Fields(string(b)) {
		if v, has, err := openNum(l, ":"); err == nil && (has || !sealed) {
			seqs[v] = true
		}
	}
	return seqs
}

// whichDone tells which of the pending records are done. seqs are the
// numbers in journal.done.
func (j *Journal) whichDone(seqs map[uint64]bool) []bool {
	done := make([]bool, len(j.pending))
	for v := range seqs {
		// A new record must not get a number that counts as done.
		j.nextSeq = max(j.nextSeq, v+1)
	}
	// Records about the same paths or the same file are applied in order.
	// So if one is done, the older ones are too, also if their lines are
	// lost. Doing them again would undo it: an unlink before a create.
	paths, above, inos := map[string]bool{}, map[string]bool{}, map[uint64]bool{}
	related := func(p string) bool {
		if paths[p] || above[p] {
			return true
		}
		for p != "" {
			if p = parentPath(p); paths[p] {
				return true
			}
		}
		return false
	}
	add := func(p string) {
		paths[p] = true
		for p != "" {
			p = parentPath(p)
			above[p] = true
		}
	}
	for i := len(done) - 1; i >= 0 && len(seqs) > 0; i-- {
		r := j.pending[i]
		if !seqs[r.Seq] && (r.Op == OpNoop || !related(r.P) && (r.P2 == "" || !related(r.P2)) && !inos[r.Ino]) {
			continue
		}
		done[i] = true
		if r.Op == OpNoop {
			continue
		}
		add(r.P)
		if r.P2 != "" {
			add(r.P2)
		}
		if r.Ino != 0 {
			inos[r.Ino] = true
		}
	}
	return done
}

// writeTo writes the records that are not applied to a new file at path and
// fsyncs it. It returns the checksum of the last line, and the size.
func (j *Journal) writeTo(path string) (chain uint32, size int64, err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	for _, r := range j.pending {
		if r.state == recApplied {
			continue
		}
		// What compaction at load cancelled is not written at all.
		r.Cancel, r.X = nil, nil
		b, _ := json.Marshal(r)
		b, chain = sealLine(b, chain)
		w.Write(b)
		size += int64(len(b))
	}
	if err := w.Flush(); err != nil {
		return 0, 0, err
	}
	return chain, size, f.Sync()
}

// renew replaces the file by a new one with the records that are not applied,
// and makes it durable. Caller holds j.mu.
func (j *Journal) renew() error {
	tmp := j.path + ".tmp"
	chain, size, err := j.writeTo(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, j.path); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	j.f.Close()
	j.f, j.chain, j.size, j.torn, j.room = f, chain, size, false, 0
	// The applied records are not in it, and it has all the others.
	j.late, j.unnoted = nil, nil
	if j.doneF != nil {
		j.doneF.Truncate(0)
	}
	j.allocate(journalRoom)
	return syncDir(filepath.Dir(j.path))
}

// journalRoom is how much space is allocated for the journal at a time, ahead
// of its end.
const journalRoom = 128 << 10

// Reserve makes sure that there is space on the disk for the records rs. It
// comes before an operation changes the cache: a change that cannot be
// written down would never reach backing. After an error nothing may change.
// Only the caller may append before it has appended rs (it holds nsMu). Only
// the paths and values in rs matter.
func (j *Journal) Reserve(rs ...*Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.reserve(rs...)
}

func (j *Journal) reserve(rs ...*Record) error {
	if err := j.writeLate(); err != nil {
		return err
	}
	n := int64(0)
	for _, r := range rs {
		n += r.maxLine()
	}
	if j.size+n <= j.room {
		return nil
	}
	if n < journalRoom && j.allocate(journalRoom) == nil {
		return nil
	}
	return j.allocate(n)
}

// allocate allocates the space for the next n bytes of the journal. The file
// keeps its size. Without an error there still may be none, if the file system
// cannot do that. Caller holds j.mu.
func (j *Journal) allocate(n int64) error {
	switch err := fallocate(int(j.f.Fd()), unix.FALLOC_FL_KEEP_SIZE, j.size, n); err {
	case nil:
		j.room = j.size + n
		return nil
	case unix.ENOTSUP, unix.ENOSYS, unix.EINVAL:
		return nil
	default:
		return err
	}
}

// maxLine is more than the line of r can take in the journal.
func (r *Record) maxLine() int64 {
	// A byte takes up to 6 in JSON, and a name that is not UTF-8 is in the
	// line twice.
	return 1024 + 8*int64(len(r.P)+len(r.P2)+len(r.Name)) + 2*int64(len(r.Val))
}

// Append adds a record. The record is written to the OS page cache
// immediately; Sync makes it durable. After an error nothing has changed.
func (j *Journal) Append(r *Record) error { return j.append(r, false) }

// AppendDone is Append for an operation that the cache has done already. The
// record is kept in any case, so the flusher does it in backing. An error says
// that it is only in memory. Then writing it is tried again before the next
// line, and Sync fails until that is done.
func (j *Journal) AppendDone(r *Record) error { return j.append(r, true) }

func (j *Journal) append(r *Record, done bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	// Before compaction, which forgets records that r makes needless.
	if err := j.reserve(r); err != nil && !done {
		return err
	}
	r.Time = time.Now().UnixNano()
	if !noCompactOnAppend && j.compact(r) {
		// The merged record was rewritten instead.
		j.cond.Broadcast()
		return j.keepLate(done)
	}
	r.Seq = j.nextSeq
	j.nextSeq++
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	keep := done || r.Cancel != nil
	r.Cancel, r.X = nil, nil // written; a later rewrite need not repeat them
	j.late = append(j.late, b)
	if err := j.writeLate(); err != nil && !keep {
		j.late = j.late[:len(j.late)-1]
		return err
	}
	j.pending = append(j.pending, r)
	if r.Op == OpData {
		if j.dataPend == nil {
			j.dataPend = map[uint64]int{}
		}
		j.dataPend[r.Ino]++
	}
	if r.Op == OpRename {
		j.renames++
	}
	j.cond.Broadcast()
	return j.keepLate(done)
}

// keepLate returns an error if lines are only in memory and the caller wants
// to know. Caller holds j.mu.
func (j *Journal) keepLate(want bool) error {
	if !want || len(j.late) == 0 {
		return nil
	}
	return j.writeLate()
}

// Unwritten returns how many lines are only in memory, because they could not
// be written.
func (j *Journal) Unwritten() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.late)
}

// related reports whether paths a and b are the same or one is inside
// the other.
func related(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) < len(b) {
		a, b = b, a
	}
	return b == "" || strings.HasPrefix(a, b) && a[len(b)] == '/'
}

func touches(r *Record, p string) bool {
	if related(r.P, p) {
		return true
	}
	return r.P2 != "" && related(r.P2, p)
}

// noCompactOnAppend is for tests: journals of older versions were not
// compacted when written, only when loaded.
var noCompactOnAppend bool

// compactWindow bounds how far back a merge partner is searched.
const compactWindow = 20000

// utimesWindow is the same for utimes, which is cheap to replay but
// frequent (rsync -t, touch on a whole tree): each search of the full
// window would cost about 0.3 ms.
const utimesWindow = 1000

// compact tries to save records: see compactRemove, compactReplace,
// compactUtimes and compactRename. It reports whether r was absorbed
// (it is not to be appended). Caller holds j.mu.
func (j *Journal) compact(r *Record) bool {
	switch r.Op {
	case OpUnlink, OpRmdir:
		return j.compactRemove(r)
	case OpUtimes:
		return j.compactUtimes(r)
	case OpRename:
		if j.compactReplace(r) {
			return false // r stays, carrying the cancellation
		}
		return j.compactRename(r)
	}
	return false
}

// compactRename tries to fold rename r (B -> C) into the record that put the
// object at B: a create at B becomes a create at C, a rename A -> B
// becomes A -> C, and C -> B followed by B -> C cancels out. This is only
// done when no record in between touches A, B or C (or anything inside
// or above them), so nobody could have seen the difference, when B
// was a new name, so the earlier rename did not replace anything there,
// and when C was a new name or is known to be another file.
// It reports whether r was absorbed. Caller holds j.mu.
func (j *Journal) compactRename(r *Record) bool {
	if r.Flags != 0 || r.P == r.P2 {
		return false
	}
	if !r.NW && (r.RIno == 0 || r.RIno == r.Ino) {
		// C existed and may be another name of the same file, which
		// makes B -> C do nothing (rename(2)), but A -> C not.
		return false
	}
	b, c := r.P, r.P2
	lo := len(j.pending) - compactWindow
	if lo < 0 {
		lo = 0
	}
	for i := len(j.pending) - 1; i >= lo; i-- {
		k := j.pending[i]
		if k.state != recIdle {
			return false
		}
		if !touches(k, b) && !touches(k, c) {
			continue
		}
		var a string
		switch {
		case k.Op == OpRename && k.Flags == 0 && k.P2 == b && k.NW:
			a = k.P
		case (k.Op == OpMknod || k.Op == OpMkdir || k.Op == OpSymlink) && k.P == b && r.NW:
			// A create cannot replace an existing C.
		default:
			return false
		}
		if a != "" && a != c && related(a, c) {
			// A -> C would move a directory into or onto itself.
			return false
		}
		if a != "" {
			for _, x := range j.pending[i+1:] {
				if touches(x, a) {
					return false
				}
			}
		}
		if a == c {
			// C -> B -> C: back where it was, B never existed.
			j.pending = append(j.pending[:i], j.pending[i+1:]...)
			j.renames--
			j.merged += 2
			j.rewrite(&Record{Seq: k.Seq, Time: k.Time, Op: OpNoop})
			return true
		}
		if a != "" {
			k.P2 = c
			k.P2d = r.P2d
			k.NW = r.NW
			k.sameVictim(r)
		} else {
			k.P = c
			k.Pd = r.P2d
		}
		if r.Ino != 0 {
			k.Ino = r.Ino
		}
		j.merged++
		j.rewrite(k)
		return true
	}
	return false
}

// compactUtimes merges utimes r into the previous utimes of the same
// object, when no record in between touches the object (by path, also
// above or below it, or by inode): only the last times count, and
// nobody can have seen the earlier ones in backing. The earlier record
// keeps its place (so a file touched over and over still gets flushed)
// and gets the new times; a time r leaves alone stays as it was.
// It reports whether r was absorbed. Caller holds j.mu.
func (j *Journal) compactUtimes(r *Record) bool {
	lo := len(j.pending) - utimesWindow
	if lo < 0 {
		lo = 0
	}
	for i := len(j.pending) - 1; i >= lo; i-- {
		k := j.pending[i]
		if !touches(k, r.P) && (r.Ino == 0 || k.Ino != r.Ino) {
			continue
		}
		if k.Op != OpUtimes || k.P != r.P || k.Ino != r.Ino || k.state != recIdle {
			return false
		}
		if !r.AOmit {
			k.Atime, k.AOmit = r.Atime, false
		}
		if !r.MOmit {
			k.Mtime, k.MOmit = r.Mtime, false
		}
		j.merged++
		j.rewrite(k)
		return true
	}
	return false
}

// Kinds of removal compaction follows an object back for.
const (
	rmUnlink  = iota // unlink: a file, symlink, device, ... or one name of it
	rmRmdir          // rmdir: a directory
	rmReplace        // rename onto it: either
)

// compactRemove handles unlink/rmdir r: if the object it removes was
// put there by a record still waiting in the queue, it never needs to
// exist in backing, and that record, r and everything in between that
// is only about the object go. "seq 153 > tmp/153; rm tmp/153" then
// costs nothing to flush, also when the file was renamed or its
// directory was moved in between. See removable.
// It reports whether r was absorbed. Caller holds j.mu.
func (j *Journal) compactRemove(r *Record) bool {
	kind := rmUnlink
	if r.Op == OpRmdir {
		kind = rmRmdir
	}
	drop, conv, ok := j.removable(r.P, r.Ino, kind, 0)
	if !ok {
		return false
	}
	j.cancel(nil, drop, conv)
	return true
}

// compactReplace handles a rename r onto an existing name: for the
// object it replaced that is the same as an unlink, so the object's
// life in the queue is cancelled as for an unlink (see removable) when
// it began there. r stays: it now moves onto a name that is free in
// backing at that point, or replaces what was there before the
// object. "write tmp; mv cur cur.old; mv tmp cur" again and again
// while backing is far behind sends only the last versions. It reports
// whether something was cancelled. Caller holds j.mu.
func (j *Journal) compactReplace(r *Record) bool {
	// RENAME_NOREPLACE never replaces, RENAME_EXCHANGE keeps both,
	// RENAME_WHITEOUT leaves something behind.
	if r.NW || r.Flags != 0 || related(r.P, r.P2) {
		return false
	}
	drop, conv, ok := j.removable(r.P2, r.RIno, rmReplace, r.Ino)
	if !ok {
		return false
	}
	j.cancel(r, drop, conv)
	return true
}

// removable follows the object that is at path p after the last record
// back through the queue, to find out whether its whole life there can
// be cancelled. ino is its inode (0: unknown). For rmReplace, src is
// the inode of the object that replaces it (0: unknown), which must be
// another one.
//
// The object is followed back by its path, which is exact as the
// journal's order is the cache's order: a rename that moved it (or a
// directory above it) gives the path it had before. Its inode, where
// the records have one, must agree. Walking back, a record that touches
// the object's path at that point
//
//   - changes the object (data, chmod, chown, utimes, xattrs): dropped
//   - moved the object there (rename X -> P onto a new name): dropped,
//     the object was at X before
//   - moved the object there over another object (rename X -> P that
//     replaced something): becomes an unlink (rmdir) of P, which is
//     what it did to the object that was there; it is dropped instead
//     if the record touching P before it removes P (P is then free)
//   - moved a directory above it: kept, the object was below the old
//     name before
//   - changes a directory above it (chmod, utimes, ...): kept
//   - created it (mknod/symlink for unlink, mkdir for rmdir, any of
//     them for rmReplace): dropped, and the search ends: the object
//     never reaches backing
//   - linked it there (link P -> X, for a non-directory): if no change
//     of the object was in between, only this name never needs to
//     exist: the link and the renames of the name go, the file stays
//     under X
//
// Anything else means no: a hard link to the object (the removal only
// removes one name), a swap of two objects, records inside a removed
// directory, a record already running or done (the create is on its
// way to backing, so the removal must follow it), or a record about the
// same inode under a name not followed.
//
// It returns the indexes of the records to drop (descending) and the
// renames to rewrite as removals. Caller holds j.mu.
func (j *Journal) removable(p string, ino uint64, kind int, src uint64) (drop []int, conv []*Record, ok bool) {
	cur := p
	sameIno := func(k *Record) bool {
		return (ino == 0 || k.Ino == 0 || k.Ino == ino) && (src == 0 || k.Ino != src)
	}
	lo := len(j.pending) - compactWindow
	if lo < 0 {
		lo = 0
	}
	var over []int     // renames that replaced something, descending
	changed := false   // drop has a change of the object
	elsewhere := false // a record about the inode under another name
	for i := len(j.pending) - 1; i >= lo; i-- {
		k := j.pending[i]
		if !touches(k, cur) {
			if ino != 0 && k.Ino == ino {
				elsewhere = true
			}
			continue
		}
		if k.state != recIdle {
			return nil, nil, false
		}
		switch {
		case k.P == cur && k.P2 == "" && isChange(k.Op):
			if !sameIno(k) {
				return nil, nil, false
			}
			drop = append(drop, i)
			changed = true
		case k.Op == OpRename && k.P2 == cur:
			// Not a swap (the other object moves too).
			if !plainRename(k) || related(k.P, cur) || !sameIno(k) {
				return nil, nil, false
			}
			if k.NW {
				drop = append(drop, i)
			} else {
				over = append(over, i)
			}
			cur = k.P
		case k.Op == OpRename && strictlyBelow(cur, k.P2):
			// A directory above it was moved.
			if !plainRename(k) || related(k.P, cur) {
				return nil, nil, false
			}
			cur, _ = replacePrefix(cur, k.P2, k.P)
		case k.P2 == "" && strictlyBelow(cur, k.P) && isChange(k.Op) && k.Op != OpData:
			// A change of a directory above it.
		case k.P == cur && k.P2 == "" && isCreate(k.Op, kind):
			// Created here. A hard link made under a name we did not
			// follow would show up with the same inode.
			if elsewhere || !sameIno(k) {
				return nil, nil, false
			}
			drop = append(drop, i)
			drop, conv = j.removals(drop, over, k.Op == OpMkdir)
			return drop, conv, true
		case k.Op == OpLink && k.P == cur && kind != rmRmdir:
			// A second name, removed again. The file itself stays
			// (under k.P2), so a change of it made via this name must
			// still reach backing. For a rename the file it moves must
			// be known to be another one.
			if changed || !sameIno(k) || kind == rmReplace && (src == 0 || k.Ino == 0) {
				return nil, nil, false
			}
			// A rename "over" another name of the same file does
			// nothing (rename(2)); with the file under two names that
			// is only ruled out where the rename knows it replaced
			// another one.
			for _, o := range over {
				if j.pending[o].RIno == 0 {
					return nil, nil, false
				}
			}
			drop = append(drop, i)
			drop, conv = j.removals(drop, over, false)
			return drop, conv, true
		default:
			return nil, nil, false
		}
	}
	return nil, nil, false
}

// isCreate reports whether op creates an object removal kind removes.
func isCreate(op string, kind int) bool {
	switch op {
	case OpMknod, OpSymlink:
		return kind != rmRmdir
	case OpMkdir:
		return kind != rmUnlink
	}
	return false
}

// removals turns the renames in over, which moved the object onto a
// name over another object, into removals of that name (rmdir if the
// object is a directory: what it replaced was one too). A rename whose
// target is already free (the record touching it before is a removal
// of it, as one made here earlier) is dropped instead. It returns drop
// with those added, descending, and the new records. Caller holds j.mu.
func (j *Journal) removals(drop, over []int, dir bool) ([]int, []*Record) {
	var conv []*Record
	for _, i := range over {
		k := j.pending[i]
		if j.freeBefore(i, k.P2) {
			drop = append(drop, i)
			continue
		}
		op := OpUnlink
		if dir {
			op = OpRmdir
		}
		c := &Record{Seq: k.Seq, Time: k.Time, Op: op, P: k.P2, Ino: k.RIno, Pd: k.P2d}
		c.sameVictim(k)
		conv = append(conv, c)
	}
	if len(over) > 0 {
		sort.Sort(sort.Reverse(sort.IntSlice(drop)))
	}
	return drop, conv
}

// freeBefore reports whether nothing is at p in backing just before
// pending record i: the newest record before it that touches p removes
// p. Caller holds j.mu.
func (j *Journal) freeBefore(i int, p string) bool {
	lo := i - compactWindow
	if lo < 0 {
		lo = 0
	}
	for i--; i >= lo; i-- {
		k := j.pending[i]
		if touches(k, p) {
			return (k.Op == OpUnlink || k.Op == OpRmdir) && k.P == p
		}
	}
	return false
}

// cancel drops the pending records at idx (descending) and replaces
// the renames conv names by their new versions. r is the record being
// appended that stays (a rename that replaced the object), or nil if it
// is absorbed.
//
// All of it is written in one line: the line of r, or else a rewritten
// record or a noop that carries the rest. Should only part of the line
// survive a crash, the loader ignores the whole line, so the journal is
// as before. Caller holds j.mu.
func (j *Journal) cancel(r *Record, idx []int, conv []*Record) {
	seqs := make([]uint64, len(idx))
	for n, d := range idx {
		seqs[n] = j.pending[d].Seq
	}
	if r != nil {
		r.Cancel, r.X = seqs, conv
	} else {
		var line *Record
		switch {
		case len(conv) > 0:
			c := *conv[0]
			line = &c
			line.X = conv[1:]
			line.Cancel = seqs
		default:
			line = &Record{Seq: seqs[0], Time: j.pending[idx[0]].Time, Op: OpNoop}
			line.Cancel = seqs[1:]
		}
		if len(line.X) == 0 {
			line.X = nil
		}
		j.rewrite(line)
	}
	bySeq := map[uint64]*Record{}
	for _, c := range conv {
		bySeq[c.Seq] = c
	}
	for i, x := range j.pending {
		if c := bySeq[x.Seq]; c != nil {
			j.pending[i] = c
			j.renames-- // it was a rename
		}
	}
	for _, d := range idx {
		x := j.pending[d]
		if x.Op == OpData && j.dataPend != nil {
			if j.dataPend[x.Ino]--; j.dataPend[x.Ino] <= 0 {
				delete(j.dataPend, x.Ino)
			}
		}
		if x.Op == OpRename {
			j.renames--
		}
		j.pending = append(j.pending[:d], j.pending[d+1:]...)
	}
	j.merged += int64(len(idx))
	if r == nil {
		j.merged++
	}
}

// sameVictim says that r removes what x removes.
func (r *Record) sameVictim(x *Record) {
	r.RSize, r.RMtime, r.Mtime, r.Name = x.RSize, x.RMtime, x.Mtime, x.Name
}

// isChange reports whether op changes an object without changing any
// name.
func isChange(op string) bool {
	switch op {
	case OpData, OpChmod, OpChown, OpUtimes, OpSetxattr, OpRmxattr:
		return true
	}
	return false
}

// plainRename reports whether rename r only moves one object (no swap,
// no whiteout). RENAME_NOREPLACE moves only onto a new name.
func plainRename(r *Record) bool {
	return r.Flags&^renameNoreplace == 0
}

// strictlyBelow reports whether p lies inside directory d.
func strictlyBelow(p, d string) bool {
	return p != d && related(p, d) && len(p) > len(d)
}

// rewrite appends a new version of an already written record; the
// loader keeps the last version of each seq. If it cannot be written, that
// is tried again before the next line. Caller holds j.mu.
func (j *Journal) rewrite(r *Record) {
	if j.f == nil {
		return // loading; the journal is rewritten afterwards
	}
	b, _ := json.Marshal(r)
	j.late = append(j.late, b)
	j.writeLate()
}

func (j *Journal) writeLate() error {
	for len(j.late) > 0 {
		if err := j.writeLine(j.late[0]); err != nil {
			return err
		}
		j.late = j.late[1:]
	}
	return nil
}

// writeLine appends a line, given without its "ck", in one write. Caller
// holds j.mu.
func (j *Journal) writeLine(b []byte) error {
	if j.torn {
		// No line may follow half a line: it would be lost with it.
		if err := j.f.Truncate(j.size); err != nil {
			return err
		}
		j.torn = false
	}
	b, own := sealLine(b, j.chain)
	if _, err := journalWrite(j.f, b); err != nil {
		// That frees the space beyond the end, too.
		j.torn, j.room = j.f.Truncate(j.size) != nil, 0
		return err
	}
	j.chain = own
	j.size += int64(len(b))
	j.dirtyW = true
	j.writes.Add(1)
	return nil
}

// journalWrite writes a line to the journal. Tests let it fail.
var journalWrite = (*os.File).Write

// Next picks the oldest record that can be applied now: it is idle,
// not waiting for a retry, eligible (flush delay, pause), and touches
// no path that an older record not yet applied touches, nor one a
// reader uses. It is marked running. Only the first window records are
// considered. nil if there is none. A record that is applied, but not on
// disk as such, counts as one that is not (Done).
func (j *Journal) Next(window int, eligible func(*Record) bool) *Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	if (j.posErr != nil || len(j.unnoted) > 0) && now.Sub(j.noteTry) > 100*time.Millisecond {
		j.note()
	}
	var blockers []string
	// Records about one object go in journal order even under
	// different names (hard links): two uploads of one file must not
	// overlap.
	var inos map[uint64]bool
	block := func(r *Record) {
		if r.Ino != 0 {
			if inos == nil {
				inos = map[uint64]bool{}
			}
			inos[r.Ino] = true
		}
		blockers = append(blockers, r.P)
		if r.P2 != "" {
			blockers = append(blockers, r.P2)
		}
	}
	for i, r := range j.pending {
		if i >= window {
			break
		}
		switch r.state {
		case recApplied:
			if slices.Contains(j.unnoted, r) {
				block(r)
			}
			continue
		case recRunning:
			block(r)
			continue
		}
		if !eligible(r) {
			break
		}
		if now.Before(r.notBefore) || r.Ino != 0 && inos[r.Ino] || relatedAny(r.P, blockers) || r.P2 != "" && relatedAny(r.P2, blockers) {
			block(r)
			continue
		}
		paths := []string{r.P}
		if r.P2 != "" {
			paths = append(paths, r.P2)
		}
		busy := false
		if r.Op != OpData {
			for p := range j.readers {
				if relatedAny(p, paths) {
					busy = true
					break
				}
			}
		}
		if busy {
			block(r)
			continue
		}
		r.state = recRunning
		if r.Op != OpData {
			if j.applying == nil {
				j.applying = map[uint64][]string{}
			}
			j.applying[r.Seq] = paths
		}
		return r
	}
	return nil
}

// Done ends a Next. On success the record counts as applied; records
// are popped from the head as soon as all older ones are applied. On
// failure it becomes idle again and is retried after backoff.
//
// Until the disk has it that a record is applied, no other about the same
// names or file may start: after a crash it is applied again, and must not
// find what the other one made. An error says that this waits now; Next tries
// again.
func (j *Journal) Done(r *Record, err error, backoff time.Duration) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	defer j.cond.Broadcast()
	delete(j.applying, r.Seq)
	if err != nil {
		r.state = recIdle
		r.notBefore = time.Now().Add(backoff)
		return nil
	}
	r.state = recApplied
	j.unnoted = append(j.unnoted, r)
	defer j.writes.Add(1)
	failing := j.posErr != nil || len(j.unnoted) > 1
	if err := j.note(); !failing {
		return err
	}
	return nil
}

// note notes on disk which records are applied, and pops those from the head.
// Caller holds j.mu.
func (j *Journal) note() error {
	j.noteTry = time.Now()
	err := j.noteHead()
	if err != nil && j.posErr == nil {
		j.posFailed = j.noteTry
	}
	j.posErr = err
	// Out of order, or journal.pos cannot be written: remember them in case
	// we restart before the older records are done.
	for len(j.unnoted) > 0 {
		if r := j.unnoted[0]; r.Seq > j.applied {
			if e := j.noteDone(r); e != nil {
				err = errors.Join(err, e)
				break
			}
		}
		j.unnoted = j.unnoted[1:]
	}
	return err
}

// PosError returns why journal.pos cannot be written, if that has been so
// for at least d. The journal does not get empty then.
func (j *Journal) PosError(d time.Duration) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.posErr == nil || time.Since(j.posFailed) < d {
		return nil
	}
	defer j.cond.Broadcast()
	j.note() // it may be fine by now
	return j.posErr
}

func (j *Journal) noteDone(r *Record) error {
	if j.doneF == nil {
		f, err := os.OpenFile(j.donePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		j.doneF = f
	}
	st, err := j.doneF.Stat()
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintln(j.doneF, sealNum(r.Seq, ":")); err != nil {
		j.doneF.Truncate(st.Size()) // no half lines
		return err
	}
	return nil
}

// noteHead pops the applied records at the head, after it has written the
// number of the last one to journal.pos.
func (j *Journal) noteHead() error {
	n := 0
	for n < len(j.pending) && j.pending[n].state == recApplied {
		n++
	}
	if n == 0 {
		return nil
	}
	if err := j.writePos(j.pending[n-1].Seq); err != nil {
		return err
	}
	for _, h := range j.pending[:n] {
		if h.Op == OpRename {
			j.renames--
		}
		if h.Op == OpData {
			if j.dataPend[h.Ino]--; j.dataPend[h.Ino] <= 0 {
				delete(j.dataPend, h.Ino)
			}
		}
		j.applied = h.Seq
	}
	clear(j.pending[:n])
	j.pending = j.pending[n:]
	if len(j.pending) == 0 {
		// Everything is applied; start over with empty files.
		j.late, j.unnoted = nil, nil
		if err := j.f.Truncate(0); err != nil {
			return err
		}
		j.chain, j.size, j.torn, j.room = 0, 0, false, 0
		// Before others take the space.
		j.allocate(journalRoom)
		if j.doneF != nil {
			j.doneF.Truncate(0)
		}
		j.pending = nil
	}
	return nil
}

// writePos writes journal.pos: all records up to seq are applied.
func (j *Journal) writePos(seq uint64) error {
	b := []byte(sealNum(seq, " ") + "\n")
	err := writeFileAtomic(j.posPath, b)
	if err == nil {
		return nil
	}
	// There is no space, or no inode, for a new file. The old one has its
	// block, and one write of so few bytes is not torn.
	f, e := os.OpenFile(j.posPath, os.O_WRONLY, 0600)
	if e != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteAt(b, 0); err != nil {
		return err
	}
	return f.Truncate(int64(len(b)))
}

// SyncDone makes journal.pos durable. Until then, a power failure can make
// cachefs apply records again.
func (j *Journal) SyncDone() error {
	f, err := os.Open(j.posPath)
	if os.IsNotExist(err) {
		return nil // no record was ever applied
	} else if err != nil {
		return err
	}
	err = f.Sync()
	f.Close()
	if err != nil {
		return err
	}
	return syncDir(filepath.Dir(j.posPath))
}

// Running returns the number of records being applied.
func (j *Journal) Running() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, r := range j.pending {
		if r.state == recRunning {
			n++
		}
	}
	return n
}

// Merged returns how many records compaction has saved.
func (j *Journal) Merged() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.merged
}

// Sync makes all appended records durable.
func (j *Journal) Sync() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.lost {
		if err := j.renew(); err != nil {
			return err
		}
		j.lost, j.dirtyW = false, false
		return nil
	}
	if err := j.writeLate(); err != nil {
		return err
	}
	if !j.dirtyW {
		return nil
	}
	if err := journalSync(j.f); err != nil {
		j.lost = true
		return err
	}
	j.dirtyW = false
	return nil
}

// journalSync makes the journal durable. Tests let it fail.
var journalSync = (*os.File).Sync

// Head returns the oldest pending record, or nil.
func (j *Journal) Head() *Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.pending) == 0 {
		return nil
	}
	return j.pending[0]
}

// Stats returns the number of pending records, how many of them are
// data uploads, and the time of the oldest.
func (j *Journal) Stats() (n, data int, oldest time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if r.Op == OpData {
			data++
		}
	}
	if len(j.pending) > 0 {
		oldest = time.Unix(0, j.pending[0].Time)
	}
	return len(j.pending), data, oldest
}

// LastSeq returns the sequence number of the newest record.
func (j *Journal) LastSeq() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.nextSeq - 1
}

// PendingCount returns the number of records not yet applied.
func (j *Journal) PendingCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.pending)
}

// WaitChange blocks until the journal changes or the timeout passes.
func (j *Journal) WaitChange(d time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closing {
		return
	}
	t := time.AfterFunc(d, func() {
		j.mu.Lock()
		j.cond.Broadcast()
		j.mu.Unlock()
	})
	j.cond.Wait()
	t.Stop()
}

// ToBacking translates a current path (relative to the root) to the
// path where the same object lives in the backing directory, by undoing
// pending renames, newest first. ok is false if the object does not
// exist in the backing directory yet (it was created locally).
func (j *Journal) ToBacking(p string) (string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.toBackingLocked(p)
}

func relatedAny(p string, ps []string) bool {
	for _, q := range ps {
		if related(p, q) {
			return true
		}
	}
	return false
}

// TryAcquire translates rel to its backing path and registers it as in
// use, unless the flusher is changing a related path (busy; call
// WaitApply and try again). Release the path with Release(brel).
func (j *Journal) TryAcquire(rel string) (brel string, ok, busy bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	brel, ok = j.toBackingLocked(rel)
	if !ok {
		return "", false, false
	}
	for _, ps := range j.applying {
		if relatedAny(brel, ps) {
			return "", false, true
		}
	}
	if j.readers == nil {
		j.readers = map[string]int{}
	}
	j.readers[brel]++
	return brel, true, false
}

// Acquire is TryAcquire that waits while the path is busy.
func (j *Journal) Acquire(rel string) (string, bool) {
	for {
		brel, ok, busy := j.TryAcquire(rel)
		if !busy {
			return brel, ok
		}
		j.WaitApply()
	}
}

func (j *Journal) Release(brel string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.readers[brel]--; j.readers[brel] <= 0 {
		delete(j.readers, brel)
	}
	j.cond.Broadcast()
}

// WaitApply waits until a namespace record being applied finishes.
func (j *Journal) WaitApply() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.applying) > 0 && !j.closing {
		j.cond.Wait()
	}
}

func (j *Journal) toBackingLocked(p string) (string, bool) {
	if len(j.pending) == 0 {
		return p, true
	}
	for i := len(j.pending) - 1; i >= 0; i-- {
		r := j.pending[i]
		if r.state == recApplied {
			continue // already in backing
		}
		switch r.Op {
		case OpRename:
			if r.Flags&renameExchange != 0 {
				if q, ok := replacePrefix(p, r.P2, r.P); ok {
					p = q
				} else if q, ok := replacePrefix(p, r.P, r.P2); ok {
					p = q
				}
			} else if q, ok := replacePrefix(p, r.P2, r.P); ok {
				p = q
			}
		case OpLink:
			// P is the new name, P2 the existing file it links to.
			if p == r.P {
				p = r.P2
			}
		case OpMkdir, OpMknod, OpSymlink:
			if _, ok := replacePrefix(p, r.P, r.P); ok {
				return "", false
			}
		}
	}
	return p, true
}

// untouched is ToBacking that also tells whether pending records change the
// data or times of the file at p.
func (j *Journal) untouched(p string) (brel string, touched, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if brel, ok = j.toBackingLocked(p); !ok {
		return "", false, false
	}
	for i := len(j.pending) - 1; i >= 0; i-- {
		r := j.pending[i]
		switch r.Op {
		case OpData, OpUtimes:
			if r.P == p {
				return brel, true, true
			}
		case OpRename:
			if q, ok := replacePrefix(p, r.P2, r.P); ok {
				p = q
			} else if q, ok := replacePrefix(p, r.P, r.P2); ok && r.Flags&renameExchange != 0 {
				p = q
			}
		case OpLink:
			if p == r.P {
				p = r.P2
			}
		}
	}
	return brel, false, true
}

// topNames returns the names in the root that pending records are about, or
// about something below.
func (j *Journal) topNames() map[string]bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	names := map[string]bool{}
	for _, r := range j.pending {
		for _, p := range []string{r.P, r.P2} {
			top, _, _ := strings.Cut(p, "/")
			names[top] = true
		}
	}
	return names
}

// Survives follows a backing path forward through the pending records.
// It returns the path the object will have once they are applied, or
// false if a pending record removes it.
func (j *Journal) Survives(p string) (string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if r.state == recApplied {
			continue
		}
		switch r.Op {
		case OpUnlink, OpRmdir:
			if _, ok := replacePrefix(p, r.P, r.P); ok {
				return "", false
			}
		case OpRename:
			if r.Flags&renameExchange != 0 {
				if q, ok := replacePrefix(p, r.P, r.P2); ok {
					p = q
				} else if q, ok := replacePrefix(p, r.P2, r.P); ok {
					p = q
				}
			} else if q, ok := replacePrefix(p, r.P, r.P2); ok {
				p = q
			} else if _, ok := replacePrefix(p, r.P2, r.P2); ok {
				return "", false // replaced by the rename
			}
		}
	}
	return p, true
}

// before calls fn for the pending records, newest first, with the path
// that the directory now at p had just after the record. It ends at the
// record that made the directory.
func (j *Journal) before(p string, fn func(r *Record, p string)) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for i := len(j.pending) - 1; i >= 0; i-- {
		r := j.pending[i]
		if r.state == recApplied {
			continue
		}
		fn(r, p)
		switch r.Op {
		case OpRename:
			if q, ok := replacePrefix(p, r.P2, r.P); ok {
				p = q
			} else if q, ok := replacePrefix(p, r.P, r.P2); ok && r.Flags&renameExchange != 0 {
				p = q
			}
		case OpMkdir:
			if related(r.P, p) && len(r.P) <= len(p) {
				return
			}
		}
	}
}

// ChangedNames returns the names in directory dir (as it is called now)
// that pending records make, remove or move: the cache knows what they
// are now, backing does not yet.
func (j *Journal) ChangedNames(dir string) map[string]bool {
	var names map[string]bool
	j.before(dir, func(r *Record, dir string) {
		if isChange(r.Op) {
			return
		}
		ps := []string{r.P}
		if r.Op == OpRename {
			ps = append(ps, r.P2)
		}
		for _, p := range ps {
			if p != "" && parentPath(p) == dir {
				if names == nil {
					names = map[string]bool{}
				}
				names[filepath.Base(p)] = true
			}
		}
	})
	return names
}

// MakesBelow reports whether pending records put something below
// directory dir (as it is called now).
func (j *Journal) MakesBelow(dir string) bool {
	found := false
	j.before(dir, func(r *Record, dir string) {
		switch r.Op {
		case OpMkdir, OpMknod, OpSymlink, OpLink:
			found = found || strictlyBelow(r.P, dir)
		case OpRename:
			found = found || strictlyBelow(r.P2, dir)
		}
	})
	return found
}

// Shutdown makes current and future WaitChange calls return at once.
func (j *Journal) Shutdown() {
	j.mu.Lock()
	j.closing = true
	j.cond.Broadcast()
	j.mu.Unlock()
}

func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.doneF != nil {
		j.doneF.Close()
	}
	return errors.Join(j.writeLate(), j.f.Sync(), j.f.Close())
}

// replacePrefix replaces the path prefix old with new in p, if p is old
// or lies below old.
func replacePrefix(p, old, new string) (string, bool) {
	if p == old {
		return new, true
	}
	if old == "" {
		return joinPath(new, p), true
	}
	if strings.HasPrefix(p, old+"/") {
		return joinPath(new, p[len(old)+1:]), true
	}
	return "", false
}

func joinPath(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "/" + b
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		os.Remove(tmp) // it takes space
	}
	return err
}

// Readers lists the backing paths readers hold right now (at most 5).
func (j *Journal) Readers() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []string
	for p := range j.readers {
		out = append(out, strconv.Quote(p))
	}
	sort.Strings(out)
	if len(out) > 5 {
		out = append(out[:5], "...")
	}
	return out
}

// HasData reports whether a data record for inode ino is not done yet.
func (j *Journal) HasData(ino uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dataPend[ino] > 0
}

// HasMknod reports whether the file with inode ino is not made in backing yet.
func (j *Journal) HasMknod(ino uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return slices.ContainsFunc(j.pending, func(r *Record) bool {
		return r.Op == OpMknod && r.Ino == ino && r.state != recApplied
	})
}

// dataRecords returns the pending data records. Only their Ino and Gen
// may be read.
func (j *Journal) dataRecords() (rs []*Record) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if r.Op == OpData && r.state != recApplied {
			rs = append(rs, r)
		}
	}
	return rs
}

// HasIno reports whether a record about inode ino is not done yet.
func (j *Journal) HasIno(ino uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if ino != 0 && (r.Ino == ino || r.RIno == ino) {
			return true
		}
	}
	return false
}

// Waiting reports whether record seq is in the journal and not applied.
func (j *Journal) Waiting(seq uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if r.Seq == seq {
			return r.state != recApplied
		}
	}
	return false
}

// NamesNow follows the file that is at r.P at pending record r forward
// through the records after r, and returns the names it has in the cache
// now, as far as the journal tells: none if it was deleted or replaced.
// Names it had besides r.P before r are not known.
func (j *Journal) NamesNow(r *Record) []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	names := []string{r.P}
	after := false
	for _, k := range j.pending {
		if k == r {
			after = true
			continue
		}
		// Also records done already: the cache has them all.
		if !after || k.Op == OpData {
			continue
		}
		var next []string
		for _, p := range names {
			switch k.Op {
			case OpUnlink, OpRmdir, OpMkdir, OpMknod, OpSymlink:
				// A create needs a free name: the removal got lost
				// in a crash.
				if _, ok := replacePrefix(p, k.P, k.P); ok {
					continue
				}
			case OpLink:
				if p == k.P {
					continue
				}
				if p == k.P2 {
					next = append(next, k.P)
				}
			case OpRename:
				if q, ok := replacePrefix(p, k.P, k.P2); ok {
					p = q
				} else if q, ok := replacePrefix(p, k.P2, k.P); ok {
					if k.Flags&renameExchange != 0 {
						p = q
					} else if p != k.P2 || r.Ino == 0 || k.Ino != r.Ino {
						continue // replaced
					}
					// Else both are names of the file, and
					// rename(2) did nothing.
				}
			}
			next = append(next, p)
		}
		names = next
	}
	return names
}
