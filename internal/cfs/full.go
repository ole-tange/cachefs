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
// are not shown. All directories are shown, also those without full files: to
// find out would take a walk of all that is below them. Only what the cache
// knows is looked at, never BACKING.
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
	cfs := d.cfs
	ds, e := fs.NewLoopbackDirStream(cfs.cpath(d.rel))
	if e != 0 {
		return nil, e
	}
	defer ds.Close()
	var es []fuse.DirEntry
	for ds.HasNext() {
		if ctx.Err() != nil {
			return nil, syscall.EINTR
		}
		de, e := ds.Next()
		if e != 0 {
			return nil, e
		}
		if de.Name == "." || de.Name == ".." {
			continue
		}
		rel := joinPath(d.rel, de.Name)
		typ := de.Mode & unix.S_IFMT
		var st unix.Stat_t
		if typ == 0 { // a file system that does not tell
			if unix.Lstat(cfs.cpath(rel), &st) != nil {
				continue
			}
			typ, de.Ino = st.Mode&unix.S_IFMT, st.Ino
		}
		switch typ {
		case unix.S_IFDIR:
			es = append(es, fuse.DirEntry{Name: de.Name, Mode: syscall.S_IFDIR, Ino: fullDirIno(rel)})
		case unix.S_IFREG:
			if !cfs.lru.has(de.Ino) {
				continue // nothing of it is cached
			}
			if full, err := cfs.fullStat(rel, &st); err == nil && full {
				es = append(es, fuse.DirEntry{Name: de.Name, Mode: syscall.S_IFREG, Ino: fullIno(st.Ino)})
			}
		}
	}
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
