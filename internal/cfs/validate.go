package cfs

import (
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
