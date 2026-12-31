// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"math"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Keeping some space free on the disk of the cache, the reserve (--keep-free).
// The journal, the meta files and journal.pos need it: without them no change
// gets safely to backing, and then no space is made. Others may fill the disk
// too, so the limits are about what is free now, not about what cachefs uses.
// Nothing is allocated for it.
//
// With the reserve R, and less than this free:
//
//	2R   prefetch stops, clean data is evicted, whatever --cache-size says
//	R    what is read is not stored in the cache; writes that need space
//	     wait for eviction and the flusher, or fail
//	R/2  names cannot be made (create, mkdir, link, ...), nor xattrs
//
// Removing, renaming, truncating and flushing may use the rest.

// spaceLevel is one of these limits.
type spaceLevel int

const (
	spaceLow  spaceLevel = iota // 2R
	spaceFull                   // R
	spaceHalf                   // R/2
)

const (
	keepFreeMin = 64 << 20 // limits of a percentage
	keepFreeMax = 1 << 30
	// keepFreeShare: and at most 1/16 of the disk.
	keepFreeShare = 16
	// minInodes: below this, names cannot be made.
	minInodes = 100
	// fullFor: an ENOSPC counts as less than R free for this long, or until
	// there is more space. Quotas are not in what statfs says.
	fullFor = 5 * time.Second
	// futileFor is how long nothing is evicted to make space after that
	// made none.
	futileFor = time.Minute
	spacePoll = 20 * time.Millisecond
)

var (
	// spaceIdle is how long a write waits while no space is made, spaceMax
	// how long at most, spaceMaxName the same for making a name (the kernel
	// locks its directory meanwhile).
	spaceIdle    = 10 * time.Second
	spaceMax     = 10 * time.Minute
	spaceMaxName = 10 * time.Second
	// statfsCache asks how much is free. Tests replace it.
	statfsCache = unix.Statfs
)

// keepFree returns the reserve for a cache of cached bytes on a disk of size
// bytes: abs, or if that is 0 pct percent of what is cached, within limits.
func keepFree(abs int64, pct float64, cached, size int64) int64 {
	if abs > 0 || pct <= 0 {
		return abs
	}
	r := int64(float64(cached) * pct / 100)
	return min(max(r, keepFreeMin), keepFreeMax, size/keepFreeShare)
}

// spaceGuard knows how much is free on the disk of the cache.
type spaceGuard struct {
	fs *FS

	errors atomic.Int64 // clients that got ENOSPC

	mu sync.Mutex // a leaf: nothing else is locked while it is held
	// What statfs said at at. It is asked again after ttl, 100 times as
	// long as it takes, and one asks at a time (asking). inodes: -1 if the
	// file system does not count them.
	free, size, inodes int64
	at                 time.Time
	ttl                time.Duration
	asking             bool
	// inflight is what is being written now, spent what was since at.
	inflight, spent int64

	// After an ENOSPC: when, and how much was free and made by then. evict:
	// how much to evict for it.
	fullAt             time.Time
	fullFree, fullMade int64
	evict              int64

	// barren is clean() at the last eviction for space that found nothing to
	// evict. futile: until when evicting frees no space.
	barren int64
	futile time.Time
	// gaveUp: a client has waited in vain, until then others do not wait
	// unless there is more than gaveUpMade.
	gaveUp     time.Time
	gaveUpMade int64

	logged   spaceLevel // what the log has it about: spaceFull or spaceLow
	loggedAt time.Time
}

// look asks the disk how much is free, if the last answer is older than its
// ttl, or in any case with now.
func (g *spaceGuard) look(now bool) {
	g.mu.Lock()
	if g.asking || !now && time.Since(g.at) < g.ttl {
		g.mu.Unlock()
		return
	}
	g.asking = true
	spent := g.spent
	g.mu.Unlock()
	t0 := time.Now()
	var s unix.Statfs_t
	err := statfsCache(g.fs.cfg.CacheDir, &s)
	d := time.Since(t0)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.asking = false
	g.at, g.ttl = time.Now(), min(max(100*d, time.Millisecond), time.Second)
	if err != nil {
		return
	}
	g.spent -= spent // it is not free any more
	g.free, g.size, g.inodes = int64(s.Bavail)*int64(s.Bsize), int64(s.Blocks)*int64(s.Bsize), -1
	if s.Files > 0 {
		g.inodes = int64(s.Ffree)
	}
}

// reserveLocked returns R. Caller holds g.mu.
func (g *spaceGuard) reserveLocked() int64 {
	c := &g.fs.cfg
	return keepFree(c.KeepFree, c.KeepFreePercent, g.fs.cachedBlocks.Load()*g.fs.bs, g.size)
}

// floorLocked returns how much must be free for level. Of a large reserve in
// bytes it is not twice as much for spaceLow. Caller holds g.mu.
func (g *spaceGuard) floorLocked(level spaceLevel) int64 {
	r := g.reserveLocked()
	switch level {
	case spaceLow:
		return r + min(r, keepFreeMax)
	case spaceHalf:
		return r / 2
	}
	return r
}

// freeLocked returns how much is free if all that is being written is there.
// Caller holds g.mu.
func (g *spaceGuard) freeLocked() int64 { return g.free - g.spent - g.inflight }

// made grows when space may have been made: by eviction, or by an upload that
// makes blocks clean.
func (g *spaceGuard) made() int64 { return g.fs.evictions.Load()*g.fs.bs + g.fs.uploaded.Load() }

// clean grows when there may be new clean data. It is never 0.
func (g *spaceGuard) clean() int64 { return g.made() + g.fs.fetchedByte.Load() + 1 }

// fitsLocked reports whether n more bytes fit above the floor of level.
// Without a reserve only an ENOSPC tells. Caller holds g.mu.
func (g *spaceGuard) fitsLocked(n int64, level spaceLevel) bool {
	if !g.fullAt.IsZero() {
		if time.Since(g.fullAt) < fullFor && g.made() == g.fullMade && g.free-g.fullFree < g.fs.bs {
			return false
		}
		g.fullAt = time.Time{}
	}
	floor := g.floorLocked(level)
	return floor == 0 || g.freeLocked()-n >= floor
}

func (g *spaceGuard) fits(n int64, level spaceLevel) bool {
	ok := g.take(n, level)
	if ok {
		g.mu.Lock()
		g.inflight -= n
		g.mu.Unlock()
	}
	return ok
}

// take is fits, and if it is true these n bytes count as used until drop.
func (g *spaceGuard) take(n int64, level spaceLevel) bool {
	for _, now := range []bool{false, true} { // the last answer may be too old
		g.look(now)
		g.mu.Lock()
		ok := g.fitsLocked(n, level)
		if ok {
			g.inflight += n
		}
		g.mu.Unlock()
		if ok {
			return true
		}
	}
	return false
}

// drop ends a take: the n bytes are written, or they will not be.
func (g *spaceGuard) drop(n int64) {
	g.mu.Lock()
	g.inflight -= n
	g.spent += n
	g.mu.Unlock()
}

// sawFull is told that something could not be written. If the disk or the quota
// is full, that counts for a while, and something is evicted.
func (g *spaceGuard) sawFull(err error) bool {
	if !isFull(err) {
		return false
	}
	g.look(true)
	g.mu.Lock()
	g.fullAt, g.fullFree, g.fullMade = time.Now(), g.free, g.made()
	g.evict = max(g.reserveLocked(), g.fs.lru.extBlocks*g.fs.bs)
	g.mu.Unlock()
	g.fs.kickEvict()
	return true
}

// noInodes reports whether there are too few inodes for new names.
func (g *spaceGuard) noInodes() bool {
	g.look(true)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.inodes >= 0 && g.inodes < minInodes && g.reserveLocked() > 0
}

// evictWanted reports whether clean data must go to make space, though the
// cache is not over its capacity.
func (g *spaceGuard) evictWanted() bool {
	g.look(false)
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.evict > 0 || g.freeLocked() < g.floorLocked(spaceLow)
}

// canEvictLocked reports whether there is something to evict, as far as we
// know. Caller holds g.mu.
func (g *spaceGuard) canEvictLocked() bool {
	return g.fs.cachedBlocks.Load() > g.fs.dirtyBlocks.Load() && g.barren != g.clean() && time.Now().After(g.futile)
}

// spaceWait is the wait of one client.
type spaceWait struct {
	start, moved time.Time // it began, and space was made last
	made         int64
}

// waitSpace waits until n bytes fit above the floor of level. It returns
// ENOSPC when nothing is going to make space, when none was made for spaceIdle,
// or when the client has waited for limit. The caller must hold no locks: the
// evicter and the flusher need them.
func (fs *FS) waitSpace(ctx context.Context, w *spaceWait, n int64, level spaceLevel, limit time.Duration) syscall.Errno {
	g := &fs.space
	if w.start.IsZero() {
		w.start = time.Now()
		w.moved, w.made = w.start, g.made()
	} else if time.Since(w.start) > limit {
		g.errors.Add(1) // there was space each time, and then not
		return syscall.ENOSPC
	}
	for {
		if g.fits(n, level) {
			return 0
		}
		now := time.Now()
		made := g.made()
		if made != w.made {
			w.moved, w.made = now, made
		}
		flush := fs.flushForSpace()
		g.mu.Lock()
		can := g.canEvictLocked() || flush
		vain := now.Before(g.gaveUp) && made == g.gaveUpMade
		if !can || vain || now.Sub(w.moved) > spaceIdle || now.Sub(w.start) > limit {
			if !vain {
				g.gaveUp, g.gaveUpMade = now.Add(fullFor), made
			}
			g.mu.Unlock()
			g.errors.Add(1)
			return syscall.ENOSPC
		}
		g.mu.Unlock()
		fs.kickEvict()
		select {
		case <-ctx.Done():
			return syscall.EINTR
		case <-fs.stop:
			return syscall.ENOSPC
		case <-time.After(spacePoll):
		}
	}
}

// flushForSpace makes the flusher write all changes now, so that their blocks
// can be evicted. It returns false if there are none, or if it must not: a
// pause and a hold stay.
func (fs *FS) flushForSpace() bool {
	if fs.dirtyBlocks.Load() == 0 || fs.paused.Load() || fs.hold.Load() != nil || fs.away.Load() != nil {
		return false
	}
	if last := fs.j.LastSeq(); fs.flushUntil.Load() < last {
		fs.touchBacking("the cache disk is full", "")
		fs.FlushInBackground()
	}
	return true
}

// roomForName is called before a name is made in the cache, without locks.
func (fs *FS) roomForName(ctx context.Context) syscall.Errno {
	if fs.space.noInodes() {
		// Eviction makes none.
		fs.space.errors.Add(1)
		return syscall.ENOSPC
	}
	if fs.space.fits(0, spaceHalf) {
		return 0
	}
	var w spaceWait
	return fs.waitSpace(ctx, &w, 0, spaceHalf, spaceMaxName)
}

// evictForSpace removes clean data, the least recently used first, until there
// is a bit more free than the floor of spaceLow. It ends when nothing is left
// to remove: others may fill the disk faster.
func (fs *FS) evictForSpace() {
	g := &fs.space
	g.look(true)
	g.mu.Lock()
	want := g.evict
	g.evict = 0
	was, floor := g.freeLocked(), g.floorLocked(spaceLow)
	can := g.canEvictLocked()
	g.mu.Unlock()
	if was >= floor && want == 0 {
		return
	}
	target := floor + floor/16 // not each time a little is written
	removed := int64(0)
	for tries := fs.lru.len(); can && tries > 0; tries-- {
		g.look(true)
		g.mu.Lock()
		free := g.freeLocked()
		g.mu.Unlock()
		if (free >= target || was >= floor) && removed >= want {
			return
		}
		if removed > max(4*(target-was), keepFreeMax/4) && free <= was {
			g.mu.Lock()
			g.futile = time.Now().Add(futileFor)
			g.mu.Unlock()
			fs.log.Printf("evicting %s made no space on the disk of the cache (a snapshot of it, or another program that fills it?); it is tried again in %v", humanBytes(float64(removed)), futileFor)
			break
		}
		n, ok := fs.evictOldest()
		if !ok {
			break
		}
		removed += int64(n) * fs.bs
	}
	if removed == 0 {
		g.mu.Lock()
		g.barren = g.clean()
		g.mu.Unlock()
	}
	// Not enough: changes that are written to backing can go, too.
	fs.flushForSpace()
}

// state returns what the status file shows: how much is free, R, and "ok",
// "low" (prefetch has stopped) or "full" (no block can be stored).
func (g *spaceGuard) state() (free, reserve int64, s string) {
	low, full := !g.fits(0, spaceLow), !g.fits(g.fs.bs, spaceFull)
	g.mu.Lock()
	defer g.mu.Unlock()
	switch {
	case full:
		s = "full"
	case low:
		s = "low"
	default:
		s = "ok"
	}
	return max(g.free, 0), g.reserveLocked(), s
}

// log tells when the disk gets full, and when it is not any more.
func (g *spaceGuard) log() {
	free, r, s := g.state()
	switch {
	case s == "full" && g.logged != spaceFull && time.Since(g.loggedAt) >= logEvery:
		g.logged, g.loggedAt = spaceFull, time.Now()
		g.fs.log.Printf("the disk of the cache is full: %s free, %s are kept free (--keep-free); what is read is not cached, and writes wait for the flusher or fail", humanBytes(float64(free)), humanBytes(float64(r)))
	case s == "ok" && g.logged == spaceFull:
		g.logged = spaceLow
		g.fs.log.Printf("the disk of the cache has space again: %s free", humanBytes(float64(free)))
	}
}

// percentCapacity is CachePercent of (free space in the cache directory
// without the reserve + what is already cached): with an empty cache that is a
// share of the free space, and on a full disk a share of what the cache holds
// now.
func (fs *FS) percentCapacity() int64 {
	g := &fs.space
	g.look(true)
	g.mu.Lock()
	free := max(g.free-g.reserveLocked(), 0)
	g.mu.Unlock()
	return int64(math.Round(float64(free+fs.cachedBlocks.Load()*fs.bs) * fs.cfg.CachePercent / 100))
}

// missingLocked returns how many bytes a fetch of what is not cached in [off,
// end) takes. Caller holds st.mu.
func (st *fileState) missingLocked(off, end int64) (n int64) {
	bs := st.fs.bs
	for b := off / bs; b*bs < min(end, st.backingSize); b++ {
		if st.bits(b) == bNone {
			n += min(bs, st.backingSize-b*bs)
		}
	}
	return n
}

// growthLocked returns how many bytes a write of [off, end) takes: blocks that
// are not cached, with what must be fetched of them, and what lies beyond the
// end of the file. Caller holds st.mu.
func (st *fileState) growthLocked(off, end int64) (n int64) {
	bs := st.fs.bs
	eof := int64(-1)
	for b := off / bs; b*bs < end; b++ {
		from, to := max(off, b*bs), min(end, (b+1)*bs)
		if st.bits(b) != bNone {
			if eof < 0 {
				eof = (st.sizeLocked() + 4095) &^ 4095 // its last page is there
			}
			from = max(from, eof)
		} else if (from > b*bs || to < (b+1)*bs) && b*bs < st.backingSize {
			from, to = b*bs, (b+1)*bs
		}
		n += max(to-from, 0)
	}
	return n
}
