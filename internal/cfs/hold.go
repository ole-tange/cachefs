// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// When the cache was moved, or backing is another directory than at the
// last mount, the pending changes may be about files that look different
// now: the copy can be an old one. So they are held: nothing is written
// to backing, whoever asks for it, until each of them was compared with
// what it is about there (DESIGN.md, "Held changes"). If all fit, the
// hold is over. Otherwise it stays until the user touches .cachefs/resume.
//
// The hold is kept in CACHE/hold, so it survives a remount. It has
// nothing to do with the user's own pause.

// hold is the file CACHE/hold (JSON).
type hold struct {
	// Final: only the user can release it. Otherwise the changes are
	// still to be compared with backing.
	Final bool `json:"final"`
	// Why tells why they do not fit, or why they cannot be compared now;
	// "" if neither is known yet. Changes is the number of changes that
	// do not fit, Example a file that one of them is about.
	Why     string `json:"why,omitempty"`
	Changes int    `json:"changes,omitempty"`
	Example string `json:"example,omitempty"`
	// OtherBacking: backing is another directory than before.
	OtherBacking bool `json:"other_backing,omitempty"`
	// Doubt is the number of files whose pending changes may not all be
	// in the copy of the cache, DoubtExample one of them.
	Doubt        int    `json:"doubt,omitempty"`
	DoubtExample string `json:"doubt_example,omitempty"`
	// Damaged: changed data does not fit its checksum, or may not.
	Damaged bool `json:"damaged,omitempty"`
}

// decided reports whether the hold stays unless something happens: the
// changes do not fit, or cannot be compared. Then Error tells why.
func (h *hold) decided() bool { return h != nil && (h.Final || h.Why != "") }

func (h *hold) Error() string {
	var s []string
	switch {
	case h.Changes > 0:
		s = append(s, fmt.Sprintf("%d pending changes do not fit backing (one: %s: %q)", h.Changes, h.Why, h.Example))
	case h.Why != "":
		s = append(s, h.Why)
	case !h.Final:
		s = append(s, "the pending changes are compared with it first")
	}
	if h.Doubt > 0 {
		s = append(s, fmt.Sprintf("changes of %d files may be missing in this copy of the cache (one: %q)", h.Doubt, h.DoubtExample))
	}
	return "nothing is written to backing: " + strings.Join(s, "; ")
}

const howToRelease = "touch .cachefs/resume to write the changes anyway"

func (fs *FS) holdPath() string { return filepath.Join(fs.cfg.CacheDir, "hold") }

func (fs *FS) readHold() *hold {
	b, err := readSmall(fs.holdPath())
	if os.IsNotExist(err) {
		return nil
	}
	h := &hold{}
	if err == nil {
		err = json.Unmarshal(b, h)
	}
	if err != nil {
		return &hold{Final: true, Why: fmt.Sprintf("CACHE/hold cannot be read: %v", err)}
	}
	return h
}

// writeHold makes h the hold that the next mount finds, also after a
// power failure. nil: none.
func (fs *FS) writeHold(h *hold) error {
	p := fs.holdPath()
	if h == nil {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
		return syncDir(fs.cfg.CacheDir)
	}
	b, err := json.MarshalIndent(h, "", " ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(p+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(append(b, '\n')); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	return syncDir(fs.cfg.CacheDir)
}

// holdPending holds the pending changes until they are compared with
// backing. It comes before the identity file forgets that something was
// moved. An earlier hold stays as it is. The parameters are the fields of
// hold.
func (fs *FS) holdPending(otherBacking bool, doubt int, example string) error {
	h := fs.readHold()
	if h == nil {
		h = &hold{}
	}
	h.OtherBacking = h.OtherBacking || otherBacking
	if doubt > h.Doubt {
		h.Doubt, h.DoubtExample = doubt, example
	}
	return fs.writeHold(h)
}

// loadHold is called at mount, when the journal is open.
func (fs *FS) loadHold() error {
	h := fs.readHold()
	if h == nil {
		return nil
	}
	if fs.j.PendingCount() == 0 {
		return fs.writeHold(nil)
	}
	if !h.Final {
		if h.Why = ""; fs.cfg.Offline {
			h.Why = "the pending changes are not compared with it (--offline)"
		}
	}
	fs.hold.Store(h)
	if h.decided() {
		fs.log.Printf("%v; %s", h, howToRelease)
	}
	return nil
}

// setHold replaces the hold was by h (nil: writing goes on), unless it
// was changed meanwhile or cannot be removed. It reports whether it did.
func (fs *FS) setHold(was, h *hold) bool {
	fs.holdMu.Lock()
	defer fs.holdMu.Unlock()
	if fs.hold.Load() != was {
		return false
	}
	if err := fs.writeHold(h); err != nil {
		fs.log.Printf("hold: %v", err)
		if h == nil {
			return false
		}
	}
	fs.hold.Store(h)
	fs.wakeFlusher()
	return true
}

// holdNow holds all pending changes until the user releases them, because
// changed data turned out to be damaged.
func (fs *FS) holdNow(what string) {
	for {
		was := fs.hold.Load()
		if was != nil && was.Final && was.Damaged {
			return
		}
		h := &hold{}
		if was != nil {
			*h = *was
		}
		h.damaged(what)
		if fs.setHold(was, h) {
			fs.log.Printf("%v; %s", h, howToRelease)
			return
		}
	}
}

// damaged makes h a hold for damaged changes.
func (h *hold) damaged(what string) {
	h.Final, h.Damaged, h.Changes, h.Example = true, true, 0, ""
	h.Why = "the cache is damaged: " + what
}

// Resume is what touching .cachefs/resume does. It returns the answer.
// The user's own pause and a hold are released one at a time: who ends a
// pause need not know of the hold.
func (fs *FS) Resume() (string, error) {
	h := fs.hold.Load()
	paused := fs.paused.Load()
	if err := fs.SetPaused(false); err != nil {
		return "", err
	}
	switch {
	case h == nil:
		return "resumed", nil
	case !h.decided():
		fs.FlushInBackground()
		return "resumed; the pending changes are compared with backing first", nil
	case paused:
		return fmt.Sprintf("resumed, but %v; %s", h, howToRelease), nil
	}
	if h.Damaged {
		fs.acceptDamage()
	}
	fs.uploadWhole()
	if !fs.setHold(h, nil) {
		return "", errors.New("the hold could not be released, see the log")
	}
	fs.log.Printf("resume: the held changes are written now, although: %v", h)
	fs.FlushInBackground()
	return fmt.Sprintf("resumed: %d held operations are written now", fs.j.PendingCount()), nil
}

// uploadWhole is called before held changes are written. An upload writes
// the changed blocks only. If somebody else has changed the file in
// backing since it was cached, that would leave a mix of two versions
// there. So the unchanged blocks that are cached count as changed too.
func (fs *FS) uploadWhole() {
	for _, r := range fs.j.dataRecords() {
		st := fs.stateByIno(r.Ino, r.Gen)
		if st == nil {
			continue
		}
		fs.nsMu.Lock()
		var rel, brel string
		ok := false
		for _, rel = range fs.j.NamesNow(r) {
			// Not a name that only exists here yet.
			if brel, ok = fs.j.ToBacking(rel); ok {
				break
			}
		}
		fs.nsMu.Unlock()
		var b unix.Stat_t
		if ok && unix.Lstat(fs.bpath(brel), &b) == nil {
			if n := st.dirtyAll(&b); n > 0 {
				fs.log.Printf("resume: %d blocks are not in the cache and stay as they are in backing, where the file has changed: the result is a mix: %s", n, logName(rel))
			}
		}
		fs.putState(st)
	}
}

// dirtyAll marks all cached blocks as changed, unless backing file b is
// as when they were cached. It returns the number of blocks that are not
// cached but should come from backing.
func (st *fileState) dirtyAll(b *unix.Stat_t) (missing int) {
	fs := st.fs
	st.mu.Lock()
	same := st.flags&fSnap != 0 && fs.snapMatches(&st.metaHdr, b, false)
	n := int64(len(st.words))
	st.mu.Unlock()
	if same {
		return 0
	}
	// The wrong ones of the unchanged blocks are not wanted.
	st.checkBlocks(0, n, false)
	st.mu.Lock()
	defer st.mu.Unlock()
	for i := range fs.numBlocks(st.sizeLocked()) {
		switch {
		case st.bits(i) == bClean:
			st.setBits(i, bDirty)
		case st.bits(i) == bNone && i*fs.bs < st.backingSize:
			missing++
		}
	}
	if err := st.persistLocked(true); err != nil {
		fs.log.Printf("persist meta of ino %d: %v", st.ino, err)
	}
	return missing
}

// retryCheck lets the flusher try again at once if backing could not be
// asked.
func (fs *FS) retryCheck() {
	if h := fs.hold.Load(); h != nil && !h.Final && h.Why != "" && !fs.cfg.Offline {
		again := *h
		again.Why = ""
		fs.setHold(h, &again)
	}
}

// changedWhileHeld is called when cache file ino turned out to have
// changed in backing, before its snapshot is renewed. If a change of it
// is pending and was not compared with backing yet, a check in a later
// mount would not see that it does not fit.
func (fs *FS) changedWhileHeld(ino uint64, rel string) {
	h := fs.hold.Load()
	if h == nil || h.Final || !fs.j.HasIno(ino) {
		return
	}
	n := *h
	n.Final, n.Why, n.Changes, n.Example = true, whyChanged, 1, rel
	if fs.setHold(h, &n) {
		fs.log.Printf("%v; %s", &n, howToRelease)
	}
}

// checkRetry is how long the flusher waits before it compares the
// pending changes again when backing could not be asked.
const checkRetry = time.Minute

// checkHeld compares held changes with backing if that is still to be
// done and backing may be touched, and releases them if they fit. Only
// the flusher calls it.
func (fs *FS) checkHeld() {
	h := fs.hold.Load()
	if h == nil {
		return
	}
	if fs.j.PendingCount() == 0 {
		fs.setHold(h, nil) // nothing is left to hold
		return
	}
	if h.Final || fs.cfg.Offline || h.Why != "" && time.Since(fs.checkedAt) < checkRetry ||
		!fs.backingAwake() && fs.flushUntil.Load() == 0 {
		return
	}
	n := *h
	n.Why = ""
	t0 := time.Now()
	err := fs.compareHeld(&n)
	fs.checkedAt = time.Now()
	switch {
	case err == errStopping:
		return
	case err != nil:
		n.Why = fmt.Sprintf("the pending changes cannot be compared with it: %v", err)
	case n.Changes > 0 || n.Doubt > 0:
		n.Final = true
	case fs.setHold(h, nil):
		fs.log.Printf("the pending changes fit backing and are written, compared in %v", time.Since(t0).Round(time.Millisecond))
		return
	default:
		n.Why = "CACHE/hold was changed or cannot be removed"
	}
	if fs.setHold(h, &n) {
		fs.log.Printf("%v; %s", &n, howToRelease)
	}
}

// Reasons why a change does not fit.
const (
	whyChanged = "changed in backing"
	whyGone    = "gone from backing"
	whyExists  = "new here, but exists in backing"
	whyUnknown = "it is not known how it looked in backing before"
	whyLost    = "its changes are not all in the journal"
)

// backCheck is something in backing that pending changes are about.
type backCheck struct {
	path string // in backing
	// fits returns "", or why the changes do not fit b, the stat of path
	// (nil: nothing is there).
	fits func(b *unix.Stat_t) string
}

// maxLogged is how many changes that do not fit are listed in the log.
const maxLogged = 100

// compareHeld does the checks and puts the result in h. It returns an
// error if backing cannot be asked.
func (fs *FS) compareHeld(h *hold) error {
	if h.OtherBacking {
		// New files in the root would fit any directory.
		names, err := os.ReadDir(fs.bpath(""))
		if err == nil && len(names) == 0 {
			err = errors.New("it is another directory than before, and empty: is it mounted?")
		}
		if err != nil {
			return err
		}
	}
	checks := fs.pendingChecks()
	fs.log.Printf("comparing the pending changes with backing before they are written: %d files and names", len(checks))
	var done atomic.Int64
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				fs.log.Printf("still comparing the pending changes with backing: %d of %d", done.Load(), len(checks))
			}
		}
	}()
	why := make([]string, len(checks))
	var failed atomic.Pointer[error]
	var next atomic.Int64
	var wg sync.WaitGroup
	for range min(32, len(why)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for failed.Load() == nil && !fs.stopping() {
				i := next.Add(1) - 1
				if i >= int64(len(why)) {
					return
				}
				c := &checks[i]
				b := &unix.Stat_t{}
				err := backingLstat(fs.bpath(c.path), b)
				if err == unix.ENOENT || err == unix.ENOTDIR {
					b, err = nil, nil
				}
				if err != nil {
					err = fmt.Errorf("%v: %q", err, c.path)
					failed.Store(&err)
					return
				}
				why[i] = c.fits(b)
				done.Add(1)
			}
		}()
	}
	wg.Wait()
	if fs.stopping() {
		return errStopping
	}
	if err := failed.Load(); err != nil {
		return *err
	}
	for i, w := range why {
		if w == "" {
			continue
		}
		if h.Changes++; h.Changes == 1 {
			h.Why, h.Example = w, checks[i].path
		}
		if h.Changes <= maxLogged {
			fs.log.Printf("a pending change does not fit: %s: %s", w, logName(checks[i].path))
		}
	}
	return nil
}

// cacheEntry is what the cache knows of a file or directory.
type cacheEntry struct {
	st   unix.Stat_t
	typ  uint32
	h    metaHdr // empty without a meta file
	link string  // target of a symlink
}

// entryAt returns what is at one of the paths, or nil.
func (fs *FS) entryAt(paths []string) *cacheEntry {
	for _, p := range paths {
		var e cacheEntry
		bt, err := lstatx(fs.cpath(p), &e.st)
		if err != nil {
			continue
		}
		e.h, _ = fs.headerNow(e.st.Ino, bt)
		e.typ = e.st.Mode & unix.S_IFMT
		if e.h.flags&fOverride != 0 {
			e.typ = e.h.ovMode & unix.S_IFMT
		}
		if e.typ == unix.S_IFLNK {
			e.link, _ = os.Readlink(fs.cpath(p))
		}
		return &e
	}
	return nil
}

// pendingChecks lists what the pending records are about in backing, with
// what it must look like. That is how it was before the records, or as
// after them, if the cache that this one is a copy of has written them
// already: then writing them again changes nothing.
func (fs *FS) pendingChecks() []backCheck {
	tree := newNSTree()
	seen := map[*nsNode]bool{}
	removed := map[*nsNode]*Record{}
	victims := map[uint64][]*Record{} // by inode: a file can lose several names
	data := map[*nsNode]bool{}
	var checks []backCheck
	var later []func()
	add := func(path string, fits func(b *unix.Stat_t) string) {
		checks = append(checks, backCheck{path, fits})
	}
	// asBefore: n must be what it was when the cache last saw it.
	asBefore := func(n *nsNode) {
		if n == nil || !n.old || n == tree.root || seen[n] {
			return
		}
		seen[n] = true
		later = append(later, func() {
			if r := removed[n]; r != nil {
				add(n.back, func(b *unix.Stat_t) string { return fs.fitsRemoval(r, victims[r.victim()], n, b) })
				return
			}
			e := fs.entryAt(tree.paths(n))
			add(n.back, func(b *unix.Stat_t) string { return fs.fitsChange(e, data[n], n.back, b) })
		})
	}
	// The names in the cache and the journal agree under nsMu.
	fs.nsMu.Lock()
	defer fs.nsMu.Unlock()
	fs.j.mu.Lock()
	recs := make([]Record, len(fs.j.pending))
	for i, r := range fs.j.pending {
		recs[i] = *r
	}
	fs.j.mu.Unlock()
	for i := range recs {
		r := &recs[i]
		s := tree.step(r)
		if s.lost {
			add(r.P, func(*unix.Stat_t) string { return whyLost })
		}
		asBefore(s.obj)
		asBefore(s.over)
		switch {
		case r.Op == OpUnlink || r.Op == OpRmdir:
			removed[s.obj] = r
			victims[r.Ino] = append(victims[r.Ino], r)
		case s.over != nil && r.Flags&renameExchange == 0:
			removed[s.over] = r
			victims[r.RIno] = append(victims[r.RIno], r)
		}
		switch r.Op {
		case OpData:
			data[s.obj] = true
		case OpRename:
			asBefore(s.dir2)
		case OpMkdir, OpMknod, OpSymlink, OpLink:
			asBefore(s.dir)
		}
		if s.taken != "" {
			later = append(later, func() {
				e := fs.entryAt(tree.paths(s.obj))
				add(s.taken, func(b *unix.Stat_t) string { return fs.fitsNew(r, s.obj, e, s.taken, b) })
			})
		}
	}
	for _, f := range later {
		f()
	}
	return checks
}

// like reports whether b has the size and mtime of the cache file, so it
// has our changes.
func (e *cacheEntry) like(b *unix.Stat_t) bool {
	return b.Size == e.st.Size && b.Mtim == e.st.Mtim
}

// likeBefore reports whether the cache file has the size and mtime that
// its backing file had before.
func (e *cacheEntry) likeBefore() bool {
	return e.h.flags&fSnap != 0 && e.h.snapSize == e.st.Size && e.h.snapMtime == unix.TimespecToNsec(e.st.Mtim)
}

func (fs *FS) sameTarget(path, target string) bool {
	l, err := os.Readlink(fs.bpath(path))
	return err == nil && l == target
}

// fitsChange: something changes, or moves, what is at path in backing.
// data tells whether that is its data. e is the cache entry with the
// changes.
func (fs *FS) fitsChange(e *cacheEntry, data bool, path string, b *unix.Stat_t) string {
	switch {
	case b == nil:
		return whyGone
	case e == nil:
		return whyLost
	case b.Mode&unix.S_IFMT != e.typ:
		return whyChanged
	case e.typ == unix.S_IFLNK:
		if !fs.sameTarget(path, e.link) {
			return whyChanged
		}
		return ""
	case e.typ != unix.S_IFREG:
		// A directory always changes; what is in it counts.
		return ""
	case e.like(b) && !(data && e.likeBefore()):
		// Its data did not change, or our change is there already. That
		// says nothing if the mtime was set back after the change.
		return ""
	case e.h.flags&fSnap == 0:
		if b.Size == 0 && e.h.flags&fData != 0 && e.h.backingSize == 0 {
			// We made the file, and have not begun to write its data.
			return ""
		}
		return whyUnknown
	case fs.snapMatches(&e.h, b, false):
		return ""
	}
	return whyChanged
}

// victim returns the inode of what r removes.
func (r *Record) victim() uint64 {
	if r.Op == OpRename {
		return r.RIno
	}
	return r.Ino
}

// fitsRemoval: record r removes n, or puts something else in its place.
// same are the records that remove names of that file, r included.
func (fs *FS) fitsRemoval(r *Record, same []*Record, n *nsNode, b *unix.Stat_t) string {
	if b == nil {
		return "" // gone already
	}
	typ := b.Mode & unix.S_IFMT
	mtime := unix.TimespecToNsec(b.Mtim)
	switch {
	case typ == unix.S_IFDIR:
		if r.Op == OpUnlink {
			return whyChanged
		}
		// Empty, but for what records before r remove or move away.
		names, err := os.ReadDir(fs.bpath(n.back))
		if err != nil {
			return err.Error()
		}
		for _, e := range names {
			if k, seen := n.kids[e.Name()]; !seen || k != nil {
				return "a removed directory has new files in backing"
			}
		}
		return ""
	case r.Op == OpRmdir:
		return whyChanged
	case typ == unix.S_IFLNK && r.Name != "":
		if !fs.sameTarget(n.back, r.Name) {
			return whyChanged
		}
		return ""
	case typ != unix.S_IFREG && typ != unix.S_IFLNK, typ == unix.S_IFREG && b.Size == 0:
		return "" // nothing in it to lose
	case typ == unix.S_IFREG:
		// Uploads between the records may have changed it since.
		for _, v := range same {
			if v.Mtime != 0 && (mtime == v.Mtime || mtime == v.RMtime && b.Size == v.RSize) {
				return ""
			}
		}
		if h, ok := fs.snapOf(r.victim()); ok && fs.snapMatches(&h, b, false) {
			return ""
		}
	}
	if r.RMtime == 0 && r.Name == "" {
		return whyUnknown
	}
	return whyChanged
}

// fitsNew: record r gives n the new name path. Something that is there
// already is fine if it is n, so that r was applied before. e is the
// cache entry of n.
func (fs *FS) fitsNew(r *Record, n *nsNode, e *cacheEntry, path string, b *unix.Stat_t) string {
	if b == nil {
		return ""
	}
	typ := b.Mode & unix.S_IFMT
	if r.Op == OpMkdir && typ == unix.S_IFDIR {
		return "" // what is made in it is checked by itself
	}
	if r.Op == OpLink && n.old {
		var was unix.Stat_t
		if unix.Lstat(fs.bpath(n.back), &was) == nil && was.Ino == b.Ino && was.Dev == b.Dev {
			return ""
		}
	}
	if e == nil || typ != e.typ {
		return whyExists
	}
	switch typ {
	case unix.S_IFDIR:
	case unix.S_IFLNK:
		if fs.sameTarget(path, e.link) {
			return ""
		}
	case unix.S_IFREG:
		if e.like(b) || r.Op == OpMknod && b.Size == 0 || e.h.flags&fSnap != 0 && fs.snapMatches(&e.h, b, false) {
			return ""
		}
	default:
		if b.Rdev == e.st.Rdev || e.h.flags&fOverride != 0 && b.Rdev == e.h.ovRdev {
			return ""
		}
	}
	return whyExists
}
