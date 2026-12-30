// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A cache mounted on another backing directory than the one it belongs to
// would be emptied, and its pending changes written to the wrong place.
// Often the directory is right, but what should be mounted on it is not, so
// it is empty. Nothing in backing tells which directory it is, and nothing
// is written there to mark it. But the cache knows the names, sizes and
// times of what is in it. So before a mount changes anything, a sample of
// that is looked up in backing (DESIGN.md, "Wrong backing"):
//
//	at least half of the sample must be there, and
//	at least one file in it must be unchanged.
//
// Otherwise the mount is refused, unless --force is given.
//
// While mounted, the same check is made again when something else turns out
// to be mounted on the backing directory, or no longer is.

const (
	sampleFirst = 16    // looked up first: mostly enough
	sampleMax   = 64    // looked up before backing is refused
	sampleWalk  = 20000 // entries of the cache that the sample is from
	sampleJobs  = 32    // lookups at a time

	// awayRetry is how long the answer that backing is another directory
	// is believed.
	awayRetry = 5 * time.Second
)

// WrongBackingError tells why backing is not taken for the directory that
// the cache belongs to.
type WrongBackingError struct{ Backing, Why string }

func (e *WrongBackingError) Error() string {
	return fmt.Sprintf("%q does not look like the directory that this cache belongs to: %s. Is it the right one, and mounted?", e.Backing, e.Why)
}

// sampled is an entry of the cache to be looked up in backing.
type sampled struct {
	rel string
	st  unix.Stat_t
	bt  btime
}

// telling: that it is unchanged says something. All empty files are the
// same, and the times of a directory change with what is in it.
func (s *sampled) telling() bool {
	switch s.st.Mode & unix.S_IFMT {
	case unix.S_IFREG:
		return s.st.Size > 0
	case unix.S_IFLNK:
		return true
	}
	return false
}

// sample returns up to sampleMax entries of the cache that backing should
// have, in random order: telling ones first, and spread over the
// directories.
func (fs *FS) sample(j *Journal) []*sampled {
	type dir struct{ telling, others []*sampled }
	var dirs []*dir
	todo := []string{""}
	for seen := 0; len(todo) > 0 && seen < sampleWalk; {
		rel := todo[0]
		todo = todo[1:]
		f, err := os.Open(fs.cpath(rel))
		if err != nil {
			continue
		}
		names, _ := f.Readdirnames(sampleWalk - seen)
		f.Close()
		seen += len(names)
		d := &dir{}
		for _, name := range names {
			s := &sampled{rel: joinPath(rel, name)}
			if s.bt, err = lstatx(fs.cpath(s.rel), &s.st); err != nil {
				continue
			}
			if s.st.Mode&unix.S_IFMT == unix.S_IFDIR {
				todo = append(todo, s.rel)
			}
			if s.telling() {
				d.telling = append(d.telling, s)
			} else {
				d.others = append(d.others, s)
			}
		}
		for _, l := range [][]*sampled{d.telling, d.others} {
			rand.Shuffle(len(l), func(a, b int) { l[a], l[b] = l[b], l[a] })
		}
		dirs = append(dirs, d)
	}
	rand.Shuffle(len(dirs), func(a, b int) { dirs[a], dirs[b] = dirs[b], dirs[a] })
	var out []*sampled
	tried := 0
	// One of each directory in turn.
	take := func(list func(*dir) []*sampled) {
		for i, more := 0, true; more; i++ {
			more = false
			for _, d := range dirs {
				l := list(d)
				if i >= len(l) {
					continue
				}
				// Asking the journal takes time if it is long.
				if tried++; len(out) >= sampleMax || tried > 100*sampleMax {
					return
				}
				more = true
				if _, ok := j.ToBacking(l[i].rel); ok {
					out = append(out, l[i])
				}
			}
		}
	}
	take(func(d *dir) []*sampled { return d.telling })
	tried = 0
	take(func(d *dir) []*sampled { return d.others })
	return out
}

// found is what lookups of the sample in backing say.
type found struct {
	n, there      int
	telling, same int
	unclear       int // files with pending changes that do not look as before
	gone, changed string
	err           error
	errAt         string
}

func (f *found) add(o found) {
	f.n += o.n
	f.there += o.there
	f.telling += o.telling
	f.same += o.same
	f.unclear += o.unclear
	if f.gone == "" {
		f.gone = o.gone
	}
	if f.changed == "" {
		f.changed = o.changed
	}
	if f.err == nil {
		f.err, f.errAt = o.err, o.errAt
	}
}

// right is the rule.
func (f *found) right() bool {
	return f.err == nil && 2*f.there >= f.n && (f.same > 0 || f.telling == 0)
}

func (f *found) why() string {
	switch {
	case f.err != nil:
		return fmt.Sprintf("it cannot be compared with the cache: %v: %q", f.err, f.errAt)
	case 2*f.there < f.n:
		return fmt.Sprintf("%d of %d files and directories that the cache knows are gone (one: %q)", f.n-f.there, f.n, f.gone)
	}
	return fmt.Sprintf("none of %d files is as the cache knows it (one: %q)", f.telling, f.changed)
}

// lookUp compares s with backing. It does not use bpath, which calls
// backingHere.
func (fs *FS) lookUp(j *Journal, s *sampled, changed map[uint64]bool) found {
	brel, touched, ok := j.untouched(s.rel)
	if !ok {
		return found{} // not in backing yet
	}
	touched = touched || changed[s.st.Ino]
	f := found{n: 1}
	p := fs.backing + "/" + brel
	var b unix.Stat_t
	switch err := unix.Lstat(p, &b); err {
	case nil:
	case unix.ENOENT, unix.ENOTDIR:
		f.gone = s.rel
		return f
	case unix.EACCES, unix.EPERM:
		f.there = 1
		return f
	default:
		f.err, f.errAt = err, s.rel
		return f
	}
	f.there = 1
	if !s.telling() {
		return f
	}
	same := false
	if typ := s.st.Mode & unix.S_IFMT; typ == b.Mode&unix.S_IFMT {
		if typ == unix.S_IFLNK {
			a, err1 := os.Readlink(fs.cpath(s.rel))
			c, err2 := os.Readlink(p)
			same = err1 == nil && err2 == nil && a == c
		} else {
			// Whole seconds: some copies and file systems keep no more.
			same = b.Size == s.st.Size && b.Mtim.Sec == s.st.Mtim.Sec
			// Not from memory: a lock may be held on that.
			if h, err := fs.readHeader(s.st.Ino); err == nil && h.bt == s.bt && h.flags&fSnap != 0 {
				same = same || b.Size == h.snapSize && b.Mtim.Sec == unix.NsecToTimespec(h.snapMtime).Sec
			}
		}
	}
	switch {
	case same:
		f.telling, f.same = 1, 1
	case touched:
		// An upload may have been cut off by a crash, or the cache was
		// moved and does not find how the file was before.
		f.unclear = 1
	default:
		f.telling, f.changed = 1, s.rel
	}
	return f
}

// changedInos returns the inodes of files whose data or times are changed by
// pending records, both as the journal has them and as they are now: they
// differ in a cache that was moved.
func (fs *FS) changedInos(j *Journal) map[uint64]bool {
	j.mu.Lock()
	inos := map[uint64]bool{}
	var names []string
	for _, r := range j.pending {
		if r.Op == OpData || r.Op == OpUtimes {
			inos[r.Ino] = true
			if len(names) < sampleWalk {
				names = append(names, r.P)
			}
		}
	}
	j.mu.Unlock()
	for _, p := range names {
		var st unix.Stat_t
		if unix.Lstat(fs.cpath(p), &st) == nil {
			inos[st.Ino] = true
		}
	}
	return inos
}

// compareSample looks up a sample of the cache in backing.
func (fs *FS) compareSample(j *Journal) (f found) {
	s := fs.sample(j)
	changed := fs.changedInos(j)
	for len(s) > 0 {
		batch := s[:min(len(s), sampleFirst)]
		if f.n > 0 {
			batch = s
		}
		s = s[len(batch):]
		res := make([]found, len(batch))
		sem := make(chan struct{}, sampleJobs)
		var wg sync.WaitGroup
		for i := range batch {
			wg.Add(1)
			sem <- struct{}{}
			go func() {
				defer wg.Done()
				res[i] = fs.lookUp(j, batch[i], changed)
				<-sem
			}()
		}
		wg.Wait()
		for _, r := range res {
			f.add(r)
		}
		if f.err != nil || f.same > 0 && f.right() || f.n >= sampleFirst && f.there == 0 {
			break
		}
	}
	return f
}

// strangeRoot: the cache knows a listing of the root with nothing in it
// but new files, so backing was empty. It returns a name that is there now
// although neither the cache nor the journal knows any of the names.
func (fs *FS) strangeRoot(j *Journal) (string, error) {
	d, err := os.Open(fs.backing)
	if err != nil {
		return "", err
	}
	defer d.Close()
	names, err := d.Readdirnames(1000)
	if err != nil && err != io.EOF {
		return "", err
	}
	known := j.topNames()
	strange := ""
	for _, name := range names {
		var st unix.Stat_t
		if known[name] || unix.Lstat(fs.cpath(name), &st) == nil {
			return "", nil
		}
		if name != "lost+found" {
			strange = name
		}
	}
	return strange, nil
}

// checkBacking returns a WrongBackingError if backing does not look like
// the directory that the cache belongs to. unsure: nothing speaks against
// it, but only the names tell, and a file with pending changes is not as it
// was. It changes nothing.
func (fs *FS) checkBacking(j *Journal) (unsure bool, err error) {
	f := fs.compareSample(j)
	if !f.right() {
		return false, &WrongBackingError{fs.backing, f.why()}
	}
	if f.n == 0 && j.PendingCount() > 0 && fs.isListed("") {
		name, err := fs.strangeRoot(j)
		if err != nil {
			return false, &WrongBackingError{fs.backing, err.Error()}
		}
		if name != "" {
			return false, &WrongBackingError{fs.backing, fmt.Sprintf("it was empty, and now has other files than the cache (one: %q)", name)}
		}
	}
	return f.telling == 0 && f.unclear > 0, nil
}

// checkBackingAtMount is checkBacking for New. other: it is another
// directory, but --force was given.
func (fs *FS) checkBackingAtMount() (other, unsure bool, err error) {
	if fs.cfg.Offline {
		return false, false, nil // neither read nor written
	}
	if _, err := os.Stat(fs.dataDir); os.IsNotExist(err) {
		return false, false, nil // a new cache
	}
	j, err := loadJournal(fs.cfg.CacheDir)
	if err != nil {
		return false, false, err
	}
	unsure, err = fs.checkBacking(j)
	var wrong *WrongBackingError
	if errors.As(err, &wrong) && fs.cfg.Force {
		fs.log.Printf("--force: mounted although %v", err)
		return true, false, nil
	}
	return false, unsure, err
}

// mountOf is where a directory is: the number of the mount it is on (0:
// unknown), and its device.
type mountOf struct{ mnt, dev uint64 }

// backingMount asks where backing is now, without asking a server.
func (fs *FS) backingMount() (m mountOf, err error) {
	var x unix.Statx_t
	err = unix.Statx(unix.AT_FDCWD, fs.backing, unix.AT_STATX_DONT_SYNC, unix.STATX_TYPE|unix.STATX_MNT_ID, &x)
	if err != nil {
		return m, err
	}
	if x.Mask&unix.STATX_MNT_ID != 0 {
		m.mnt = x.Mnt_id
	}
	m.dev = unix.Mkdev(x.Dev_major, x.Dev_minor)
	return m, nil
}

// backingHere reports whether what is at the path of backing is still what
// was mounted there when it was compared with the cache. If something else
// is there now, that is compared, which takes some lookups. So sshfs can be
// mounted again under a running cachefs. It takes no locks but that of the
// journal, as it is called with others held.
func (fs *FS) backingHere() bool {
	if fs.cfg.Offline {
		return true
	}
	now, err := fs.backingMount()
	if err != nil && err != unix.ENOENT && err != unix.ENOTDIR {
		return true // the operation itself will tell
	}
	if at := fs.backingAt.Load(); err == nil && at != nil && *at == now {
		if fs.away.Load() != nil {
			fs.awayMu.Lock()
			if fs.away.Swap(nil) != nil {
				fs.log.Printf("backing is back")
			}
			fs.awayMu.Unlock()
		}
		return true
	}
	fs.awayMu.Lock()
	defer fs.awayMu.Unlock()
	if at := fs.backingAt.Load(); err == nil && at != nil && *at == now {
		return true
	}
	was := fs.away.Load()
	if was != nil && was.at == now && time.Since(was.when) < awayRetry {
		return false
	}
	why := ""
	if err != nil {
		why = (&WrongBackingError{fs.backing, err.Error()}).Error()
	} else if f := fs.compareSample(fs.j); f.n == 0 || f.telling == 0 && f.unclear > 0 {
		why = fmt.Sprintf("something else is mounted at %q than before, and the cache knows too little to compare it: unmount cachefs and mount it again", fs.backing)
	} else if !f.right() {
		why = (&WrongBackingError{fs.backing, f.why()}).Error()
	} else if again, err := fs.backingMount(); err != nil || again != now {
		why = "backing is being mounted or unmounted"
	}
	if why == "" {
		fs.backingAt.Store(&now)
		fs.away.Store(nil)
		fs.log.Printf("backing was mounted again: it fits the cache")
		return true
	}
	fs.away.Store(&awayWhy{now, time.Now(), why})
	if was == nil {
		fs.log.Printf("backing is gone: nothing is read from it or written to it, and pending changes are kept, until it is back: %s", why)
	}
	return false
}

// awayWhy: something else is at the path of backing.
type awayWhy struct {
	at   mountOf
	when time.Time
	why  string
}

// awayPath is a path that every system call refuses with ENAMETOOLONG. It
// stands for all of backing while something else is there: any path below
// it would be missing, and missing files are taken for deleted ones.
var awayPath = "/" + strings.Repeat("x", 300)

// backingErrno is errnoOf for errors from backing that a client sees.
func (fs *FS) backingErrno(err error) syscall.Errno {
	e := errnoOf(err)
	if e == syscall.ENAMETOOLONG && fs.away.Load() != nil {
		return syscall.EIO
	}
	return e
}
