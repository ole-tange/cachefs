// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"time"

	"golang.org/x/sys/unix"
)

// The evicter keeps the cached data below the capacity by punching
// holes into the least recently used extents. Dirty blocks are never
// evicted. It runs every half second, and at once when a fetch takes
// the cache over the capacity (the prefetch waits for it then). If the
// disk has little space, it evicts more (space.go).
//
// It evicts down to 95 % of the capacity (with the default cold_insert
// of 0.9: 1 − (1 − cold_insert)/2, kept within 90–99 %). One round then
// takes about half of the hot extents behind the LRU's insertion point,
// not all of them, so prefetched data waiting there for its reader
// survives a round (see lru.go).

func (fs *FS) evictLoop() {
	defer fs.wg.Done()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-fs.stop:
			return
		case <-t.C:
		case <-fs.evictKick:
		}
		fs.evictIfNeeded()
		if fs.space.evictWanted() {
			fs.evictForSpace()
		}
		fs.space.log()
	}
}

// kickEvict makes the evicter run now if the cache is over capacity, or the
// disk has too little space.
func (fs *FS) kickEvict() {
	if fs.cachedBlocks.Load()*fs.bs <= fs.capacity.Load() && !fs.space.evictWanted() {
		return
	}
	select {
	case fs.evictKick <- struct{}{}:
	default:
	}
}

func (fs *FS) evictIfNeeded() {
	if fs.cachedBlocks.Load()*fs.bs <= fs.capacity.Load() {
		return
	}
	low := fs.lowWater()
	// Each extent is tried at most once per round, so a cache full of
	// dirty data does not spin.
	tries := fs.lru.len()
	for fs.cachedBlocks.Load()*fs.bs > low && tries > 0 {
		tries--
		if _, ok := fs.evictOldest(); !ok {
			return
		}
	}
}

// evictOldest evicts the least recently used extent, and returns how many
// blocks that were. ok is false if there is none.
func (fs *FS) evictOldest() (n int, ok bool) {
	k, pf, ok := fs.lru.popOldest()
	if !ok {
		return 0, false
	}
	dirty, n := fs.evictExtent(k)
	if w := min(n, pf); w > 0 {
		// Prefetched and never read: wasted.
		fs.prefetchWastedByte.Add(int64(w) * fs.bs)
		fs.pf.wasted(k.ino, k.ext*fs.lru.extBlocks*fs.bs, (k.ext+1)*fs.lru.extBlocks*fs.bs)
	}
	if dirty {
		// Still holds dirty blocks: keep it around.
		fs.lru.touch(k.ino, k.ext*fs.lru.extBlocks)
	}
	return n, true
}

// lowWater is what the evicter evicts down to.
func (fs *FS) lowWater() int64 {
	f := 1 - (1-fs.pf.coldInsert())/2
	f = min(max(f, 0.9), 0.99)
	return int64(float64(fs.capacity.Load()) * f)
}

// evictExtent drops the clean blocks of one extent. It returns true if
// the extent still has dirty blocks, and the number of blocks evicted.
func (fs *FS) evictExtent(k lruKey) (bool, int) {
	st := fs.stateByIno(k.ino, 0)
	if st == nil {
		return false, 0
	}
	defer fs.putState(st)
	bs := fs.bs
	st.mu.Lock()
	defer st.mu.Unlock()
	first := k.ext * fs.lru.extBlocks
	size := st.sizeLocked()
	var clean []int64
	hasDirty := false
	for b := first; b < first+fs.lru.extBlocks; b++ {
		switch st.bits(b) {
		case bClean:
			end := (b + 1) * bs
			if end > size {
				end = size
			}
			// Only blocks the backing file can give back.
			if st.fetching[b] == nil && end <= st.backingSize {
				clean = append(clean, b)
			}
		case bDirty:
			hasDirty = true
		}
	}
	if len(clean) == 0 {
		return hasDirty, 0
	}
	// The meta file must say "not cached" before the data is gone.
	words := make([]uint32, len(clean))
	for i, b := range clean {
		words[i] = st.word(b)
		st.setWord(b, 0)
	}
	st.evictGen++
	st.evictedAt[k.ext] = st.evictGen
	if err := st.beginPunchLocked(); err != nil {
		fs.log.Printf("evict ino %d: %v", st.ino, err)
		for i, b := range clean {
			st.setWord(b, words[i])
		}
		return true, 0
	}
	defer st.endPunchLocked()
	defer st.keepMtimeLocked()()
	for _, b := range clean {
		if testHookPunch != nil {
			testHookPunch(st, b)
		}
		if err := unix.Fallocate(st.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, b*bs, bs); err != nil {
			fs.log.Printf("punch hole ino %d block %d: %v", st.ino, b, err)
		}
	}
	fs.evictions.Add(int64(len(clean)))
	return hasDirty, len(clean)
}

// capacityLoop recomputes a percentage capacity every CacheResize, so
// the cache grows when space is freed on the disk and shrinks when
// others fill it.
func (fs *FS) capacityLoop() {
	defer fs.wg.Done()
	t := time.NewTicker(fs.cfg.CacheResize)
	defer t.Stop()
	for {
		select {
		case <-fs.stop:
			return
		case <-t.C:
		}
		c := fs.percentCapacity()
		old := fs.capacity.Swap(c)
		if d := c - old; d > old/20 || -d > old/20 {
			fs.log.Printf("cache capacity %d MiB (was %d MiB)", c>>20, old>>20)
		}
		fs.kickEvict()
	}
}
