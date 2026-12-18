// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"container/heap"
	"sync"
	"syscall"
	"time"
)

// Prefetching of file data in the background. A client read fetches
// only the blocks it asks for; the blocks after it are fetched by a
// global pool of workers, one chunk per backing read, so a client that
// needs a block being prefetched waits for one chunk at most (through
// fileState.fetching, like any other fetch).
//
// Locking: prefetcher.mu is a leaf lock. Nothing else is locked while
// it is held; it may be taken while fs.statesMu is held.

const (
	defaultPrefetchJobs = 4
	// workerIdle: a worker without work exits after this long.
	workerIdle = 5 * time.Second
	// maxChunk is the largest prefetch read.
	maxChunk = 1 << 20
)

type prefetcher struct {
	fs *FS

	mu      sync.Mutex
	queue   streamHeap // streams with work, earliest deadline first
	workers int        // running workers
	idle    int        // workers waiting for work
	closed  bool
	wake    chan struct{}
}

func newPrefetcher(fs *FS) *prefetcher {
	return &prefetcher{fs: fs, wake: make(chan struct{}, 64)}
}

// jobs is the largest number of prefetch reads at a time.
func (p *prefetcher) jobs() int {
	if j := p.fs.cfg.PrefetchJobs; j > 0 {
		return j
	}
	return defaultPrefetchJobs
}

// chunk is the size of one prefetch read, a multiple of the block size.
func (p *prefetcher) chunk() int64 {
	bs := p.fs.bs
	return max(bs, maxChunk/bs*bs)
}

// observe is called after a client read of [off, end) of st. It feeds
// the file's stream table and queues the read-ahead.
func (p *prefetcher) observe(st *fileState, off, end int64) {
	fs := p.fs
	bs := fs.bs
	st.mu.Lock()
	bsize := st.backingSize
	st.mu.Unlock()
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	t := st.streams
	if t == nil {
		t = &streamTable{st: st}
		st.streams = t
	}
	s, created, gone := t.observe(off, end, now, bs)
	if gone != nil {
		p.cancelLocked(gone)
	}
	if created {
		// A seek: what was planned for the other streams is not
		// wanted any more. A stream that is still being read gets
		// its read-ahead again with its next read.
		for _, o := range t.s {
			if o != s {
				p.cancelLocked(o)
			}
		}
	}
	if s.next < s.pos {
		s.next = s.pos
	}
	if ra := int64(fs.cfg.ReadAhead); s.seq && ra > 0 {
		// ra blocks after the block the read ended in.
		lim := (s.pos+bs-1)/bs*bs + ra*bs
		s.limit = max(s.limit, min(lim, bsize))
	}
	p.scheduleLocked(s, now)
}

// cancelLocked drops the planned prefetch of s; reads in flight finish.
func (p *prefetcher) cancelLocked(s *stream) {
	s.limit = s.next
	if s.heapIdx >= 0 {
		heap.Remove(&p.queue, s.heapIdx)
	}
}

// scheduleLocked puts s in the queue if it has work, or takes it out.
func (p *prefetcher) scheduleLocked(s *stream, now time.Time) {
	if s.next >= s.limit || s.inflight >= 1 || s.tab.st == nil {
		if s.heapIdx >= 0 {
			heap.Remove(&p.queue, s.heapIdx)
		}
		return
	}
	// The earliest deadline goes first: when the reader gets to the
	// next chunk, at an assumed 10 MB/s.
	s.deadline = s.lastSeen.Add(time.Duration(float64(max(s.next-s.pos, 0)) / 10e6 * float64(time.Second)))
	if s.heapIdx >= 0 {
		heap.Fix(&p.queue, s.heapIdx)
	} else {
		heap.Push(&p.queue, s)
	}
	p.kickLocked()
}

// kickLocked wakes a worker, starting one if there are too few.
func (p *prefetcher) kickLocked() {
	if p.idle == 0 && p.workers < p.jobs() && !p.closed {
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

// detachLocked forgets the streams of a file that is being unloaded.
// Caller holds fs.statesMu.
func (p *prefetcher) detach(st *fileState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := st.streams
	if t == nil {
		return
	}
	for _, s := range t.s {
		p.cancelLocked(s)
	}
	t.st = nil
	st.streams = nil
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

// pfJob is one chunk to prefetch: blocks [b0, b1) of st.
type pfJob struct {
	s      *stream
	st     *fileState
	b0, b1 int64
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
		if p.closed {
			p.workers--
			return pfJob{}, false
		}
		if j, ok := p.claimLocked(time.Now()); ok {
			return j, true
		}
		if time.Since(idleSince) >= workerIdle {
			p.workers--
			return pfJob{}, false
		}
		p.idle++
		p.mu.Unlock()
		select {
		case <-p.wake:
		case <-p.fs.stop:
		case <-timer.C:
		}
		p.mu.Lock()
		p.idle--
	}
}

// claimLocked takes the next chunk of the stream with the earliest
// deadline.
func (p *prefetcher) claimLocked(now time.Time) (pfJob, bool) {
	if p.queue.Len() == 0 {
		return pfJob{}, false
	}
	s := p.queue[0]
	bs := p.fs.bs
	chunk := p.chunk()
	c0 := s.next / bs * bs
	c1 := min((c0/chunk+1)*chunk, s.limit)
	j := pfJob{s: s, st: s.tab.st, b0: c0 / bs, b1: (c1 + bs - 1) / bs}
	s.next = c1
	s.inflight++
	p.scheduleLocked(s, now)
	return j, true
}

// run fetches the missing blocks of one chunk.
func (p *prefetcher) run(j pfJob) {
	fs := p.fs
	var e syscall.Errno
	if fs.acquire(j.st) {
		e = j.st.prefetchBlocks(j.b0, j.b1)
		fs.putState(j.st)
	}
	p.mu.Lock()
	j.s.inflight--
	if e != 0 {
		p.cancelLocked(j.s)
	}
	p.scheduleLocked(j.s, time.Now())
	p.mu.Unlock()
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
// cached nor being fetched.
func (st *fileState) prefetchBlocks(b0, b1 int64) syscall.Errno {
	bs := st.fs.bs
	st.mu.Lock()
	if st.removed {
		st.mu.Unlock()
		return 0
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
		return 0
	}
	c := make(chan struct{})
	for _, r := range runs {
		for b := r[0]; b < r[1]; b++ {
			st.fetching[b] = c
		}
	}
	st.mu.Unlock()

	var e syscall.Errno
	for _, r := range runs {
		if e = st.fetch(r[0], r[1], true); e != 0 {
			break
		}
	}

	st.mu.Lock()
	for _, r := range runs {
		for b := r[0]; b < r[1]; b++ {
			delete(st.fetching, b)
		}
	}
	close(c)
	st.mu.Unlock()
	return e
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
