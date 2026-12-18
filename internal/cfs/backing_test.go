// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"math"
	"testing"
	"time"
)

// fakeClock is a clock for tests that moves only when told to.
type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock { return &fakeClock{t: time.Unix(1e9, 0)} }

func (c *fakeClock) now() time.Time      { return c.t }
func (c *fakeClock) add(d time.Duration) { c.t = c.t.Add(d) }

func near(got, want, tol float64) bool { return math.Abs(got-want) <= tol*math.Abs(want) }

func TestBackingStats(t *testing.T) {
	c := newFakeClock()
	b := newBackingStats()
	b.now = c.now
	if bw := b.bandwidth(); bw != 0 {
		t.Fatalf("bandwidth %v before any read", bw)
	}
	if _, ok := b.latency(); ok {
		t.Fatal("latency known before any read")
	}
	// One read at a time: 1 MB in 100 ms, then 50 ms idle.
	for i := 0; i < 20; i++ {
		s := b.begin()
		c.add(100 * time.Millisecond)
		b.end(s, 1e6, true)
		c.add(50 * time.Millisecond)
	}
	if bw := b.bandwidth(); !near(bw, 10e6, 0.01) {
		t.Fatalf("bandwidth %.0f, want 10 MB/s (idle time does not count)", bw)
	}
	// Two reads in parallel: busy time counts once. (The reads
	// above leave the 10 s window first.)
	c.add(11 * time.Second)
	for i := 0; i < 20; i++ {
		s1 := b.begin()
		s2 := b.begin()
		c.add(100 * time.Millisecond)
		b.end(s1, 1e6, true)
		b.end(s2, 1e6, true)
	}
	if bw := b.bandwidth(); !near(bw, 20e6, 0.01) {
		t.Fatalf("bandwidth %.0f, want 20 MB/s with two reads at a time", bw)
	}
	if tc := b.chunkTime(1e6); tc != 100*time.Millisecond {
		t.Fatalf("chunk time %v", tc)
	}
	// Latency: opens and small reads; the minimum of the last 30 s.
	b.openDone(300 * time.Millisecond)
	s := b.begin()
	c.add(200 * time.Millisecond)
	b.end(s, 4096, false)
	if l, _ := b.latency(); l != 200*time.Millisecond {
		t.Fatalf("latency %v, want 200ms", l)
	}
	c.add(31 * time.Second)
	b.openDone(250 * time.Millisecond)
	if l, _ := b.latency(); l != 250*time.Millisecond {
		t.Fatalf("latency %v after 31 s, want the new sample 250ms", l)
	}
	// A slow link: one read of 1 MiB takes 17 s, longer than the
	// window; the last reads still count. The latency (250 ms) at the
	// start of each read does not.
	for i := 0; i < 5; i++ {
		s := b.begin()
		c.add(17 * time.Second)
		b.end(s, 1<<20, true)
	}
	if bw := b.bandwidth(); !near(bw, float64(1<<20)/16.75, 0.01) {
		t.Fatalf("slow link bandwidth %.0f, want %.0f", bw, float64(1<<20)/16.75)
	}
}
