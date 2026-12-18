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
// evicted.

func (fs *FS) evictLoop() {
	defer fs.wg.Done()
	t := time.NewTicker(500 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-fs.stop:
			return
		case <-t.C:
			fs.evictIfNeeded()
		}
	}
}

func (fs *FS) evictIfNeeded() {
	if fs.cachedBlocks.Load()*fs.bs <= fs.capacity {
		return
	}
	low := fs.capacity / 10 * 9
	// Each extent is tried at most once per round, so a cache full of
	// dirty data does not spin.
	tries := fs.lru.len()
	for fs.cachedBlocks.Load()*fs.bs > low && tries > 0 {
		tries--
		k, ok := fs.lru.oldest()
		if !ok {
			return
		}
		fs.lru.remove(k)
		if fs.evictExtent(k) {
			// Still holds dirty blocks: keep it around.
			fs.lru.touch(k.ino, k.ext*fs.lru.extBlocks)
		}
	}
}

// evictExtent drops the clean blocks of one extent. It returns true if
// the extent still has dirty blocks.
func (fs *FS) evictExtent(k lruKey) bool {
	st := fs.stateByIno(k.ino, 0)
	if st == nil {
		return false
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
		return hasDirty
	}
	// The meta file must say "not cached" before the data is gone.
	for _, b := range clean {
		st.setBits(b, bNone)
	}
	st.evictGen++
	st.evictedAt[k.ext] = st.evictGen
	if err := st.persistLocked(true); err != nil {
		fs.log.Printf("evict ino %d: %v", st.ino, err)
		for _, b := range clean {
			st.setBits(b, bClean)
		}
		return true
	}
	defer st.keepMtimeLocked()()
	for _, b := range clean {
		if err := unix.Fallocate(st.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, b*bs, bs); err != nil {
			fs.log.Printf("punch hole ino %d block %d: %v", st.ino, b, err)
		}
	}
	fs.evictions.Add(int64(len(clean)))
	return hasDirty
}
