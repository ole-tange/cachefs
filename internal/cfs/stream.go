// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"math"
	"time"
)

// Detection of streaming access. Only the access pattern is used,
// never names or contents: cachefs may sit below encfs and see
// encrypted names, and the pattern is the same for films, music, disk
// images and logs.
//
// Each loaded file has a table of up to maxStreams streams (like ZFS'
// zfetch). A read that lands near the front of a stream continues it,
// with room for reads that the kernel sends out of order (async
// readahead: up to 12 × 128 KiB in flight) and for gaps (pages the
// kernel already had). Any other read starts a new stream, a
// candidate, which replaces the stream that was used least recently: a
// seek, or a second reader of the same file. A candidate does not need
// to start at offset 0: a player that resumes a film reads the header,
// the index at the end, and then streams from the middle; that gives
// three candidates, and the third becomes a stream.
//
// A candidate enters streaming mode when it has read streamThreshold
// bytes that moved its front forward (counted in bytes, not reads: the
// kernel reads 128 KiB at a time; gaps do not count, so random reads
// that happen to land a bit ahead of a stream do not make one). The
// threshold is lower
// when nothing else on the file competes, and right after a seek in a
// file that was streamed (warm start) or when the blocks just before
// the new position are cached (a resumed film). A stream that sees no
// reads for streamIdle is idle: nothing more is prefetched for it.
//
// The table is bookkeeping only; the prefetcher (pool.go) decides what
// to fetch from it. Times come from the caller, so tests can use a
// clock of their own.

const maxStreams = 4

var (
	// streamThreshold: forward progress that makes a candidate a
	// stream.
	streamThreshold int64 = 4 << 20
	// streamWarmThreshold: the threshold after a seek in a file that
	// was streamed, or when the blocks before the start are cached,
	// and when no other stream on the file competes (at least two
	// blocks, though).
	streamWarmThreshold int64 = 1 << 20
	// streamBackTol: reads this far behind the front of a stream
	// still belong to it (reordering).
	streamBackTol int64 = 4 << 20
	// streamFwdTol: reads this far beyond the front (or beyond what
	// was prefetched) still belong to it (gaps).
	streamFwdTol int64 = 2 << 20
	// streamIdle: a stream without reads for this long gets no more
	// prefetch.
	streamIdle = 10 * time.Second
	// streamForget: a stream without reads for this long leaves the
	// table.
	streamForget = 60 * time.Second
)

type streamMode uint8

const (
	modeCandidate streamMode = iota
	modeStreaming
)

// stream is one sequential reader of a file.
type stream struct {
	tab       *streamTable
	id        uint64
	start     int64      // lowest offset read while a candidate
	pos       int64      // high-water mark: largest end of a read
	matched   int64      // bytes read that moved pos forward
	mode      streamMode // candidate or streaming
	threshold int64      // progress needed for streaming mode
	seq       bool       // read on closely from start, or started at 0
	created   time.Time
	lastSeen  time.Time // last read that belonged to the stream

	rate   rateEst // consumption: progress of pos per second
	waits  waitWin // time client reads waited for backing, last 10 s
	stalls int     // client reads in streaming mode that waited

	// Prefetch state, owned by the prefetcher (under its mu).
	window   int64  // streaming: prefetch distance in bytes
	growMark int64  // streaming: the window doubles when pos gets here
	wasteCap int64  // streaming: cap after prefetch was evicted unread
	refill   bool   // streaming: filling the window up (hysteresis)
	ahead    []span // streaming: prefetched ranges at or after pos
	aheadB   int64  // bytes in ahead
	claimB   int64  // bytes claimed by reads in flight
	next     int64  // prefetch is claimed up to here
	limit    int64  // candidate: read-ahead up to here
	size     int64  // backing size of the file when last seen
	inflight int    // chunks being fetched
	heapIdx  int    // index in the prefetcher's queue, -1 if not queued
	deadline time.Time
	idle     bool      // marked idle (logged, prefetch dropped)
	errUntil time.Time // no prefetch until then: it failed
	path     string    // for status and log
	logged   time.Time // last log line about the stream
}

type span struct{ a, b int64 }

// streamTable holds the streams of one file.
type streamTable struct {
	st *fileState
	s  []*stream
	// warm: a stream on this file was in streaming mode; a new
	// candidate (after a seek) gets the low threshold and its rate.
	warm bool
	rate rateEst
}

// detEnv is what the detector needs to know besides the read.
type detEnv struct {
	bs        int64
	streaming bool // streaming mode allowed
	// prevCached: the blocks just before the read are cached (the
	// file was read up to here before).
	prevCached bool
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// fwdTol is how far beyond its front a read still belongs to s.
func (s *stream) fwdTol(bs int64) int64 {
	return max(streamFwdTol, 2*bs, s.window)
}

// match returns the stream the read at off continues, or nil.
func (t *streamTable) match(off, bs int64) *stream {
	var best *stream
	var bestD int64
	for _, s := range t.s {
		lo := s.pos - streamBackTol
		hi := max(s.pos, s.next) + s.fwdTol(bs)
		if off < lo || off > hi {
			continue
		}
		if d := abs64(off - s.pos); best == nil || d < bestD {
			best, bestD = s, d
		}
	}
	return best
}

// seqGap: a read at most this far beyond the front of a stream
// continues it closely (two kernel reads out of order).
func seqGap(bs int64) int64 { return max(2*bs, 256<<10) }

// earlyThreshold is the threshold for a candidate that is alone.
func earlyThreshold(bs int64) int64 { return max(streamWarmThreshold, 2*bs) }

// competed reports whether another stream on the file has made
// progress recently: then a candidate needs the full threshold.
func (t *streamTable) competed(s *stream, now time.Time, bs int64) bool {
	for _, o := range t.s {
		if o != s && o.matched >= earlyThreshold(bs) && now.Sub(o.lastSeen) < streamIdle {
			return true
		}
	}
	return false
}

// observe records a client read of [off, end) at time now. It returns
// the stream the read belongs to, whether that stream is new, the
// stream the new one replaced (if any), and whether the stream entered
// streaming mode with this read.
func (t *streamTable) observe(off, end int64, now time.Time, env detEnv) (s *stream, created bool, gone *stream, entered bool) {
	bs := env.bs
	t.forget(now)
	if s = t.match(off, bs); s == nil {
		s = &stream{
			tab: t, start: off, pos: end, matched: end - off, next: end, limit: end,
			seq: off == 0, created: now, lastSeen: now, heapIdx: -1,
			threshold: streamThreshold,
		}
		if t.warm || env.prevCached {
			s.threshold = earlyThreshold(bs)
		}
		s.rate.progress(off, end, now)
		created = true
		if len(t.s) < maxStreams {
			t.s = append(t.s, s)
		} else {
			old := 0
			for i, o := range t.s {
				if o.lastSeen.Before(t.s[old].lastSeen) {
					old = i
				}
			}
			gone = t.s[old]
			t.s[old] = s
		}
		if t.warm {
			// Same file, same reader most likely: same tempo.
			s.rate.inherit(t.rate)
		}
	} else {
		if s.mode == modeCandidate && off < s.start {
			s.start = off
		}
		if end > s.pos {
			// Read-ahead only for a read that continues the stream
			// closely, not one that lands somewhere ahead.
			if off <= s.pos+seqGap(bs) {
				s.seq = true
			}
			s.matched += end - max(off, s.pos)
			s.rate.progress(s.pos, end, now)
			s.pos = end
		}
		s.lastSeen = now
		s.idle = false
	}
	if s.mode == modeStreaming && s.rate.known() {
		t.rate = s.rate
	}
	if s.mode == modeCandidate && env.streaming && s.seq {
		th := s.threshold
		if !t.competed(s, now, bs) {
			th = min(th, earlyThreshold(bs))
		}
		if s.matched >= th {
			s.mode = modeStreaming
			t.warm = true
			entered = true
		}
	}
	return s, created, gone, entered
}

// isIdle reports whether s has had no reads for streamIdle.
func (s *stream) isIdle(now time.Time) bool { return now.Sub(s.lastSeen) >= streamIdle }

// forget drops streams without reads for streamForget, unless the
// prefetcher still has reads in flight for them.
func (t *streamTable) forget(now time.Time) {
	k := 0
	for _, s := range t.s {
		if now.Sub(s.lastSeen) < streamForget || s.inflight > 0 || s.heapIdx >= 0 {
			t.s[k] = s
			k++
		}
	}
	for i := k; i < len(t.s); i++ {
		t.s[i] = nil
	}
	t.s = t.s[:k]
}

// trimAhead forgets prefetched ranges the reader has passed.
func (s *stream) trimAhead() {
	k := 0
	for _, r := range s.ahead {
		if r.b <= s.pos {
			s.aheadB -= r.b - r.a
			continue
		}
		if r.a < s.pos {
			s.aheadB -= s.pos - r.a
			r.a = s.pos
		}
		s.ahead[k] = r
		k++
	}
	s.ahead = s.ahead[:k]
}

// addAhead records that [a, b) was prefetched for s.
func (s *stream) addAhead(a, b int64) {
	if a < s.pos {
		a = s.pos
	}
	if b <= a {
		return
	}
	i := len(s.ahead)
	for i > 0 && s.ahead[i-1].a > a {
		i--
	}
	s.ahead = append(s.ahead, span{})
	copy(s.ahead[i+1:], s.ahead[i:])
	s.ahead[i] = span{a, b}
	s.aheadB += b - a
}

// rateEst measures how fast a stream consumes: the progress of its
// high-water mark (not the bytes of the reads, which reordering and the
// kernel's page cache distort), in buckets of about 1 s, smoothed with
// an EWMA of time constant 5 s. Time without progress (pause, a full
// player buffer) does not count, so a pause does not pull the rate
// towards 0, and the rate is the tempo of the reader while it reads.
type rateEst struct {
	bStart time.Time // start of the current bucket
	bPos   int64     // pos at the start of the bucket
	last   time.Time // last progress
	lastP  int64     // pos after the last progress
	ewma   float64   // bytes per second
	secs   float64   // seconds measured
}

// rateKnown: seconds of measurement before the rate is used.
const rateKnown = 3

// progress records that pos moved from p0 to p1 at now.
func (r *rateEst) progress(p0, p1 int64, now time.Time) {
	switch {
	case r.bStart.IsZero():
		r.bStart, r.bPos = now, p0
	case now.Sub(r.last) > time.Second:
		// No progress for a while: close the bucket at the last
		// progress and start a new one here.
		r.sample(r.lastP-r.bPos, max(r.last.Sub(r.bStart), 100*time.Millisecond))
		r.bStart, r.bPos = now, p0
	case now.Sub(r.bStart) >= time.Second:
		r.sample(p1-r.bPos, now.Sub(r.bStart))
		r.bStart, r.bPos = now, p1
	}
	r.last, r.lastP = now, p1
}

func (r *rateEst) sample(n int64, d time.Duration) {
	if n <= 0 || d <= 0 {
		return
	}
	v := float64(n) / d.Seconds()
	if r.secs == 0 {
		r.ewma = v
	} else {
		w := 1 - math.Pow(0.8, d.Seconds())
		r.ewma += w * (v - r.ewma)
	}
	r.secs += d.Seconds()
}

// inherit takes over the rate of an earlier stream of the file, but
// not its buckets.
func (r *rateEst) inherit(o rateEst) {
	r.ewma, r.secs = o.ewma, o.secs
}

func (r *rateEst) known() bool { return r.secs >= rateKnown }

// get returns the rate in bytes per second, 0 if not known yet.
func (r *rateEst) get() float64 {
	if !r.known() {
		return 0
	}
	return r.ewma
}

// waitWin sums the time client reads waited for backing in the last
// 10 seconds, in buckets of one second.
type waitWin struct {
	sec [10]int64 // unix second of the bucket
	ns  [10]int64
}

func (w *waitWin) add(now time.Time, d time.Duration) {
	s := now.Unix()
	i := s % int64(len(w.sec))
	if w.sec[i] != s {
		w.sec[i], w.ns[i] = s, 0
	}
	w.ns[i] += int64(d)
}

// frac returns the part of the last 10 s (or of the time since since,
// if shorter) that reads waited.
func (w *waitWin) frac(now, since time.Time) float64 {
	s := now.Unix()
	var tot int64
	for i := range w.sec {
		if s-w.sec[i] < int64(len(w.sec)) {
			tot += w.ns[i]
		}
	}
	span := min(now.Sub(since), time.Duration(len(w.sec))*time.Second)
	if span < time.Second {
		span = time.Second
	}
	return float64(tot) / float64(span)
}

// bulkWait: a stream whose reads waited for backing more than this part
// of the time reads faster than backing delivers: bulk (a copy), not a
// stream with a tempo of its own.
const bulkWait = 0.5

func (s *stream) isBulk(now time.Time) bool { return s.waits.frac(now, s.created) > bulkWait }
