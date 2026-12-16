package cfs

import (
	"os"
	"path/filepath"
	"syscall"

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
	if fs.cfg.Offline {
		return false
	}
	fs.validMu.Lock()
	done := fs.validated[st.ino]
	fs.validated[st.ino] = true
	fs.validMu.Unlock()
	if done {
		return false
	}

	st.mu.Lock()
	h := st.metaHdr
	dirty := st.queued
	for b := int64(0); !dirty && b < int64(len(st.bitmap))*4; b++ {
		dirty = st.bits(b) == bDirty
	}
	var cst unix.Stat_t
	unix.Fstat(st.fd, &cst)
	st.mu.Unlock()
	if dirty {
		return false
	}

	fs.bLock.RLock()
	fs.nsMu.Lock()
	brel, ok := fs.j.ToBacking(rel)
	fs.nsMu.Unlock()
	if !ok {
		fs.bLock.RUnlock()
		return false // created here, not in backing yet
	}
	var b unix.Stat_t
	err := unix.Lstat(fs.bpath(brel), &b)
	fs.bLock.RUnlock()
	if err != nil {
		fs.log.Printf("check %q against backing: %v", rel, err)
		return false
	}
	var changed bool
	if h.flags&fSnap != 0 {
		changed = !h.snapMatches(&b)
	} else {
		// Older cache entry without a snapshot: compare with the
		// cache copy, which got size and mtime from backing.
		changed = b.Size != cst.Size || unix.TimespecToNsec(b.Mtim) != unix.TimespecToNsec(cst.Mtim)
	}
	if !changed {
		return false
	}
	fs.log.Printf("%q changed in backing since it was cached: dropping cached data", rel)
	st.invalidate(&b)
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
	st.backingSize = b.Size
	st.setSnap(b)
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
// mount. If the directory is listed and the backing directory is
// unchanged since (mtime, ctime, size, inode), nothing happens.
// Otherwise the cache is merged with backing: names that appeared in
// backing get placeholders, names that disappeared are removed from
// the cache. Pending local changes are respected in both directions.
func (fs *FS) validateDir(n *Node, ino uint64, rel string) syscall.Errno {
	if fs.cfg.Offline {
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
		// Not listed: the first listing fetches everything anyway.
		return 0
	}
	if h.flags&fSnap != 0 {
		fs.bLock.RLock()
		brel, ok := fs.j.ToBacking(rel)
		var b unix.Stat_t
		var err error
		if ok {
			err = unix.Lstat(fs.bpath(brel), &b)
		}
		fs.bLock.RUnlock()
		if !ok {
			return 0 // created here
		}
		if err == nil && h.snapMatches(&b) {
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
	fs.bLock.RLock()
	defer fs.bLock.RUnlock()
	brel, ok := fs.j.ToBacking(rel)
	if !ok {
		return 0
	}
	d, err := os.Open(fs.bpath(brel))
	if err != nil {
		fs.log.Printf("check directory %q against backing: %v", rel, err)
		return 0
	}
	bnames, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		fs.log.Printf("check directory %q against backing: %v", rel, err)
		return 0
	}
	inBacking := make(map[string]bool, len(bnames))
	for _, name := range bnames {
		inBacking[name] = true
	}
	times, terr := saveTimes(fs.cpath(rel))
	var added, removed []string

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
		if p, ok := fs.j.Survives(joinPath(brel, name)); !ok || p != joinPath(brel, name) {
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
			h.setSnap(&bst)
		}
	})
	if len(added)+len(removed) > 0 {
		fs.log.Printf("%q changed in backing since it was cached: %d new, %d gone", rel, len(added), len(removed))
	}
	if len(added)+len(removed) > 0 && n != nil {
		// Drop the kernel's cached listing (FOPEN_CACHE_DIR). This
		// runs at opendir, where the kernel holds no directory lock.
		n.NotifyContent(0, 0)
	}
	if len(removed) > 0 && n != nil {
		// Not from inside the readdir request: the kernel may hold
		// the directory lock.
		go func() {
			for _, name := range removed {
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
		fs.log.Printf("%q is gone from backing but has local changes: kept", crel)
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
		fs.log.Printf("remove %q from cache: %v", crel, err)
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
		fs.statesMu.Lock()
		st := fs.states[s.Ino]
		fs.statesMu.Unlock()
		if st != nil {
			st.mu.Lock()
			for b := int64(0); b < int64(len(st.bitmap))*4 && !dirty; b++ {
				dirty = st.bits(b) == bDirty
			}
			dirty = dirty || st.queued
			st.mu.Unlock()
			return nil
		}
		if h, bm, err := fs.readMetaFile(s.Ino); err == nil && h.flags&fData != 0 {
			for _, by := range bm {
				for k := 0; k < 4; k++ {
					if int(by>>(k*2))&3 == bDirty {
						dirty = true
					}
				}
			}
		}
		return nil
	})
	return dirty
}
