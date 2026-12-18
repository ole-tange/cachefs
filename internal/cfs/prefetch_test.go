// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// throttle makes the backing directory slow: every read and open waits
// a fixed latency, and the bytes read pass through one token bucket
// shared by all calls, so running reads in parallel does not cheat.
type throttle struct {
	lat time.Duration
	bw  float64 // bytes per second, 0 = unlimited

	mu   sync.Mutex
	free time.Time // when the shared link is idle again

	opens atomic.Int64
}

func (th *throttle) delay(n int) {
	time.Sleep(th.lat)
	if th.bw <= 0 || n <= 0 {
		return
	}
	th.mu.Lock()
	now := time.Now()
	if th.free.Before(now) {
		th.free = now
	}
	th.free = th.free.Add(time.Duration(float64(n) / th.bw * float64(time.Second)))
	until := th.free
	th.mu.Unlock()
	time.Sleep(time.Until(until))
}

// throttleBacking slows down reads from backing until the test ends.
// Call it before newEnv, so it is undone after the unmount.
func throttleBacking(t *testing.T, lat time.Duration, bw float64) *throttle {
	th := &throttle{lat: lat, bw: bw}
	oldP, oldO := backingPread, backingOpen
	backingPread = func(fd int, p []byte, off int64) (int, error) {
		n, err := oldP(fd, p, off)
		th.delay(n)
		return n, err
	}
	backingOpen = func(path string, mode int, perm uint32) (int, error) {
		th.opens.Add(1)
		time.Sleep(lat)
		return oldO(path, mode, perm)
	}
	t.Cleanup(func() { backingPread, backingOpen = oldP, oldO })
	return th
}

// bulkRead reads the whole file as fast as possible and returns the
// throughput in bytes per second.
func bulkRead(t *testing.T, p string, want []byte) float64 {
	t.Helper()
	f, err := os.Open(p)
	must(t, err)
	defer f.Close()
	start := time.Now()
	var got bytes.Buffer
	if _, err := io.CopyBuffer(&got, f, make([]byte, 128<<10)); err != nil {
		t.Fatal(err)
	}
	d := time.Since(start)
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatal("bulk read: content differs")
	}
	return float64(len(want)) / d.Seconds()
}

// pacedRead reads n bytes of the file from off in pieces of piece bytes
// at rate bytes per second, like a media player. It returns the longest
// time a read took after the first warm bytes.
func pacedRead(t *testing.T, p string, want []byte, off, n int64, piece int, rate float64, warm int64) time.Duration {
	t.Helper()
	f, err := os.Open(p)
	must(t, err)
	defer f.Close()
	buf := make([]byte, piece)
	start := time.Now()
	var worst time.Duration
	for pos := off; pos < off+n; pos += int64(piece) {
		due := start.Add(time.Duration(float64(pos-off) / rate * float64(time.Second)))
		time.Sleep(time.Until(due))
		t0 := time.Now()
		m, err := f.ReadAt(buf, pos)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		d := time.Since(t0)
		if !bytes.Equal(buf[:m], want[pos:pos+int64(m)]) {
			t.Fatalf("paced read at %d: content differs", pos)
		}
		if pos-off >= warm && d > worst {
			worst = d
		}
	}
	return worst
}

// TestThrottledBaseline measures reading from a slow backing (20 ms,
// 20 MB/s): the throughput of a bulk copy and the longest read of a
// player reading 4 MB/s. The numbers are logged for comparison.
func TestThrottledBaseline(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	throttleBacking(t, 20*time.Millisecond, 20e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	r := rand.New(rand.NewSource(7))
	bulk := randBytes(r, 16<<20)
	paced := randBytes(r, 8<<20)
	must(t, os.WriteFile(e.b("bulk"), bulk, 0644))
	must(t, os.WriteFile(e.b("paced"), paced, 0644))
	e.mount()
	bw := bulkRead(t, e.m("bulk"), bulk)
	worst := pacedRead(t, e.m("paced"), paced, 0, int64(len(paced)), 128<<10, 4e6, 1<<20)
	t.Logf("bulk %.1f MB/s (%.0f %% of 20 MB/s); paced 4 MB/s: longest read %v", bw/1e6, bw/20e6*100, worst)
	t.Logf("status:\n%s", e.ctl("status"))
}

// openRandom opens a file of the mount with the kernel's readahead
// turned off, so cachefs sees exactly the reads the test makes.
func openRandom(t *testing.T, p string) *os.File {
	t.Helper()
	f, err := os.Open(p)
	must(t, err)
	must(t, unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_RANDOM))
	return f
}

func readAt(t *testing.T, f *os.File, want []byte, off int64, n int) {
	t.Helper()
	buf := make([]byte, n)
	m, err := f.ReadAt(buf, off)
	if err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if !bytes.Equal(buf[:m], want[off:off+int64(m)]) {
		t.Fatalf("read at %d: content differs", off)
	}
}

// The read-ahead is fetched in the background: the client gets its own
// block without waiting for the blocks after it, and a read at offset 0
// counts as sequential.
func TestAsyncReadAhead(t *testing.T) {
	throttleBacking(t, 30*time.Millisecond, 20e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	data := randBytes(rand.New(rand.NewSource(8)), 8<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	e.mount()
	f := openRandom(t, e.m("f"))
	defer f.Close()
	readAt(t, f, data, 0, 64<<10)
	if d := e.fs.demandFetchByte.Load(); d != 64<<10 {
		t.Fatalf("client fetched %d bytes, want one block", d)
	}
	waitFor(t, func() bool { return e.fs.prefetchByte.Load() == 128<<10 })
	// The read-ahead is there: no fetch for the client.
	readAt(t, f, data, 64<<10, 128<<10)
	if d := e.fs.demandFetchByte.Load(); d != 64<<10 {
		t.Fatalf("client fetched %d bytes, want the read-ahead to serve it", d)
	}
	// A read a bit beyond the end of the last one (a gap of pages the
	// kernel had) is still sequential.
	waitFor(t, func() bool { return e.fs.prefetchByte.Load() == 256<<10 })
	readAt(t, f, data, 320<<10, 64<<10)
	waitFor(t, func() bool { return e.fs.prefetchByte.Load() == 384<<10 })
	// A read far away is not; it gets no read-ahead.
	readAt(t, f, data, 6<<20, 4<<10)
	time.Sleep(200 * time.Millisecond)
	if p := e.fs.prefetchByte.Load(); p != 384<<10 {
		t.Fatalf("prefetched %d bytes after a seek, want 384 KiB", p)
	}
}

func (e *env) loaded() int {
	e.fs.statesMu.Lock()
	defer e.fs.statesMu.Unlock()
	return len(e.fs.states)
}

// streamingCount returns the number of active streams in streaming mode.
func (e *env) streamingCount() int {
	n, _ := e.fs.pf.streamStatus()
	return n
}

// /.cachefs/prefetch shows the settings and changes them; a bad line
// changes nothing.
func TestPrefetchControl(t *testing.T) {
	e := newEnv(t, Config{ReadAhead: 3, StreamMaxAhead: 64 << 20})
	e.mount()
	got := e.ctl("prefetch")
	for _, want := range []string{"enabled=1\n", "stream=1\n", "read_ahead=3\n", "max_ahead=64M\n", "jobs=4\n", "cold_insert=0.9\n", "rate=0\n", "close_grace=auto\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("prefetch shows %q, missing %q", got, want)
		}
	}
	write := func(s string) error { return os.WriteFile(e.m(".cachefs/prefetch"), []byte(s), 0644) }
	must(t, write("max_ahead=128M\njobs=2\n"))
	if got := e.ctl("prefetch"); !strings.Contains(got, "max_ahead=128M\n") || !strings.Contains(got, "jobs=2\n") {
		t.Fatalf("after write: %q", got)
	}
	for _, bad := range []string{"jobs=3\nfoo=1\n", "jobs=0\n", "jobs=3\nmax_ahead=lots\n", "enabled=maybe\n", "nonsense\n", "rate=-1M\n", "cold_insert=1.5\n"} {
		err := write(bad)
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("write %q: %v, want EINVAL", bad, err)
		}
	}
	if got := e.ctl("prefetch"); !strings.Contains(got, "jobs=2\n") {
		t.Fatalf("a bad write changed the settings: %q", got)
	}
	must(t, write("enabled=0\nclose_grace=2s\nrate=512K\n"))
	if got := e.ctl("prefetch"); !strings.Contains(got, "enabled=0\n") || !strings.Contains(got, "close_grace=2s\n") || !strings.Contains(got, "rate=512K\n") {
		t.Fatalf("after write: %q", got)
	}
	// Other control files cannot be written.
	if err := os.WriteFile(e.m(".cachefs/status"), []byte("x"), 0644); err == nil {
		t.Fatal("status is writable")
	}
}

// A player that resumes a film reads the header, the end, and then
// streams from the middle: streaming mode within 4 MiB of the jump.
func TestJumpIntoMiddle(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	data := randBytes(rand.New(rand.NewSource(9)), 64<<20)
	must(t, os.WriteFile(e.b("film"), data, 0644))
	e.mount()
	f := openRandom(t, e.m("film"))
	defer f.Close()
	readAt(t, f, data, 0, 64<<10)
	readAt(t, f, data, int64(len(data))-64<<10, 64<<10)
	mid := int64(len(data) / 2)
	off := mid
	for ; e.streamingCount() == 0; off += 128 << 10 {
		if off-mid > 4<<20 {
			t.Fatalf("not streaming 4 MiB after the jump")
		}
		readAt(t, f, data, off, 128<<10)
	}
	t.Logf("streaming after %d KiB", (off-mid)>>10)
	// As the reader goes on, the window grows and the prefetch gets
	// ahead of it.
	for end := off + 2<<20; off < end; off += 128 << 10 {
		readAt(t, f, data, off, 128<<10)
	}
	waitFor(t, func() bool { return e.ahead() >= 1<<20 })
}

// ahead returns how far the prefetch of the most advanced stream is
// ahead of its reader.
func (e *env) ahead() int64 {
	p := e.fs.pf
	p.mu.Lock()
	defer p.mu.Unlock()
	var a int64
	for t := range p.tables {
		for _, s := range t.s {
			a = max(a, s.next-s.pos)
		}
	}
	return a
}

// Closing a file in the middle of a stream: prefetch goes on for
// close_grace, then the file is unloaded; a reopen soon after uses the
// backing fd kept open; unmounting while prefetching is quick; no
// goroutines are left.
func TestCloseMidStream(t *testing.T) {
	th := throttleBacking(t, 20*time.Millisecond, 20e6)
	before := runtime.NumGoroutine()
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2, CloseGrace: 300 * time.Millisecond})
	data := randBytes(rand.New(rand.NewSource(10)), 64<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	e.mount()
	f := openRandom(t, e.m("f"))
	for off := int64(0); off < 8<<20; off += 128 << 10 {
		readAt(t, f, data, off, 128<<10)
	}
	if e.streamingCount() != 1 {
		t.Fatal("not streaming")
	}
	f.Close()
	opens := th.opens.Load()
	// Prefetch goes on for a while after the close.
	p0 := e.fs.prefetchByte.Load()
	time.Sleep(150 * time.Millisecond)
	if e.fs.prefetchByte.Load() == p0 {
		t.Fatal("no prefetch after close")
	}
	waitFor(t, func() bool { return e.loaded() == 0 })
	p1 := e.fs.prefetchByte.Load()
	time.Sleep(200 * time.Millisecond)
	if p := e.fs.prefetchByte.Load(); p != p1 {
		t.Fatalf("prefetched %d bytes after the grace", p-p1)
	}
	// Reopen: the stream and the backing fd are still there.
	f = openRandom(t, e.m("f"))
	readAt(t, f, data, 8<<20, 128<<10)
	if n := th.opens.Load() - opens; n != 0 {
		t.Fatalf("backing file opened %d times again after a reopen", n)
	}
	for off := int64(8<<20 + 128<<10); off < 10<<20; off += 128 << 10 {
		readAt(t, f, data, off, 128<<10)
	}
	f.Close()
	// Unmount while prefetch runs.
	start := time.Now()
	e.unmount()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("unmount took %v", d)
	}
	time.Sleep(100 * time.Millisecond)
	if after := runtime.NumGoroutine(); after > before+2 {
		t.Fatalf("%d goroutines before, %d after unmount:\n%s", before, after, stacks())
	}
}

// cachedIn returns the number of bytes of [a, b) of a loaded file that
// are cached.
func (e *env) cachedIn(name string, a, b int64) int64 {
	var cst unix.Stat_t
	must(e.t, unix.Lstat(e.cache+"/data/"+name, &cst))
	e.fs.statesMu.Lock()
	st := e.fs.states[cst.Ino]
	e.fs.statesMu.Unlock()
	if st == nil {
		e.t.Fatalf("%s not loaded", name)
	}
	bs := e.fs.bs
	st.mu.Lock()
	defer st.mu.Unlock()
	var n int64
	for blk := a / bs; blk*bs < b; blk++ {
		if st.bits(blk) != bNone {
			n += bs
		}
	}
	return n
}

// §7 test 1: a reader at a steady tempo below the backing's bandwidth
// never waits after a warm-up, and the prefetch does not run away:
// fetched − read stays within the window cap.
func TestPacedReader(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	throttleBacking(t, 20*time.Millisecond, 20e6)
	const maxAhead = 8 << 20
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2, StreamMaxAhead: maxAhead})
	data := randBytes(rand.New(rand.NewSource(11)), 40<<20)
	must(t, os.WriteFile(e.b("film"), data, 0644))
	e.mount()
	f, err := os.Open(e.m("film"))
	must(t, err)
	defer f.Close()
	const piece = 128 << 10
	const rate = 8e6
	buf := make([]byte, piece)
	start := time.Now()
	var worst, over time.Duration
	var runaway int64
	for pos := int64(0); pos < int64(len(data)); pos += piece {
		time.Sleep(time.Until(start.Add(time.Duration(float64(pos) / rate * float64(time.Second)))))
		t0 := time.Now()
		n, err := f.ReadAt(buf, pos)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		d := time.Since(t0)
		if !bytes.Equal(buf[:n], data[pos:pos+int64(n)]) {
			t.Fatalf("content differs at %d", pos)
		}
		if pos >= 4<<20 && d > worst {
			worst = d
		}
		// Kernel readahead and the chunks in flight come on top of
		// the window.
		if a := e.fetched() - (pos + piece) - maxAhead - 4<<20; a > runaway {
			runaway = a
		}
	}
	over = time.Since(start) - time.Duration(float64(len(data))/rate*float64(time.Second))
	t.Logf("longest read after warm-up %v, late by %v", worst, over)
	if worst > 50*time.Millisecond {
		t.Errorf("a read took %v after the warm-up", worst)
	}
	if runaway > 0 {
		t.Errorf("prefetch ran %d bytes beyond the window cap", runaway)
	}
	if st := e.ctl("status"); !strings.Contains(st, "mode=paced") {
		t.Errorf("not a paced stream:\n%s", st)
	}
}

// §7 test 2: a copy as fast as possible gets at least 80 % of the
// backing's bandwidth (the stop-and-go read-ahead of phase 0 gave 40 %).
func TestBulkThroughput(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	throttleBacking(t, 20*time.Millisecond, 20e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	data := randBytes(rand.New(rand.NewSource(12)), 64<<20)
	must(t, os.WriteFile(e.b("copy"), data, 0644))
	e.mount()
	bw := bulkRead(t, e.m("copy"), data)
	t.Logf("bulk %.1f MB/s (%.0f %% of 20 MB/s)", bw/1e6, bw/20e6*100)
	if bw < 0.8*20e6 && !raceEnabled {
		t.Errorf("bulk read %.1f MB/s, want at least 80 %% of 20 MB/s", bw/1e6)
	}
	if st := e.ctl("status"); !strings.Contains(st, "prefetch_bytes") {
		t.Fatal(st)
	}
}

// §7 test 3: a seek drops the prefetch planned for the old position:
// at most a window and the chunks in flight are fetched beyond it, and
// the new stream grows.
func TestSeekDropsOldStream(t *testing.T) {
	throttleBacking(t, 10*time.Millisecond, 40e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2, StreamMaxAhead: 4 << 20})
	data := randBytes(rand.New(rand.NewSource(13)), 64<<20)
	must(t, os.WriteFile(e.b("film"), data, 0644))
	e.mount()
	f := openRandom(t, e.m("film"))
	defer f.Close()
	const piece = 128 << 10
	old := int64(len(data)) * 3 / 10 / piece * piece
	for off := int64(0); off < old; off += piece {
		readAt(t, f, data, off, piece)
	}
	jump := int64(len(data)) * 7 / 10 / piece * piece
	readAt(t, f, data, jump, piece)
	time.Sleep(300 * time.Millisecond)
	beyond := e.cachedIn("film", old, jump)
	// Window cap 4 MiB, plus up to 4 chunks of 1 MiB in flight.
	if beyond > 8<<20 {
		t.Fatalf("%d bytes fetched beyond the old position", beyond)
	}
	for off := jump + piece; off < jump+8<<20; off += piece {
		readAt(t, f, data, off, piece)
	}
	time.Sleep(100 * time.Millisecond)
	if again := e.cachedIn("film", old, jump); again != beyond {
		t.Fatalf("old stream fetched %d more bytes after the seek", again-beyond)
	}
	p := e.fs.pf
	p.mu.Lock()
	defer p.mu.Unlock()
	for tab := range p.tables {
		for _, s := range tab.s {
			if s.pos > jump && (s.mode != modeStreaming || s.window <= p.wminLocked() || s.next-s.pos < 1<<20) {
				t.Fatalf("new stream: mode %v, window %d, %d ahead", s.mode, s.window, s.next-s.pos)
			}
		}
	}
}

// §7 test 4: random reads (thumbnails, scrubbing) never make a stream
// and fetch only the blocks they touch.
func TestScrubbing(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	data := randBytes(rand.New(rand.NewSource(14)), 128<<20)
	must(t, os.WriteFile(e.b("film"), data, 0644))
	e.mount()
	f := openRandom(t, e.m("film"))
	defer f.Close()
	r := rand.New(rand.NewSource(15))
	for i := 0; i < 50; i++ {
		readAt(t, f, data, 64<<10+r.Int63n(int64(len(data))-128<<10), 64<<10)
	}
	time.Sleep(100 * time.Millisecond)
	// A read that happens to land just after an earlier one gets the
	// read-ahead (2 blocks); that is all.
	if p := e.fs.prefetchByte.Load(); p > 4*2*64<<10 || e.streamingCount() != 0 {
		t.Fatalf("prefetched %d bytes, %d streams", p, e.streamingCount())
	}
	if got := e.fs.demandFetchByte.Load(); got > 50*2*64<<10 {
		t.Fatalf("fetched %d bytes for 50 reads of 64 KiB", got)
	}
}

// §7 test 5: three streams at 4 MB/s each against 20 MB/s do not wait;
// three at 10 MB/s (more than backing gives) slow down alike.
func TestMultipleStreams(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	throttleBacking(t, 20*time.Millisecond, 20e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	r := rand.New(rand.NewSource(16))
	var files [][]byte
	for i := 0; i < 6; i++ {
		d := randBytes(r, 12<<20)
		files = append(files, d)
		must(t, os.WriteFile(e.b(fmt.Sprint("f", i)), d, 0644))
	}
	e.mount()
	run := func(first int, rate float64) []time.Duration {
		res := make([]time.Duration, 3)
		var wg sync.WaitGroup
		for k := 0; k < 3; k++ {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				i := first + k
				start := time.Now()
				w := pacedRead(t, e.m(fmt.Sprint("f", i)), files[i], 0, int64(len(files[i])), 128<<10, rate, 3<<20)
				if rate < 5e6 {
					res[k] = w
				} else {
					res[k] = time.Since(start)
				}
			}(k)
		}
		wg.Wait()
		return res
	}
	worst := run(0, 4e6)
	t.Logf("3 × 4 MB/s: longest reads after warm-up %v", worst)
	for _, w := range worst {
		if w > 100*time.Millisecond {
			t.Errorf("a stream waited %v", w)
		}
	}
	took := run(3, 10e6)
	t.Logf("3 × 10 MB/s: took %v", took)
	lo, hi := took[0], took[0]
	for _, d := range took {
		lo, hi = min(lo, d), max(hi, d)
	}
	if float64(hi) > 1.5*float64(lo) {
		t.Errorf("unfair: the streams took %v", took)
	}
}

// pfIdle reports whether no prefetch is queued or running.
func (e *env) pfIdle() bool {
	p := e.fs.pf
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running == 0 && p.queue.Len() == 0
}

// setPrefetch writes lines to /.cachefs/prefetch.
func (e *env) setPrefetch(s string) {
	e.t.Helper()
	must(e.t, os.WriteFile(e.m(".cachefs/prefetch"), []byte(s), 0644))
}

// §7 test 7, with no protection of the window: a stream through a
// cache of 32 MiB at a tempo below the backing's bandwidth reads all it
// prefetched (nothing is evicted unread), and what it read stays in the
// cache like any data read: the end of the film is there after a
// remount.
func TestStreamThroughSmallCache(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	throttleBacking(t, 5*time.Millisecond, 40e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2, CacheSize: 32 << 20})
	film := randBytes(rand.New(rand.NewSource(17)), 96<<20)
	must(t, os.WriteFile(e.b("film"), film, 0644))
	e.mount()
	pacedRead(t, e.m("film"), film, 0, int64(len(film)), 128<<10, 20e6, 0)
	pf, wasted := e.fs.prefetchByte.Load(), e.fs.prefetchWastedByte.Load()
	t.Logf("prefetched %d MiB, %d bytes of it evicted unread", pf>>20, wasted)
	if pf < int64(len(film))/2 {
		t.Fatalf("prefetched only %d bytes", pf)
	}
	if wasted != 0 {
		t.Fatalf("%d prefetched bytes evicted unread", wasted)
	}
	if st := e.ctl("status"); !strings.Contains(st, "prefetch_wasted_bytes 0\n") {
		t.Fatalf("status:\n%s", st)
	}
	if c := e.fs.cachedBlocks.Load() * e.fs.bs; c > 32<<20 {
		t.Fatalf("cache holds %d bytes", c)
	}
	e.unmount()
	e.mount()
	f0 := e.fetched()
	f := openRandom(t, e.m("film"))
	defer f.Close()
	for off := int64(len(film)) - 16<<20; off < int64(len(film)); off += 128 << 10 {
		readAt(t, f, film, off, 128<<10)
	}
	if n := e.fetched() - f0; n != 0 {
		t.Fatalf("the last 16 MiB of the film read: %d bytes fetched again", n)
	}
}

// §7 test 7, second half: prefetch that is never read goes before data
// that was read. Read-ahead after a few short reads (files given up)
// is evicted before a file that was read before them.
func TestAbandonedPrefetchEvictedFirst(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2, CacheSize: 32 << 20})
	r := rand.New(rand.NewSource(18))
	old := randBytes(r, 16<<20)
	warm := randBytes(r, 4<<20)
	push := randBytes(r, 32<<20)
	must(t, os.WriteFile(e.b("old"), old, 0644))
	must(t, os.WriteFile(e.b("warm"), warm, 0644))
	must(t, os.WriteFile(e.b("push"), push, 0644))
	var given [][]byte
	for i := 0; i < 4; i++ {
		d := randBytes(r, 8<<20)
		given = append(given, d)
		must(t, os.WriteFile(e.b(fmt.Sprint("given", i)), d, 0644))
	}
	e.mount()
	ext := e.fs.lru.extBlocks * e.fs.bs
	read := func(name string, data []byte) *os.File {
		f := openRandom(t, e.m(name))
		t.Cleanup(func() { f.Close() })
		for off := int64(0); off < int64(len(data)); off += 128 << 10 {
			readAt(t, f, data, off, 128<<10)
		}
		return f
	}
	read("old", old)
	read("warm", warm)
	// Two short reads at the start of each file, and its read-ahead
	// of 2 MiB is never read.
	e.setPrefetch("read_ahead=32\n")
	for i, d := range given {
		f := openRandom(t, e.m(fmt.Sprint("given", i)))
		defer f.Close()
		readAt(t, f, d, 0, 64<<10)
		readAt(t, f, d, 64<<10, 64<<10)
	}
	waitFor(t, e.pfIdle)
	// The read-ahead beyond the first extent (that one was read
	// from, so it is in use).
	cold := func() int64 {
		var n int64
		for i := range given {
			n += e.cachedIn(fmt.Sprint("given", i), ext, 8<<20)
		}
		return n
	}
	if c := cold(); c < 4<<20 {
		t.Fatalf("read-ahead: %d bytes", c)
	}
	// Read more than the cache holds, with no prefetch of its own.
	e.setPrefetch("enabled=0\n")
	f := openRandom(t, e.m("push"))
	defer f.Close()
	for off := int64(0); ; off += 64 << 10 {
		if off >= int64(len(push)) {
			t.Fatal("warm was never evicted")
		}
		readAt(t, f, push, off, 64<<10)
		e.fs.evictIfNeeded()
		if e.cachedIn("warm", 0, int64(len(warm))) < int64(len(warm)) {
			if c := cold(); c != 0 {
				t.Fatalf("warm evicted while %d bytes of read-ahead never read were cached", c)
			}
			break
		}
	}
	if w := e.fs.prefetchWastedByte.Load(); w < 4<<20 {
		t.Fatalf("prefetch_wasted_bytes %d", w)
	}
}

// §7 test 8: data written ahead of a stream, where the prefetch is or
// soon will be, is never overwritten by the prefetch.
func TestWriteAheadOfStream(t *testing.T) {
	throttleBacking(t, 10*time.Millisecond, 20e6)
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2})
	data := randBytes(rand.New(rand.NewSource(19)), 16<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	want := append([]byte(nil), data...)
	e.mount()
	f, err := os.OpenFile(e.m("f"), os.O_RDWR, 0)
	must(t, err)
	r := rand.New(rand.NewSource(20))
	const piece = 128 << 10
	buf := make([]byte, piece)
	for pos := int64(0); pos < int64(len(data)); pos += piece {
		n, err := f.ReadAt(buf, pos)
		if err != nil && err != io.EOF {
			t.Fatal(err)
		}
		if !bytes.Equal(buf[:n], want[pos:pos+int64(n)]) {
			t.Fatalf("content differs at %d", pos)
		}
		// A small write somewhere in the next 3 MiB: in the
		// window, in a chunk being fetched, or beyond.
		w := pos + piece + r.Int63n(3<<20)
		p := randBytes(r, 1+r.Intn(5000))
		if w+int64(len(p)) > int64(len(data)) {
			continue
		}
		if _, err := f.WriteAt(p, w); err != nil {
			t.Fatal(err)
		}
		copy(want[w:], p)
	}
	must(t, f.Close())
	if e.fs.prefetchByte.Load() == 0 {
		t.Fatal("nothing prefetched")
	}
	e.sync()
	got, err := os.ReadFile(e.b("f"))
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("backing differs after sync")
	}
	e.unmount()
	e.mount()
	got, err = os.ReadFile(e.m("f"))
	must(t, err)
	if !bytes.Equal(got, want) {
		t.Fatal("cache differs after remount")
	}
}

// Phase 5: the rate setting caps the bandwidth of all prefetch, and a
// stream gets FADV_SEQUENTIAL on its backing fd once.
func TestPrefetchRate(t *testing.T) {
	throttleBacking(t, time.Millisecond, 200e6)
	var seq atomic.Int64
	oldF := backingFadvise
	backingFadvise = func(fd int, off, n int64, advice int) error {
		if advice == unix.FADV_SEQUENTIAL {
			seq.Add(1)
		}
		return oldF(fd, off, n, advice)
	}
	t.Cleanup(func() { backingFadvise = oldF }) // after the unmount
	const rate = 2 << 20
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 2, PrefetchRate: rate})
	data := randBytes(rand.New(rand.NewSource(21)), 24<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	e.mount()
	if got := e.ctl("prefetch"); !strings.Contains(got, "rate=2M\n") {
		t.Fatalf("prefetch shows %q", got)
	}
	start := time.Now()
	pacedRead(t, e.m("f"), data, 0, 16<<20, 128<<10, 8e6, 0)
	d := time.Since(start)
	p := e.fs.prefetchByte.Load()
	t.Logf("prefetched %.1f MiB in %v with a cap of 2 MiB/s", float64(p)/(1<<20), d)
	// One chunk (1 MiB) may start at once.
	if lim := int64(d.Seconds()*rate) + 1<<20; p > lim {
		t.Fatalf("prefetched %d bytes in %v, the cap allows %d", p, d, lim)
	}
	if p < 1<<20 {
		t.Fatalf("prefetched only %d bytes", p)
	}
	if n := seq.Load(); n != 1 {
		t.Fatalf("FADV_SEQUENTIAL given %d times", n)
	}
}
