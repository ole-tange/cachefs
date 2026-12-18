// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"testing"
)

// check verifies the marker bookkeeping of l.
func (l *lru) check(t *testing.T) {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	behind, hot, seen := 0, 0, false
	for e := l.l.Front(); e != nil; e = e.Next() {
		en := e.Value.(*lruEnt)
		if en.marker {
			seen = true
			continue
		}
		if en.cold {
			if !seen {
				t.Fatalf("cold extent %v in front of the marker", en.key)
			}
			continue
		}
		hot++
		if en.behind != seen {
			t.Fatalf("extent %v: behind %v, after the marker %v", en.key, en.behind, seen)
		}
		if seen {
			behind++
		}
	}
	want := float64(hot) * l.coldFrac
	if behind != l.behind || hot != l.hot || float64(behind) < want-2 || float64(behind) > want+2 {
		t.Fatalf("%d of %d hot extents behind the marker (counted %d of %d), want about %.0f", behind, hot, l.behind, l.hot, want)
	}
}

func TestLRUColdInsert(t *testing.T) {
	l := newLRU(1)
	for i := int64(0); i < 100; i++ {
		l.touch(1, i) // 0 is the oldest
	}
	l.check(t)
	for i := int64(0); i < 10; i++ {
		l.insertCold(2, i)
		l.check(t)
	}
	// The 10 % oldest go first, then the prefetched extents, oldest
	// first, then everything that was used.
	for i := int64(0); i < 10; i++ {
		k, pf, _ := l.popOldest()
		if k != (lruKey{1, i}) || pf != 0 {
			t.Fatalf("pop %d: %v (pf %d)", i, k, pf)
		}
	}
	for i := int64(0); i < 10; i++ {
		k, pf, _ := l.popOldest()
		if k != (lruKey{2, i}) || pf != 1 {
			t.Fatalf("pop %d after the oldest: %v (pf %d), want prefetched extent %d", i, k, pf, i)
		}
	}
	if k, _, _ := l.popOldest(); k.ino != 1 {
		t.Fatalf("then %v", k)
	}
	l.check(t)

	// Reading a prefetched extent counts its blocks as used and
	// moves it to the front.
	l.insertCold(3, 0)
	l.insertCold(3, 0)
	if used := l.touchRead(3, 0); used != 2 {
		t.Fatalf("used %d", used)
	}
	if used := l.touchRead(3, 0); used != 0 {
		t.Fatalf("used %d the second time", used)
	}
	l.removeIno(1)
	l.check(t)
	if l.len() != 1 {
		t.Fatalf("len %d", l.len())
	}

	// cold_insert 1: prefetched data goes to the back; 0: to the front.
	l = newLRU(1)
	for i := int64(0); i < 20; i++ {
		l.touch(1, i)
	}
	l.setColdInsert(1)
	l.check(t)
	l.insertCold(2, 0)
	if k, _, _ := l.popOldest(); k.ino != 2 {
		t.Fatalf("cold_insert 1: %v evicted first", k)
	}
	l.setColdInsert(0)
	l.check(t)
	l.insertCold(2, 1)
	l.touch(1, 0)
	l.touch(1, 1)
	// The prefetched extent goes after all hot extents there were
	// when it came, before the two touched after it.
	for i := 0; i < 18; i++ {
		if k, _, _ := l.popOldest(); k.ino != 1 {
			t.Fatalf("cold_insert 0: %v evicted as %d.", k, i+1)
		}
	}
	if k, _, _ := l.popOldest(); k.ino != 2 {
		t.Fatalf("cold_insert 0: %v evicted last but two", k)
	}
	l.check(t)
}

// A stream whose window is within its share of the cold segment reads
// all it prefetched before the evicter takes it, while everything it
// read pushes the rest of the cache out like any read data.
func TestLRUStreamNoWaste(t *testing.T) {
	const capacity = 1000 // extents
	for _, streams := range []int{1, 3} {
		window := int64(capacity * (1 - defaultColdInsert) / 2 / float64(streams))
		// The cache is full of other data when the streams start.
		l := newLRU(1)
		count := capacity - streams*int(window+1)
		for i := 0; i < count; i++ {
			l.touch(9, int64(i))
		}
		low := int(capacity * (1 - (1-defaultColdInsert)/2))
		present := map[lruKey]bool{}
		wasted, missed := 0, 0
		for i := int64(0); i < 20000; i++ {
			s := uint64(i % int64(streams))
			pos := i / int64(streams)
			// The reader reads pos: it was prefetched (or is the
			// first blocks).
			k := lruKey{100 + s, pos}
			if pos >= window && !present[k] {
				missed++
			}
			l.touchRead(k.ino, k.ext)
			if !present[k] {
				present[k] = true
				count++
			}
			// The prefetch keeps the window full.
			for p := pos + 1; p <= pos+window; p++ {
				pk := lruKey{100 + s, p}
				if !present[pk] {
					l.insertCold(pk.ino, pk.ext)
					present[pk] = true
					count++
				}
			}
			if count > capacity {
				for count > low {
					k, pf, _ := l.popOldest()
					delete(present, k)
					count--
					wasted += pf
				}
			}
		}
		l.check(t)
		if wasted != 0 || missed != 0 {
			t.Fatalf("%d streams: %d prefetched extents evicted unread, %d reads missed", streams, wasted, missed)
		}
	}
}
