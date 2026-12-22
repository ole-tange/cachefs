// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Reads from the backing directory go through backingPread and opens
// of backing files for reading through backingOpen, so tests can make
// the backing directory slow (see throttle in the tests), and advice
// on a backing fd through backingFadvise. backingLstat is only used by
// the check of held changes (hold.go).
var (
	backingPread   = unix.Pread
	backingOpen    = unix.Open
	backingFadvise = unix.Fadvise
	backingLstat   = unix.Lstat
)

// backingStats measures the backing directory as a whole (one per
// mount): every fetch reports its size and duration, every open of a
// backing file its duration.
//
//   - latency: the smallest latency sample of the last 30 s: opens, and
//     reads so small that their transfer time hardly counts. The last
//     estimate is kept while there are no new samples. (The duration of
//     the block-sized reads cannot tell latency from transfer time.)
//   - bandwidth: bytes fetched divided by the time at least one fetch
//     was running, over the last 10 s, or the last 4 fetches if that
//     covers more (one fetch can take longer than 10 s on a slow link).
//     The latency at the start of each busy period is not counted, so
//     this is the bandwidth of the link, also when one read at a time
//     waits for the latency each time (else the bandwidth-delay product
//     would be underestimated, and so would the number of reads needed
//     at a time to keep the link busy).
//   - chunk time: EWMA of the duration of prefetch reads.
type backingStats struct {
	mu  sync.Mutex
	now func() time.Time

	active   int       // reads running now
	busyFrom time.Time // start of busy time not yet accounted
	newBusy  bool      // the next event is the first of a busy period
	events   [64]bwEvent
	nev      int // events recorded (index = nev % len)

	lat     []latSample
	latLast time.Duration
	latSet  bool

	tc    float64 // EWMA of prefetch read durations in seconds
	tcSet bool
}

type bwEvent struct {
	at    time.Time
	bytes int64
	busy  time.Duration // busy time since the previous event
}

type latSample struct {
	at time.Time
	d  time.Duration
}

const (
	bwWindow  = 10 * time.Second
	bwMinEv   = 4
	latWindow = 30 * time.Second
	// latSmall: reads up to this size are latency samples.
	latSmall = 32 << 10
)

func newBackingStats() *backingStats {
	return &backingStats{now: time.Now}
}

// begin is called when a read from backing starts; it returns the
// start time to pass to end.
func (b *backingStats) begin() time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.active == 0 {
		b.busyFrom = now
		b.newBusy = true
	}
	b.active++
	return now
}

// end records a finished read of n bytes that started at start.
// prefetch reads also feed the chunk time.
func (b *backingStats) end(start time.Time, n int64, prefetch bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	d := now.Sub(start)
	busy := now.Sub(b.busyFrom)
	if b.newBusy && b.latSet {
		// The first byte came a latency after the request.
		busy -= min(b.latLast, busy/2)
	}
	b.newBusy = false
	b.busyFrom = now
	b.active--
	b.events[b.nev%len(b.events)] = bwEvent{at: now, bytes: n, busy: busy}
	b.nev++
	if n <= latSmall {
		b.addLatLocked(now, d)
	}
	if prefetch {
		s := d.Seconds()
		if !b.tcSet {
			b.tc, b.tcSet = s, true
		} else {
			b.tc = 0.2*s + 0.8*b.tc
		}
	}
}

// openDone records the duration of an open of a backing file: at least
// one round trip on a network file system.
func (b *backingStats) openDone(d time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.addLatLocked(b.now(), d)
}

func (b *backingStats) addLatLocked(now time.Time, d time.Duration) {
	// Drop samples that left the window.
	i := 0
	for i < len(b.lat) && now.Sub(b.lat[i].at) > latWindow {
		i++
	}
	b.lat = append(b.lat[i:], latSample{now, d})
	if len(b.lat) > 256 {
		b.lat = b.lat[len(b.lat)-256:]
	}
	b.latLast, b.latSet = b.minLatLocked(), true
}

func (b *backingStats) minLatLocked() time.Duration {
	m := time.Duration(-1)
	for _, s := range b.lat {
		if m < 0 || s.d < m {
			m = s.d
		}
	}
	return m
}

// latency returns the estimated latency of a backing read, and false
// if nothing has been measured yet.
func (b *backingStats) latency() (time.Duration, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.latLast, b.latSet
}

// bandwidth returns the estimated bandwidth in bytes per second, 0 if
// unknown.
func (b *backingStats) bandwidth() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.bandwidthLocked()
}

func (b *backingStats) bandwidthLocked() float64 {
	now := b.now()
	var bytes int64
	var busy time.Duration
	n := b.nev
	if n > len(b.events) {
		n = len(b.events)
	}
	for k := 0; k < n; k++ {
		e := b.events[(b.nev-1-k)%len(b.events)]
		if k >= bwMinEv && now.Sub(e.at) > bwWindow {
			break
		}
		bytes += e.bytes
		busy += e.busy
	}
	if b.active > 0 {
		// A read that runs longer than all the reads counted (a
		// hanging backing) pulls the estimate down while it runs.
		if cur := now.Sub(b.busyFrom); cur > busy {
			busy = cur
		}
	}
	if busy <= 0 || bytes == 0 {
		return 0
	}
	return float64(bytes) / busy.Seconds()
}

// chunkTime returns the estimated duration of a prefetch read of
// chunk bytes.
func (b *backingStats) chunkTime(chunk int64) time.Duration {
	b.mu.Lock()
	tc, ok := b.tc, b.tcSet
	b.mu.Unlock()
	if ok {
		return time.Duration(tc * float64(time.Second))
	}
	l, _ := b.latency()
	if bw := b.bandwidth(); bw > 0 {
		return l + time.Duration(float64(chunk)/bw*float64(time.Second))
	}
	return l
}
