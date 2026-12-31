// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"container/heap"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Prefetching of file data in the background. A client read fetches
// only the blocks it asks for; everything else is fetched by a global
// pool of workers, one chunk per backing read, so a client that needs a
// block being prefetched waits for one chunk at most (through
// fileState.fetching, like any other fetch).
//
// What is fetched comes from the stream tables (stream.go):
//
//   - a candidate that reads sequentially gets the ordinary --read-ahead:
//     read_ahead blocks after its last read;
//   - a stream in streaming mode gets a window: prefetch is kept up to
//     window bytes ahead of its position (cached blocks are skipped and
//     do not count). The window starts small, max(read_ahead, 2) blocks,
//     and doubles each time the reader has used half of it, and at once
//     when a client read had to wait for backing (a stall), up to its
//     goal. Prefetch is driven by the position: when the reader pauses,
//     so does the prefetch. The window is refilled when it is down to
//     3/4, so the backing sees chunks, not single blocks.
//
// The goal depends on how the stream reads (stream.go measures its
// rate, backing.go the backing's bandwidth BW and latency L):
//
//   - paced (a player: its reads seldom wait for backing): a lead in
//     time, rate × (lead + chunk time) + chunk × inflight;
//   - bulk (a copy: its reads wait for backing more than half the
//     time): only enough to keep the backing busy, max(2 × BW × L,
//     4 chunks), at most 32 MiB, so a copy of 50 GB does not fill the
//     cache with prefetch;
//   - until the rate is known (3 s), the window only doubles;
//
// and it is at most max_ahead.
//
// Scheduling: one queue for all streams, earliest deadline first (the
// time the reader gets to the next chunk at its rate), so concurrent
// streams share the backing by need and slow down alike when it is too
// slow. A chunk is clamp(BW × 2 s, block, 1 MiB): on a slow link (500
// KB/s, or slower) a seek waits at most about 2 s for the chunk in flight (but at
// least one block: use a small --block-size there). Prefetch reads at a
// time, per stream and in all: 1 + ceil(BW × L / chunk − 1/4), 1 to 4,
// at most jobs: enough to cover the bandwidth-delay product, and a
// single read on a slow link, where more reads at a time do not add
// bandwidth but delay the next client read. Client reads go first:
// they never wait for a worker, and while one is fetching, workers
// hold back chunks whose deadline is more than 2 chunk times away.
//
// A seek (a new candidate) drops what was planned for the other
// streams of the file; reads in flight finish. A stream without reads
// for 10 s gets nothing more. When the file is closed, prefetch that is
// planned or running goes on for close_grace (players and file servers
// close and reopen), and the stream table and the backing file's fd
// are kept for 30 s, so a reopen continues where it was (an open over
// sshfs with 300 ms latency costs a second or more).
//
// The rate setting caps the bandwidth of all prefetch (client reads
// are not capped): each prefetch read reserves its transfer time at
// the cap before it starts, and gives back the time of cached blocks
// it skipped; the window and chunk sizes are then planned with the cap
// as the bandwidth. A stream in streaming mode gets FADV_SEQUENTIAL on
// its backing fd once, so NFS or sshfs below reads further ahead. When
// a prefetch read fails, the stream gets no prefetch for errorPause;
// the client's own reads report the error.
//
// Locking: prefetcher.mu may be taken while fs.statesMu is held; while
// it is held, only backingStats.mu and the LRU's mu are taken.

const (
	defaultPrefetchJobs = 4
	// workerIdle: a worker without work exits after this long.
	workerIdle = 5 * time.Second
	// maxChunk is the largest prefetch read.
	maxChunk = 1 << 20
	// recentKeep: how long the streams and the backing fd of a closed
	// file are kept.
	recentKeep = 30 * time.Second
	// maxHeldFds: backing fds of closed files kept open at most.
	maxHeldFds = 16
	// maxGraces: closed files that prefetch goes on for at most.
	maxGraces = 64
	// errorPause: a stream whose prefetch failed gets no prefetch for
	// this long.
	errorPause = 5 * time.Second
	// logEvery: at most one log line per file per this long.
	logEvery = time.Minute
	// chunkSecs: a prefetch read takes about this long at most (but
	// it reads one block at least).
	chunkSecs = 2
	// bulkMaxAhead: the largest window of a bulk stream.
	bulkMaxAhead = 32 << 20
	// maxInflight: the most prefetch reads of one stream at a time.
	maxInflight = 4
	// overloadAfter: a warning is logged when the streams have read
	// faster than backing delivers for this long.
	overloadAfter = 10 * time.Second
)

type prefetcher struct {
	fs *FS

	mu      sync.Mutex
	set     pfSettings
	queue   streamHeap // streams with work, earliest deadline first
	tables  map[*streamTable]struct{}
	workers int // running workers
	idle    int // workers waiting for work
	running int // prefetch reads in flight
	closed  bool
	wake    chan struct{}
	nextID  uint64

	graces map[*fileState]*time.Timer // closed files still prefetching
	recent map[uint64]recentTable     // streams of closed files
	held   map[uint64]heldFd          // backing fds of closed files

	link     linkParams // cached for linkTTL
	linkAt   time.Time
	rateAt   time.Time // rate cap: when the next prefetch read may start
	active   int       // streams in streaming mode, cached for linkTTL
	activeAt time.Time

	overSince  time.Time // streams read faster than backing since
	overLogged time.Time
}

// linkParams describe the backing as the prefetcher uses it.
type linkParams struct {
	bw       float64       // bandwidth, bytes per second; 0 = unknown
	capped   bool          // bw is the rate cap, not the backing's
	lat      time.Duration // latency
	tc       time.Duration // duration of a chunk read
	chunk    int64         // size of a prefetch read
	inflight int           // prefetch reads at a time
}

const linkTTL = 100 * time.Millisecond

type recentTable struct {
	t  *streamTable
	bt btime
	at time.Time
}

type heldFd struct {
	fd  int
	seq bool // FADV_SEQUENTIAL given
	bt  btime
	at  time.Time
}

// later returns the later of two times.
func later(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

func newPrefetcher(fs *FS) *prefetcher {
	return &prefetcher{
		fs:     fs,
		set:    settingsFromConfig(&fs.cfg),
		wake:   make(chan struct{}, 64),
		tables: map[*streamTable]struct{}{},
		graces: map[*fileState]*time.Timer{},
		recent: map[uint64]recentTable{},
		held:   map[uint64]heldFd{},
	}
}

// Settings returns the prefetch settings as key=value lines.
func (fs *FS) PrefetchSettings() string {
	p := fs.pf
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.set.format()
}

// SetPrefetch changes prefetch settings from key=value lines. On an
// unknown key or a bad value nothing is changed.
func (fs *FS) SetPrefetch(text string) error {
	p := fs.pf
	p.mu.Lock()
	ns, err := p.set.apply(text)
	if err != nil {
		p.mu.Unlock()
		return err
	}
	old := p.set
	p.set = ns
	if ns.rate != old.rate {
		p.linkAt, p.rateAt = time.Time{}, time.Time{}
	}
	if ns.coldInsert != old.coldInsert {
		fs.lru.setColdInsert(ns.coldInsert)
	}
	if !ns.enabled || !ns.stream {
		for t := range p.tables {
			for _, s := range t.s {
				if !ns.enabled {
					p.cancelLocked(s)
				} else if s.mode == modeStreaming {
					s.mode = modeCandidate
					p.cancelLocked(s)
				}
			}
		}
	}
	p.kickLocked()
	p.mu.Unlock()
	if old != ns {
		fs.log.Printf("prefetch settings: %s", strings.ReplaceAll(strings.TrimSpace(ns.format()), "\n", " "))
	}
	return nil
}

// linkLocked returns the link parameters, measured at most linkTTL ago.
func (p *prefetcher) linkLocked(now time.Time) linkParams {
	if !p.linkAt.IsZero() && now.Sub(p.linkAt) < linkTTL {
		return p.link
	}
	b := p.fs.bstats
	bs := p.fs.bs
	lp := linkParams{bw: b.bandwidth()}
	if r := float64(p.set.rate); r > 0 && (lp.bw == 0 || r < lp.bw) {
		// Prefetch gets no more than the rate cap: plan with it.
		lp.bw, lp.capped = r, true
	}
	lp.lat, _ = b.latency()
	// A chunk: about chunkSecs of transfer, whole blocks, 1 MiB at
	// most; one block until the bandwidth is known.
	lp.chunk = bs
	if lp.bw > 0 {
		lp.chunk = max(bs, min(int64(lp.bw*chunkSecs), maxChunk)/bs*bs)
	}
	lp.tc = b.chunkTime(lp.chunk)
	bdp := lp.bw * lp.lat.Seconds()
	lp.inflight = min(max(1+int(math.Ceil(bdp/float64(lp.chunk)-0.25)), 1), maxInflight)
	p.link, p.linkAt = lp, now
	return lp
}

// chunkLocked is the size of one prefetch read, a multiple of the
// block size.
func (p *prefetcher) chunkLocked() int64 {
	return p.linkLocked(time.Now()).chunk
}

// wminLocked is the smallest window: the read-ahead, but 2 blocks at
// least.
func (p *prefetcher) wminLocked() int64 {
	return max(int64(p.set.readAhead), 2) * p.fs.bs
}

// coldInsert returns the LRU insertion point of prefetched data.
func (p *prefetcher) coldInsert() float64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.set.coldInsert
}

// capLocked is the largest window of s: max_ahead, and the active
// streams share half the cold segment of the LRU, so a stream's unread
// prefetch stays in front of what the evicter takes (lru.go, evict.go).
// After prefetch of s was evicted unread, its cap was halved.
func (p *prefetcher) capLocked(s *stream) int64 {
	c := p.set.maxAhead
	n := max(p.activeLocked(time.Now()), 1)
	c = min(c, int64((1-p.set.coldInsert)*float64(p.fs.capacity.Load())/2)/int64(n))
	if s.wasteCap > 0 {
		c = min(c, s.wasteCap)
	}
	return max(c, p.wminLocked())
}

// activeLocked returns the number of streams in streaming mode that are
// not idle, counted at most linkTTL ago.
func (p *prefetcher) activeLocked(now time.Time) int {
	if !p.activeAt.IsZero() && now.Sub(p.activeAt) < linkTTL {
		return p.active
	}
	n := 0
	for t := range p.tables {
		for _, s := range t.s {
			if s.mode == modeStreaming && !s.isIdle(now) {
				n++
			}
		}
	}
	p.active, p.activeAt = n, now
	return n
}

// wasted is called when the evicter dropped prefetched blocks of
// [a, b) of file ino that were never read: the stream they were
// prefetched for gets half the cap, so it fits in the cold segment.
func (p *prefetcher) wasted(ino uint64, a, b int64) {
	var msg string
	now := time.Now()
	p.mu.Lock()
	for t := range p.tables {
		if t.st == nil || t.st.ino != ino {
			continue
		}
		for _, s := range t.s {
			if s.mode != modeStreaming || b <= s.pos || a >= max(s.next, s.pos+s.window) {
				continue
			}
			c := max(min(p.capLocked(s), s.window)/2, p.wminLocked())
			if s.wasteCap == 0 || c < s.wasteCap {
				s.wasteCap = c
				s.window = min(s.window, c)
				if m := p.logLineLocked(s, now, "prefetch evicted unread; window cap"); m != "" {
					msg = m
				}
			}
			// The ranges are gone; the reader will need them.
			k := 0
			for _, r := range s.ahead {
				if r.b <= a || r.a >= b {
					s.ahead[k] = r
					k++
				} else {
					s.aheadB -= r.b - r.a
				}
			}
			s.ahead = s.ahead[:k]
		}
	}
	p.mu.Unlock()
	if msg != "" {
		p.fs.log.Print(msg)
	}
}

// goalLocked is the window s should grow to.
func (p *prefetcher) goalLocked(s *stream, now time.Time) int64 {
	lp := p.linkLocked(now)
	wmin := p.wminLocked()
	wcap := p.capLocked(s)
	var target int64
	switch {
	case s.isBulk(now):
		target = min(max(int64(2*lp.bw*lp.lat.Seconds()), 4*lp.chunk), bulkMaxAhead)
	case s.rate.known():
		target = int64(s.rate.get()*(p.set.lead+lp.tc).Seconds()) + lp.chunk*int64(lp.inflight)
	default:
		target = wcap
	}
	return max(min(target, wcap), wmin)
}

// inflightLocked is how many chunks may be fetched at a time, of one
// stream and in all.
func (p *prefetcher) inflightLocked() int {
	return min(p.linkLocked(time.Now()).inflight, p.set.jobs)
}

// effRateLocked is the rate at which s is expected to read on.
func (p *prefetcher) effRateLocked(s *stream, now time.Time) float64 {
	r := s.rate.get()
	if bw := p.linkLocked(now).bw; s.isBulk(now) || r == 0 {
		r = max(r, bw)
	}
	if r <= 0 {
		r = 10e6
	}
	return max(r, 1e3)
}

// closeGraceLocked is how long prefetch goes on after the last close.
func (p *prefetcher) closeGraceLocked() time.Duration {
	if g := p.set.closeGrace; g > 0 {
		return g
	}
	l, _ := p.fs.bstats.latency()
	return max(defaultCloseGrace, 20*l)
}

// observe is called after a client read of [off, end) of st, which
// waited the given time for backing. It feeds the file's stream table
// and plans the prefetch.
func (p *prefetcher) observe(st *fileState, off, end int64, waited time.Duration) {
	fs := p.fs
	bs := fs.bs
	st.mu.Lock()
	bsize := st.backingSize
	b := off / bs
	prevCached := b >= 1 && st.bits(b-1) != bNone && (b < 2 || st.bits(b-2) != bNone)
	st.mu.Unlock()
	now := time.Now()

	p.mu.Lock()
	if p.closed || !p.set.enabled {
		p.mu.Unlock()
		return
	}
	t := st.streams
	if t == nil {
		t = &streamTable{st: st}
		st.streams = t
		p.tables[t] = struct{}{}
	}
	s, created, gone, entered := t.observe(off, end, now, detEnv{bs: bs, streaming: p.set.stream, prevCached: prevCached})
	if created {
		p.nextID++
		s.id = p.nextID
	}
	s.size = bsize
	if gone != nil {
		p.cancelLocked(gone)
	}
	if created {
		// A seek: what was planned for the other streams is not
		// wanted any more. A stream that is still being read gets
		// its prefetch again with its next read.
		for _, o := range t.s {
			if o != s {
				p.cancelLocked(o)
			}
		}
	}
	if s.next < s.pos {
		s.next = s.pos
	}
	if entered {
		s.window = p.wminLocked()
		s.growMark = s.pos + s.window/2
		s.refill = true
	}
	if waited > 0 {
		s.waits.add(now, waited)
	}
	p.planLocked(s, now, waited > 0)
	p.mu.Unlock()
	if entered {
		path := fs.statePath(st)
		p.mu.Lock()
		s.path = path
		msg := p.logLineLocked(s, now, "streaming")
		p.mu.Unlock()
		if msg != "" {
			fs.log.Print(msg)
		}
	}
}

// logLineLocked returns a log line about s, or "" if the file had one
// within logEvery.
func (p *prefetcher) logLineLocked(s *stream, now time.Time, what string) string {
	if !s.logged.IsZero() && now.Sub(s.logged) < logEvery {
		return ""
	}
	for _, o := range s.tab.s {
		if o != s && !o.logged.IsZero() && now.Sub(o.logged) < logEvery {
			return ""
		}
	}
	s.logged = now
	msg := fmt.Sprintf("%s at %s, window %s", what, humanSize(float64(s.pos)), humanSize(float64(s.window)))
	if r := s.rate.get(); r > 0 {
		msg += ", rate " + humanRate(r)
	}
	return msg + ": " + s.logName()
}

func (s *stream) name() string {
	if s.path != "" {
		return fmt.Sprintf("%q", s.path)
	}
	if s.tab.st != nil {
		return fmt.Sprintf("ino %d", s.tab.st.ino)
	}
	return fmt.Sprintf("#%d", s.id)
}

// logName names s for the end of a log line.
func (s *stream) logName() string {
	if s.path != "" {
		return logName(s.path)
	}
	return s.name()
}

// statePath returns the path of a loaded file for messages.
func (fs *FS) statePath(st *fileState) string {
	if p, ok := fs.fdRel(st.fd); ok {
		return p
	}
	return fmt.Sprintf("ino %d", st.ino)
}

// planLocked updates the window of s after a read and queues work.
// stalled: the read waited for backing.
func (p *prefetcher) planLocked(s *stream, now time.Time, stalled bool) {
	bs := p.fs.bs
	switch s.mode {
	case modeCandidate:
		ra := int64(p.set.readAhead)
		if lp := p.linkLocked(now); lp.bw > 0 && lp.bw*chunkSecs < maxChunk {
			// A slow link: every block counts.
			ra = min(ra, 1)
		}
		if s.seq && ra > 0 {
			// ra blocks after the block the read ended in.
			lim := (s.pos+bs-1)/bs*bs + ra*bs
			s.limit = max(s.limit, min(lim, s.size))
		}
	case modeStreaming:
		goal := p.goalLocked(s, now)
		if stalled {
			s.stalls++
		}
		if s.pos >= s.growMark || stalled {
			s.window = min(2*s.window, goal)
			s.growMark = s.pos + s.window/2
		}
		s.window = max(min(s.window, goal), p.wminLocked())
		s.trimAhead()
		if s.aheadB+s.claimB < s.window*3/4 {
			s.refill = true
		}
	}
	p.scheduleLocked(s, now)
}

// cancelLocked drops the planned prefetch of s; reads in flight finish.
func (p *prefetcher) cancelLocked(s *stream) {
	s.limit = s.next
	s.refill = false
	if s.heapIdx >= 0 {
		heap.Remove(&p.queue, s.heapIdx)
	}
}

// hasWorkLocked reports whether s has a chunk to fetch now.
func (p *prefetcher) hasWorkLocked(s *stream) bool {
	if s.tab.st == nil || s.idle || s.inflight >= p.inflightLocked() || time.Now().Before(s.errUntil) {
		return false
	}
	if s.mode == modeStreaming {
		if s.aheadB+s.claimB >= s.window {
			s.refill = false
		}
		return s.refill && s.next < s.size
	}
	return s.next < s.limit
}

// busyLocked reports whether t has prefetch planned or running.
func (p *prefetcher) busyLocked(t *streamTable) bool {
	for _, s := range t.s {
		if s.inflight > 0 || p.hasWorkLocked(s) {
			return true
		}
	}
	return false
}

// scheduleLocked puts s in the queue if it has work, or takes it out.
func (p *prefetcher) scheduleLocked(s *stream, now time.Time) {
	if !p.hasWorkLocked(s) {
		if s.heapIdx >= 0 {
			heap.Remove(&p.queue, s.heapIdx)
		}
		return
	}
	// Earliest deadline first: when the reader gets to the next
	// chunk.
	r := p.effRateLocked(s, now)
	s.deadline = s.lastSeen.Add(time.Duration(float64(max(s.next-s.pos, 0)) / r * float64(time.Second)))
	if s.heapIdx >= 0 {
		heap.Fix(&p.queue, s.heapIdx)
	} else {
		heap.Push(&p.queue, s)
	}
	p.kickLocked()
}

// kickLocked wakes a worker, starting one if there are too few.
func (p *prefetcher) kickLocked() {
	if p.closed {
		return
	}
	if p.idle == 0 && p.workers < p.set.jobs && p.queue.Len() > 0 {
		p.workers++
		p.fs.wg.Add(1)
		go p.worker()
		return
	}
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// adopt gives a file that is being loaded the streams and backing fd it
// had when it was closed less than recentKeep ago. Caller holds
// fs.statesMu.
func (p *prefetcher) adopt(st *fileState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	if h, ok := p.held[st.ino]; ok {
		delete(p.held, st.ino)
		if h.bt == st.bt && st.bfd < 0 && now.Sub(h.at) < recentKeep {
			st.bfd, st.bfdSeq = h.fd, h.seq
		} else {
			unix.Close(h.fd)
		}
	}
	if r, ok := p.recent[st.ino]; ok {
		delete(p.recent, st.ino)
		if r.bt == st.bt && now.Sub(r.at) < recentKeep && !p.closed {
			r.t.st = st
			st.streams = r.t
			p.tables[r.t] = struct{}{}
		}
	}
}

// detach is called when a file is unloaded: its streams and its
// backing fd are kept for recentKeep, unless the file is gone. Caller
// holds fs.statesMu.
func (p *prefetcher) detach(st *fileState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	gone := st.removed || st.gonePend
	if t := st.streams; t != nil {
		for _, s := range t.s {
			p.cancelLocked(s)
		}
		delete(p.tables, t)
		t.st = nil
		st.streams = nil
		if len(t.s) > 0 && !gone && !p.closed {
			p.recent[st.ino] = recentTable{t: t, bt: st.bt, at: time.Now()}
		}
	}
	if st.bfd >= 0 && !gone && !p.closed {
		if old, ok := p.held[st.ino]; ok {
			unix.Close(old.fd)
		}
		if len(p.held) >= maxHeldFds {
			var oldest uint64
			first := true
			for ino, h := range p.held {
				if first || h.at.Before(p.held[oldest].at) {
					oldest, first = ino, false
				}
			}
			unix.Close(p.held[oldest].fd)
			delete(p.held, oldest)
		}
		p.held[st.ino] = heldFd{fd: st.bfd, seq: st.bfdSeq, bt: st.bt, at: time.Now()}
		st.bfd = -1
	}
}

// forgetIno drops what is kept of a file that is gone. Caller holds
// fs.statesMu.
func (p *prefetcher) forgetIno(ino uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if h, ok := p.held[ino]; ok {
		unix.Close(h.fd)
		delete(p.held, ino)
	}
	delete(p.recent, ino)
}

// lastClose is called when the last handle of st is closed. If
// prefetch is planned or running, it goes on for close_grace: the
// caller's reference to st is kept until then, and lastClose returns
// true. Otherwise the planned prefetch is dropped.
func (p *prefetcher) lastClose(st *fileState) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := st.streams
	if t == nil {
		return false
	}
	grace := p.closeGraceLocked()
	if p.closed || grace <= 0 || !p.busyLocked(t) {
		for _, s := range t.s {
			p.cancelLocked(s)
		}
		return false
	}
	if tm := p.graces[st]; tm != nil {
		// Still in the grace of an earlier close: start it anew.
		if tm.Stop() {
			tm.Reset(grace)
		}
		return false
	}
	// Each file in its grace holds its fds: with many files closed at
	// once (small files read in parallel), only the first maxGraces
	// get one.
	if len(p.graces) >= maxGraces {
		for _, s := range t.s {
			p.cancelLocked(s)
		}
		return false
	}
	p.graces[st] = time.AfterFunc(grace, func() { p.graceEnd(st) })
	return true
}

// graceEnd ends the grace after the last close of st: planned prefetch
// is dropped unless the file was opened again, and the reference taken
// in lastClose is released.
func (p *prefetcher) graceEnd(st *fileState) {
	p.mu.Lock()
	delete(p.graces, st)
	if t := st.streams; t != nil && st.opens.Load() == 0 {
		for _, s := range t.s {
			p.cancelLocked(s)
		}
	}
	p.mu.Unlock()
	p.fs.putState(st)
}

// unpinLocked ends the grace of st early. It returns true if the
// caller must release the reference (the timer did not fire yet).
func (p *prefetcher) unpinLocked(st *fileState) bool {
	tm := p.graces[st]
	if tm == nil || !tm.Stop() {
		return false
	}
	delete(p.graces, st)
	if t := st.streams; t != nil {
		for _, s := range t.s {
			p.cancelLocked(s)
		}
	}
	return true
}

// unpinGone ends the grace of a file that lost its last name. Caller
// holds fs.statesMu; it returns true if the reference was dropped.
func (p *prefetcher) unpinGone(st *fileState) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.unpinLocked(st)
}

// close stops the prefetcher: no new work is started.
func (p *prefetcher) close() {
	p.mu.Lock()
	p.closed = true
	for p.queue.Len() > 0 {
		heap.Pop(&p.queue)
	}
	p.mu.Unlock()
}

// addWorker counts one more goroutine that Stop waits for, unless it is
// stopping already.
func (p *prefetcher) addWorker() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed {
		p.fs.wg.Add(1)
	}
	return !p.closed
}

// shutdown releases what the prefetcher holds, after the workers have
// stopped.
func (p *prefetcher) shutdown() {
	p.mu.Lock()
	var release []*fileState
	for st := range p.graces {
		if p.unpinLocked(st) {
			release = append(release, st)
		}
	}
	for ino, h := range p.held {
		unix.Close(h.fd)
		delete(p.held, ino)
	}
	p.recent = map[uint64]recentTable{}
	p.mu.Unlock()
	for _, st := range release {
		p.fs.putState(st)
	}
}

// janitor marks streams idle and drops what is kept too long.
func (p *prefetcher) janitor() {
	defer p.fs.wg.Done()
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-p.fs.stop:
			return
		case <-t.C:
			p.tick(time.Now())
		}
	}
}

func (p *prefetcher) tick(now time.Time) {
	var logs []string
	p.mu.Lock()
	// Do the streams read faster than backing delivers?
	var want float64
	stalled := false
	for t := range p.tables {
		for _, s := range t.s {
			if s.mode == modeStreaming && !s.isIdle(now) {
				want += s.rate.get()
				stalled = stalled || s.waits.frac(now, s.created) > 0
			}
		}
	}
	if lp := p.linkLocked(now); lp.bw > 0 && stalled && want > 0.9*lp.bw {
		if p.overSince.IsZero() {
			p.overSince = now
		}
		if now.Sub(p.overSince) >= overloadAfter && now.Sub(p.overLogged) >= logEvery {
			p.overLogged = now
			what := "backing too slow"
			if lp.capped {
				what = "prefetch rate cap too low"
			}
			logs = append(logs, fmt.Sprintf("%s: the streams read %s, backing gives %s", what, humanRate(want), humanRate(lp.bw)))
		}
	} else {
		p.overSince = time.Time{}
	}
	for t := range p.tables {
		for _, s := range t.s {
			if s.mode == modeStreaming && !s.idle && s.isIdle(now) {
				s.idle = true
				p.cancelLocked(s)
				if msg := p.logLineLocked(s, now, "idle"); msg != "" {
					logs = append(logs, msg)
				}
			}
		}
		t.forget(now)
	}
	for ino, h := range p.held {
		if now.Sub(h.at) >= recentKeep {
			unix.Close(h.fd)
			delete(p.held, ino)
		}
	}
	for ino, r := range p.recent {
		if now.Sub(r.at) >= recentKeep {
			delete(p.recent, ino)
		}
	}
	p.mu.Unlock()
	for _, l := range logs {
		p.fs.log.Print(l)
	}
}

// pfJob is one chunk to prefetch: blocks [b0, b1) of st.
type pfJob struct {
	s      *stream
	st     *fileState
	b0, b1 int64
	claim  int64 // bytes counted in s.claimB
	bytes  int64 // bytes counted against the rate cap
	seq    bool  // for a stream in streaming mode
}

func (p *prefetcher) worker() {
	defer p.fs.wg.Done()
	for {
		j, ok := p.next()
		if !ok {
			return
		}
		p.run(j)
	}
}

// next waits for a chunk to prefetch. It returns false when the worker
// should exit.
func (p *prefetcher) next() (pfJob, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	idleSince := time.Now()
	timer := time.NewTimer(workerIdle)
	defer timer.Stop()
	for {
		if p.closed || p.workers > p.set.jobs {
			p.workers--
			return pfJob{}, false
		}
		j, ok, retry := p.claimLocked(time.Now())
		if ok {
			return j, true
		}
		if p.queue.Len() == 0 && time.Since(idleSince) >= workerIdle {
			p.workers--
			return pfJob{}, false
		}
		if p.queue.Len() > 0 {
			idleSince = time.Now()
		}
		wait := workerIdle
		if retry > 0 {
			wait = retry
		}
		timer.Reset(wait)
		p.idle++
		p.mu.Unlock()
		select {
		case <-p.wake:
		case <-p.fs.stop:
		case <-timer.C:
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		p.mu.Lock()
		p.idle--
	}
}

// wakeOne wakes a waiting worker, if any.
func (p *prefetcher) wakeOne() {
	select {
	case p.wake <- struct{}{}:
	default:
	}
}

// claimLocked takes the next chunk of the stream with the earliest
// deadline. If there is work that must wait, retry says how long.
func (p *prefetcher) claimLocked(now time.Time) (pfJob, bool, time.Duration) {
	if p.queue.Len() == 0 || !p.set.enabled || !p.fs.backingAwake() {
		// Near-line and asleep: woken by touchBacking.
		return pfJob{}, false, 0
	}
	lp := p.linkLocked(now)
	if p.running >= p.inflightLocked() {
		return pfJob{}, false, 0
	}
	if fs := p.fs; fs.cachedBlocks.Load()*fs.bs > fs.capacity.Load() {
		// The evicter has not caught up: no new prefetch until it
		// has made room.
		fs.kickEvict()
		return pfJob{}, false, 20 * time.Millisecond
	}
	if !p.fs.space.fits(0, spaceLow) {
		// The same for the space on the disk.
		p.fs.kickEvict()
		return pfJob{}, false, 200 * time.Millisecond
	}
	if p.set.rate > 0 && now.Before(p.rateAt) {
		// The rate cap: the next read waits for its turn.
		return pfJob{}, false, min(p.rateAt.Sub(now), time.Second)
	}
	s := p.queue[0]
	if p.fs.demandInflight.Load() > 0 {
		// A client is fetching: it goes first, unless the chunk is
		// needed soon.
		if hold := s.deadline.Sub(now) - 2*lp.tc; hold > 0 {
			return pfJob{}, false, min(hold, 100*time.Millisecond)
		}
	}
	bs := p.fs.bs
	chunk := lp.chunk
	c0 := s.next / bs * bs
	c1 := min((c0/chunk+1)*chunk, (s.size+bs-1)/bs*bs)
	if s.mode == modeCandidate {
		c1 = min(c1, s.limit)
	} else {
		// Not beyond the window: the unread prefetch has to fit
		// in its share of the LRU's cold segment.
		room := s.window - s.aheadB - s.claimB
		c1 = min(c1, c0+max((room+bs-1)/bs*bs, bs))
	}
	j := pfJob{s: s, st: s.tab.st, b0: c0 / bs, b1: (c1 + bs - 1) / bs, bytes: c1 - c0, seq: s.mode == modeStreaming}
	if j.seq {
		j.claim = c1 - s.next
		s.claimB += j.claim
	}
	if r := p.set.rate; r > 0 {
		p.rateAt = later(p.rateAt, now).Add(time.Duration(float64(j.bytes) / float64(r) * float64(time.Second)))
	}
	s.next = c1
	s.inflight++
	p.running++
	p.scheduleLocked(s, now)
	return j, true, 0
}

// run fetches the missing blocks of one chunk.
func (p *prefetcher) run(j pfJob) {
	fs := p.fs
	var e syscall.Errno
	var got []span
	ok := fs.acquire(j.st)
	if ok {
		got, e = j.st.prefetchBlocks(j.b0, j.b1)
		if j.seq && len(got) > 0 {
			j.st.adviseSequential()
		}
		fs.putState(j.st)
	}
	var fetched int64
	for _, r := range got {
		fetched += r.b - r.a
	}
	now := time.Now()
	var release *fileState
	var msg string
	p.mu.Lock()
	s := j.s
	s.inflight--
	p.running--
	s.claimB -= j.claim
	if r := p.set.rate; r > 0 && fetched < j.bytes {
		// Cached blocks were skipped: give their time back.
		p.rateAt = p.rateAt.Add(-time.Duration(float64(j.bytes-fetched) / float64(r) * float64(time.Second)))
	}
	if s.mode == modeStreaming {
		for _, r := range got {
			s.addAhead(r.a, r.b)
		}
	}
	if !ok {
		p.cancelLocked(s)
	} else if e != 0 {
		// The client reads report the error; the prefetch waits.
		p.cancelLocked(s)
		s.errUntil = now.Add(errorPause)
		if s.logged.IsZero() || now.Sub(s.logged) >= logEvery {
			s.logged = now
			msg = fmt.Sprintf("prefetch: %v; paused for %v: %s", e, errorPause, s.logName())
		}
	}
	p.scheduleLocked(s, now)
	// A closed file whose prefetch is done needs no grace.
	if st := s.tab.st; st != nil && st.opens.Load() == 0 && p.graces[st] != nil && !p.busyLocked(s.tab) {
		if p.unpinLocked(st) {
			release = st
		}
	}
	p.mu.Unlock()
	if release != nil {
		fs.putState(release)
	}
	if msg != "" {
		fs.log.Print(msg)
	}
}

// acquire takes a reference to st if it is still loaded and in use.
func (fs *FS) acquire(st *fileState) bool {
	fs.statesMu.Lock()
	defer fs.statesMu.Unlock()
	if fs.states[st.ino] != st || st.refs <= 0 {
		return false
	}
	st.refs++
	return true
}

// prefetchBlocks fetches the blocks in [b0, b1) that are neither
// cached nor being fetched, and returns the byte ranges it fetched.
func (st *fileState) prefetchBlocks(b0, b1 int64) ([]span, syscall.Errno) {
	bs := st.fs.bs
	st.mu.Lock()
	if st.removed {
		st.mu.Unlock()
		return nil, 0
	}
	var runs [][2]int64
	for b := b0; b < b1 && b*bs < st.backingSize; b++ {
		if st.bits(b) != bNone || st.fetching[b] != nil {
			continue
		}
		if n := len(runs); n > 0 && runs[n-1][1] == b {
			runs[n-1][1] = b + 1
		} else {
			runs = append(runs, [2]int64{b, b + 1})
		}
	}
	if len(runs) == 0 {
		st.mu.Unlock()
		return nil, 0
	}
	c := make(chan struct{})
	for _, r := range runs {
		for b := r[0]; b < r[1]; b++ {
			st.fetching[b] = c
		}
	}
	st.mu.Unlock()

	var e syscall.Errno
	var got []span
	for _, r := range runs {
		n := (r[1] - r[0]) * bs
		if !st.fs.space.take(n, spaceFull) {
			e = syscall.ENOSPC
			break
		}
		e = st.fetch(r[0], r[1], true)
		st.fs.space.drop(n)
		if e != 0 {
			st.fs.space.sawFull(e)
			break
		}
		got = append(got, span{r[0] * bs, r[1] * bs})
	}

	st.mu.Lock()
	for _, r := range runs {
		for b := r[0]; b < r[1]; b++ {
			delete(st.fetching, b)
		}
	}
	close(c)
	st.mu.Unlock()
	return got, e
}

// streamStatus returns the status lines about streams.
func (p *prefetcher) streamStatus() (active int, lines []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	var ss []*stream
	for t := range p.tables {
		for _, s := range t.s {
			if s.mode == modeStreaming && !s.isIdle(now) {
				ss = append(ss, s)
			}
		}
	}
	sort.Slice(ss, func(i, j int) bool { return ss[i].id < ss[j].id })
	for _, s := range ss {
		r := s.rate.get()
		lead := "?"
		if r > 0 {
			lead = fmt.Sprintf("%.0fs", float64(max(s.next-s.pos, 0))/r)
		}
		// Sizes and rates have up to 4 digits plus a unit; pad them to
		// that width, and the lead to 3, so the columns line up from
		// stream to stream. The name comes last, as it varies most.
		lines = append(lines, fmt.Sprintf("pos=%-5s rate=%-8s lead=%-3s window=%-5s ahead=%-5s inflight=%d stalls=%d mode=%s %s",
			humanSize(float64(s.pos)), humanRate(r), lead, humanSize(float64(s.window)),
			humanSize(float64(s.aheadB)), s.inflight, s.stalls, s.modeName(now), s.name()))
	}
	return len(ss), lines
}

// modeName tells how s reads: paced, bulk, or warming (rate not known
// yet).
func (s *stream) modeName(now time.Time) string {
	switch {
	case s.isBulk(now):
		return "bulk"
	case s.rate.known():
		return "paced"
	}
	return "warming"
}

// streamHeap orders streams by the deadline of their next chunk.
type streamHeap []*stream

func (h streamHeap) Len() int           { return len(h) }
func (h streamHeap) Less(i, j int) bool { return h[i].deadline.Before(h[j].deadline) }
func (h streamHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].heapIdx = i
	h[j].heapIdx = j
}
func (h *streamHeap) Push(x any) {
	s := x.(*stream)
	s.heapIdx = len(*h)
	*h = append(*h, s)
}
func (h *streamHeap) Pop() any {
	old := *h
	n := len(old)
	s := old[n-1]
	old[n-1] = nil
	s.heapIdx = -1
	*h = old[:n-1]
	return s
}
