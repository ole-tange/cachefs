// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// Node is a file or directory of the mounted file system. Everything
// is served from cache/data; see populate.go for how entries get there.
type Node struct {
	fs.Inode
	cfs *FS
}

// Root returns the root node to mount.
func (cfs *FS) Root() fs.InodeEmbedder {
	return &Node{cfs: cfs}
}

var (
	_ = (fs.NodeLookuper)((*Node)(nil))
	_ = (fs.NodeGetattrer)((*Node)(nil))
	_ = (fs.NodeSetattrer)((*Node)(nil))
	_ = (fs.NodeReaddirer)((*Node)(nil))
	_ = (fs.NodeMkdirer)((*Node)(nil))
	_ = (fs.NodeMknoder)((*Node)(nil))
	_ = (fs.NodeCreater)((*Node)(nil))
	_ = (fs.NodeSymlinker)((*Node)(nil))
	_ = (fs.NodeLinker)((*Node)(nil))
	_ = (fs.NodeUnlinker)((*Node)(nil))
	_ = (fs.NodeRmdirer)((*Node)(nil))
	_ = (fs.NodeRenamer)((*Node)(nil))
	_ = (fs.NodeOpener)((*Node)(nil))
	_ = (fs.NodeReadlinker)((*Node)(nil))
	_ = (fs.NodeGetxattrer)((*Node)(nil))
	_ = (fs.NodeSetxattrer)((*Node)(nil))
	_ = (fs.NodeRemovexattrer)((*Node)(nil))
	_ = (fs.NodeListxattrer)((*Node)(nil))
	_ = (fs.NodeStatfser)((*Node)(nil))
	_ = (fs.NodeFsyncer)((*Node)(nil))
)

func (n *Node) rel() string {
	if n.IsRoot() {
		return ""
	}
	return strings.TrimPrefix(n.Path(nil), "/")
}

// ino returns the inode number of the node's entry in cache/data.
func (n *Node) ino() uint64 {
	if n.IsRoot() {
		return n.cfs.rootIno
	}
	return n.StableAttr().Ino
}

func (n *Node) childRel(name string) string { return joinPath(n.rel(), name) }

// statPath lstats a cache entry and fixes the result up.
func (n *Node) statPath(rel string, st *unix.Stat_t) syscall.Errno {
	bt, err := lstatx(n.cfs.cpath(rel), st)
	if err != nil {
		return errnoOf(err)
	}
	n.cfs.fixStat(st, bt)
	return 0
}

func (n *Node) newChild(ctx context.Context, st *unix.Stat_t) *fs.Inode {
	return n.NewInode(ctx, &Node{cfs: n.cfs}, fs.StableAttr{
		Mode: st.Mode & unix.S_IFMT,
		Ino:  st.Ino,
	})
}

func (n *Node) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if n.IsRoot() && name == n.cfs.cfg.CtlName {
		return n.cfs.ctlInode(ctx, n, out), 0
	}
	rel := n.rel()
	if e := n.cfs.lookupEntry(n.ino(), rel, name); e != 0 {
		return nil, e
	}
	var st unix.Stat_t
	if e := n.statPath(joinPath(rel, name), &st); e != 0 {
		return nil, e
	}
	if n.cfs.isAdopted(st.Ino) {
		n.cfs.recheckName(n.ino(), joinPath(rel, name))
		// Also when a listing gave it a new cache file meanwhile.
		if e := n.statPath(joinPath(rel, name), &st); e != 0 {
			return nil, e
		}
	}
	out.Attr.FromStat(toSyscallStat(&st))
	return n.newChild(ctx, &st), 0
}

func (n *Node) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	if h, ok := f.(*fileHandle); ok {
		return h.Getattr(ctx, out)
	}
	var st unix.Stat_t
	if e := n.statPath(n.rel(), &st); e != 0 {
		return e
	}
	out.FromStat(toSyscallStat(&st))
	return 0
}

func callerIDs(ctx context.Context) (uint32, uint32) {
	if c, ok := fuse.FromContext(ctx); ok {
		return c.Uid, c.Gid
	}
	return uint32(os.Geteuid()), uint32(os.Getegid())
}

// setOwnerMode gives a cache entry its owner and mode, directly as
// root, through the override fields of the meta file otherwise.
func (cfs *FS) setOwnerMode(cp string, typ, mode, uid, gid uint32, rdev uint64) {
	mode &= 07777
	if cfs.isRoot {
		unix.Lchown(cp, int(uid), int(gid))
		if typ != unix.S_IFLNK {
			unix.Chmod(cp, mode)
		}
		return
	}
	if typ == unix.S_IFLNK {
		return
	}
	need := uint32(0600)
	if typ == unix.S_IFDIR {
		need = 0700
	}
	unix.Chmod(cp, mode|need)
	ov := int(uid) != os.Geteuid() || int(gid) != os.Getegid() || mode&need != need || typ != unix.S_IFDIR && typ != unix.S_IFREG
	cfs.updateMetaPath(cp, func(h *metaHdr) {
		if ov || h.flags&fOverride != 0 {
			h.flags |= fOverride
			h.ovMode, h.ovUid, h.ovGid, h.ovRdev = typ|mode, uid, gid, rdev
		}
	})
}

// reserve makes sure that operations with the paths and values of rs can be
// recorded. It comes before the cache is changed: after an error the operation
// must fail and change nothing. Caller holds nsMu until record.
func (cfs *FS) reserve(rs ...*Record) syscall.Errno {
	err := cfs.j.Reserve(rs...)
	cfs.space.sawFull(err)
	return errnoOf(err)
}

// record appends the record of an operation that is done in the cache. Caller
// holds nsMu.
func (cfs *FS) record(r *Record) {
	if err := cfs.j.AppendDone(r); err != nil {
		cfs.log.Printf("journal: %v; until it can be written, a change is only in memory (%s): %s", err, r.Op, recNames(r))
	}
}

func (n *Node) Setattr(ctx context.Context, f fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	cfs := n.cfs
	if sz, ok := in.GetSize(); ok {
		var st *fileState
		if h, ok := f.(*fileHandle); ok {
			st = h.st
		} else {
			var e syscall.Errno
			st, e = n.openState()
			if e != 0 {
				return e
			}
			defer cfs.putState(st)
		}
		if e := st.truncate(int64(sz)); e != 0 {
			return e
		}
	}
	mode, mok := in.GetMode()
	uid, uok := in.GetUID()
	gid, gok := in.GetGID()
	mtime, mtok := in.GetMTime()
	atime, atok := in.GetATime()
	if mok || uok || gok || mtok || atok {
		cfs.nsMu.Lock()
		rel := n.rel()
		cp := cfs.cpath(rel)
		var cur unix.Stat_t
		bt, err := lstatx(cp, &cur)
		if err != nil {
			cfs.nsMu.Unlock()
			return errnoOf(err)
		}
		cfs.fixStat(&cur, bt)
		typ := cur.Mode & unix.S_IFMT
		each := &Record{P: rel}
		if e := cfs.reserve(each, each, each); e != 0 {
			cfs.nsMu.Unlock()
			return e
		}
		if mok {
			cur.Mode = typ | mode&07777
			if cfs.isRoot {
				if err := unix.Chmod(cp, mode&07777); err != nil {
					cfs.nsMu.Unlock()
					return errnoOf(err)
				}
			} else {
				cfs.setOwnerMode(cp, typ, mode, cur.Uid, cur.Gid, cur.Rdev)
			}
			cfs.record(&Record{Op: OpChmod, P: rel, Mode: mode & 07777, Ino: regIno(&cur)})
		}
		if uok || gok {
			if uok {
				cur.Uid = uid
			}
			if gok {
				cur.Gid = gid
			}
			if cfs.isRoot {
				if err := unix.Lchown(cp, int(cur.Uid), int(cur.Gid)); err != nil {
					cfs.nsMu.Unlock()
					return errnoOf(err)
				}
			} else {
				cfs.setOwnerMode(cp, typ, cur.Mode, cur.Uid, cur.Gid, cur.Rdev)
			}
			cfs.record(&Record{Op: OpChown, P: rel, Uid: int(cur.Uid), Gid: int(cur.Gid), Ino: regIno(&cur)})
		}
		if mtok || atok {
			r := &Record{Op: OpUtimes, P: rel, AOmit: !atok, MOmit: !mtok, Ino: regIno(&cur)}
			if atok {
				r.Atime = atime.UnixNano()
			}
			if mtok {
				r.Mtime = mtime.UnixNano()
			}
			if err := utimes(cp, r); err != nil {
				cfs.nsMu.Unlock()
				return errnoOf(err)
			}
			cfs.record(r)
		}
		cfs.nsMu.Unlock()
	}
	return n.Getattr(ctx, f, out)
}

// openState loads the file state of this (regular file) node.
func (n *Node) openState() (*fileState, syscall.Errno) {
	return n.openStateAt(n.rel())
}

// openStateAt is openState with a known path: a node that has just
// been created is not attached to the tree yet.
func (n *Node) openStateAt(rel string) (*fileState, syscall.Errno) {
	cfs := n.cfs
	st, err := cfs.getStateHint(n.ino(), func() (int, error) {
		return unix.Open(cfs.cpath(rel), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	}, n.rel)
	if err != nil {
		return nil, errnoOf(err)
	}
	return st, 0
}

func (n *Node) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	st, e := n.openState()
	if e != 0 {
		return nil, 0, e
	}
	if flags&syscall.O_TRUNC != 0 {
		// The old content is thrown away: no need to check it
		// against backing (and the check must not undo the truncate).
		n.cfs.validMu.Lock()
		n.cfs.validated[st.ino] = true
		n.cfs.validMu.Unlock()
		if e := st.truncate(0); e != 0 {
			n.cfs.putState(st)
			return nil, 0, e
		}
	}
	acc := flags & syscall.O_ACCMODE
	ff := uint32(fuse.FOPEN_KEEP_CACHE)
	if n.cfs.validate(st, n.rel()) {
		// The file changed in backing: drop the kernel's copy too.
		ff = 0
		n.NotifyContent(0, 0)
	}
	n.cfs.prefetchParents(n)
	return newHandle(st, acc != syscall.O_RDONLY, flags&syscall.O_APPEND != 0), ff, 0
}

// regIno returns the inode number for journal records about regular
// files and directories (so the flusher can update their backing
// snapshot), else 0.
func regIno(st *unix.Stat_t) uint64 {
	if t := st.Mode & unix.S_IFMT; t == unix.S_IFREG || t == unix.S_IFDIR {
		return st.Ino
	}
	return 0
}

func (n *Node) regIno() uint64 {
	if t := n.StableAttr().Mode & unix.S_IFMT; t == unix.S_IFREG || t == unix.S_IFDIR {
		return n.ino()
	}
	return 0
}

func (n *Node) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	rel := n.rel()
	if e := n.cfs.ensureListedCtx(ctx, n.ino(), rel); e != 0 {
		return nil, e
	}
	if e := n.cfs.validateDir(n, n.ino(), rel); e != 0 {
		return nil, e
	}
	return fs.NewLoopbackDirStream(n.cfs.cpath(rel))
}

var _ = (fs.NodeOpendirHandler)((*Node)(nil))

// OpendirHandle reads the whole listing at open and lets the kernel
// cache it (FOPEN_CACHE_DIR), so repeated directory walks do not come
// to user space. The kernel drops the cache itself when it changes the
// directory; changes it does not see (merges with the backing directory
// after remount) are invalidated with NotifyContent.
func (n *Node) OpendirHandle(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	ds, e := n.Readdir(ctx)
	if e != 0 {
		return nil, 0, e
	}
	defer ds.Close()
	var list []fuse.DirEntry
	for ds.HasNext() {
		de, e := ds.Next()
		if e != 0 {
			return nil, 0, e
		}
		list = append(list, de)
	}
	return fs.NewListDirStream(list), fuse.FOPEN_CACHE_DIR | fuse.FOPEN_KEEP_CACHE, 0
}

func (n *Node) Readlink(ctx context.Context) ([]byte, syscall.Errno) {
	t, err := os.Readlink(n.cfs.cpath(n.rel()))
	if err != nil {
		return nil, errnoOf(err)
	}
	return []byte(t), 0
}

// prepCreate checks a new name and lists the parent directory. The disk must
// have space for it.
func (n *Node) prepCreate(ctx context.Context, name string) syscall.Errno {
	if n.IsRoot() && name == n.cfs.cfg.CtlName {
		return syscall.EPERM
	}
	if e := n.cfs.roomForName(ctx); e != 0 {
		return e
	}
	return n.cfs.ensureListed(n.ino(), n.rel())
}

func (n *Node) entry(ctx context.Context, rel string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	var st unix.Stat_t
	if e := n.statPath(rel, &st); e != 0 {
		return nil, e
	}
	out.Attr.FromStat(toSyscallStat(&st))
	return n.newChild(ctx, &st), 0
}

func (n *Node) Mkdir(ctx context.Context, name string, mode uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if e := n.prepCreate(ctx, name); e != 0 {
		return nil, e
	}
	cfs := n.cfs
	uid, gid := callerIDs(ctx)
	cfs.nsMu.Lock()
	rel := n.childRel(name)
	cp := cfs.cpath(rel)
	r := &Record{Op: OpMkdir, P: rel, Mode: mode & 07777, Uid: int(uid), Gid: int(gid), Pd: n.ino()}
	if e := cfs.reserve(r); e != 0 {
		cfs.nsMu.Unlock()
		return nil, e
	}
	if err := unix.Mkdir(cp, 0700); err != nil {
		cfs.nsMu.Unlock()
		return nil, errnoOf(err)
	}
	cfs.setOwnerMode(cp, unix.S_IFDIR, mode, uid, gid, 0)
	cfs.setListed(rel)
	var dst unix.Stat_t
	unix.Lstat(cp, &dst)
	r.Ino = dst.Ino
	cfs.record(r)
	cfs.nsMu.Unlock()
	return n.entry(ctx, rel, out)
}

func (n *Node) Mknod(ctx context.Context, name string, mode, rdev uint32, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if e := n.prepCreate(ctx, name); e != 0 {
		return nil, e
	}
	cfs := n.cfs
	uid, gid := callerIDs(ctx)
	typ := mode & unix.S_IFMT
	cfs.nsMu.Lock()
	rel := n.childRel(name)
	cp := cfs.cpath(rel)
	r := &Record{Op: OpMknod, P: rel, Mode: mode, Rdev: uint64(rdev), Uid: int(uid), Gid: int(gid), Pd: n.ino()}
	if e := cfs.reserve(r); e != 0 {
		cfs.nsMu.Unlock()
		return nil, e
	}
	err := unix.Mknod(cp, typ|0600, int(rdev))
	if err == unix.EPERM && !cfs.isRoot && typ != unix.S_IFREG {
		var fd int
		fd, err = unix.Open(cp, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
		if err == nil {
			unix.Close(fd)
		}
	}
	if err != nil {
		cfs.nsMu.Unlock()
		return nil, errnoOf(err)
	}
	cfs.setOwnerMode(cp, typ, mode, uid, gid, uint64(rdev))
	if typ == unix.S_IFREG {
		var e syscall.Errno
		if r.Ino, e = cfs.newLocalFile(cp); e != 0 {
			cfs.nsMu.Unlock()
			return nil, e
		}
	}
	cfs.record(r)
	cfs.nsMu.Unlock()
	return n.entry(ctx, rel, out)
}

// newLocalFile writes the meta file of a file created locally: it has
// no data in the backing directory. It returns the file's inode. If the meta
// file cannot be written, it removes the file again.
func (cfs *FS) newLocalFile(cp string) (uint64, syscall.Errno) {
	var s unix.Stat_t
	if err := unix.Lstat(cp, &s); err != nil {
		return 0, errnoOf(err)
	}
	st, err := cfs.getState(s.Ino, func() (int, error) {
		return unix.Open(cp, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		unix.Unlink(cp)
		cfs.entryGone(s.Ino)
		return 0, errnoOf(err)
	}
	st.mu.Lock()
	st.backingSize = 0
	st.gen = 0
	err = st.materializeLocked()
	st.mu.Unlock()
	if err != nil {
		cfs.space.sawFull(err)
		unix.Unlink(cp)
		cfs.entryGone(s.Ino)
	}
	cfs.putState(st)
	return s.Ino, errnoOf(err)
}

func (n *Node) Create(ctx context.Context, name string, flags uint32, mode uint32, out *fuse.EntryOut) (*fs.Inode, fs.FileHandle, uint32, syscall.Errno) {
	if e := n.prepCreate(ctx, name); e != 0 {
		return nil, nil, 0, e
	}
	cfs := n.cfs
	uid, gid := callerIDs(ctx)
	cfs.nsMu.Lock()
	rel := n.childRel(name)
	cp := cfs.cpath(rel)
	r := &Record{Op: OpMknod, P: rel, Mode: unix.S_IFREG | mode&07777, Uid: int(uid), Gid: int(gid), Pd: n.ino()}
	if e := cfs.reserve(r); e != 0 {
		cfs.nsMu.Unlock()
		return nil, nil, 0, e
	}
	fd, err := unix.Open(cp, unix.O_CREAT|unix.O_EXCL|unix.O_RDWR|unix.O_CLOEXEC, 0600)
	if err == unix.EEXIST && flags&syscall.O_EXCL == 0 {
		cfs.nsMu.Unlock()
		// Raced with another create: open the existing file.
		ch, e := n.entry(ctx, rel, out)
		if e != 0 {
			return nil, nil, 0, e
		}
		node := ch.Operations().(*Node)
		st, e := node.openStateAt(rel)
		if e != 0 {
			return nil, nil, 0, e
		}
		if flags&syscall.O_TRUNC != 0 {
			if e := st.truncate(0); e != 0 {
				cfs.putState(st)
				return nil, nil, 0, e
			}
		}
		return ch, newHandle(st, true, false), fuse.FOPEN_KEEP_CACHE, 0
	}
	if err != nil {
		cfs.nsMu.Unlock()
		return nil, nil, 0, errnoOf(err)
	}
	unix.Close(fd)
	cfs.setOwnerMode(cp, unix.S_IFREG, mode, uid, gid, 0)
	var e syscall.Errno
	if r.Ino, e = cfs.newLocalFile(cp); e != 0 {
		cfs.nsMu.Unlock()
		return nil, nil, 0, e
	}
	cfs.record(r)
	cfs.nsMu.Unlock()
	ch, e := n.entry(ctx, rel, out)
	if e != 0 {
		return nil, nil, 0, e
	}
	node := ch.Operations().(*Node)
	st, e := node.openStateAt(rel)
	if e != 0 {
		return nil, nil, 0, e
	}
	return ch, newHandle(st, true, false), fuse.FOPEN_KEEP_CACHE, 0
}

func (n *Node) Symlink(ctx context.Context, target, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if e := n.prepCreate(ctx, name); e != 0 {
		return nil, e
	}
	cfs := n.cfs
	uid, gid := callerIDs(ctx)
	cfs.nsMu.Lock()
	rel := n.childRel(name)
	cp := cfs.cpath(rel)
	r := &Record{Op: OpSymlink, P: rel, Name: target, Uid: int(uid), Gid: int(gid), Pd: n.ino()}
	if e := cfs.reserve(r); e != 0 {
		cfs.nsMu.Unlock()
		return nil, e
	}
	if err := unix.Symlink(target, cp); err != nil {
		cfs.nsMu.Unlock()
		return nil, errnoOf(err)
	}
	cfs.setOwnerMode(cp, unix.S_IFLNK, 0777, uid, gid, 0)
	cfs.record(r)
	cfs.nsMu.Unlock()
	return n.entry(ctx, rel, out)
}

func (n *Node) Link(ctx context.Context, target fs.InodeEmbedder, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	t, ok := target.(*Node)
	if !ok {
		return nil, syscall.EXDEV
	}
	if e := n.prepCreate(ctx, name); e != 0 {
		return nil, e
	}
	cfs := n.cfs
	cfs.nsMu.Lock()
	rel := n.childRel(name)
	trel := t.rel()
	r := &Record{Op: OpLink, P: rel, P2: trel, Ino: t.ino(), Pd: n.ino()}
	if e := cfs.reserve(r); e != 0 {
		cfs.nsMu.Unlock()
		return nil, e
	}
	if err := unix.Link(cfs.cpath(trel), cfs.cpath(rel)); err != nil {
		cfs.nsMu.Unlock()
		return nil, errnoOf(err)
	}
	cfs.record(r)
	cfs.nsMu.Unlock()
	return n.entry(ctx, rel, out)
}

// removed is called after the cache entry with stat st has lost a
// name. If that was its last real name, its meta file goes too.
func (cfs *FS) removed(st *unix.Stat_t, h metaHdr, hasMeta bool) {
	typ := st.Mode & unix.S_IFMT
	if typ == unix.S_IFDIR {
		cfs.entryGone(st.Ino)
		return
	}
	left := int(st.Nlink) - 1
	if typ == unix.S_IFREG && cfs.linkIno(st.Ino) == st.Ino {
		left--
	}
	if hasMeta && h.bino != "" {
		idx := filepath.Join(cfs.linksDir, h.bino)
		var s unix.Stat_t
		if unix.Lstat(idx, &s) == nil && s.Ino == st.Ino {
			left--
			if left <= 0 {
				os.Remove(idx)
			}
		}
	}
	if left <= 0 {
		cfs.entryGone(st.Ino)
	}
}

// noteVictim notes in r what the cache entry at cp, with stat st and meta
// header h, looks like in backing. r removes it there.
func (cfs *FS) noteVictim(r *Record, cp string, st *unix.Stat_t, h metaHdr, hasMeta bool) {
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFLNK:
		r.Name, _ = os.Readlink(cp)
	case unix.S_IFREG:
		r.RSize, r.Mtime = st.Size, unix.TimespecToNsec(st.Mtim)
		if hasMeta {
			// The snapshot of the last upload may only be in memory.
			h, hasMeta = cfs.headerNow(st.Ino, h.bt)
		}
		if hasMeta && h.flags&fSnap != 0 {
			r.RSize, r.RMtime = h.snapSize, h.snapMtime
		}
	}
}

// statMeta stats a cache entry and returns its meta header.
func (cfs *FS) statMeta(cp string, st *unix.Stat_t) (metaHdr, bool, error) {
	bt, err := lstatx(cp, st)
	if err != nil {
		return metaHdr{}, false, err
	}
	h, ok := cfs.metaFor(st.Ino, bt)
	return h, ok, nil
}

// keepBacking opens the backing file of an open file that is about to
// lose its name, so its uncached blocks stay readable.
func (cfs *FS) keepBacking(cp string) {
	var s unix.Stat_t
	if unix.Lstat(cp, &s) != nil || s.Mode&unix.S_IFMT != unix.S_IFREG {
		return
	}
	cfs.statesMu.Lock()
	st := cfs.states[s.Ino]
	if st != nil {
		st.refs++
	}
	cfs.statesMu.Unlock()
	if st == nil {
		return
	}
	st.mu.Lock()
	need := st.backingSize > 0 && !st.removed
	st.mu.Unlock()
	if need {
		// Best effort: if it fails, a later read reports it.
		st.backingFdLog(false)
	}
	cfs.putState(st)
}

func (n *Node) Unlink(ctx context.Context, name string) syscall.Errno {
	cfs := n.cfs
	if e := cfs.ensureListed(n.ino(), n.rel()); e != 0 {
		return e
	}
	cfs.keepBacking(cfs.cpath(n.childRel(name)))
	cfs.nsMu.Lock()
	defer cfs.nsMu.Unlock()
	rel := n.childRel(name)
	cp := cfs.cpath(rel)
	var st unix.Stat_t
	h, hasMeta, err := cfs.statMeta(cp, &st)
	if err != nil {
		return errnoOf(err)
	}
	r := &Record{Op: OpUnlink, P: rel, Ino: regIno(&st), Pd: n.ino()}
	cfs.noteVictim(r, cp, &st, h, hasMeta)
	if e := cfs.reserve(r); e != 0 {
		return e
	}
	if err := unix.Unlink(cp); err != nil {
		return errnoOf(err)
	}
	cfs.record(r)
	cfs.removed(&st, h, hasMeta)
	return 0
}

func (n *Node) Rmdir(ctx context.Context, name string) syscall.Errno {
	cfs := n.cfs
	if e := cfs.ensureListed(n.ino(), n.rel()); e != 0 {
		return e
	}
	rel := n.childRel(name)
	var st unix.Stat_t
	if err := unix.Lstat(cfs.cpath(rel), &st); err != nil {
		return errnoOf(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return syscall.ENOTDIR
	}
	// Emptiness can only be judged on a fully listed directory.
	if e := cfs.ensureListed(st.Ino, rel); e != 0 {
		return e
	}
	cfs.nsMu.Lock()
	defer cfs.nsMu.Unlock()
	rel = n.childRel(name)
	r := &Record{Op: OpRmdir, P: rel, Ino: st.Ino, Pd: n.ino()}
	if e := cfs.reserve(r); e != 0 {
		return e
	}
	if err := unix.Rmdir(cfs.cpath(rel)); err != nil {
		return errnoOf(err)
	}
	cfs.record(r)
	cfs.entryGone(st.Ino)
	return 0
}

func (n *Node) Rename(ctx context.Context, name string, newParent fs.InodeEmbedder, newName string, flags uint32) syscall.Errno {
	cfs := n.cfs
	np, ok := newParent.(*Node)
	if !ok {
		return syscall.EXDEV
	}
	if (n.IsRoot() && name == cfs.cfg.CtlName) || (np.IsRoot() && newName == cfs.cfg.CtlName) {
		return syscall.EPERM
	}
	if e := cfs.ensureListedCtx(ctx, n.ino(), n.rel()); e != 0 {
		return e
	}
	if e := cfs.ensureListedCtx(ctx, np.ino(), np.rel()); e != 0 {
		return e
	}
	// A directory being listed in the background must not move away
	// under the listing.
	if ch := n.GetChild(name); ch != nil && ch.IsDir() {
		if e := cfs.waitListing(ctx, ch.StableAttr().Ino); e != 0 {
			return e
		}
	}
	// A directory that is replaced must be empty, which we can only
	// tell when it is listed.
	var dst unix.Stat_t
	if unix.Lstat(cfs.cpath(np.childRel(newName)), &dst) == nil && dst.Mode&unix.S_IFMT == unix.S_IFDIR {
		if e := cfs.ensureListed(dst.Ino, np.childRel(newName)); e != 0 {
			return e
		}
	}
	cfs.keepBacking(cfs.cpath(np.childRel(newName)))
	cfs.nsMu.Lock()
	defer cfs.nsMu.Unlock()
	src := n.childRel(name)
	dstRel := np.childRel(newName)
	var victim unix.Stat_t
	var vh metaHdr
	var vHasMeta bool
	hasVictim, sameFile := false, false
	if flags&unix.RENAME_EXCHANGE == 0 {
		var err error
		vh, vHasMeta, err = cfs.statMeta(cfs.cpath(dstRel), &victim)
		hasVictim = err == nil
	}
	if hasVictim {
		var s unix.Stat_t
		if unix.Lstat(cfs.cpath(src), &s) == nil && s.Ino == victim.Ino {
			hasVictim, sameFile = false, true
		}
	}
	var srcSt, dstSt unix.Stat_t
	unix.Lstat(cfs.cpath(src), &srcSt)
	dstIsNew := flags&unix.RENAME_EXCHANGE == 0 && errnoOf(unix.Lstat(cfs.cpath(dstRel), &dstSt)) == unix.ENOENT
	r := &Record{Op: OpRename, P: src, P2: dstRel, Flags: flags, Ino: regIno(&srcSt), Pd: n.ino(), P2d: np.ino(), NW: dstIsNew}
	if hasVictim {
		r.RIno = regIno(&victim)
		cfs.noteVictim(r, cfs.cpath(dstRel), &victim, vh, vHasMeta)
	}
	if e := cfs.reserve(r); e != 0 {
		return e
	}
	if err := unix.Renameat2(unix.AT_FDCWD, cfs.cpath(src), unix.AT_FDCWD, cfs.cpath(dstRel), uint(flags)); err != nil {
		return errnoOf(err)
	}
	if sameFile {
		return 0 // two names of one file: rename(2) has done nothing
	}
	cfs.record(r)
	if hasVictim {
		cfs.removed(&victim, vh, vHasMeta)
	}
	return 0
}

func (n *Node) Getxattr(ctx context.Context, attr string, dest []byte) (uint32, syscall.Errno) {
	if isInternalXattr(attr) {
		return 0, syscall.ENODATA
	}
	sz, err := unix.Lgetxattr(n.cfs.cpath(n.rel()), attr, dest)
	return uint32(sz), errnoOf(err)
}

func (n *Node) Listxattr(ctx context.Context, dest []byte) (uint32, syscall.Errno) {
	cp := n.cfs.cpath(n.rel())
	sz, err := unix.Llistxattr(cp, nil)
	if err != nil {
		return 0, errnoOf(err)
	}
	buf := make([]byte, sz+1)
	sz, err = unix.Llistxattr(cp, buf)
	if err != nil {
		return 0, errnoOf(err)
	}
	var res []byte
	for _, name := range strings.Split(string(buf[:sz]), "\x00") {
		if name == "" || isInternalXattr(name) {
			continue
		}
		res = append(res, name...)
		res = append(res, 0)
	}
	if len(dest) == 0 {
		return uint32(len(res)), 0
	}
	if len(dest) < len(res) {
		return uint32(len(res)), syscall.ERANGE
	}
	copy(dest, res)
	return uint32(len(res)), 0
}

func (n *Node) Setxattr(ctx context.Context, attr string, data []byte, flags uint32) syscall.Errno {
	if isInternalXattr(attr) {
		return syscall.EPERM
	}
	cfs := n.cfs
	if e := cfs.roomForName(ctx); e != 0 {
		return e
	}
	cfs.nsMu.Lock()
	defer cfs.nsMu.Unlock()
	rel := n.rel()
	r := &Record{Op: OpSetxattr, P: rel, Name: attr, Val: append([]byte(nil), data...), Ino: n.regIno()}
	if e := cfs.reserve(r); e != 0 {
		return e
	}
	if err := unix.Lsetxattr(cfs.cpath(rel), attr, data, int(flags)); err != nil {
		return errnoOf(err)
	}
	cfs.record(r)
	return 0
}

func (n *Node) Removexattr(ctx context.Context, attr string) syscall.Errno {
	if isInternalXattr(attr) {
		return syscall.EPERM
	}
	cfs := n.cfs
	cfs.nsMu.Lock()
	defer cfs.nsMu.Unlock()
	rel := n.rel()
	r := &Record{Op: OpRmxattr, P: rel, Name: attr, Ino: n.regIno()}
	if e := cfs.reserve(r); e != 0 {
		return e
	}
	if err := unix.Lremovexattr(cfs.cpath(rel), attr); err != nil {
		return errnoOf(err)
	}
	cfs.record(r)
	return 0
}

func (n *Node) Statfs(ctx context.Context, out *fuse.StatfsOut) syscall.Errno {
	cfs := n.cfs
	cfs.statfsMu.Lock()
	defer cfs.statfsMu.Unlock()
	if time.Since(cfs.statfsAt) > 30*time.Second {
		var s unix.Statfs_t
		if err := unix.Statfs(cfs.backing, &s); err != nil {
			return errnoOf(err)
		}
		cfs.statfsLast = s
		cfs.statfsAt = time.Now()
	}
	s := cfs.statfsLast
	out.Blocks = s.Blocks
	out.Bfree = s.Bfree
	out.Bavail = s.Bavail
	out.Files = s.Files
	out.Ffree = s.Ffree
	out.Bsize = uint32(s.Bsize)
	out.NameLen = uint32(s.Namelen)
	out.Frsize = uint32(s.Frsize)
	return 0
}

// Fsync on a directory (or without a handle) makes the journal durable.
func (n *Node) Fsync(ctx context.Context, f fs.FileHandle, flags uint32) syscall.Errno {
	if h, ok := f.(*fileHandle); ok {
		return h.Fsync(ctx, flags)
	}
	return errnoOf(n.cfs.j.Sync())
}
