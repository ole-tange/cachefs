// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// A cache that was moved (identity.go) is rekeyed at mount, before
// anything else uses it: the meta files, the index in links/ and the
// journal get the inode numbers that the files have now (DESIGN.md,
// "Rekey").
//
// The new files are made in CACHE/rekey, beside the old ones. Then
// rekey/commit is written, and from there the rekey only goes forward:
// the new files are renamed into place, and data/ is cleaned up. A mount
// that finds a commit from here finishes the job, one without a commit
// starts over. rekey/ is removed when the new identity file is written.

// testHookRekey, if set (tests), is called before each step of a rekey.
// An error ends the mount there, as a crash would.
var testHookRekey func(step string) error

// testHookNoRekey (tests): a moved cache is used as older versions do.
var testHookNoRekey bool

func rekeyStep(step string) error {
	if testHookRekey == nil {
		return nil
	}
	return testHookRekey(step)
}

func (fs *FS) rekeyPath(name string) string {
	return filepath.Join(fs.cfg.CacheDir, "rekey", name)
}

// rekeyCommit is the file rekey/commit (JSON).
type rekeyCommit struct {
	// The place that the new files are for: the inodes of this file and
	// of data/.
	Self fileID `json:"self"`
	Data fileID `json:"data"`
	// Pending is the number of records in the new journal.
	Pending int `json:"pending"`
	// Doubt is the number of files whose pending changes may not all be
	// in the copy, Example one of them.
	Doubt   int    `json:"doubt"`
	Example string `json:"example,omitempty"`
	// Keep holds the paths in data/ that stay although they have no meta
	// file: pending records are about them.
	Keep []fileName `json:"keep,omitempty"`
	// Relink: paths in data/ that become names of "<ino>.d". In a copy
	// made without hard links they are files of their own.
	Relink []relink `json:"relink,omitempty"`
}

// fileName is written as bytes: JSON changes names that are not UTF-8.
type fileName []byte

type relink struct {
	P   fileName `json:"p"`
	Ino uint64   `json:"i"`
}

func pathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// resumeRekey finishes a rekey that was committed when the last mount
// ended, and removes one that was not. It must run before anything is
// made in the cache. It reports whether the cache is keyed for the place
// it is in now.
func (fs *FS) resumeRekey() (here bool, err error) {
	if !pathExists(fs.rekeyPath("")) {
		return false, nil
	}
	var c rekeyCommit
	b, err := os.ReadFile(fs.rekeyPath("commit"))
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	committed := err == nil
	if committed {
		self, err := idOf(fs.rekeyPath("commit"))
		if err != nil {
			return false, err
		}
		data, err := idOf(fs.dataDir)
		if err != nil {
			return false, err
		}
		// Without birth times the numbers may be the same by chance.
		here = self == c.Self && data == c.Data && self.Born != 0
	}
	if !committed && pathExists(fs.metaDir) {
		// The old files are still in place, or it was done.
		return false, os.RemoveAll(fs.rekeyPath(""))
	}
	fs.log.Printf("rekey: finishing what an earlier mount began")
	if err := fs.rekeyForward(&c, here); err != nil {
		return false, err
	}
	if !here {
		// Keyed for the place that it was copied from in the middle of
		// the rekey.
		return false, fs.rekeyDone()
	}
	return true, nil
}

// rekeyForward puts the files of a committed rekey in place. All of it
// can be done again after a crash. The steps in data/ only make sense in
// the place the commit is for (here).
func (fs *FS) rekeyForward(c *rekeyCommit, here bool) error {
	if err := rekeyStep("hold"); err != nil {
		return err
	}
	if c.Pending > 0 {
		// Backing may have changed since the copy was made.
		if err := fs.holdPending(false, c.Doubt, c.Example); err != nil {
			return err
		}
	}
	for _, name := range []string{"meta", "links"} {
		if err := fs.rekeySwap(name); err != nil {
			return err
		}
	}
	if err := rekeyStep("journal"); err != nil {
		return err
	}
	// The records keep their numbers, so journal.pos and journal.done
	// stay right.
	if err := os.Rename(fs.rekeyPath("journal"), filepath.Join(fs.cfg.CacheDir, "journal")); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := syncDir(fs.cfg.CacheDir); err != nil {
		return err
	}
	if !here {
		return nil
	}
	if err := rekeyStep("relink"); err != nil {
		return err
	}
	for _, l := range c.Relink {
		if err := fs.relinkData(l); err != nil {
			return err
		}
	}
	if err := rekeyStep("xattrs"); err != nil {
		return err
	}
	if c.Pending > 0 {
		if err := fs.setPendingXattrs(); err != nil {
			return err
		}
	}
	if err := rekeyStep("prune"); err != nil {
		return err
	}
	keep := make(map[string]bool, len(c.Keep))
	for _, p := range c.Keep {
		keep[string(p)] = true
	}
	fs.pruneData("", keep)
	if err := rekeyStep("punch"); err != nil {
		return err
	}
	fs.punchUncached()
	return nil
}

// rekeySwap puts rekey/name in place of CACHE/name.
func (fs *FS) rekeySwap(name string) error {
	if err := rekeyStep(name + " out"); err != nil {
		return err
	}
	cur, next, old := filepath.Join(fs.cfg.CacheDir, name), fs.rekeyPath(name), fs.rekeyPath(name+".old")
	if !pathExists(next) {
		if !pathExists(cur) && pathExists(old) {
			// A copy that missed the new one.
			return os.Rename(old, cur)
		}
		return nil
	}
	if pathExists(cur) {
		if pathExists(old) {
			// An older version, which does not know of the rekey, was
			// here meanwhile and made a new one.
			old = fmt.Sprintf("%s.unused-%x", cur, newGen())
			fs.log.Printf("rekey: %s was made anew since the rekey began: moved to %s", cur, old)
		}
		if err := os.Rename(cur, old); err != nil {
			return err
		}
	}
	if err := rekeyStep(name + " in"); err != nil {
		return err
	}
	return os.Rename(next, cur)
}

// relinkData makes l.P in data/ a name of "<l.Ino>.d".
func (fs *FS) relinkData(l relink) error {
	cp := fs.cpath(string(l.P))
	var st unix.Stat_t
	if unix.Lstat(cp, &st) == nil && st.Ino == l.Ino {
		return nil
	}
	dir := filepath.Dir(cp)
	times, terr := saveTimes(dir)
	tmp := fs.rekeyPath("link")
	os.Remove(tmp)
	if err := os.Link(fs.linkPath(l.Ino), tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, cp); err != nil {
		return err
	}
	if terr == nil {
		restoreTimes(dir, times)
	}
	return nil
}

// setPendingXattrs repeats the pending changes of extended attributes in
// data/: many copies are made without them.
func (fs *FS) setPendingXattrs() error {
	j, err := loadJournal(fs.cfg.CacheDir)
	if err != nil {
		return err
	}
	type change struct {
		n   *nsNode
		rec *Record
	}
	tree := newNSTree()
	var cs []change
	for _, rec := range j.pending {
		if s := tree.step(rec); rec.Op == OpSetxattr || rec.Op == OpRmxattr {
			cs = append(cs, change{s.obj, rec})
		}
	}
	for _, c := range cs {
		for _, p := range tree.paths(c.n) {
			if c.rec.Op == OpSetxattr {
				unix.Lsetxattr(fs.cpath(p), c.rec.Name, c.rec.Val, 0)
			} else {
				unix.Lremovexattr(fs.cpath(p), c.rec.Name)
			}
		}
	}
	return nil
}

// pruneData removes from directory rel in data/ what has no meta file and
// is not in keep: it came from backing and will be made anew from there
// when it is looked up. It reports whether rel is empty then.
func (fs *FS) pruneData(rel string, keep map[string]bool) (empty bool) {
	dir := fs.cpath(rel)
	ents, err := os.ReadDir(dir)
	if err != nil {
		fs.log.Printf("rekey: %v", err)
		return false
	}
	times, terr := saveTimes(dir)
	left := len(ents)
	for _, e := range ents {
		p := joinPath(rel, e.Name())
		if e.IsDir() && !fs.pruneData(p, keep) || keep[p] {
			continue
		}
		var st unix.Stat_t
		err := unix.Lstat(fs.cpath(p), &st)
		if err == nil {
			if pathExists(fs.metaPath(st.Ino)) {
				continue
			}
			err = os.Remove(fs.cpath(p))
		}
		if err != nil {
			fs.log.Printf("rekey: %v: %s", err, logName(p))
			continue
		}
		left--
	}
	if left < len(ents) && terr == nil {
		restoreTimes(dir, times)
	}
	return left == 0
}

// punchUncached makes holes of the blocks that are not cached. A copy made
// without --sparse has zeros there, which take space. A live copy may have
// older data there, which would show where the file was cut off and made
// longer again.
func (fs *FS) punchUncached() {
	fs.scanMetaDir(func(path string) bool {
		ino, err := strconv.ParseUint(filepath.Base(path), 16, 64)
		if err != nil {
			return true
		}
		h, words, err := fs.readMetaFile(ino)
		if err != nil || h.flags&fData == 0 {
			return true
		}
		fd, err := unix.Open(path+".d", unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return true
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if unix.Fstat(fd, &st) != nil {
			return true
		}
		fs.punchFile(fd, &st, words)
		return true
	})
}

// punchFile does that for file fd with stat st.
func (fs *FS) punchFile(fd int, st *unix.Stat_t, words []uint32) {
	d := dataMap{fd: fd, bs: int(fs.bs)}
	blocks := fs.numBlocks(st.Size)
	punched := false
	for b := int64(0); b < blocks; b++ {
		n := int64(0)
		for b+n < blocks && !isCached(wordAt(words, b+n)) && !d.hole(b+n) {
			n++
		}
		if n == 0 {
			continue
		}
		if err := unix.Fallocate(fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, b*fs.bs, n*fs.bs); err != nil {
			fs.log.Printf("punch hole ino %x: %v", st.Ino, err)
			break
		}
		punched = true
		b += n
	}
	if punched {
		futimens(fd, []unix.Timespec{{Nsec: unix.UTIME_OMIT}, st.Mtim})
	}
}

// rekeyDone removes rekey/. The commit goes first: without it the rest is
// known as garbage.
func (fs *FS) rekeyDone() error {
	if err := rekeyStep("done"); err != nil {
		return err
	}
	if err := os.Remove(fs.rekeyPath("commit")); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := syncDir(fs.rekeyPath("")); err != nil {
		return err
	}
	if err := rekeyStep("clean up"); err != nil {
		return err
	}
	t0 := time.Now()
	if err := os.RemoveAll(fs.rekeyPath("")); err != nil {
		return err
	}
	fs.log.Printf("rekey: removed the old files in %v", time.Since(t0).Round(time.Millisecond))
	return nil
}

// rekeyer builds the new files.
type rekeyer struct {
	fs *FS
	j  *Journal
	// whole: clean blocks can be believed (place.whole), if there is
	// data in them (checkBlocks).
	whole bool
	// since: data files born then or later are from the same copy as the
	// identity file.
	since int64
	// holes and dense: there are blocks that are not cached, and are
	// holes or not. If all are holes, no copy has filled them with
	// zeros, and a block without data can be told without reading.
	holes, dense atomic.Bool

	ents  map[uint64]*dataEnt // data/ by inode number
	metas map[uint64]*oldMeta // meta/ by the inode number in the name
	byIno map[uint64]*newMeta // by the inode number now
	byGen map[uint64]*newMeta // by the generation in the old meta file
	tree  *nsTree
	objs  map[*nsNode]*rekeyObj // what the pending records are about

	c       rekeyCommit
	mu      sync.Mutex // guards c.Doubt and c.Example, files and errors
	files   atomic.Int64
	dropped atomic.Int64 // clean blocks not believed
}

// dataEnt is an entry of data/.
type dataEnt struct {
	ino            uint64
	bt             btime
	mode, uid, gid uint32
	size, blocks   int64
	mtime          int64
	paths          []string
	// lone: a "<ino>.d" that has no name in data/ (copied without hard
	// links, or of a deleted file). Then paths are those in c.Relink.
	lone bool
}

func newDataEnt(st *unix.Stat_t, bt btime) *dataEnt {
	return &dataEnt{ino: st.Ino, bt: bt, mode: st.Mode, uid: st.Uid, gid: st.Gid,
		size: st.Size, blocks: st.Blocks, mtime: unix.TimespecToNsec(st.Mtim)}
}

func (e *dataEnt) is(typ uint32) bool { return e.mode&unix.S_IFMT == typ }

// oldMeta is a meta file as it was.
type oldMeta struct {
	h     *metaHdr
	words []uint32
	link  string // its ".d" file, "": no cached data
	used  bool
}

// newMeta is a meta file to be written.
type newMeta struct {
	ent   *dataEnt
	h     metaHdr
	words []uint32
	data  string // a path of the file, for its new ".d" link; "": no cached data
	// named: its names are known, by pending records or placeLone. queued: one is a data record.
	named, queued bool
	// rebuild: blocks that hold data but are not cached according to the
	// meta file are local changes.
	rebuild bool
	dirty   bool
	// odd: the words are not those that belong to the header or the file.
	odd bool
}

// rekeyObj is an object that pending records are about.
type rekeyObj struct {
	olds []uint64 // its inode numbers in the records
	gens []uint64 // those of its data records
	ino  uint64   // its inode number now, 0: it is gone
	m    *newMeta
}

// rekey gives the cache the inode numbers of the place it is in now. p
// is what findPlace said.
func (fs *FS) rekey(p place) error {
	t0 := time.Now()
	r := &rekeyer{fs: fs, whole: p.clean, tree: newNSTree(),
		ents: map[uint64]*dataEnt{}, metas: map[uint64]*oldMeta{},
		byIno: map[uint64]*newMeta{}, byGen: map[uint64]*newMeta{}, objs: map[*nsNode]*rekeyObj{}}
	r.since = math.MaxInt64
	if p.id != nil {
		// Older versions have neither the identity file nor the second
		// marker. Then every block is looked at.
		r.whole = p.whole
		var st unix.Stat_t
		if err := unix.Lstat(fs.identityPath(), &st); err != nil {
			return err
		}
		r.since = unix.TimespecToNsec(st.Ctim)
	}
	if !r.whole {
		fs.log.Printf("rekey: the copy was made while the cache was mounted, or after a crash: only pending changes are kept")
	}
	stop := r.progress(t0)
	defer stop()
	if err := rekeyStep("build"); err != nil {
		return err
	}
	if err := os.RemoveAll(fs.rekeyPath("")); err != nil {
		return err
	}
	for _, d := range []string{"meta", "links"} {
		if err := os.MkdirAll(fs.rekeyPath(d), 0700); err != nil {
			return err
		}
	}
	var err error
	if r.j, err = loadJournal(fs.cfg.CacheDir); err != nil {
		return err
	}
	if err := r.readData(); err != nil {
		return err
	}
	r.readMetas()
	r.matchFiles()
	r.matchRecords(p.id)
	if r.whole {
		r.placeLone()
		if err := r.each(r.findHoles); err != nil {
			return err
		}
		if r.dense.Load() || !r.holes.Load() {
			fs.log.Printf("rekey: the copy may have zeros for data that is missing (it was made without --sparse): a part of every cached block is read")
		}
	}
	if err := r.each(r.checkBlocks); err != nil {
		return err
	}
	if err := r.addRecords(); err != nil {
		return err
	}
	if !fs.isRoot {
		r.askBacking()
	}
	if err := r.write(); err != nil {
		return err
	}
	if err := r.commit(); err != nil {
		return err
	}
	if err := fs.rekeyForward(&r.c, true); err != nil {
		return err
	}
	fs.log.Printf("rekey: %d files with cached data or pending changes kept, %d clean blocks not believed, %d pending operations, in %v",
		len(r.byIno), r.dropped.Load(), r.c.Pending, time.Since(t0).Round(time.Millisecond))
	return nil
}

// progress logs now and then how far the rekey is, until stop is called.
func (r *rekeyer) progress(t0 time.Time) (stop func()) {
	done := make(chan struct{})
	go func() {
		t := time.NewTicker(10 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				r.fs.log.Printf("rekey: still working after %v, %d files looked at", time.Since(t0).Round(time.Second), r.files.Load())
			}
		}
	}()
	return func() { close(done) }
}

func (r *rekeyer) doubt(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.c.Doubt++; r.c.Example == "" {
		r.c.Example = name
	}
}

// readData finds all entries of data/.
func (r *rekeyer) readData() error {
	return filepath.WalkDir(r.fs.dataDir, func(p string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		var st unix.Stat_t
		bt, err := lstatx(p, &st)
		if err != nil {
			return err
		}
		r.files.Add(1)
		e := r.ents[st.Ino]
		if e == nil {
			e = newDataEnt(&st, bt)
			r.ents[st.Ino] = e
		}
		e.paths = append(e.paths, strings.TrimPrefix(p[len(r.fs.dataDir):], "/"))
		return nil
	})
}

// at returns the entry at path p in data/, or nil.
func (r *rekeyer) at(p string) *dataEnt {
	var st unix.Stat_t
	if unix.Lstat(r.fs.cpath(p), &st) != nil {
		return nil
	}
	return r.ents[st.Ino]
}

// readMetas reads the old meta files.
func (r *rekeyer) readMetas() {
	r.fs.scanMetaDir(func(path string) bool {
		key, err := strconv.ParseUint(filepath.Base(path), 16, 64)
		if err != nil {
			return true // "<ino>.d", or not ours
		}
		r.files.Add(1)
		buf, err := os.ReadFile(path)
		if err != nil {
			r.fs.log.Printf("rekey: %v", err)
			return true
		}
		o := &oldMeta{}
		if o.h, o.words, err = decodeMeta(buf, key, r.fs.bs); err != nil {
			return true
		}
		if o.h.flags&fData != 0 && pathExists(path+".d") {
			o.link = path + ".d"
		}
		r.mu.Lock()
		r.metas[key] = o
		r.mu.Unlock()
		return true
	})
}

// matchFiles finds the files that the old meta files are about: by the
// ".d" link, or because the inode number and birth time still fit (a
// backup restored in place).
//
// There can be several for one file: an older version, which did not
// notice that the cache was moved, has used it and made new meta files.
// The later birth time tells which is the newer one.
func (r *rekeyer) matchFiles() {
	type match struct {
		o   *oldMeta
		ent *dataEnt
	}
	byFile := map[uint64][]match{}
	for key, o := range r.metas {
		var ent *dataEnt
		if o.link != "" {
			var st unix.Stat_t
			bt, err := lstatx(o.link, &st)
			if err != nil {
				continue
			}
			if ent = r.ents[st.Ino]; ent == nil {
				ent = newDataEnt(&st, bt)
				ent.lone = true
			}
		} else if ent = r.ents[key]; ent == nil || o.h.bt != ent.bt || ent.bt == (btime{}) {
			continue
		}
		o.used = true
		byFile[ent.ino] = append(byFile[ent.ino], match{o, ent})
	}
	for ino, ms := range byFile {
		sortSlice(ms, func(a, b match) bool { return a.o.h.bt.ns() > b.o.h.bt.ns() })
		m := &newMeta{ent: ms[0].ent, h: *ms[0].o.h, words: ms[0].o.words}
		for _, x := range ms[1:] {
			r.merge(m, x.o)
		}
		for _, x := range ms {
			o := x.o.h
			m.odd = m.odd || o.torn || slices.ContainsFunc(x.o.words, impossible) ||
				o.version == metaVersion && o.flags&fData != 0 && int64(o.nwords) != r.fs.numBlocks(m.ent.size)
			if x.o.link != "" {
				m.data = x.o.link
				r.byGen[x.o.h.gen] = m
			}
		}
		if m.data == "" {
			m.h.flags &^= fData
		}
		r.byIno[ino] = m
	}
}

// merge adds what the older meta file o of the same file knows to m.
func (r *rekeyer) merge(m *newMeta, o *oldMeta) {
	if o.h.flags&fOverride != 0 && m.h.flags&fOverride == 0 {
		m.h.flags |= fOverride
		m.h.ovMode, m.h.ovUid, m.h.ovGid, m.h.ovRdev = o.h.ovMode, o.h.ovUid, o.h.ovGid, o.h.ovRdev
	}
	if m.h.bino == "" {
		m.h.bino, m.h.unseen = o.h.bino, o.h.unseen
	}
	if o.h.flags&fSnap != 0 && m.h.flags&fSnap == 0 {
		m.h.flags |= fSnap
		m.h.snapMtime, m.h.snapCtime, m.h.snapSize = o.h.snapMtime, o.h.snapCtime, o.h.snapSize
		m.h.snapIno, m.h.snapMount, m.h.snapBack = o.h.snapIno, o.h.snapMount, o.h.snapBack
	}
	if o.link == "" {
		return
	}
	if m.h.flags&fData == 0 {
		m.h.flags |= fData
		m.h.gen, m.h.backingSize, m.h.atime = o.h.gen, o.h.backingSize, o.h.atime
	}
	// The older clean blocks are only clean if backing did not change in
	// between.
	same := o.h.flags&fSnap != 0 && o.h.snapMtime == m.h.snapMtime && o.h.snapCtime == m.h.snapCtime && o.h.snapSize == m.h.snapSize
	words := make([]uint32, max(len(m.words), len(o.words)))
	copy(words, m.words)
	for b, w := range o.words {
		if o.h.gen != m.h.gen {
			w &^= sumMask // it covers the generation
		}
		switch old, now := wordState(w), wordState(words[b]); {
		case old == bDirty && now == bNone:
			words[b] = w
			m.h.backingSize = min(m.h.backingSize, o.h.backingSize)
		case old == bDirty && now == bClean && len(m.ent.paths) > 0:
			// The older version has fetched the block over the change.
			r.doubt(m.ent.paths[0])
		case old == bClean && same && now == bNone:
			words[b] = w
		}
	}
	m.words = words
}

// matchRecords finds the objects that the pending records are about, and
// puts their inode numbers in the records.
func (r *rekeyer) matchRecords(id *identity) {
	type ref struct {
		p *uint64
		o *rekeyObj
	}
	var refs []ref
	obj := func(n *nsNode) *rekeyObj {
		o := r.objs[n]
		if o == nil {
			o = &rekeyObj{}
			r.objs[n] = o
		}
		return o
	}
	add := func(p *uint64, n *nsNode) {
		if *p == 0 {
			return
		}
		o := &rekeyObj{} // gone, and not known by the journal
		if n != nil {
			o = obj(n)
		}
		o.olds = append(o.olds, *p)
		refs = append(refs, ref{p, o})
	}
	if id != nil {
		root := id.Data.Ino
		add(&root, r.tree.root)
	}
	for _, rec := range r.j.pending {
		s := r.tree.step(rec)
		if rec.Op == OpData {
			o := obj(s.obj)
			o.gens = append(o.gens, rec.Gen)
		}
		// Also those without an inode number in the record: a symlink,
		// and what a rename swaps with.
		obj(s.obj)
		if s.over != nil {
			obj(s.over)
		}
		add(&rec.Ino, s.obj)
		add(&rec.Pd, s.dir)
		add(&rec.P2d, s.dir2)
		add(&rec.RIno, s.over)
	}
	for n, o := range r.objs {
		r.resolve(n, o)
	}

	// Records about one object keep one number, also when it is gone:
	// compaction and the order of the flusher go by that. An object that
	// is gone gets a number that no file has; its old one may be that of
	// another file now.
	ids := map[uint64]uint64{}
	for _, f := range refs {
		if f.o.ino != 0 && ids[*f.p] == 0 {
			ids[*f.p] = f.o.ino
		}
	}
	byRec := map[*uint64]*rekeyObj{}
	for _, f := range refs {
		byRec[f.p] = f.o
		old := *f.p
		if f.o.ino != 0 {
			*f.p = f.o.ino
			continue
		}
		if ids[old] == 0 {
			ids[old] = newGen() | 1<<63
			// It may have other names, which no record is about.
			if x := r.metas[old]; x != nil && x.link != "" {
				if m := r.byGen[x.h.gen]; m != nil && !m.ent.lone {
					ids[old] = m.ent.ino
				}
			}
		}
		*f.p = ids[old]
	}
	for _, rec := range r.j.pending {
		if o := byRec[&rec.Ino]; rec.Op == OpData && o != nil && o.m != nil && o.m.data != "" {
			rec.Gen = o.m.h.gen
			o.m.queued = true
		}
	}
}

// resolve finds object n in data/, and its meta file.
func (r *rekeyer) resolve(n *nsNode, o *rekeyObj) {
	paths := r.tree.paths(n)
	if len(paths) == 0 {
		return // removed
	}
	var ent *dataEnt
	for _, p := range paths {
		if ent = r.at(p); ent != nil {
			break
		}
	}
	use := func(m *newMeta) {
		o.m, o.ino, m.named = m, m.ent.ino, true
	}
	// The generation in a data record is random: it cannot be wrong.
	for _, g := range o.gens {
		if m := r.byGen[g]; m != nil {
			use(m)
			break
		}
	}
	if o.m == nil {
		for _, old := range o.olds {
			// Copied without hard links: the path is a copy of the
			// ".d" file, or the other way round.
			x := r.metas[old]
			if x == nil || x.link == "" {
				continue
			}
			if m := r.byGen[x.h.gen]; m != nil && m.ent.lone && ent != nil && ent.is(unix.S_IFREG) &&
				ent.size == m.ent.size && ent.mtime == m.ent.mtime {
				use(m)
			} else if m != nil && !m.ent.lone && ent == nil {
				// It got another name while the copy was made.
				use(m)
			}
		}
	}
	if o.m != nil {
		if o.m.ent.lone {
			for _, p := range paths {
				if pathExists(r.fs.cpath(parentPath(p))) {
					r.c.Relink = append(r.c.Relink, relink{fileName(p), o.m.ent.ino})
					o.m.ent.paths = append(o.m.ent.paths, p)
				}
			}
			o.m.named = len(o.m.ent.paths) > 0 // else see setAside
		}
		return
	}
	if ent == nil {
		if len(o.gens) > 0 {
			r.doubt(paths[0]) // its data is not in the copy
		}
		return
	}
	o.ino = ent.ino
	if !ent.is(unix.S_IFREG) && !ent.is(unix.S_IFDIR) {
		for _, p := range paths {
			r.c.Keep = append(r.c.Keep, fileName(p))
		}
		return
	}
	m := r.byIno[ent.ino]
	for _, old := range o.olds {
		// The number now is that of a record made here by an older
		// version; it says nothing about the old meta file.
		if x := r.metas[old]; m == nil && x != nil && !x.used && x.link == "" && old != ent.ino {
			x.used = true
			m = &newMeta{ent: ent, h: *x.h}
			m.h.flags &^= fData
		}
	}
	if m == nil {
		m = &newMeta{ent: ent}
	}
	r.byIno[ent.ino] = m
	use(m)
	if len(o.gens) > 0 && ent.is(unix.S_IFREG) {
		// The meta file is lost (an older version removes one whose
		// inode number is that of another file now). All data in the
		// file that is not known to be clean may be a change.
		r.fs.log.Printf("rekey: the meta file is lost: all data in the file counts as changed: %s", logName(paths[0]))
		r.doubt(paths[0])
		if m.h.flags&fData == 0 {
			m.h.flags |= fData
			for i := range m.words {
				m.words[i] &^= sumMask // of another generation
			}
			m.h.gen, m.h.backingSize = o.gens[0], ent.size
			m.data = r.fs.cpath(ent.paths[0])
		}
		m.rebuild = true
	}
}

// maxAlike is how many files of the same size and mtime are compared.
const maxAlike = 16

// placeLone finds the names of the unchanged files in a copy made without
// hard links. There the file in data/ is a copy of the ".d" file: it has
// the same size, mtime and data. If several files are alike in that, their
// data is fetched again.
func (r *rekeyer) placeLone() {
	type key struct{ size, mtime int64 }
	lone := map[key][]*newMeta{}
	for _, m := range r.byIno {
		if m.ent.lone && !m.named && m.h.flags&fData != 0 && !hasState(m.words, bDirty) {
			k := key{m.ent.size, m.ent.mtime}
			lone[k] = append(lone[k], m)
		}
	}
	if len(lone) == 0 {
		return
	}
	named := map[key][]*dataEnt{}
	for _, e := range r.ents {
		if k := (key{e.size, e.mtime}); e.is(unix.S_IFREG) && lone[k] != nil {
			named[k] = append(named[k], e)
		}
	}
	for k, ms := range lone {
		ents := named[k]
		if len(ents) == 0 || len(ents) > maxAlike || len(ms) > maxAlike {
			continue
		}
		is := map[*newMeta][]*dataEnt{}
		of := map[*dataEnt]int{}
		for _, m := range ms {
			for _, e := range ents {
				if r.sameData(m, e, len(ents)+len(ms) > 2) {
					is[m] = append(is[m], e)
					of[e]++
				}
			}
		}
		for m, es := range is {
			// A file with a meta file of its own was used since.
			if len(es) != 1 || of[es[0]] != 1 || r.byIno[es[0].ino] != nil {
				continue
			}
			for _, p := range es[0].paths {
				r.c.Relink = append(r.c.Relink, relink{fileName(p), m.ent.ino})
				m.ent.paths = append(m.ent.paths, p)
			}
			m.named = true
		}
	}
}

// sameData reports whether file e in data/ has the cached blocks of m:
// all of them, or the start of each unless full.
func (r *rekeyer) sameData(m *newMeta, e *dataEnt, full bool) bool {
	a, blocks, err := r.openData(m)
	if err != nil {
		return false
	}
	defer unix.Close(a.fd)
	b := a
	if b.fd, err = unix.Open(r.fs.cpath(e.paths[0]), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0); err != nil {
		return false
	}
	defer unix.Close(b.fd)
	n := len(zeroPage)
	if full {
		n = a.bs
	}
	abuf, bbuf := make([]byte, n), make([]byte, n)
	for i := int64(0); i < blocks; i++ {
		if !isCached(wordAt(m.words, i)) {
			continue
		}
		if a.hole(i) != b.hole(i) {
			return false
		}
		an, err := unix.Pread(a.fd, abuf, i*int64(a.bs))
		if err != nil {
			return false
		}
		bn, err := unix.Pread(b.fd, bbuf, i*int64(a.bs))
		if err != nil {
			return false
		}
		if !bytes.Equal(abuf[:an], bbuf[:bn]) {
			return false
		}
	}
	return true
}

// each calls fn for all new meta files, from several goroutines.
func (r *rekeyer) each(fn func(m *newMeta) error) error {
	next := make(chan *newMeta)
	errs := make([]error, 8)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for m := range next {
				if errs[i] == nil {
					errs[i] = fn(m)
				}
				r.files.Add(1)
			}
		}()
	}
	for _, m := range r.byIno {
		next <- m
	}
	close(next)
	wg.Wait()
	return errors.Join(errs...)
}

// openData opens the data file of m.
func (r *rekeyer) openData(m *newMeta) (d dataMap, blocks int64, err error) {
	fd, err := unix.Open(m.data, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return d, 0, fmt.Errorf("%s: %w", m.data, err)
	}
	return dataMap{fd: fd, bs: int(r.fs.bs)}, r.fs.numBlocks(m.ent.size), nil
}

// findHoles sets r.holes and r.dense.
func (r *rekeyer) findHoles(m *newMeta) error {
	if m.h.flags&fData == 0 {
		return nil
	}
	d, blocks, err := r.openData(m)
	if err != nil {
		return err
	}
	defer unix.Close(d.fd)
	for b := int64(0); b < blocks && !r.dense.Load(); b++ {
		if isCached(wordAt(m.words, b)) {
			continue
		}
		if d.hole(b) {
			r.holes.Store(true)
		} else {
			r.dense.Store(true)
		}
	}
	return nil
}

// checkBlocks decides which blocks of a file are cached and dirty.
//
// rsync skips a file with the same size and mtime. cachefs sets the mtime
// back when it has fetched a block, so an rsync over an older copy takes
// the new meta file, but not the block: there is a hole, or zeros if the
// file was not copied as a sparse one. That copy may have been copied
// again, so all files are the same age now.
func (r *rekeyer) checkBlocks(m *newMeta) error {
	if m.h.flags&fData == 0 || m.ent.lone && !m.named && !hasState(m.words, bDirty) {
		return nil
	}
	d, blocks, err := r.openData(m)
	if err != nil {
		return err
	}
	defer unix.Close(d.fd)
	believe := r.whole
	born := m.ent.bt.ns()
	if born != 0 && m.h.flags&fSnap != 0 && m.h.snapCtime > born {
		// Backing changed after this copy of the data was made.
		believe = false
	}
	if m.h.flags&fSnap == 0 && !r.whole {
		// Made here and never written to backing. Data that the meta
		// file does not know of was written while it was copied.
		m.rebuild = true
	}
	missing := d.empty
	if r.holes.Load() && !r.dense.Load() {
		missing = d.hole
	}
	// Zeros in a changed block may have been written, or the data is
	// missing. A local change sets the mtime, so rsync has seen it.
	sure := r.whole && born >= r.since
	words := make([]uint32, blocks)
	// Words that are damaged, or were copied while they were written, and
	// changes are pending: any block with data may be one.
	lost := m.odd && m.queued
	doubt := lost
	for i := range words {
		b := int64(i)
		w := wordAt(m.words, b)
		switch v := wordState(w); {
		case lost && missing(b):
			w = 0
		case lost && r.whole:
			w = bDirty | w&sumMask
		case lost:
			w = bDirty
		case m.odd && !(isCached(w) && hasSum(w) || v == bDirty && !missing(b)):
			w = 0
		case v == bClean:
			if !believe || missing(b) {
				w = 0
				r.dropped.Add(1)
			}
		case v == bDirty:
			doubt = doubt || !sure && d.empty(b)
			if !r.whole {
				w = bDirty // the data may be newer than its checksum
			}
		case m.rebuild && !d.empty(b):
			w = bDirty
		}
		words[i] = w
		m.dirty = m.dirty || wordState(w) == bDirty
	}
	if n := int64(len(m.words)); n > blocks {
		doubt = doubt || hasState(m.words[blocks:], bDirty)
	}
	if doubt {
		name := m.data
		if len(m.ent.paths) > 0 {
			name = m.ent.paths[0]
		}
		r.doubt(name)
	}
	m.words = words
	return nil
}

// dataMap tells which blocks of a file hold data. It is asked in
// ascending order.
type dataMap struct {
	fd, bs   int
	from, to int64 // data (not a hole), at or after the last block
	buf      []byte
}

// hole reports whether block b is a hole.
func (d *dataMap) hole(b int64) bool {
	off := b * int64(d.bs)
	if d.to <= off {
		var err error
		if d.from, err = unix.Seek(d.fd, off, unix.SEEK_DATA); err == unix.ENXIO {
			d.from, d.to = math.MaxInt64, math.MaxInt64
		} else if d.to, err = unix.Seek(d.fd, d.from, unix.SEEK_HOLE); err != nil {
			d.from, d.to = 0, math.MaxInt64 // holes are not known here
		}
	}
	return d.from >= off+int64(d.bs)
}

var zeroPage [4096]byte

// empty reports whether block b is all zero.
func (d *dataMap) empty(b int64) bool {
	if d.hole(b) {
		return true
	}
	if d.buf == nil {
		d.buf = make([]byte, d.bs)
	}
	// Mostly the first page tells.
	for at, n := 0, len(zeroPage); at < d.bs; at, n = at+n, d.bs {
		part := d.buf[at:min(at+n, d.bs)]
		got, err := unix.Pread(d.fd, part, b*int64(d.bs)+int64(at))
		if err != nil {
			return false
		}
		for part = part[:got]; len(part) > 0; {
			k := min(len(part), len(zeroPage))
			if !bytes.Equal(part[:k], zeroPage[:k]) {
				return false
			}
			part = part[k:]
		}
	}
	return true
}

// addRecords adds data records for changed files that have none: their
// changes were made while the copy was made, or the record was lost in a
// crash.
func (r *rekeyer) addRecords() error {
	add := func(rec *Record) {
		rec.Seq, rec.Time = r.j.nextSeq, time.Now().UnixNano()
		r.j.nextSeq++
		r.j.pending = append(r.j.pending, rec)
	}
	made := map[string]bool{}
	// create adds the record that makes the entry at p.
	create := func(p string, ent *dataEnt) {
		mode, uid, gid := ent.mode, ent.uid, ent.gid
		if m := r.byIno[ent.ino]; m != nil && m.h.flags&fOverride != 0 {
			mode, uid, gid = m.h.ovMode, m.h.ovUid, m.h.ovGid
		}
		rec := &Record{Op: OpMknod, P: p, Mode: mode, Uid: int(uid), Gid: int(gid), Ino: ent.ino}
		if ent.is(unix.S_IFDIR) {
			rec.Op, rec.Mode = OpMkdir, mode&07777
		}
		if d := r.at(parentPath(p)); d != nil {
			rec.Pd = d.ino
		}
		add(rec)
		made[p] = true
	}
	for ino, m := range r.byIno {
		if m.ent.lone && !m.named {
			// A copy without hard links, and nothing tells the name.
			if m.dirty {
				if err := r.setAside(m); err != nil {
					return err
				}
			}
			delete(r.byIno, ino)
			continue
		}
		if !m.dirty || m.queued {
			continue
		}
		p := m.ent.paths[0]
		r.fs.log.Printf("rekey: changed, but not in the journal: %s", logName(p))
		if n := r.tree.at(p); m.h.flags&fSnap == 0 && !n.made {
			// Never written to backing. The directories above it may
			// not be there either.
			for i, c := range p {
				if c != '/' || made[p[:i]] {
					continue
				}
				d := r.tree.at(p[:i])
				if ent := r.at(p[:i]); ent != nil && !d.made {
					if _, err := os.Lstat(r.fs.bpath(d.back)); !d.old || os.IsNotExist(err) {
						create(p[:i], ent)
					}
				}
			}
			create(p, m.ent)
		}
		add(&Record{Op: OpData, P: p, Ino: ino, Gen: m.h.gen})
	}
	r.c.Pending = len(r.j.pending)
	return nil
}

// setAside saves the data of a changed file whose name is not known.
func (r *rekeyer) setAside(m *newMeta) error {
	dir := filepath.Join(r.fs.cfg.CacheDir, "unplaced")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	p := filepath.Join(dir, fmt.Sprintf("%x", m.h.gen))
	r.fs.log.Printf("rekey: a file with local changes has no known name (copied without hard links): saved, holes are not cached: %s", p)
	r.doubt(p)
	if err := os.Link(m.data, p); err != nil && !os.IsExist(err) {
		return err
	}
	return nil
}

// askBacking gets the owner and mode of the directories above the files
// that are kept. Without root, data/ does not have them, and the meta
// files of directories cannot be found again.
func (r *rekeyer) askBacking() {
	ask := map[string]*dataEnt{}
	above := func(p string) {
		for p = parentPath(p); p != "" && ask[p] == nil; p = parentPath(p) {
			ent := r.at(p)
			if ent == nil || r.byIno[ent.ino] != nil {
				continue
			}
			ask[p] = ent
		}
	}
	for _, m := range r.byIno {
		for _, p := range m.ent.paths {
			above(p)
		}
	}
	for _, p := range r.c.Keep {
		above(string(p))
	}
	for _, l := range r.c.Relink {
		above(string(l.P))
	}
	var backs []string
	var ents []*dataEnt
	for p, ent := range ask {
		if n := r.tree.at(p); n.old {
			backs = append(backs, n.back)
			ents = append(ents, ent)
		}
	}
	sts, errs := r.fs.lstatMany("", backs)
	for i, ent := range ents {
		b := &sts[i]
		if errs[i] != nil || b.Mode&unix.S_IFMT != unix.S_IFDIR ||
			int(b.Uid) == r.fs.euid && int(b.Gid) == r.fs.egid && b.Mode&0700 == 0700 {
			continue
		}
		r.byIno[ent.ino] = &newMeta{ent: ent, h: metaHdr{flags: fOverride, ovMode: b.Mode, ovUid: b.Uid, ovGid: b.Gid}}
	}
}

// write makes the new files in rekey/ and makes them durable.
func (r *rekeyer) write() error {
	fs := r.fs
	if err := rekeyStep("write links"); err != nil {
		return err
	}
	for _, m := range r.byIno {
		if m.h.bino == "" {
			continue
		}
		src := m.data
		if src == "" {
			src = fs.cpath(m.ent.paths[0])
		}
		if err := os.Link(src, filepath.Join(fs.rekeyPath("links"), m.h.bino)); os.IsExist(err) {
			m.h.bino, m.h.unseen = "", 0 // another file has it
		} else if err != nil {
			return err
		}
	}
	if err := rekeyStep("write meta"); err != nil {
		return err
	}
	if err := r.each(r.writeMeta); err != nil {
		return err
	}
	if err := rekeyStep("write journal"); err != nil {
		return err
	}
	if _, _, err := r.j.writeTo(fs.rekeyPath("journal")); err != nil {
		return err
	}
	if err := rekeyStep("sync"); err != nil {
		return err
	}
	// One call for all, also for the data that a copy has just written.
	fd, err := unix.Open(fs.rekeyPath(""), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Syncfs(fd)
}

func (r *rekeyer) writeMeta(m *newMeta) error {
	h := m.h
	h.bt = m.ent.bt
	if m.ent.is(unix.S_IFDIR) {
		h.flags &^= fListed | fSnap
	}
	ino := m.ent.ino
	p := filepath.Join(r.fs.rekeyPath("meta"), fmt.Sprintf("%03x", ino&0xfff), fmt.Sprintf("%x", ino))
	h.dataCtime = 0 // not of this file
	buf := encodeMeta(r.fs.bs, ino, &h, m.words)
	err := os.WriteFile(p, buf, 0600)
	if os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			return err
		}
		err = os.WriteFile(p, buf, 0600)
	}
	if err == nil && h.flags&fData != 0 {
		err = os.Link(m.data, p+".d")
	}
	return err
}

// commit writes rekey/commit.
func (r *rekeyer) commit() error {
	if err := rekeyStep("commit"); err != nil {
		return err
	}
	fs := r.fs
	p := fs.rekeyPath("commit")
	f, err := os.OpenFile(p+".tmp", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if r.c.Self, err = idOf(p + ".tmp"); err != nil {
		return err
	}
	if r.c.Data, err = idOf(fs.dataDir); err != nil {
		return err
	}
	b, err := json.Marshal(&r.c)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	if err := syncDir(fs.rekeyPath("")); err != nil {
		return err
	}
	return syncDir(fs.cfg.CacheDir)
}
