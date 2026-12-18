// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"math/rand"
	"testing"
	"time"
)

// det drives a stream table with synthetic reads and a fake clock.
type det struct {
	t   *testing.T
	tab *streamTable
	clk *fakeClock
	env detEnv
	// entered: streams that entered streaming mode, in order.
	entered []*stream
}

func newDet(t *testing.T, bs int64) *det {
	return &det{t: t, tab: &streamTable{}, clk: newFakeClock(), env: detEnv{bs: bs, streaming: true}}
}

// read observes a read of n bytes at off; the clock then moves by dt.
func (d *det) read(off, n int64, dt time.Duration) *stream {
	s, _, _, entered := d.tab.observe(off, off+n, d.clk.now(), d.env)
	if entered {
		d.entered = append(d.entered, s)
	}
	d.clk.add(dt)
	return s
}

// seq reads [from, to) in pieces of 128 KiB, rate bytes per second.
func (d *det) seq(from, to int64, rate float64) *stream {
	var s *stream
	const piece = 128 << 10
	for off := from; off < to; off += piece {
		s = d.read(off, min(piece, to-off), time.Duration(piece/rate*float64(time.Second)))
	}
	return s
}

func (d *det) streaming() int {
	n := 0
	for _, s := range d.tab.s {
		if s.mode == modeStreaming {
			n++
		}
	}
	return n
}

const MiB = 1 << 20

func TestDetectSequential(t *testing.T) {
	d := newDet(t, MiB)
	// Alone on the file: the low threshold (2 blocks) applies.
	s := d.seq(0, 2*MiB-128<<10, 8e6)
	if s.mode != modeCandidate {
		t.Fatal("streaming before 2 MiB")
	}
	s = d.seq(2*MiB-128<<10, 3*MiB, 8e6)
	if s.mode != modeStreaming || s.pos != 3*MiB {
		t.Fatalf("mode %v pos %d after 3 MiB", s.mode, s.pos)
	}
	if len(d.entered) != 1 || len(d.tab.s) != 1 {
		t.Fatalf("entered %d, streams %d", len(d.entered), len(d.tab.s))
	}
}

func TestDetectSequentialThreshold(t *testing.T) {
	d := newDet(t, MiB)
	// Something else on the file has made progress: the full
	// threshold of 4 MiB applies.
	d.seq(500*MiB, 502*MiB, 8e6)
	d.entered = nil
	d.tab.s[0].mode = modeCandidate
	d.tab.warm = false
	other := d.tab.s[0]
	other.lastSeen = d.clk.now()
	s := d.seq(0, 3*MiB, 1e9) // fast, so the other stays recent
	if s.mode != modeCandidate {
		t.Fatalf("streaming after 3 MiB while another stream competes")
	}
	s = d.seq(3*MiB, 4*MiB+128<<10, 1e9)
	if s.mode != modeStreaming || s.pos != 4*MiB+128<<10 {
		t.Fatalf("mode %v pos %d after 4 MiB", s.mode, s.pos)
	}
}

// Reads that arrive out of order (async readahead: 12 × 128 KiB in
// flight) and gaps of pages the kernel had keep one stream.
func TestDetectReorderAndGaps(t *testing.T) {
	d := newDet(t, 64<<10)
	r := rand.New(rand.NewSource(1))
	const piece = 128 << 10
	for base := int64(0); base < 30*MiB; base += 12 * piece {
		order := r.Perm(12)
		for _, i := range order {
			d.read(base+int64(i)*piece, piece, time.Millisecond)
		}
	}
	if len(d.tab.s) != 1 {
		t.Fatalf("%d streams after reordered reads", len(d.tab.s))
	}
	s := d.tab.s[0]
	if s.pos != 30*MiB || s.mode != modeStreaming {
		t.Fatalf("pos %d mode %v", s.pos, s.mode)
	}
	// Gaps: every other 1 MiB is in the kernel's page cache.
	for off := int64(30 * MiB); off < 64*MiB; off += 2 * MiB {
		d.seq(off, off+MiB, 1e9)
	}
	if len(d.tab.s) != 1 || s.pos != 63*MiB {
		t.Fatalf("%d streams, pos %d after gaps", len(d.tab.s), s.pos)
	}
}

// MP4 with the index at the end: start, end, start again.
func TestDetectMoov(t *testing.T) {
	d := newDet(t, MiB)
	size := int64(4000 * MiB)
	d.read(0, 64<<10, time.Millisecond)
	d.read(size-2*MiB, 2*MiB, time.Millisecond)
	s := d.seq(64<<10, 8*MiB, 8e6)
	if s.mode != modeStreaming || s.start != 0 {
		t.Fatalf("mode %v start %d", s.mode, s.start)
	}
	if len(d.tab.s) != 2 || d.streaming() != 1 {
		t.Fatalf("%d streams, %d streaming", len(d.tab.s), d.streaming())
	}
}

// A seek while streaming: the new candidate gets a warm start.
func TestDetectSeek(t *testing.T) {
	d := newDet(t, MiB)
	old := d.seq(0, 30*MiB, 8e6)
	if old.mode != modeStreaming {
		t.Fatal("not streaming")
	}
	s := d.read(700*MiB, 128<<10, time.Millisecond)
	if s == old || s.threshold != earlyThreshold(MiB) {
		t.Fatalf("seek: same stream %v, threshold %d", s == old, s.threshold)
	}
	// The old stream is recent and competes, but the file was
	// streamed: 2 MiB (2 blocks) instead of 4 MiB.
	s = d.seq(700*MiB+128<<10, 702*MiB, 8e6)
	if s.mode != modeStreaming {
		t.Fatal("no warm start after the seek")
	}
}

// Thumbnails, scrubbing: many random reads never make a stream.
func TestDetectRandomSeeks(t *testing.T) {
	d := newDet(t, 64<<10)
	r := rand.New(rand.NewSource(2))
	for i := 0; i < 50; i++ {
		d.read(r.Int63n(200*MiB), 64<<10, 10*time.Millisecond)
	}
	if len(d.entered) != 0 {
		t.Fatalf("%d streams after random reads", len(d.entered))
	}
	if len(d.tab.s) > maxStreams {
		t.Fatalf("%d streams in the table", len(d.tab.s))
	}
}

// Two readers of one file, their reads interleaved.
func TestDetectTwoStreams(t *testing.T) {
	d := newDet(t, MiB)
	const piece = 128 << 10
	a, b := int64(0), int64(1000*MiB)
	for i := 0; i < 80; i++ {
		d.read(a, piece, 5*time.Millisecond)
		d.read(b, piece, 5*time.Millisecond)
		a += piece
		b += piece
	}
	if len(d.tab.s) != 2 || d.streaming() != 2 {
		t.Fatalf("%d streams, %d streaming", len(d.tab.s), d.streaming())
	}
	for _, s := range d.tab.s {
		if s.pos != s.start+80*piece {
			t.Fatalf("stream from %d at %d", s.start, s.pos)
		}
	}
}

// A pause of 30 s: idle, then the same stream goes on.
func TestDetectPause(t *testing.T) {
	d := newDet(t, MiB)
	s := d.seq(0, 8*MiB, 8e6)
	d.clk.add(30 * time.Second)
	if !s.isIdle(d.clk.now()) {
		t.Fatal("not idle after 30 s")
	}
	s2 := d.seq(8*MiB, 9*MiB, 8e6)
	if s2 != s || s.mode != modeStreaming || s.isIdle(d.clk.now()) {
		t.Fatal("did not resume the stream")
	}
	// After streamForget the stream is gone.
	d.clk.add(streamForget)
	d.tab.forget(d.clk.now())
	if len(d.tab.s) != 0 {
		t.Fatal("stream not forgotten")
	}
}

// A player resuming a film: header, index at the end, then streaming
// from the middle, with no history. Streaming mode within 4 MiB.
func TestDetectJumpIntoMiddle(t *testing.T) {
	for _, bs := range []int64{64 << 10, MiB} {
		d := newDet(t, bs)
		size := int64(4000 * MiB)
		d.read(0, 64<<10, 2*time.Millisecond)
		d.read(size-64<<10, 64<<10, 2*time.Millisecond)
		mid := size / 2
		var s *stream
		const piece = 128 << 10
		for off := mid; off < mid+4*MiB && len(d.entered) == 0; off += piece {
			s = d.read(off, piece, 10*time.Millisecond)
		}
		if len(d.entered) != 1 || d.entered[0] != s || s.start != mid {
			t.Fatalf("bs %d: no stream within 4 MiB of the jump", bs)
		}
		if got := s.pos - mid; got > 4*MiB {
			t.Fatalf("bs %d: streaming after %d bytes", bs, got)
		}
	}
	// Same with the blocks before the jump point cached (the film was
	// watched up to here): the warm threshold applies at once.
	d := newDet(t, MiB)
	d.read(0, 64<<10, time.Millisecond)
	d.read(100*MiB, 64<<10, time.Millisecond)
	d.tab.s[0].matched = 3 * MiB // pretend both made progress, so they compete
	d.tab.s[1].matched = 3 * MiB
	d.env.prevCached = true
	s := d.read(2000*MiB, 128<<10, time.Millisecond)
	if s.threshold != earlyThreshold(MiB) {
		t.Fatalf("threshold %d with the blocks before cached", s.threshold)
	}
}

// The rate is the progress of the front per second while reading;
// pauses do not count.
func TestDetectRate(t *testing.T) {
	d := newDet(t, MiB)
	s := d.seq(0, 16*MiB, 8e6) // 2 s
	if s.rate.known() {
		t.Fatal("rate known after 2 s")
	}
	s = d.seq(16*MiB, 48*MiB, 8e6) // 4 s more
	if r := s.rate.get(); !near(r, 8e6, 0.05) {
		t.Fatalf("rate %.0f, want 8 MB/s", r)
	}
	// A pause of 30 s, then on at the same tempo.
	d.clk.add(30 * time.Second)
	s = d.seq(48*MiB, 64*MiB, 8e6)
	if r := s.rate.get(); !near(r, 8e6, 0.05) {
		t.Fatalf("rate %.0f after a pause, want 8 MB/s", r)
	}
	// Faster: the EWMA (time constant about 5 s) follows.
	s = d.seq(64*MiB, 320*MiB, 16e6) // 17 s
	if r := s.rate.get(); !near(r, 16e6, 0.05) {
		t.Fatalf("rate %.0f after speeding up, want 16 MB/s", r)
	}
	// After a seek the new stream inherits the rate.
	n := d.read(1000*MiB, 128<<10, time.Millisecond)
	if n == s || !n.rate.known() || !near(n.rate.get(), s.rate.get(), 0.01) {
		t.Fatalf("new stream rate %.0f, old %.0f", n.rate.get(), s.rate.get())
	}
}

// A player that reads in bursts (Kodi: fill the buffer, then wait):
// the pauses between them do not pull the rate down (it is that of the
// bursts, at most; the window cap keeps that in bounds).
func TestDetectBursts(t *testing.T) {
	d := newDet(t, MiB)
	var s *stream
	for off := int64(0); off < 160*MiB; off += 8 * MiB {
		s = d.seq(off, off+8*MiB, 40e6) // 0.2 s
		d.clk.add(2 * time.Second)
	}
	if r := s.rate.get(); r < 8e6 || r > 45e6 {
		t.Fatalf("rate %.0f for bursts of 40 MB/s every 2 s", r)
	}
}

// Bulk or paced: the part of the time client reads waited.
func TestDetectBulk(t *testing.T) {
	d := newDet(t, MiB)
	s := d.read(0, 128<<10, 0)
	for i := 0; i < 100; i++ {
		s.waits.add(d.clk.now(), 80*time.Millisecond)
		s = d.read(int64(i+1)*128<<10, 128<<10, 100*time.Millisecond)
	}
	if !s.isBulk(d.clk.now()) {
		t.Fatalf("waiting 80 %% of the time is not bulk (%.2f)", s.waits.frac(d.clk.now(), s.created))
	}
	for i := 100; i < 220; i++ {
		s.waits.add(d.clk.now(), 5*time.Millisecond)
		s = d.read(int64(i+1)*128<<10, 128<<10, 100*time.Millisecond)
	}
	if s.isBulk(d.clk.now()) {
		t.Fatalf("waiting 5 %% of the time is bulk (%.2f)", s.waits.frac(d.clk.now(), s.created))
	}
}
