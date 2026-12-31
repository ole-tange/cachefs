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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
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
	words  []uint32 // state and checksum of each block (sum.go)
	nDirty int      // blocks in state bDirty

	metaDirty bool   // in-memory meta is newer than the meta file
	punching  bool   // see beginPunchLocked
	metaPages bitset // the pages of the meta file with newer words
	dataDirty bool   // data written since last fdatasync
	queued    bool   // a data record for this file is pending in the journal
	// queueing: that record is being written, no data may change yet.
	queueing  chan struct{}
	uploading int // uploads of this file running right now
	// cutTo: the smallest size the file had since its last upload began.
	cutTo int64
	// evictGen counts evictions in the file; evictedAt holds, per
	// LRU extent, the evictGen of its last eviction, and invalGen the
	// evictGen when all cached data was dropped. A read checks them
	// for the range it read.
	evictGen  uint64
	evictedAt map[int64]uint64
	invalGen  uint64
	// blockVer holds the verSeq of the last write to each dirty block.
	// Never the same twice, also if the block was dropped in between.
	blockVer map[int64]uint64
	verSeq   uint64
	fetching map[int64]chan struct{}

	// Checksums. checked: the block was fetched, written or compared with
	// its sum since the file was loaded. checking: it is compared now.
	// bad: it was changed and is wrong, that was logged. unsummed: blocks
	// written that have no sum yet. quietSeq: verSeq at the last makeSums.
	checked  bitset
	checking map[int64]chan struct{}
	bad      map[int64]bool
	unsummed map[int64]struct{}
	quietSeq uint64
	// readTo: the end of the last client read. readSeq: how much was read
	// sequentially up to there. ahead: checkAhead is running.
	readTo, readSeq int64
	ahead           bool

	// syncErr: the disk did not take some of the data, see syncDataLocked.
	syncErr error

	removed  bool          // the file is gone, meta deleted
	gonePend bool          // file lost its last name while open
	hint     func() string // path of the file from the FUSE tree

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

func (st *fileState) word(b int64) uint32 { return wordAt(st.words, b) }

func (st *fileState) bits(b int64) int { return wordState(st.word(b)) }

// setWord changes the word of block b and keeps the counters and the
// checksum of the words up to date. Caller holds st.mu and has called
// materializeLocked.
func (st *fileState) setWord(b int64, w uint32) {
	old := st.word(b)
	if old == w {
		return
	}
	if n := b + 1 - int64(len(st.words)); n > 0 {
		st.words = append(st.words, make([]uint32, n)...)
	}
	st.words[b] = w
	st.wsum ^= wordHash(b, old) ^ wordHash(b, w)
	st.metaPages.add((metaHeaderSize + 4*b) / metaPage)
	st.metaDirty = true
	if wordState(old) == bDirty {
		st.nDirty--
	}
	if wordState(w) == bDirty {
		st.nDirty++
	}
	st.fs.accountBits(wordState(old), wordState(w))
}

// setBits changes the state of block b. The checksum stays: the data is
// the same. Caller holds st.mu and has called materializeLocked.
func (st *fileState) setBits(b int64, v int) {
	if v == bNone {
		st.setWord(b, 0)
		return
	}
	st.setWord(b, st.word(b)&sumMask|uint32(v))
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

func (fs *FS) accountWords(words []uint32, sign int64) {
	var cached, dirty int64
	for _, w := range words {
		if isCached(w) {
			cached++
		}
		if wordState(w) == bDirty {
			dirty++
		}
	}
	fs.cachedBlocks.Add(sign * cached)
	fs.dirtyBlocks.Add(sign * dirty)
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
		checking:  map[int64]chan struct{}{},
		bad:       map[int64]bool{},
		unsummed:  map[int64]struct{}{},
		hint:      hint,
	}
	h, words, err := fs.readMetaFile(ino)
	if err == nil && h.bt == bt {
		st.metaHdr = *h
		if h.flags&fData != 0 {
			if fs.linkIno(ino) == ino {
				st.loadWords(words, s.Size)
			} else {
				// Data link lost: forget the cached blocks.
				fs.accountWords(words, -1)
				st.flags &^= fData
				st.wsum = 0
				st.metaDirty = true
			}
		}
	} else {
		if err == nil {
			// Stale meta of an earlier entry with this inode number.
			if h.flags&fData != 0 && fs.linkIno(ino) == ino {
				fs.accountWords(words, -1)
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

// loadWords takes the words of a file of the given size from its meta file.
func (st *fileState) loadWords(words []uint32, size int64) {
	fs := st.fs
	if st.torn || slices.ContainsFunc(words, impossible) {
		// Damaged after the mount looked at it, or not looked at.
		fs.accountWords(words, -1)
		if fs.j != nil && fs.j.HasData(st.ino) {
			words, _ = fs.changedBlocks(st.fd, size, &st.metaHdr, words, true, seesHoles(fs.tmpDir))
			fs.log.Printf("damaged: the meta file of inode %d, which has pending changes", st.ino)
			fs.holdNow(fmt.Sprintf("the meta file of a changed file (inode %d) does not fit its checksum", st.ino))
		} else {
			n := 0
			words, n = fs.usableWords(st.fd, size, words)
			fs.log.Printf("the meta file of inode %d does not fit its checksum: %d blocks are not used", st.ino, n)
		}
		fs.accountWords(words, 1)
		st.metaDirty = true
	}
	st.words, st.wsum = words, hashWords(words)
	for _, w := range words {
		if wordState(w) == bDirty {
			st.nDirty++
		}
	}
	st.torn = false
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
	if err := os.MkdirAll(filepath.Dir(lp), 0700); err != nil {
		return err
	}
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
	gen := st.gen
	st.gen = newGen()
	st.flags |= fData
	st.metaDirty = true
	// The journal names the generation, and only the meta file knows the
	// size in backing: after a crash both must be there.
	if err := st.persistLocked(false); err != nil {
		st.gen = gen
		st.flags &^= fData
		return err
	}
	return nil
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
	// syncErr: also a client that opens the file later must get it.
	keep := (st.metaDirty || len(st.unsummed) > 0 || st.syncErr != nil && st.nDirty > 0) && !st.removed && !gone
	st.mu.Unlock()
	if gone {
		fs.removeStateLocked(st)
	}
	if keep && persist && !st.lingering && fs.lingering >= maxLingering {
		st.refs++
		fs.statesMu.Unlock()
		st.makeSums(true)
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

// persistLocked writes the meta file. Data written before is made durable
// first, so the meta file never claims a block is cached when its data
// might be lost. Caller holds st.mu.
func (st *fileState) persistLocked(syncMeta bool) error {
	if st.removed || st.gonePend || (!st.metaDirty && !syncMeta) {
		return nil
	}
	if !st.metaDirty {
		// Nothing changed; make sure what is there is durable.
		if f, err := os.Open(st.fs.metaPath(st.ino)); err == nil {
			err = f.Sync()
			f.Close()
			if err != nil {
				// The kernel takes it for written now.
				st.metaDirty, st.whole = true, true
				return err
			}
		}
		return nil
	}
	if st.dataDirty {
		if err := st.syncDataLocked(); err != nil {
			return err
		}
	}
	st.dataCtime = 0
	if st.hasData() {
		var s unix.Stat_t
		if err := unix.Fstat(st.fd, &s); err != nil {
			return err
		}
		st.dataCtime = unix.TimespecToNsec(s.Ctim)
		if st.punching {
			st.dataCtime = ctimePunching
		}
		n := st.fs.numBlocks(s.Size)
		for b := n; b < int64(len(st.words)); b++ {
			st.setWord(b, 0)
		}
		if have := int64(len(st.words)); have > n {
			st.words = st.words[:n:n]
		} else if have < n {
			st.words = append(st.words, make([]uint32, n-have)...)
		}
	}
	pages := st.metaPages
	if pages == nil {
		pages = bitset{}
	}
	if st.whole {
		pages = nil
	}
	if err := st.fs.writeMeta(st.ino, &st.metaHdr, st.words, pages, syncMeta); err != nil {
		return err
	}
	st.whole = false
	clear(st.metaPages)
	st.fs.mcache.put(st.ino, &st.metaHdr)
	st.metaDirty = false
	return nil
}

// syncDataLocked makes the data that is written durable. If the disk did not
// take some of it, the kernel tells that once, and takes it for written from
// then on. So the error stays with the file, and each fsync of a client is an
// error, until backing has all of its changes. Caller holds st.mu.
func (st *fileState) syncDataLocked() error {
	if err := cacheSync(st.fd); err != nil {
		if st.syncErr == nil && st.nDirty > 0 {
			st.fs.log.Printf("the cache disk did not take data: %v; fsync is an error until backing has it: %s", err, st.nameForLog())
		}
		st.syncErr = err
		st.dataDirty = true
		// What is read from now on may come from the disk.
		clear(st.checked)
		return err
	}
	st.dataDirty = false
	if st.nDirty == 0 {
		st.syncErr = nil
	}
	return nil
}

// cacheSync makes the data of a cache file durable. Tests let it fail.
var cacheSync = unix.Fdatasync

// testHookPunch, if set (tests), runs before the data of a block is removed.
var testHookPunch func(st *fileState, b int64)

// beginPunchLocked writes the meta file before the data of blocks that are
// not cached any more is removed: it must say so first. If we are killed
// before all of it is gone, a file with pending changes would count as
// changed where the old data still is, because its data is newer than its
// meta file (recoverFile). So that gets a mark. Caller holds st.mu until
// endPunchLocked, so nothing else changes the data.
func (st *fileState) beginPunchLocked() error {
	st.punching = st.queued || st.fs.j.HasData(st.ino)
	err := st.persistLocked(true)
	if err != nil {
		st.unmarkLocked()
	}
	return err
}

// endPunchLocked removes the mark. It must be gone, also after a power
// failure, before the next change of the data.
func (st *fileState) endPunchLocked() {
	if !st.punching {
		return
	}
	st.punching = false
	st.metaDirty = true
	if err := st.persistLocked(true); err != nil {
		st.fs.log.Printf("persist meta of ino %d: %v", st.ino, err)
		st.unmarkLocked()
	}
}

// unmarkLocked is for a meta file that could not be written. If it has the
// mark, it is removed: then all data counts as changed after a crash.
func (st *fileState) unmarkLocked() {
	st.punching = false
	if h, err := st.fs.readHeader(st.ino); err != nil || h.dataCtime == ctimePunching {
		os.Remove(st.fs.metaPath(st.ino))
		st.metaDirty, st.whole = true, true
	}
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
		fs.accountWords(st.words, -1)
		st.words, st.wsum, st.nDirty = nil, 0, 0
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
	if h, words, err := fs.readMetaFile(ino); err == nil && h.flags&fData != 0 && fs.linkIno(ino) == ino {
		fs.accountWords(words, -1)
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
