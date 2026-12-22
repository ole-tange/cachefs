// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// After a mount, the backing directory may have been changed by
// someone else. The first time a cached file is opened in a mount, its
// backing file is stat'ed and compared with what it looked like when
// the cached data was right (mtime, ctime, size, inode). If it differs,
// the clean cached blocks are dropped and size and times are taken from
// backing. Files with local changes not yet written are left alone
// (local changes win). Offline mode skips the check.

// validate checks the file once per mount. It returns true if cached
// data was dropped.
func (fs *FS) validate(st *fileState, rel string) bool {
	if fs.cfg.Offline || !fs.backingAwake() {
		// Near-line and asleep: checked at an open while awake.
		return false
	}
	fs.validMu.Lock()
	done := fs.validated[st.ino]
	fs.validated[st.ino] = true
	fs.validMu.Unlock()
	if done {
		return false
	}

	// Local changes, queued or being uploaded, win: nothing to check.
	// Looked at again once the backing path is held, since an upload
	// may have started in between.
	localChanges := func() bool {
		// queued is not kept when the state is dropped from memory.
		if fs.j.HasData(st.ino) {
			return true
		}
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.queued || st.uploading > 0 {
			return true
		}
		for b := int64(0); b < int64(len(st.bitmap))*4; b++ {
			if st.bits(b) == bDirty {
				return true
			}
		}
		return false
	}
	if localChanges() {
		return false
	}

	brel, ok := fs.j.Acquire(rel)
	if !ok {
		return false // created here, not in backing yet
	}
	var b unix.Stat_t
	err := unix.Lstat(fs.bpath(brel), &b)
	fs.j.Release(brel)
	if err != nil {
		fs.log.Printf("check against backing: %v: %s", err, logName(rel))
		return false
	}
	if localChanges() {
		return false
	}
	return fs.compare(st, &b, rel, brel)
}

// compare compares the cached file st, which has no local changes, with
// b, the stat of its backing file at brel, and drops the cached data if
// that has changed. It returns true if it did.
func (fs *FS) compare(st *fileState, b *unix.Stat_t, rel, brel string) bool {
	st.mu.Lock()
	h := st.metaHdr
	var cst unix.Stat_t
	unix.Fstat(st.fd, &cst)
	st.mu.Unlock()
	// We changed it ourselves and the new snapshot is not taken yet.
	fs.snapMu.Lock()
	_, own := fs.snapPend[st.ino]
	own = own || fs.snapBusy[st.ino] > 0
	delete(fs.snapPend, st.ino)
	fs.snapMu.Unlock()
	if own {
		fs.refreshSnap(st.ino, b, brel)
		return false
	}
	fs.adopt(st.ino, &h)
	var changed bool
	var why string
	if h.flags&fSnap != 0 {
		changed = !fs.snapMatches(&h, b, h.snapMount == fs.mountID)
		why = snapDiff(&h, b, h.snapMount == fs.mountID)
		if !changed && h.flags&fData != 0 && (h.backingSize != h.snapSize || cst.Size != h.snapSize) {
			// Without local changes all three are the same.
			changed = true
			why = fmt.Sprintf("the cache is damaged: size %d, %d and %d (data, meta, backing)", cst.Size, h.backingSize, b.Size)
		}
	} else {
		// Older cache entry without a snapshot: compare with the
		// cache copy, which got size and mtime from backing.
		changed = b.Size != cst.Size || unix.TimespecToNsec(b.Mtim) != unix.TimespecToNsec(cst.Mtim)
		why = fmt.Sprintf("no snapshot; size %d/%d, mtime %s/%s (cache/backing)", cst.Size, b.Size,
			fmtNs(unix.TimespecToNsec(cst.Mtim)), fmtNs(unix.TimespecToNsec(b.Mtim)))
	}
	if !changed {
		if h.flags&fSnap != 0 && h.snapMount != fs.mountID {
			// Take the inode number of this mount, for the check on
			// upload.
			fs.refreshSnap(st.ino, b, brel)
			if h.bino == "" && b.Nlink > 1 {
				// Its index entry was taken by another file, which
				// has its old inode number in a restored backing.
				fs.reindex(st.ino, fmt.Sprintf("/proc/self/fd/%d", st.fd), b, fs.bpath(brel))
			}
		}
		return false
	}
	fs.log.Printf("changed in backing since it was cached (%s): dropping cached data: %s", why, logName(rel))
	fs.changedWhileHeld(st.ino, rel)
	st.invalidate(b)
	fs.takeMode(st.ino, rel, b)
	if h.bino != "" || b.Nlink > 1 {
		// It may be another file now: other names belong to it.
		fs.reindex(st.ino, fmt.Sprintf("/proc/self/fd/%d", st.fd), b, fs.bpath(brel))
	}
	return true
}

// takeMode gives cache entry rel (inode ino) the mode and owner of its
// backing file or directory b, unless a change of ours is pending. It
// reports whether they were others.
func (fs *FS) takeMode(ino uint64, rel string, b *unix.Stat_t) bool {
	fs.nsMu.Lock()
	defer fs.nsMu.Unlock()
	var st unix.Stat_t
	bt, err := lstatx(fs.cpath(rel), &st)
	if err != nil || st.Ino != ino || fs.j.HasIno(ino) {
		return false
	}
	fs.fixStat(&st, bt)
	if st.Mode == b.Mode && st.Uid == b.Uid && st.Gid == b.Gid {
		return false
	}
	// A change of ours may have reached backing after b was taken. No new
	// one can come while we hold nsMu.
	var now unix.Stat_t
	brel, ok := fs.j.ToBacking(rel)
	if !ok || unix.Lstat(fs.bpath(brel), &now) != nil ||
		now.Mode&unix.S_IFMT != st.Mode&unix.S_IFMT ||
		st.Mode == now.Mode && st.Uid == now.Uid && st.Gid == now.Gid {
		return false
	}
	fs.setOwnerMode(fs.cpath(rel), now.Mode&unix.S_IFMT, now.Mode, now.Uid, now.Gid, now.Rdev)
	return true
}

// invalidate drops the clean cached data and takes size and times from
// the backing file stat b.
func (st *fileState) invalidate(b *unix.Stat_t) {
	fs := st.fs
	st.mu.Lock()
	defer st.mu.Unlock()
	var clean []int64
	for blk := int64(0); blk < int64(len(st.bitmap))*4; blk++ {
		if st.bits(blk) == bClean {
			st.setBits(blk, bNone)
			clean = append(clean, blk)
		}
	}
	st.evictGen++
	st.invalGen = st.evictGen
	st.backingSize = b.Size
	fs.setSnap(&st.metaHdr, b)
	st.flags |= fBlocks
	st.stBlocks = b.Blocks
	st.metaDirty = true
	// The meta file must say "not cached" before the data changes.
	if err := st.persistLocked(true); err != nil {
		fs.log.Printf("invalidate ino %d: %v", st.ino, err)
	}
	for _, blk := range clean {
		unix.Fallocate(st.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, blk*fs.bs, fs.bs)
	}
	unix.Ftruncate(st.fd, b.Size)
	futimens(st.fd, []unix.Timespec{b.Atim, b.Mtim})
	fs.lru.removeIno(st.ino)
}

// validateDir is called at the first readdir of a directory in a
// mount, when it is listed. If that was done just now, or the backing
// directory is unchanged since (mtime, ctime, size, inode), nothing
// happens.
// Otherwise the cache is merged with backing: names that appeared in
// backing get placeholders, names that disappeared are removed from
// the cache. Pending local changes are respected in both directions.
// dirValidated reports whether directory ino was checked in this mount.
func (fs *FS) dirValidated(ino uint64) bool {
	if fs.cfg.Offline {
		return true
	}
	fs.validMu.Lock()
	defer fs.validMu.Unlock()
	return fs.validated[ino]
}

func (fs *FS) validateDir(n *Node, ino uint64, rel string) syscall.Errno {
	if fs.cfg.Offline || !fs.backingAwake() {
		return 0
	}
	fs.validMu.Lock()
	done := fs.validated[ino]
	fs.validated[ino] = true
	fs.validMu.Unlock()
	if done {
		return 0
	}
	var cst unix.Stat_t
	bt, err := lstatx(fs.cpath(rel), &cst)
	if err != nil {
		return errnoOf(err)
	}
	h, ok := fs.metaFor(cst.Ino, bt)
	if !ok || h.flags&fListed == 0 {
		return 0
	}
	if h.flags&fSnap != 0 {
		brel, ok := fs.j.Acquire(rel)
		var b unix.Stat_t
		var err error
		if ok {
			err = unix.Lstat(fs.bpath(brel), &b)
			fs.j.Release(brel)
		}
		if !ok {
			return 0 // created here
		}
		if err == nil && fs.snapMatches(&h, &b, h.snapMount == fs.mountID) {
			if h.snapMount != fs.mountID {
				fs.refreshSnap(cst.Ino, &b, brel)
			}
			return 0
		}
	}
	return fs.mergeDir(n, ino, rel)
}

func (fs *FS) mergeDir(n *Node, ino uint64, rel string) syscall.Errno {
	fs.dirMerges.Add(1)
	l := fs.dirLock(ino)
	l.Lock()
	defer l.Unlock()
	brel, ok := fs.j.Acquire(rel)
	if !ok {
		return 0
	}
	defer fs.j.Release(brel)
	d, err := os.Open(fs.bpath(brel))
	if err != nil {
		fs.log.Printf("check directory against backing: %v: %s", err, logName(rel))
		return 0
	}
	bnames, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		fs.log.Printf("check directory against backing: %v: %s", err, logName(rel))
		return 0
	}
	inBacking := make(map[string]bool, len(bnames))
	for _, name := range bnames {
		inBacking[name] = true
	}
	times, terr := saveTimes(fs.cpath(rel))
	var added, removed []string
	swapped := fs.checkNames(rel, brel, bnames)

	fs.nsMu.Lock()
	// New in backing: unless a pending local change removes or
	// renames it, it gets a placeholder.
	for _, name := range bnames {
		if rel == "" && name == fs.cfg.CtlName {
			continue
		}
		var st unix.Stat_t
		if unix.Lstat(fs.cpath(joinPath(rel, name)), &st) == nil {
			continue
		}
		if p, ok := fs.j.Survives(joinPath(brel, name)); !ok || p != joinPath(rel, name) {
			continue
		}
		if e := fs.placeholder(rel, brel, name); e == 0 {
			added = append(added, name)
		}
	}
	// Gone from backing: unless it was created or moved here locally.
	cd, err := os.Open(fs.cpath(rel))
	var cnames []string
	if err == nil {
		cnames, _ = cd.Readdirnames(-1)
		cd.Close()
	}
	for _, name := range cnames {
		if inBacking[name] {
			continue
		}
		crel := joinPath(rel, name)
		b, ok := fs.j.ToBacking(crel)
		if !ok {
			continue // created locally, not flushed yet
		}
		if b != joinPath(brel, name) {
			if _, err := os.Lstat(fs.bpath(b)); err == nil {
				continue // moved here locally
			}
		}
		if fs.dropEntry(crel) {
			removed = append(removed, name)
		}
	}
	fs.nsMu.Unlock()

	if terr == nil {
		restoreTimes(fs.cpath(rel), times)
	}
	var bst unix.Stat_t
	berr := unix.Lstat(fs.bpath(brel), &bst)
	fs.updateMetaPath(fs.cpath(rel), func(h *metaHdr) {
		h.flags |= fListed
		if berr == nil {
			fs.setSnap(h, &bst)
		}
	})
	moded := berr == nil && fs.takeMode(ino, rel, &bst)
	if len(added)+len(removed) > 0 {
		fs.log.Printf("directory changed in backing since it was cached: %d new, %d gone: %s", len(added), len(removed), logName(rel))
	}
	if (moded || len(added)+len(removed)+len(swapped) > 0) && n != nil {
		// Drop the kernel's cached listing (FOPEN_CACHE_DIR). This
		// runs at opendir, where the kernel holds no directory lock.
		n.NotifyContent(0, 0)
	}
	if stale := append(removed, swapped...); len(stale) > 0 && n != nil {
		// Not from inside the readdir request: the kernel may hold
		// the directory lock.
		go func() {
			for _, name := range stale {
				n.NotifyEntry(name)
			}
		}()
	}
	return 0
}

// dropEntry removes a cache entry (and everything below it) that no
// longer exists in backing, unless it holds local changes that are not
// written yet. Caller holds nsMu.
func (fs *FS) dropEntry(crel string) bool {
	cp := fs.cpath(crel)
	if fs.hasDirty(cp) {
		fs.log.Printf("gone from backing but has local changes: kept: %s", logName(crel))
		return false
	}
	if fs.j.MakesBelow(crel) {
		fs.log.Printf("gone from backing but has new entries: kept: %s", logName(crel))
		return false
	}
	var gone []unix.Stat_t
	filepath.Walk(cp, func(p string, fi os.FileInfo, err error) error {
		var s unix.Stat_t
		if err == nil && unix.Lstat(p, &s) == nil {
			gone = append(gone, s)
		}
		return nil
	})
	if err := os.RemoveAll(cp); err != nil {
		fs.log.Printf("remove from cache: %v: %s", err, logName(crel))
		return false
	}
	for i := range gone {
		s := &gone[i]
		if s.Mode&unix.S_IFMT == unix.S_IFDIR {
			fs.entryGone(s.Ino)
			continue
		}
		var h metaHdr
		var ok bool
		if m, _, err := fs.readMetaFile(s.Ino); err == nil {
			h, ok = *m, true
		}
		fs.removed(s, h, ok)
	}
	return true
}

// hasDirty tells whether a cache entry or anything below it has data
// not yet written to backing.
func (fs *FS) hasDirty(cp string) bool {
	dirty := false
	filepath.Walk(cp, func(p string, fi os.FileInfo, err error) error {
		if err != nil || dirty || !fi.Mode().IsRegular() {
			return nil
		}
		var s unix.Stat_t
		if unix.Lstat(p, &s) != nil {
			return nil
		}
		dirty = fs.inoDirty(s.Ino)
		return nil
	})
	return dirty
}

// inoDirty tells whether cache file ino has data not yet written to
// backing.
func (fs *FS) inoDirty(ino uint64) bool {
	fs.statesMu.Lock()
	st := fs.states[ino]
	fs.statesMu.Unlock()
	if st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		for b := int64(0); b < int64(len(st.bitmap))*4; b++ {
			if st.bits(b) == bDirty {
				return true
			}
		}
		return st.queued || st.uploading > 0
	}
	if h, bm, err := fs.readMetaFile(ino); err == nil && h.flags&fData != 0 {
		for _, by := range bm {
			for k := 0; k < 4; k++ {
				if int(by>>(k*2))&3 == bDirty {
					return true
				}
			}
		}
	}
	return false
}

func fmtNs(ns int64) string { return time.Unix(0, ns).Format("2006-01-02T15:04:05.000000000") }

// snapDiff says which parts of the snapshot differ from b, for the log.
func snapDiff(h *metaHdr, b *unix.Stat_t, cmpIno bool) string {
	var d []string
	if m := unix.TimespecToNsec(b.Mtim); h.snapMtime != m {
		d = append(d, "mtime "+fmtNs(h.snapMtime)+" -> "+fmtNs(m))
	}
	if c := unix.TimespecToNsec(b.Ctim); h.snapCtime != c {
		d = append(d, "ctime "+fmtNs(h.snapCtime)+" -> "+fmtNs(c))
	}
	if h.snapSize != b.Size {
		d = append(d, fmt.Sprintf("size %d -> %d", h.snapSize, b.Size))
	}
	if cmpIno && h.snapIno != b.Ino {
		d = append(d, fmt.Sprintf("inode %d -> %d", h.snapIno, b.Ino))
	}
	return strings.Join(d, ", ")
}
