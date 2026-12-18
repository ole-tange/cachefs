// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"testing"
	"time"
)

// linkFor returns the link parameters the prefetcher derives from a
// backing with bandwidth bw (bytes/s) and latency lat, with blocks of
// bs bytes, after reads of the size it would use there.
func linkFor(bs int64, bw float64, lat time.Duration) linkParams {
	c := newFakeClock()
	b := newBackingStats()
	b.now = c.now
	b.openDone(lat)
	n := max(bs, min(int64(bw*2), 1<<20)/bs*bs)
	for i := 0; i < 8; i++ {
		s := b.begin()
		c.add(lat + time.Duration(float64(n)/bw*float64(time.Second)))
		b.end(s, n, true)
	}
	fs := &FS{bs: bs, bstats: b}
	p := newPrefetcher(fs)
	return p.linkLocked(c.now())
}

func TestLinkParams(t *testing.T) {
	for _, c := range []struct {
		what     string
		bs       int64
		bw       float64
		lat      time.Duration
		chunk    int64
		inflight int
	}{
		// §4.4: sshfs over 500 kbit/s and 300 ms: one read at a
		// time, chunks of about 2 s but at least a block.
		{"500 kbit/s, 300 ms, 128K blocks", 128 << 10, 62.5e3, 300 * time.Millisecond, 128 << 10, 1},
		{"500 kbit/s, 300 ms, 1M blocks", 1 << 20, 62.5e3, 300 * time.Millisecond, 1 << 20, 1},
		{"500 kbit/s, 300 ms, 16K blocks", 16 << 10, 62.5e3, 300 * time.Millisecond, 112 << 10, 1},
		// Ole's link: sshfs at 500 KB/s and 300 ms: 1 MiB chunks
		// (about 2 s), one read at a time.
		{"500 KB/s, 300 ms, 1M blocks", 1 << 20, 500e3, 300 * time.Millisecond, 1 << 20, 1},
		// §2.2: 50 Mbit/s and 300 ms: 3 chunks in flight.
		{"50 Mbit/s, 300 ms", 1 << 20, 6.25e6, 300 * time.Millisecond, 1 << 20, 3},
		// The tests' throttle: 20 MB/s, 20 ms.
		{"20 MB/s, 20 ms", 64 << 10, 20e6, 20 * time.Millisecond, 1 << 20, 2},
		// A local disk.
		{"local", 1 << 20, 500e6, 50 * time.Microsecond, 1 << 20, 1},
	} {
		lp := linkFor(c.bs, c.bw, c.lat)
		if lp.chunk != c.chunk || lp.inflight != c.inflight {
			t.Errorf("%s: chunk %d, inflight %d (bw %.0f, latency %v); want chunk %d, inflight %d",
				c.what, lp.chunk, lp.inflight, lp.bw, lp.lat, c.chunk, c.inflight)
		}
	}
}
