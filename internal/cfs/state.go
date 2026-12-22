// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Block states, 2 bits per block in the bitmap.
const (
	bNone  = 0 // 00: not cached
	bClean = 1 // 01: cached, identical to backing
	bResv  = 2 // 10: reserved
	bDirty = 3 // 11: cached and modified, not yet written to backing
)

// fileState is the in-memory state of one cached regular file (one
// inode in cache/data). Its metaHdr is authoritative while loaded.
type fileState struct {
	fs  *FS
	ino uint64

	mu   sync.Mutex
	refs int // guarded by fs.statesMu
	// lingering: no references, kept until the checkpointer has
	// written its meta file. Guarded by fs.statesMu.
	lingering bool

	fd     int  // O_RDWR fd of the cache data file
	bfd    int  // O_RDONLY fd of the backing file, -1 if not open
	bfdSeq bool // FADV_SEQUENTIAL given on bfd

	metaHdr
	bitmap []byte

	metaDirty bool // in-memory meta is newer than the meta file
	dataDirty bool // data written since last fdatasync
	queued    bool // a data record for this file is pending in the journal
	uploading int  // uploads of this file running right now
	truncGen  uint64
	// evictGen counts evictions in the file; evictedAt holds, per
	// LRU extent, the evictGen of its last eviction, and invalGen the
	// evictGen when all cached data was dropped. A read checks them
	// for the range it read.
	evictGen  uint64
	evictedAt map[int64]uint64
	invalGen  uint64
	blockVer  map[int64]uint64
	fetching  map[int64]chan struct{}
	removed   bool          // the file is gone, meta deleted
	gonePend  bool          // file lost its last name while open
	hint      func() string // path of the file from the FUSE tree

	streams *streamTable // sequential readers; guarded by fs.pf.mu
	opens   atomic.Int32 // open file handles
}

func (st *fileState) hasData() bool { return st.flags&fData != 0 }

// rel returns the current path of the file. Caller holds fs.nsMu so
// the path is consistent with the journal.
func (st *fileState) rel() (string, bool) {
	if p, ok := st.fs.fdRel(st.fd); ok {
		return p, true
	}
	st.mu.Lock()
	h := st.hint
	st.mu.Unlock()
	if h == nil {
		return "", false
	}
	// The name it was opened with is gone. The FUSE tree knows the other
	// names that were looked up.
	if p := h(); p != "" && st.fs.hasIno(p, st.ino) {
		return p, true
	}
	return st.otherName()
}

func (fs *FS) hasIno(rel string, ino uint64) bool {
	var s unix.Stat_t
	return unix.Lstat(fs.cpath(rel), &s) == nil && s.Ino == ino
}

// otherName searches data/ for a name of the file (hard links in backing),
// and opens the file by it, so that the next search is not needed.
func (st *fileState) otherName() (string, bool) {
	fs := st.fs
	var s unix.Stat_t
	if unix.Fstat(st.fd, &s) != nil {
		return "", false
	}
	if s.Nlink == 0 || s.Nlink == 1 && fs.linkIno(st.ino) == st.ino {
		return "", false // deleted, only "<ino>.d" is left
	}
	found := ""
	filepath.WalkDir(fs.dataDir, func(p string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return nil
		}
		if rel := strings.TrimPrefix(p, fs.dataDir+"/"); fs.hasIno(rel, st.ino) {
			found = rel
			return filepath.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", false
	}
	if fd, err := unix.Open(fs.cpath(found), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0); err == nil {
		st.mu.Lock()
		unix.Dup3(fd, st.fd, unix.O_CLOEXEC)
		st.mu.Unlock()
		unix.Close(fd)
	}
	return found, true
}

func (st *fileState) bits(b int64) int {
	i := b / 4
	if i >= int64(len(st.bitmap)) {
		return bNone
	}
	return int(st.bitmap[i]>>((b%4)*2)) & 3
}

// setBits changes the state of block b and keeps the global counters
// up to date. Caller holds st.mu and has called materializeLocked.
func (st *fileState) setBits(b int64, v int) {
	old := st.bits(b)
	if old == v {
		return
	}
	i := b / 4
	if i >= int64(len(st.bitmap)) {
		nb := make([]byte, i+1+int64(len(st.bitmap))/4)
		copy(nb, st.bitmap)
		st.bitmap = nb
	}
	sh := uint((b % 4) * 2)
	st.bitmap[i] = st.bitmap[i]&^(3<<sh) | byte(v)<<sh
	st.metaDirty = true
	st.fs.accountBits(old, v)
}

func (fs *FS) accountBits(old, v int) {
	present := func(x int) bool { return x == bClean || x == bDirty }
	if present(old) && !present(v) {
		fs.cachedBlocks.Add(-1)
	} else if !present(old) && present(v) {
		fs.cachedBlocks.Add(1)
	}
	if old == bDirty && v != bDirty {
		fs.dirtyBlocks.Add(-1)
	} else if old != bDirty && v == bDirty {
		fs.dirtyBlocks.Add(1)
	}
}

func (fs *FS) accountBitmap(bm []byte, sign int) {
	for _, by := range bm {
		for k := 0; k < 4; k++ {
			if v := int(by>>(k*2)) & 3; v != bNone {
				if sign > 0 {
					fs.accountBits(bNone, v)
				} else {
					fs.accountBits(v, bNone)
				}
			}
		}
	}
}

// numBlocks returns the number of blocks a file of the given size has.
func (fs *FS) numBlocks(size int64) int64 {
	return (size + fs.bs - 1) / fs.bs
}

// getState returns the state of the cache data file with inode ino,
// opening it with openFn if it is not loaded. Release with putState.
func (fs *FS) getState(ino uint64, openFn func() (int, error)) (*fileState, error) {
	return fs.getStateHint(ino, openFn, nil)
}

// getStateHint is getState for callers that know the file's path in
// cache/data: if the loaded state's fd was opened through the hidden
// "<ino>.d" link, it is replaced by one opened through the real path,
// so /proc/self/fd shows the current path of the file.
func (fs *FS) getStateHint(ino uint64, openFn func() (int, error), hint func() string) (*fileState, error) {
	fs.statesMu.Lock()
	defer fs.statesMu.Unlock()
	if st := fs.states[ino]; st != nil {
		st.refs++
		fs.unlingerLocked(st)
		if hint != nil {
			st.mu.Lock()
			st.hint = hint
			if _, ok := fs.fdRel(st.fd); !ok {
				if nfd, err := openFn(); err == nil {
					unix.Dup3(nfd, st.fd, unix.O_CLOEXEC)
					unix.Close(nfd)
				}
			}
			st.mu.Unlock()
		}
		return st, nil
	}
	fd, err := openFn()
	if err != nil {
		return nil, err
	}
	var s unix.Stat_t
	bt, err := fstatx(fd, &s)
	if err != nil {
		unix.Close(fd)
		return nil, err
	}
	if s.Ino != ino {
		unix.Close(fd)
		return nil, syscall.ESTALE
	}
	st := &fileState{
		fs:        fs,
		ino:       ino,
		refs:      1,
		fd:        fd,
		bfd:       -1,
		blockVer:  map[int64]uint64{},
		evictedAt: map[int64]uint64{},
		fetching:  map[int64]chan struct{}{},
		hint:      hint,
	}
	h, bm, err := fs.readMetaFile(ino)
	if err == nil && h.bt == bt {
		st.metaHdr = *h
		if h.flags&fData != 0 {
			if fs.linkIno(ino) == ino {
				st.bitmap = bm
			} else {
				// Data link lost: forget the cached blocks.
				fs.accountBitmap(bm, -1)
				st.flags &^= fData
				st.metaDirty = true
			}
		}
	} else {
		if err == nil {
			// Stale meta of an earlier entry with this inode number.
			if h.flags&fData != 0 && fs.linkIno(ino) == ino {
				fs.accountBitmap(bm, -1)
			}
			fs.dropMeta(ino)
		}
		st.metaHdr = metaHdr{bt: bt}
	}
	if st.flags&fData == 0 {
		st.backingSize = s.Size
	}
	if st.atime == 0 {
		st.atime = time.Now().UnixNano()
	}
	fs.pf.adopt(st)
	fs.states[ino] = st
	return st, nil
}

// stateByIno loads a state via the "<ino>.d" link. If gen is non-zero
// it must match. Returns nil if the file no longer exists.
func (fs *FS) stateByIno(ino uint64, gen uint64) *fileState {
	st, err := fs.getState(ino, func() (int, error) {
		return unix.Open(fs.linkPath(ino), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	})
	if err != nil {
		return nil
	}
	st.mu.Lock()
	ok := !st.removed && st.hasData() && (gen == 0 || st.gen == gen)
	st.mu.Unlock()
	if !ok {
		fs.putState(st)
		return nil
	}
	return st
}

// materializeLocked makes sure the file can hold cached data: it gets
// a generation and the "<ino>.d" link. Caller holds st.mu.
func (st *fileState) materializeLocked() error {
	if st.hasData() {
		return nil
	}
	fs := st.fs
	lp := fs.linkPath(st.ino)
	os.MkdirAll(filepath.Dir(lp), 0700)
	if fs.linkIno(st.ino) != st.ino {
		os.Remove(lp)
		src := fmt.Sprintf("/proc/self/fd/%d", st.fd)
		if err := unix.Linkat(unix.AT_FDCWD, src, unix.AT_FDCWD, lp, unix.AT_SYMLINK_FOLLOW); err != nil {
			if !st.gonePend {
				return err
			}
			// Deleted while open: track blocks in memory only.
		}
	}
	st.gen = newGen()
	st.flags |= fData
	st.metaDirty = true
	// The journal names the generation, and only the meta file knows the
	// size in backing: after a crash both must be there.
	return st.persistLocked(false)
}

func (fs *FS) putState(st *fileState) { fs.putStateTry(st, true) }

// putStateTry releases a reference. When the last one goes and the
// meta file is not written yet, the state is kept (with its fds) for
// the checkpointer. When maxLingering states already wait, and persist
// is true, the caller writes the meta file itself instead: the
// checkpointer alone cannot keep up with files read or written by many
// clients at once (each needs an fdatasync), and every waiting state
// holds open files.
func (fs *FS) putStateTry(st *fileState, persist bool) {
	fs.statesMu.Lock()
	defer fs.statesMu.Unlock()
	st.refs--
	if st.refs > 0 {
		return
	}
	st.mu.Lock()
	gone := st.gonePend && !st.removed
	keep := st.metaDirty && !st.removed && !gone
	st.mu.Unlock()
	if gone {
		fs.removeStateLocked(st)
	}
	if keep && persist && !st.lingering && fs.lingering >= maxLingering {
		st.refs++
		fs.statesMu.Unlock()
		st.mu.Lock()
		if err := st.persistLocked(false); err != nil {
			fs.log.Printf("persist meta of ino %d: %v", st.ino, err)
		}
		st.mu.Unlock()
		fs.putStateTry(st, false)
		fs.statesMu.Lock()
		return
	}
	if keep {
		// The checkpointer persists and frees it. When many wait,
		// it runs at once instead of at its next tick.
		if !st.lingering {
			st.lingering = true
			fs.lingering++
			if fs.lingering >= maxLingering {
				select {
				case fs.ckptKick <- struct{}{}:
				default:
				}
			}
		}
		return
	}
	fs.freeStateLocked(st)
}

// maxLingering is the number of closed files waiting for their meta
// file that makes the checkpointer run at once.
const maxLingering = 512

// unlingerLocked notes that st is used again. Caller holds fs.statesMu.
func (fs *FS) unlingerLocked(st *fileState) {
	if st.lingering {
		st.lingering = false
		fs.lingering--
	}
}

func (fs *FS) freeStateLocked(st *fileState) {
	fs.unlingerLocked(st)
	if fs.states[st.ino] == st {
		delete(fs.states, st.ino)
	}
	fs.pf.detach(st)
	if st.fd >= 0 {
		unix.Close(st.fd)
		st.fd = -1
	}
	if st.bfd >= 0 {
		unix.Close(st.bfd)
		st.bfd = -1
	}
}

// persistLocked writes the meta file. Data written before the bitmap
// snapshot is made durable first, so the meta file never claims a
// block is cached when its data might be lost. Caller holds st.mu.
func (st *fileState) persistLocked(syncMeta bool) error {
	if st.removed || st.gonePend || (!st.metaDirty && !syncMeta) {
		return nil
	}
	if !st.metaDirty {
		// Nothing changed; make sure what is there is durable.
		if f, err := os.Open(st.fs.metaPath(st.ino)); err == nil {
			f.Sync()
			f.Close()
		}
		return nil
	}
	if st.dataDirty {
		if err := unix.Fdatasync(st.fd); err != nil {
			return err
		}
		st.dataDirty = false
	}
	var bm []byte
	if st.hasData() {
		nb := st.fs.numBlocks(st.sizeLocked())
		bmLen := (nb + 3) / 4
		bm = st.bitmap
		if int64(len(bm)) > bmLen {
			bm = bm[:bmLen]
		} else if int64(len(bm)) < bmLen {
			bm = append(append([]byte(nil), bm...), make([]byte, bmLen-int64(len(bm)))...)
		}
	}
	if err := st.fs.writeMetaFile(st.ino, encodeMeta(st.fs.bs, &st.metaHdr, bm), syncMeta); err != nil {
		return err
	}
	st.fs.mcache.put(st.ino, &st.metaHdr)
	st.metaDirty = false
	return nil
}

func (st *fileState) sizeLocked() int64 {
	var s unix.Stat_t
	if err := unix.Fstat(st.fd, &s); err != nil {
		return 0
	}
	return s.Size
}

// removeStateLocked forgets the cached data of a loaded state whose
// file is gone. Caller holds fs.statesMu.
func (fs *FS) removeStateLocked(st *fileState) {
	st.mu.Lock()
	if !st.removed {
		fs.accountBitmap(st.bitmap, -1)
		st.bitmap = nil
		st.removed = true
		st.metaDirty = false
	}
	st.mu.Unlock()
	fs.lru.removeIno(st.ino)
	fs.dropMeta(st.ino)
}

// entryGone is called when the last name of a cache entry has been
// removed. Its meta file (and cached data) go too. If the file is still
// open, that happens when it is closed.
func (fs *FS) entryGone(ino uint64) {
	fs.statesMu.Lock()
	defer fs.statesMu.Unlock()
	fs.pf.forgetIno(ino)
	if st := fs.states[ino]; st != nil {
		if st.refs > 0 && fs.pf.unpinGone(st) {
			// Only prefetch after the last close held it.
			st.refs--
		}
		if st.refs > 0 {
			st.mu.Lock()
			st.gonePend = true
			st.mu.Unlock()
			return
		}
		fs.removeStateLocked(st)
		fs.freeStateLocked(st)
		return
	}
	if h, bm, err := fs.readMetaFile(ino); err == nil && h.flags&fData != 0 && fs.linkIno(ino) == ino {
		fs.accountBitmap(bm, -1)
	}
	fs.lru.removeIno(ino)
	fs.dropMeta(ino)
}

func newGen() uint64 {
	var b [8]byte
	for {
		rand.Read(b[:])
		if g := binary.LittleEndian.Uint64(b[:]); g != 0 {
			return g
		}
	}
}
