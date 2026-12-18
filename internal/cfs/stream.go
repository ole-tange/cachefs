// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "time"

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
	seq       bool       // moved forward from start, or started at 0
	created   time.Time
	lastSeen  time.Time // last read that belonged to the stream

	// Prefetch state, owned by the prefetcher (under its mu).
	window   int64  // streaming: prefetch distance in bytes
	growMark int64  // streaming: the window doubles when pos gets here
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
	path     string    // for status and log
	logged   time.Time // last log line about the stream
}

type span struct{ a, b int64 }

// streamTable holds the streams of one file.
type streamTable struct {
	st *fileState
	s  []*stream
	// warm: a stream on this file was in streaming mode; a new
	// candidate (after a seek) gets the low threshold.
	warm bool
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
	} else {
		if s.mode == modeCandidate && off < s.start {
			s.start = off
		}
		if end > s.pos {
			s.matched += end - max(off, s.pos)
			s.pos = end
			s.seq = true
		}
		s.lastSeen = now
		s.idle = false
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
