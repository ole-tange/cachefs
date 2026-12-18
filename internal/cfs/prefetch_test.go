// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"errors"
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
	for _, want := range []string{"enabled=1\n", "stream=1\n", "read_ahead=3\n", "max_ahead=64M\n", "jobs=4\n", "close_grace=auto\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("prefetch shows %q, missing %q", got, want)
		}
	}
	write := func(s string) error { return os.WriteFile(e.m(".cachefs/prefetch"), []byte(s), 0644) }
	must(t, write("max_ahead=128M\njobs=2\n"))
	if got := e.ctl("prefetch"); !strings.Contains(got, "max_ahead=128M\n") || !strings.Contains(got, "jobs=2\n") {
		t.Fatalf("after write: %q", got)
	}
	for _, bad := range []string{"jobs=3\nfoo=1\n", "jobs=0\n", "jobs=3\nmax_ahead=lots\n", "enabled=maybe\n", "nonsense\n"} {
		err := write(bad)
		if !errors.Is(err, syscall.EINVAL) {
			t.Fatalf("write %q: %v, want EINVAL", bad, err)
		}
	}
	if got := e.ctl("prefetch"); !strings.Contains(got, "jobs=2\n") {
		t.Fatalf("a bad write changed the settings: %q", got)
	}
	must(t, write("enabled=0\nclose_grace=2s\n"))
	if got := e.ctl("prefetch"); !strings.Contains(got, "enabled=0\n") || !strings.Contains(got, "close_grace=2s\n") {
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
