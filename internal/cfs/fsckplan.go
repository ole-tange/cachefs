// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// A repair by fsck is a plan that is carried out (DESIGN.md, "Repair"). All
// that it needs is in CACHE/fsck/<id>/ before anything in the cache changes:
//
//	plan      the steps. It is there as a whole or not at all: without it
//	          nothing was changed
//	new/      the files that are put in place
//	old/      what was there before
//	lost/     what may be the only copy of a change. list.txt tells of it
//	done      all steps are done
//	undo      it is taken back; undone: all of it is
//	given-up  it was not finished, and never will be
//
// Each step can be done again, and so can taking it back. So after a kill
// all of them are simply done from the start.

// repairStep changes one thing in the cache. All paths are relative to
// CACHE.
type repairStep struct {
	Do   string   `json:"do"`
	Path planPath `json:"path"`
	// To is where stepMove puts the file, or another name of the file of
	// stepLink and stepUnlink.
	To planPath `json:"to,omitempty"`
	// New is the file that stepPut puts at Path. Size and CRC are what it
	// holds. Old is the one it replaces, "" if there is none. For stepPunch
	// Old is a file with the data that goes.
	New  string `json:"new,omitempty"`
	Old  string `json:"old,omitempty"`
	Size int64  `json:"size,omitempty"`
	CRC  uint32 `json:"crc,omitempty"`
	// Ino is the inode of the file at Path, for stepLink after it.
	Ino uint64 `json:"ino,omitempty"`
	// Blocks are what stepPunch removes from a file. It also gives it
	// another size: Was before, Size after.
	Blocks []BlockRun `json:"blocks,omitempty"`
	Was    int64      `json:"was,omitempty"`
	// Mtime is that of the file for stepPunch, and of the meta file for
	// stepUnlist. It stays.
	Mtime int64  `json:"mtime,omitempty"`
	Mode  uint32 `json:"mode,omitempty"` // for stepMkdir
	Uid   uint32 `json:"uid,omitempty"`
	Gid   uint32 `json:"gid,omitempty"`

	phase int // before the plan is written
}

const (
	stepPut    = "put"    // the file at Path gets another content
	stepMove   = "move"   // the file or directory goes to To
	stepLink   = "link"   // the file at To gets the name Path
	stepUnlink = "unlink" // the file loses the name Path, and keeps To
	stepMkdir  = "mkdir"
	stepPunch  = "punch"  // blocks of a data file become holes
	stepUnlist = "unlist" // the directory with this meta file is listed again
)

// planPath is a path. In JSON it is a string, or a list with its bytes if
// it is not UTF-8.
type planPath string

func (p planPath) MarshalJSON() ([]byte, error) {
	if utf8.ValidString(string(p)) {
		return json.Marshal(string(p))
	}
	return json.Marshal([][]byte{[]byte(p)})
}

func (p *planPath) UnmarshalJSON(b []byte) error {
	var bs [][]byte
	if json.Unmarshal(b, &bs) == nil && len(bs) == 1 {
		*p = planPath(bs[0])
		return nil
	}
	return json.Unmarshal(b, (*string)(p))
}

// repairPlan is the file plan: a line for its head, and one for each step.
// The lines have checksums like those of the journal.
type repairPlan struct {
	Version int    `json:"version"`
	ID      string `json:"id"`
	// Session is that in CACHE/identity after the repair, "" if there is
	// no such file. Each mount makes a new one.
	Session string `json:"session"`
	BS      int64  `json:"block_size"`
	// Lock: CACHE/lock was made for the repair.
	Lock bool `json:"lock,omitempty"`
	// Dirs are the directories that change, with their times before that.
	Dirs  []dirTimes `json:"dirs"`
	Count int        `json:"steps"`

	steps []repairStep
}

type dirTimes struct {
	Path  planPath `json:"path"`
	Atime int64    `json:"atime"`
	Mtime int64    `json:"mtime"`
}

const planVersion = 1

func repairsDir(cache string) string { return filepath.Join(cache, "fsck") }

// repairDir is the directory of a repair.
type repairDir struct {
	cache string // CACHE
	id    string
}

func (d repairDir) path(name string) string { return filepath.Join(repairsDir(d.cache), d.id, name) }
func (d repairDir) has(name string) bool    { return pathExists(d.path(name)) }

// planned: the cache was changed, or was about to be.
func (d repairDir) planned() bool { return d.has("plan") }

// unfinished tells what is not finished, "" if nothing is.
func (d repairDir) unfinished() string {
	switch {
	case !d.planned() || d.has("given-up") || d.has("undone"):
		return ""
	case d.has("undo"):
		return "undo"
	case !d.has("done"):
		return "repair"
	}
	return ""
}

// repairs returns the repairs of a cache, the oldest first.
func repairs(cache string) ([]repairDir, error) {
	f, err := openRead(repairsDir(cache), unix.O_DIRECTORY)
	if os.IsNotExist(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var out []repairDir
	for _, n := range names {
		if isDir(filepath.Join(repairsDir(cache), n)) {
			out = append(out, repairDir{cache, n})
		}
	}
	return out, nil
}

// checkRepairs refuses a cache that is half repaired: what is in it does not
// fit together. That is also so with --force.
func checkRepairs(cache string) error {
	ds, err := repairs(cache)
	if err != nil {
		return err
	}
	for _, d := range ds {
		if what := d.unfinished(); what != "" {
			return fmt.Errorf("the %s %s of the cache is not finished: run cachefs fsck --repair %s first, or cachefs fsck --undo %s %s (--force does not help)", what, d.id, logName(cache), d.id, logName(cache))
		}
	}
	return nil
}

// lostFiles returns the directories with changes that repairs of the cache
// have set aside.
func lostFiles(cache string) (dirs []string) {
	ds, _ := repairs(cache)
	for _, d := range ds {
		if d.has("undone") {
			continue
		}
		if ents, err := os.ReadDir(d.path("lost")); err == nil && len(ents) > 0 {
			dirs = append(dirs, d.path("lost"))
		}
	}
	return dirs
}

// testHookRepair, if set (tests), runs before each step of a repair or an
// undo. An error stops it there.
var testHookRepair func(step string) error

func repairPoint(step string) error {
	if testHookRepair == nil {
		return nil
	}
	return testHookRepair(step)
}

// write makes the plan durable, after all that is in the directory.
func (p *repairPlan) write(d repairDir) error {
	if err := repairPoint("sync the new files"); err != nil {
		return err
	}
	if err := syncAll(d.path("")); err != nil {
		return err
	}
	if err := syncDir(d.cache); err != nil {
		return err
	}
	if err := repairPoint("write the plan"); err != nil {
		return err
	}
	var out []byte
	chain := uint32(0)
	add := func(v any) error {
		b, err := json.Marshal(v)
		if err == nil {
			b, chain = sealLine(b, chain)
			out = append(out, b...)
		}
		return err
	}
	p.Count = len(p.steps)
	if err := add(p); err != nil {
		return err
	}
	for i := range p.steps {
		if err := add(&p.steps[i]); err != nil {
			return err
		}
	}
	return writeFileSync(d.path("plan"), out)
}

// syncAll writes all of the file system that p is on.
func syncAll(p string) error {
	fd, err := unix.Open(p, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Syncfs(fd)
}

// readPlan reads the plan, and checks that it is one that we wrote.
func readPlan(d repairDir) (*repairPlan, error) {
	f, err := openRead(d.path("plan"), 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	p := &repairPlan{}
	chain := uint32(0)
	rd := bufio.NewReaderSize(f, 1<<20)
	next := func(v any) error {
		line, long, _, err := readLine(rd)
		if err != nil && err != io.EOF {
			return err
		}
		body, ck := openLine(bytes.TrimSuffix(line, []byte("\n")))
		if long || !ck.good || ck.link != chain {
			return errors.New("the plan is damaged")
		}
		chain = ck.own
		return json.Unmarshal(body, v)
	}
	if err := next(p); err != nil {
		return nil, err
	}
	if p.Version != planVersion || p.ID != d.id || p.BS <= 0 {
		return nil, fmt.Errorf("the plan is of version %d, for %q", p.Version, p.ID)
	}
	for range p.Count {
		var s repairStep
		if err := next(&s); err != nil {
			return nil, err
		}
		for _, path := range []string{string(s.Path), string(s.To), s.New, s.Old} {
			if path != "" && (filepath.Clean(path) != path || !filepath.IsLocal(path)) {
				return nil, fmt.Errorf("the plan has the bad path %.300q", path)
			}
		}
		p.steps = append(p.steps, s)
	}
	return p, nil
}

// sessionOf returns the session in CACHE/identity, "" if there is none.
func sessionOf(cache string) string {
	b, err := readSmall(filepath.Join(cache, "identity"))
	if err != nil {
		return ""
	}
	id, err := parseIdentity(b)
	if err != nil {
		return ""
	}
	return id.Session
}

// planRun carries out a plan, or takes it back.
type planRun struct {
	d    repairDir
	plan *repairPlan
	// real are directories that were looked at: they are no links.
	real map[string]bool
}

func (r *planRun) abs(rel string) string { return filepath.Join(r.d.cache, rel) }

// noLink makes sure that no directory on the way to rel is a link.
func (r *planRun) noLink(rel string) error {
	if rel == "" {
		return nil
	}
	return realDirs(r.d.cache, parentPath(rel), r.real)
}

// realDirs checks that dir (relative to root) and all above it, below root,
// are directories. seen are those that are known to be.
func realDirs(root, dir string, seen map[string]bool) error {
	for at := 0; at < len(dir) && !seen[dir]; at++ {
		if n := strings.IndexByte(dir[at:], '/'); n >= 0 {
			at += n
		} else {
			at = len(dir)
		}
		if seen[dir[:at]] {
			continue
		}
		var st unix.Stat_t
		p := filepath.Join(root, dir[:at])
		if err := unix.Lstat(p, &st); err != nil {
			return &os.PathError{Op: "lstat", Path: p, Err: err}
		}
		if st.Mode&unix.S_IFMT != unix.S_IFDIR {
			return &os.PathError{Op: "lstat", Path: p, Err: unix.ENOTDIR}
		}
		if len(seen) > 1<<16 {
			clear(seen)
		}
		seen[dir[:at]] = true
	}
	return nil
}

// inoAt returns the inode at rel, 0 if there is nothing.
func (r *planRun) inoAt(rel string) (uint64, error) {
	var st unix.Stat_t
	switch err := unix.Lstat(r.abs(rel), &st); err {
	case nil:
		return st.Ino, nil
	case unix.ENOENT:
		return 0, nil
	default:
		return 0, &os.PathError{Op: "lstat", Path: r.abs(rel), Err: err}
	}
}

func (r *planRun) mark(name string) error {
	return writeFileSync(r.d.path(name), []byte(time.Now().Format(time.RFC3339)+"\n"))
}

// finish does all steps. If ctx ends, it stops before the next one.
func (r *planRun) finish(ctx context.Context) error {
	for i := range r.plan.steps {
		s := &r.plan.steps[i]
		if err := r.each(ctx, s, false); err != nil {
			return err
		}
	}
	r.times(func(p string) bool { return p == "data" || strings.HasPrefix(p, "data/") })
	if err := repairPoint("sync"); err != nil {
		return err
	}
	if err := syncAll(r.d.cache); err != nil {
		return err
	}
	if err := repairPoint("done"); err != nil {
		return err
	}
	return r.mark("done")
}

// try goes through the steps without doing them, and tells if one of them
// could not be done: a plan that cannot be finished must not be begun.
func (r *planRun) try() error {
	// What is at the paths that steps change: an inode, or none.
	const none, made = 0, ^uint64(0)
	now := map[string]uint64{}
	var at func(p string) (uint64, error)
	at = func(p string) (uint64, error) {
		if ino, ok := now[p]; ok {
			return ino, nil
		}
		if p != "" {
			switch dir, err := at(parentPath(p)); {
			case err != nil || dir == none || dir == made:
				return none, err
			}
			if _, moved := now[parentPath(p)]; !moved && r.noLink(p) != nil {
				return none, nil
			}
		}
		return r.inoAt(p)
	}
	for i := range r.plan.steps {
		s := &r.plan.steps[i]
		path, to := string(s.Path), string(s.To)
		is, err := at(path)
		var other uint64
		if err == nil && to != "" {
			other, err = at(to)
		}
		if err != nil {
			return err
		}
		fail := func(what string) error {
			return fmt.Errorf("%s %s: %s", s.Do, logName(path), what)
		}
		if dir, _ := at(parentPath(path)); dir == none && path != "" {
			return fail("there is no directory for it")
		}
		switch s.Do {
		case stepPut:
			if (is == none) != (s.Old == "") {
				return fail("there is something else")
			}
			now[path] = made
		case stepMove:
			if is != s.Ino || other != none {
				return fail("it is not there")
			}
			now[path], now[to] = none, is
		case stepLink:
			if is != none && is != s.Ino || other != s.Ino {
				return fail("another file is there, or this one is not")
			}
			now[path] = s.Ino
		case stepUnlink:
			if is != s.Ino || other != s.Ino {
				return fail("it is not there, or has no other name")
			}
			now[path] = none
		case stepMkdir:
			if is != none {
				return fail("there is something else")
			}
			now[path] = made
		case stepPunch:
			if is != s.Ino {
				return fail("it is another file")
			}
		case stepUnlist:
			if is == none {
				return fail("it is not there")
			}
		}
	}
	return nil
}

// each does a step, or takes it back.
func (r *planRun) each(ctx context.Context, s *repairStep, back bool) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	err := repairPoint(s.Do + " " + string(s.Path))
	if err == nil {
		err = r.noLink(string(s.Path))
		switch {
		case err == nil || os.IsNotExist(err):
			if err = nil; back {
				err = s.undo(r)
			} else {
				err = s.do(r)
			}
		case errors.Is(err, unix.ENOTDIR) && s.without(r, back):
			err = nil
		}
	}
	// The hold and what comes after it in this order, also after a power
	// failure.
	if err == nil && !strings.Contains(string(s.Path), "/") {
		err = syncDir(r.d.cache)
	}
	if err != nil {
		return fmt.Errorf("%s %s: %w", s.Do, logName(string(s.Path)), err)
	}
	return nil
}

// without reports whether nothing is left to be done for a step (back: to
// take it back), although a later step has put a file where the directory of
// its Path was.
func (s *repairStep) without(r *planRun, back bool) bool {
	switch s.Do {
	case stepMove:
		return !back && pathExists(r.abs(string(s.To)))
	case stepUnlink:
		return !back
	case stepPut:
		return back && s.Old == ""
	case stepLink, stepMkdir:
		return back
	}
	return false
}

// undo takes back all steps, the last one first.
func (r *planRun) undo(ctx context.Context) error {
	if !r.d.has("undo") {
		if err := repairPoint("begin the undo"); err != nil {
			return err
		}
		if err := r.mark("undo"); err != nil {
			return err
		}
	}
	for i := len(r.plan.steps) - 1; i >= 0; i-- {
		s := &r.plan.steps[i]
		if err := r.each(ctx, s, true); err != nil {
			return err
		}
	}
	if r.plan.Lock {
		os.Remove(r.abs("lock"))
	}
	r.times(func(string) bool { return true })
	if err := repairPoint("sync"); err != nil {
		return err
	}
	if err := syncAll(r.d.cache); err != nil {
		return err
	}
	if err := repairPoint("undone"); err != nil {
		return err
	}
	return r.mark("undone")
}

// times gives the directories the times back that they had.
func (r *planRun) times(which func(p string) bool) {
	for _, d := range slices.Backward(r.plan.Dirs) {
		if p := string(d.Path); which(p) && r.noLink(p) == nil && isDir(r.abs(p)) {
			restoreTimes(r.abs(p), savedTimes{unix.NsecToTimespec(d.Atime), unix.NsecToTimespec(d.Mtime)})
		}
	}
}

func (s *repairStep) do(r *planRun) error {
	p := r.abs(string(s.Path))
	switch s.Do {
	case stepPut:
		if err := os.Rename(r.abs(s.New), p); !os.IsNotExist(err) {
			return err
		}
		return nil // done before
	case stepMove:
		err := unix.Renameat2(unix.AT_FDCWD, p, unix.AT_FDCWD, r.abs(string(s.To)), unix.RENAME_NOREPLACE)
		if err == unix.EINVAL || err == unix.ENOSYS || err == unix.EEXIST {
			if pathExists(r.abs(string(s.To))) {
				return nil // done, and Path is something else now
			}
			err = unix.Rename(p, r.abs(string(s.To)))
		}
		if err == unix.ENOENT && pathExists(r.abs(string(s.To))) {
			return nil
		}
		return err
	case stepLink:
		return r.link(string(s.To), string(s.Path), s.Ino)
	case stepUnlink:
		return r.unlink(string(s.Path), s.Ino)
	case stepMkdir:
		if isDir(p) {
			return nil
		}
		if err := unix.Mkdir(p, 0700); err != nil {
			return err
		}
		unix.Lchown(p, int(s.Uid), int(s.Gid))
		return unix.Chmod(p, s.Mode&07777)
	case stepPunch:
		return s.punch(r)
	case stepUnlist:
		return s.setListed(r, false)
	}
	return fmt.Errorf("unknown step %q", s.Do)
}

func (s *repairStep) undo(r *planRun) error {
	p := r.abs(string(s.Path))
	switch s.Do {
	case stepPut:
		if s.Old == "" {
			if pathExists(r.abs(s.New)) {
				return nil // it was not put there yet, or is back
			}
			return os.Rename(p, r.abs(s.New))
		}
		old, err := r.inoAt(s.Old)
		if err != nil || old == 0 {
			return err // done before
		}
		now, err := r.inoAt(string(s.Path))
		if err != nil {
			return err
		}
		if now == old {
			return os.Remove(r.abs(s.Old))
		}
		return os.Rename(r.abs(s.Old), p)
	case stepMove:
		if !pathExists(r.abs(string(s.To))) {
			return nil
		}
		return os.Rename(r.abs(string(s.To)), p)
	case stepLink:
		return r.unlink(string(s.Path), s.Ino)
	case stepUnlink:
		return r.link(string(s.To), string(s.Path), s.Ino)
	case stepMkdir:
		if err := unix.Rmdir(p); err != nil && err != unix.ENOENT {
			return err
		}
		return nil
	case stepPunch:
		return s.fill(r)
	case stepUnlist:
		return s.setListed(r, true)
	}
	return fmt.Errorf("unknown step %q", s.Do)
}

// check tells what is not as the step left it, "" if all is. made are the
// paths that steps make.
func (s *repairStep) check(r *planRun, made map[string]bool) (string, error) {
	path := string(s.Path)
	if err := r.noLink(path); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	now, err := r.inoAt(path)
	if err != nil {
		return "", err
	}
	switch s.Do {
	case stepPut:
		if !sameSum(r.abs(path), s.Size, s.CRC) {
			return logName(path) + " has changed", nil
		}
	case stepMove:
		if to, err := r.inoAt(string(s.To)); err != nil {
			return "", err
		} else if to != s.Ino {
			return logName(string(s.To)) + " is gone", nil
		}
		if now != 0 && !made[path] {
			return logName(path) + " is there again", nil
		}
	case stepLink:
		if now != s.Ino {
			return logName(path) + " is another file", nil
		}
	case stepUnlink:
		if now != 0 && !made[path] {
			return logName(path) + " is there again", nil
		}
	case stepMkdir:
		if !isDir(r.abs(path)) {
			return logName(path) + " is no directory", nil
		}
	case stepPunch:
		var st unix.Stat_t
		if err := unix.Lstat(r.abs(path), &st); err != nil {
			return "", err
		}
		if st.Ino != s.Ino || st.Size != s.Size || unix.TimespecToNsec(st.Mtim) != s.Mtime {
			return logName(path) + " has changed", nil
		}
	case stepUnlist:
		h, err := r.header(s)
		if err != nil || h.flags&fListed != 0 {
			return logName(path) + " has changed", nil
		}
	}
	return "", nil
}

// sameSum reports whether a file has the given size and checksum.
func sameSum(p string, size int64, crc uint32) bool {
	var st unix.Stat_t
	if unix.Lstat(p, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Size != size {
		return false
	}
	sum, err := sumFile(p)
	return err == nil && sum == fileSum{size, crc}
}

func (r *planRun) link(from, to string, ino uint64) error {
	now, err := r.inoAt(to)
	switch {
	case err != nil:
		return err
	case now == ino:
		return nil
	case now != 0:
		return fmt.Errorf("another file is there (inode %d)", now)
	}
	if err := r.noLink(from); err != nil {
		return err
	}
	if have, err := r.inoAt(from); err != nil || have != ino {
		return fmt.Errorf("%s is inode %d, not %d (%v)", logName(from), have, ino, err)
	}
	return unix.Link(r.abs(from), r.abs(to))
}

func (r *planRun) unlink(path string, ino uint64) error {
	now, err := r.inoAt(path)
	if err != nil || now != ino {
		return err // it is gone, or is the file that was there before
	}
	return unix.Unlink(r.abs(path))
}

// openData opens the file that a stepPunch is about.
func (s *repairStep) openData(r *planRun) (fd int, err error) {
	if fd, err = unix.Open(r.abs(string(s.Path)), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0); err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if err = unix.Fstat(fd, &st); err == nil && (st.Ino != s.Ino || st.Mode&unix.S_IFMT != unix.S_IFREG) {
		err = fmt.Errorf("it is another file (inode %d)", st.Ino)
	}
	if err != nil {
		unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

func (s *repairStep) keepTimes(fd int) error {
	return futimens(fd, []unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(s.Mtime)})
}

func (s *repairStep) punch(r *planRun) error {
	fd, err := s.openData(r)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	bs := r.plan.BS
	for _, b := range s.Blocks {
		if unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, b.From*bs, b.N*bs) == nil {
			continue
		}
		for off, end := b.From*bs, min((b.From+b.N)*bs, s.Was); off < end; {
			n, err := unix.Pwrite(fd, zeroPage[:min(int64(len(zeroPage)), end-off)], off)
			if err != nil {
				return err
			}
			off += int64(n)
		}
	}
	if s.Size != s.Was {
		if err := unix.Ftruncate(fd, s.Size); err != nil {
			return err
		}
	}
	return s.keepTimes(fd)
}

// fill takes back a stepPunch.
func (s *repairStep) fill(r *planRun) error {
	fd, err := s.openData(r)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if s.Size != s.Was {
		if err := unix.Ftruncate(fd, s.Was); err != nil {
			return err
		}
	}
	if s.Old != "" {
		old, err := openRead(r.abs(s.Old), 0)
		if err != nil {
			return err
		}
		defer old.Close()
		if err := copyRuns(int(old.Fd()), fd, s.Blocks, r.plan.BS, s.Was); err != nil {
			return err
		}
	}
	return s.keepTimes(fd)
}

// copyRuns copies blocks of file from, of the given size, to file to, but
// no holes.
func copyRuns(from, to int, runs []BlockRun, bs, size int64) error {
	buf := make([]byte, 1<<20)
	for _, b := range runs {
		for off, end := b.From*bs, min((b.From+b.N)*bs, size); off < end; {
			if at, err := unix.Seek(from, off, unix.SEEK_DATA); err == unix.ENXIO {
				break
			} else if err == nil && at > off {
				off = at
				continue
			}
			n, err := unix.Pread(from, buf[:min(int64(len(buf)), end-off)], off)
			if err != nil {
				return err
			}
			if n == 0 {
				return io.ErrUnexpectedEOF
			}
			if _, err := unix.Pwrite(to, buf[:n], off); err != nil {
				return err
			}
			off += int64(n)
		}
	}
	return nil
}

func (r *planRun) header(s *repairStep) (*metaHdr, error) {
	f, err := openRead(r.abs(string(s.Path)), 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, metaHeaderSize)
	if _, err := io.ReadFull(f, buf); err != nil {
		return nil, err
	}
	return decodeHeader(buf, s.Ino, r.plan.BS)
}

// setListed changes fListed in the header of the meta file of a directory,
// in one write.
func (s *repairStep) setListed(r *planRun, listed bool) error {
	f, err := os.OpenFile(r.abs(string(s.Path)), os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	buf := make([]byte, metaHeaderSize)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return err
	}
	if _, err := decodeHeader(buf, s.Ino, r.plan.BS); err != nil {
		return err
	}
	if changeListed(buf, s.Ino, listed) {
		if _, err := f.WriteAt(buf, 0); err != nil {
			return err
		}
	}
	return s.keepTimes(int(f.Fd()))
}
