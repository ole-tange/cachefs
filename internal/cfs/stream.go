// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "time"

// Detection of sequential access. Only the access pattern is used,
// never names or contents: cachefs may sit below encfs and see
// encrypted names. Each loaded file has a table of up to maxStreams
// streams (like ZFS' zfetch). A read that lands near the front of a
// stream continues it, with room for reads that the kernel sends out of
// order (async readahead: up to 12 × 128 KiB in flight) and for gaps
// (pages the kernel already had). Any other read starts a new stream,
// which replaces the stream that was used least recently: a seek, or a
// second reader of the same file.
//
// The table is pure bookkeeping; the prefetcher (pool.go) decides what
// to fetch from it.

const maxStreams = 4

var (
	// streamBackTol: reads this far behind the front of a stream
	// still belong to it (reordering).
	streamBackTol int64 = 4 << 20
	// streamFwdTol: reads this far beyond the front still belong to
	// it (gaps of pages the kernel already had).
	streamFwdTol int64 = 2 << 20
)

// stream is one sequential reader of a file.
type stream struct {
	tab      *streamTable
	start    int64     // offset of the read that started the stream
	pos      int64     // high-water mark: largest end of a read
	seq      bool      // moved forward from start, or started at 0
	lastSeen time.Time // last read that belonged to the stream

	// Prefetch state, owned by the prefetcher (under its mu).
	next     int64 // prefetch is claimed up to here
	limit    int64 // prefetch up to here
	inflight int   // chunks being fetched
	heapIdx  int   // index in the prefetcher's queue, -1 if not queued
	deadline time.Time
}

// streamTable holds the streams of one file.
type streamTable struct {
	st *fileState
	s  []*stream
}

func abs64(x int64) int64 {
	if x < 0 {
		return -x
	}
	return x
}

// match returns the stream the read at off continues, or nil.
func (t *streamTable) match(off, bs int64) *stream {
	var best *stream
	var bestD int64
	for _, s := range t.s {
		lo := s.pos - streamBackTol
		hi := max(s.pos, s.next) + max(streamFwdTol, 2*bs)
		if off < lo || off > hi {
			continue
		}
		if d := abs64(off - s.pos); best == nil || d < bestD {
			best, bestD = s, d
		}
	}
	return best
}

// observe records a client read of [off, end) at time now. It returns
// the stream the read belongs to, whether that stream is new, and the
// stream the new one replaced, if any.
func (t *streamTable) observe(off, end int64, now time.Time, bs int64) (s *stream, created bool, gone *stream) {
	if s = t.match(off, bs); s != nil {
		if end > s.pos {
			s.pos = end
			s.seq = true
		}
		s.lastSeen = now
		return s, false, nil
	}
	s = &stream{tab: t, start: off, pos: end, next: end, limit: end, seq: off == 0, lastSeen: now, heapIdx: -1}
	if len(t.s) < maxStreams {
		t.s = append(t.s, s)
		return s, true, nil
	}
	old := 0
	for i, o := range t.s {
		if o.lastSeen.Before(t.s[old].lastSeen) {
			old = i
		}
	}
	gone = t.s[old]
	t.s[old] = s
	return s, true, gone
}
