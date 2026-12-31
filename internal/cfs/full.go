// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"fmt"
	"hash/fnv"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// The control directory "full" shows the files that are completely in the
// cache, under the names they have in the mount. Nothing of it is stored:
// what is full is seen from the words of each file when it is asked for, so
// it cannot be wrong after a rename, an eviction or a crash.
//
// A file is full if at least one block of it is cached, and none would have
// to be fetched. So files without cached data (empty ones, or only a hole)
// are not shown. A directory is listed if there is a full file somewhere
// below it; looking up a directory by name does not check that. Only what
// the cache knows is looked at, never BACKING.
//
// The files can be read, but nothing can be changed here. They are the same
// cache files as in the mount, so a block that is evicted after the file was
// listed is fetched again.

// fullWords reports whether a file of the given size with these words is
// full. Blocks from backingSize on that are not cached are zeros.
func (cfs *FS) fullWords(words []uint32, size, backingSize int64) bool {
	n := cfs.numBlocks(size)
	fetched := cfs.numBlocks(min(size, backingSize))
	some := false
	for b := range n {
		w := wordAt(words, b)
		if impossible(w) || !isCached(w) && b < fetched {
			return false
		}
		some = some || isCached(w)
	}
	return some
}

// isFull reports whether the regular file in data/ with this stat is full.
func (cfs *FS) isFull(s *unix.Stat_t, bt btime) bool {
	cfs.statesMu.Lock()
	st := cfs.states[s.Ino]
	cfs.statesMu.Unlock()
	if st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		return !st.removed && st.hasData() && cfs.fullWords(st.words, s.Size, st.backingSize)
	}
	h, words, err := cfs.readMetaFile(s.Ino)
	return err == nil && h.bt == bt && h.flags&fData != 0 && !h.torn &&
		cfs.fullWords(words, s.Size, h.backingSize) && cfs.linkIno(s.Ino) == s.Ino
}

// fullStat stats the entry rel of data/ and reports whether it is a full
// file. st is as in the mount.
func (cfs *FS) fullStat(rel string, st *unix.Stat_t) (full bool, err error) {
	bt, err := lstatx(cfs.cpath(rel), st)
	if err != nil {
		return false, err
	}
	full = st.Mode&unix.S_IFMT == unix.S_IFREG && cfs.isFull(st, bt)
	cfs.fixStat(st, bt)
	return full, nil
}

// has reports whether there is cached data of file ino.
func (l *lru) has(ino uint64) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.byIno[ino]) > 0
}

// fullDirs remembers which directories have a full file below them. To find
// out can take a walk of all of data/, and find asks again at each level. It
// is kept for ten times as long as the walk took: where that is noticeable
// the answer can be a bit old, elsewhere it is not.
type fullDirs struct {
	mu    sync.Mutex
	until time.Time
	m     map[uint64]bool // by inode in data/
}

func (d *fullDirs) get(ino uint64) (full, known bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil || time.Now().After(d.until) {
		d.m = nil
		return false, false
	}
	full, known = d.m[ino]
	return full, known
}

func (d *fullDirs) add(m map[uint64]bool, took time.Duration) {
	now := time.Now()
	until := now.Add(min(10*took, time.Minute))
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.m == nil || now.After(d.until) {
		d.m, d.until = m, until
		return
	}
	// The older answers may not live longer than they should.
	if until.Before(d.until) {
		d.until = until
	}
	for ino, full := range m {
		d.m[ino] = full
	}
}

// fullEntries calls fn for each full file and each directory in directory
// rel of data/, until fn returns false. Directories come last.
func (cfs *FS) fullEntries(ctx context.Context, rel string, fn func(name string, ino uint64, dir bool) bool) syscall.Errno {
	ds, e := fs.NewLoopbackDirStream(cfs.cpath(rel))
	if e != 0 {
		return e
	}
	defer ds.Close()
	var dirs []fuse.DirEntry
	for ds.HasNext() {
		if ctx.Err() != nil {
			return syscall.EINTR
		}
		de, e := ds.Next()
		if e != 0 {
			return e
		}
		if de.Name == "." || de.Name == ".." {
			continue
		}
		typ := de.Mode & unix.S_IFMT
		var st unix.Stat_t
		if typ == 0 { // a file system that does not tell
			if unix.Lstat(cfs.cpath(joinPath(rel, de.Name)), &st) != nil {
				continue
			}
			typ, de.Ino = st.Mode&unix.S_IFMT, st.Ino
		}
		switch typ {
		case unix.S_IFDIR:
			dirs = append(dirs, de)
		case unix.S_IFREG:
			if !cfs.lru.has(de.Ino) {
				continue
			}
			if full, err := cfs.fullStat(joinPath(rel, de.Name), &st); err == nil && full && !fn(de.Name, st.Ino, false) {
				return 0
			}
		}
	}
	for _, de := range dirs {
		if !fn(de.Name, de.Ino, true) {
			return 0
		}
	}
	return 0
}

// anyFull reports whether there is a full file below directory rel (inode
// ino). seen gets the answers for the directories it looked at.
func (cfs *FS) anyFull(ctx context.Context, rel string, ino uint64, seen map[uint64]bool) (bool, syscall.Errno) {
	if full, known := cfs.fullDirs.get(ino); known {
		return full, 0
	}
	found := false
	var sub syscall.Errno
	e := cfs.fullEntries(ctx, rel, func(name string, ino uint64, dir bool) bool {
		if dir {
			found, sub = cfs.anyFull(ctx, joinPath(rel, name), ino, seen)
		} else {
			found = true
		}
		return !found && sub == 0
	})
	if e == 0 {
		e = sub
	}
	if e == syscall.EINTR {
		return false, e
	}
	// Any other error: it is removed now, or cannot be read.
	seen[ino] = found
	return found, 0
}

// fullIno is the inode number that entry ino of data/ has in "full". Tools
// must not take the two for the same file, as one can be read only.
func fullIno(ino uint64) uint64 { return ino | 3<<62 }

// go-fuse takes nodes with the same StableAttr for the same node. Those here
// must never be a node of the mount, whatever numbers data/ has.
const (
	fullFileGen = 1
	fullDirGen  = 2
)

// fullDir is a directory in "full". There is one node for each path: when a
// directory is renamed, its new name gets another node.
type fullDir struct {
	fs.Inode
	cfs *FS
	rel string
}

// fullFile is a full file in "full".
type fullFile struct {
	fs.Inode
	cfs *FS
	ino uint64                 // in data/
	rel atomic.Pointer[string] // the name it was looked up by last
}

var (
	_ = (fs.NodeLookuper)((*fullDir)(nil))
	_ = (fs.NodeReaddirer)((*fullDir)(nil))
	_ = (fs.NodeGetattrer)((*fullDir)(nil))
	_ = (fs.NodeUnlinker)((*fullDir)(nil))
	_ = (fs.NodeRmdirer)((*fullDir)(nil))
	_ = (fs.NodeOpener)((*fullFile)(nil))
	_ = (fs.NodeGetattrer)((*fullFile)(nil))
)

func fullDirIno(rel string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(rel))
	return fullIno(h.Sum64())
}

// fullAttr changes the attributes of an entry to those it has in "full":
// who may read it is the same, nobody may write.
func fullAttr(a *fuse.Attr, ino uint64) {
	a.Ino = ino
	a.Mode &^= 0222
	if a.Mode&syscall.S_IFMT == syscall.S_IFDIR {
		a.Nlink = 1 // the number of subdirectories is not known
	}
}

// fullDirInode returns the node of the directory rel in "full".
func (cfs *FS) fullDirInode(ctx context.Context, parent *fs.Inode, rel string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	// What is in "full" changes without the kernel knowing.
	out.SetEntryTimeout(ctlAttrTimeout)
	out.SetAttrTimeout(ctlAttrTimeout)
	var st unix.Stat_t
	if _, err := cfs.fullStat(rel, &st); err != nil {
		return nil, errnoOf(err)
	}
	ino := fullDirIno(rel)
	out.Attr.FromStat(toSyscallStat(&st))
	fullAttr(&out.Attr, ino)
	return parent.NewInode(ctx, &fullDir{cfs: cfs, rel: rel}, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: ino, Gen: fullDirGen}), 0
}

func (d *fullDir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	// Also if it fails: go-fuse would let the kernel keep that for --ttl.
	out.SetEntryTimeout(ctlAttrTimeout)
	out.SetAttrTimeout(ctlAttrTimeout)
	rel := joinPath(d.rel, name)
	var st unix.Stat_t
	full, err := d.cfs.fullStat(rel, &st)
	switch {
	case err != nil:
		return nil, errnoOf(err)
	case st.Mode&unix.S_IFMT == unix.S_IFDIR:
		return d.cfs.fullDirInode(ctx, &d.Inode, rel, out)
	case !full:
		return nil, syscall.ENOENT
	}
	ino := fullIno(st.Ino)
	out.Attr.FromStat(toSyscallStat(&st))
	fullAttr(&out.Attr, ino)
	n := &fullFile{cfs: d.cfs, ino: st.Ino}
	n.rel.Store(&rel)
	ch := d.NewInode(ctx, n, fs.StableAttr{Mode: syscall.S_IFREG, Ino: ino, Gen: fullFileGen})
	if old, ok := ch.Operations().(*fullFile); ok {
		old.rel.Store(&rel)
	}
	return ch, 0
}

func (d *fullDir) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	start := time.Now()
	seen := map[uint64]bool{}
	var es []fuse.DirEntry
	var sub syscall.Errno
	e := d.cfs.fullEntries(ctx, d.rel, func(name string, ino uint64, dir bool) bool {
		if !dir {
			es = append(es, fuse.DirEntry{Name: name, Mode: syscall.S_IFREG, Ino: fullIno(ino)})
			return true
		}
		rel := joinPath(d.rel, name)
		var full bool
		if full, sub = d.cfs.anyFull(ctx, rel, ino, seen); full {
			es = append(es, fuse.DirEntry{Name: name, Mode: syscall.S_IFDIR, Ino: fullDirIno(rel)})
		}
		return sub == 0
	})
	if e == 0 {
		e = sub
	}
	if e != 0 {
		return nil, e
	}
	d.cfs.fullDirs.add(seen, time.Since(start))
	return fs.NewListDirStream(es), 0
}

func (d *fullDir) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	var st unix.Stat_t
	if _, err := d.cfs.fullStat(d.rel, &st); err != nil {
		return errnoOf(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return syscall.ESTALE
	}
	out.FromStat(toSyscallStat(&st))
	fullAttr(&out.Attr, fullDirIno(d.rel))
	out.SetTimeout(ctlAttrTimeout)
	return 0
}

// go-fuse lets rm succeed, and does nothing, if these are missing.
func (d *fullDir) Unlink(ctx context.Context, name string) syscall.Errno { return syscall.EPERM }
func (d *fullDir) Rmdir(ctx context.Context, name string) syscall.Errno  { return syscall.EPERM }

func (n *fullFile) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if h, ok := f.(*fileHandle); ok {
		if e := h.Getattr(ctx, out); e != 0 {
			return e
		}
	} else {
		var st unix.Stat_t
		if _, err := n.cfs.fullStat(*n.rel.Load(), &st); err != nil {
			return errnoOf(err)
		}
		if st.Ino != n.ino {
			return syscall.ESTALE
		}
		out.FromStat(toSyscallStat(&st))
	}
	fullAttr(&out.Attr, fullIno(n.ino))
	out.SetTimeout(ctlAttrTimeout)
	return 0
}

func (n *fullFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY || flags&syscall.O_TRUNC != 0 {
		return nil, 0, syscall.EACCES
	}
	cfs := n.cfs
	rel := func() string { return *n.rel.Load() }
	st, err := cfs.getStateHint(n.ino, func() (int, error) {
		return unix.Open(cfs.cpath(rel()), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}, rel)
	if err != nil {
		return nil, 0, errnoOf(err)
	}
	// As for an open in the mount: the first one looks for changes in
	// backing. The kernel does not see that this is the same file as the
	// one in the mount, so it may not keep what it read earlier.
	if cfs.validate(st, rel()) {
		n.NotifyContent(0, 0) // the size it has just been told is wrong
	}
	return newHandle(st, false, false), 0, 0
}

// ListFull calls fn, in order, with the names of the full files of a cache
// that is not mounted. It changes nothing.
func ListFull(ctx context.Context, cacheDir string, fn func(name string)) error {
	c, err := NewFsck(FsckConfig{CacheDir: cacheDir, Jobs: 8, Found: func(*Finding) {}})
	if err != nil {
		return err
	}
	defer c.Close()
	c.checkState(ctx)
	switch {
	case c.unchecked != "":
		return fmt.Errorf("%s: mount the cache first", c.unchecked)
	case c.moved != "":
		// The meta files have the inode numbers of the old place.
		return fmt.Errorf("the cache was moved, copied or restored (%s): mount it first, that finds the files again", c.moved)
	}
	var mu sync.Mutex
	var names []string
	var failed error
	c.walk(ctx, c.fs.dataDir, func(rel string, st *unix.Stat_t, bt btime) {
		if st.Mode&unix.S_IFMT == unix.S_IFREG && st.Size > 0 && c.fs.isFull(st, bt) {
			mu.Lock()
			defer mu.Unlock()
			names = append(names, rel)
		}
	}, func(p string, err error) {
		mu.Lock()
		defer mu.Unlock()
		if failed == nil {
			failed = fmt.Errorf("not all could be read: %s: %w", logName(p), err)
		}
	})
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slices.Sort(names)
	for _, name := range names {
		fn(name)
	}
	return failed
}
