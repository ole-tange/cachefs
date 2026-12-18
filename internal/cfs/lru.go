// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"container/list"
	"sync"
)

// lru tracks extents (ExtentBlocks consecutive blocks of one file) in
// least recently used order; the evicter takes the oldest.
//
// Data a client reads or writes, and blocks fetched because a client
// asked for them, go to the front (hot extents). Blocks that cachefs
// fetched on its own (prefetch, also the ordinary read-ahead) are
// inserted further back, at the insertion point (cold extents): a
// marker in the list with coldFrac (10 %) of the hot extents behind
// it. When a client reads them, they go to the front like all data
// read: a film that was watched is a file that was read. Prefetched
// data that is never read (a seek away, a film given up) is evicted
// after the hot data that was behind the insertion point when it came,
// so before anything that was used more recently, but not at once.
//
// New cold extents go right after the marker, in front of older ones,
// which slide towards the tail. The marker counts only hot extents and
// moves over hot extents only: hot extents that it passes when it moves
// towards the front land in front of the cold ones. So a cold extent
// lives as long as the hot extents behind it when it came last, no
// matter how many cold extents come after it or are read meanwhile.
// The evicter takes at most half of those in one round (evict.go), and
// the prefetcher keeps the unread prefetch of all streams within half
// of them (pool.go: the window cap), so a stream reads its prefetch
// before it is evicted.
//
// The marker (like InnoDB's LRU_old) moves one extent at a time as the
// number of hot extents changes, so everything is O(1) amortized
// (moving it back past cold extents, after a file was removed, costs
// their number). The segment is counted in extents, not bytes.
type lru struct {
	mu        sync.Mutex
	extBlocks int64
	l         *list.List // of *lruEnt; front = most recently used
	m         map[lruKey]*list.Element
	byIno     map[uint64]map[int64]*list.Element
	marker    *list.Element
	hot       int     // hot extents
	behind    int     // hot extents behind the marker
	coldFrac  float64 // wanted part of the hot extents behind the marker
}

type lruKey struct {
	ino uint64
	ext int64
}

type lruEnt struct {
	key    lruKey
	pf     int  // blocks prefetched into the extent and not read since
	cold   bool // prefetched and not used since: behind the marker
	behind bool // hot and behind the marker
	marker bool
}

const defaultColdInsert = 0.9

func newLRU(extBlocks int64) *lru {
	l := &lru{
		extBlocks: extBlocks,
		l:         list.New(),
		m:         map[lruKey]*list.Element{},
		byIno:     map[uint64]map[int64]*list.Element{},
		coldFrac:  1 - defaultColdInsert,
	}
	l.marker = l.l.PushBack(&lruEnt{marker: true})
	return l
}

// setColdInsert moves the insertion point to frac of the way from the
// front (0) to the back (1) of the hot extents.
func (l *lru) setColdInsert(frac float64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.coldFrac = 1 - frac
	for l.rebalanceLocked() {
	}
}

// rebalanceLocked moves the marker up to two steps towards its place;
// it returns true if it is not there yet.
func (l *lru) rebalanceLocked() bool {
	target := int(float64(l.hot)*l.coldFrac + 0.5)
	for i := 0; i < 2; i++ {
		switch {
		case l.behind < target:
			// All in front of the marker is hot.
			e := l.marker.Prev()
			if e == nil {
				return false
			}
			l.l.MoveAfter(e, l.marker)
			e.Value.(*lruEnt).behind = true
			l.behind++
		case l.behind > target:
			e := l.marker.Next()
			for e != nil && e.Value.(*lruEnt).cold {
				e = e.Next()
			}
			if e == nil {
				return false
			}
			l.l.MoveBefore(e, l.marker)
			e.Value.(*lruEnt).behind = false
			l.behind--
		default:
			return false
		}
	}
	return l.behind != target
}

func (l *lru) addLocked(k lruKey, at func(any) *list.Element, cold bool) *list.Element {
	e := at(&lruEnt{key: k, cold: cold})
	if !cold {
		l.hot++
	}
	l.m[k] = e
	bi := l.byIno[k.ino]
	if bi == nil {
		bi = map[int64]*list.Element{}
		l.byIno[k.ino] = bi
	}
	bi[k.ext] = e
	return e
}

// toFrontLocked moves e to the front; it is hot now.
func (l *lru) toFrontLocked(e *list.Element) {
	en := e.Value.(*lruEnt)
	if en.cold {
		en.cold = false
		l.hot++
	} else if en.behind {
		l.behind--
	}
	en.behind = false
	l.l.MoveToFront(e)
}

func (l *lru) pushFront(v any) *list.Element { return l.l.PushFront(v) }

// touch moves the extent of block to the front: a client wrote it, or
// a fetch for a client filled it.
func (l *lru) touch(ino uint64, block int64) {
	k := lruKey{ino, block / l.extBlocks}
	l.mu.Lock()
	defer l.mu.Unlock()
	if e := l.m[k]; e != nil {
		l.toFrontLocked(e)
	} else {
		l.addLocked(k, l.pushFront, false)
	}
	l.rebalanceLocked()
}

// touchRead moves the extent of block to the front because a client
// read it. It returns the number of prefetched blocks in the extent
// that had not been read (they are now counted as used).
func (l *lru) touchRead(ino uint64, block int64) int {
	k := lruKey{ino, block / l.extBlocks}
	l.mu.Lock()
	defer l.mu.Unlock()
	used := 0
	if e := l.m[k]; e != nil {
		en := e.Value.(*lruEnt)
		used, en.pf = en.pf, 0
		l.toFrontLocked(e)
	} else {
		l.addLocked(k, l.pushFront, false)
	}
	l.rebalanceLocked()
	return used
}

// insertCold records a block that was prefetched. A new extent, or one
// that is still cold, goes right after the marker; a hot one (in use)
// stays where it is.
func (l *lru) insertCold(ino uint64, block int64) {
	k := lruKey{ino, block / l.extBlocks}
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.m[k]
	switch {
	case e == nil:
		e = l.addLocked(k, func(v any) *list.Element { return l.l.InsertAfter(v, l.marker) }, true)
	case e.Value.(*lruEnt).cold:
		l.l.MoveAfter(e, l.marker)
	}
	e.Value.(*lruEnt).pf++
}

// blockGone is a hook for when a block leaves the cache. Extents are
// removed lazily by the evicter.
func (l *lru) blockGone(ino uint64, block int64) {}

func (l *lru) remove(k lruKey) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.removeLocked(k)
	l.rebalanceLocked()
}

func (l *lru) removeLocked(k lruKey) {
	if e := l.m[k]; e != nil {
		en := e.Value.(*lruEnt)
		if !en.cold {
			l.hot--
			if en.behind {
				l.behind--
			}
		}
		l.l.Remove(e)
		delete(l.m, k)
		if bi := l.byIno[k.ino]; bi != nil {
			delete(bi, k.ext)
			if len(bi) == 0 {
				delete(l.byIno, k.ino)
			}
		}
	}
}

func (l *lru) removeIno(ino uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for ext := range l.byIno[ino] {
		l.removeLocked(lruKey{ino, ext})
	}
	for l.rebalanceLocked() {
	}
}

// popOldest removes the least recently used extent and returns it with
// the number of prefetched blocks in it that were never read.
func (l *lru) popOldest() (lruKey, int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.l.Back()
	if e == l.marker {
		e = e.Prev()
	}
	if e == nil {
		return lruKey{}, 0, false
	}
	en := e.Value.(*lruEnt)
	l.removeLocked(en.key)
	l.rebalanceLocked()
	return en.key, en.pf, true
}

// len returns the number of extents.
func (l *lru) len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.l.Len() - 1
}
