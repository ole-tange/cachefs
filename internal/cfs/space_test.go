// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestKeepFree(t *testing.T) {
	const M, G, T = 1 << 20, 1 << 30, 1 << 40
	for _, c := range []struct {
		abs          int64
		pct          float64
		cached, size int64
		want         int64
	}{
		{0, 1, 0, 100 * G, 64 * M},
		{0, 1, 10 * G, 100 * G, 10 * G / 100},
		{0, 1, 500 * G, T, G},
		{0, 10, 500 * G, T, G},
		{0, 1, 0, 64 * M, 4 * M},
		{0, 1, G, 1 * G, 64 * M},
		{0, -1, 500 * G, T, 0},
		{3 * G, 0, 0, 4 * G, 3 * G}, // as it is given
		{1000, 0, 500 * G, T, 1000},
	} {
		if got := keepFree(c.abs, c.pct, c.cached, c.size); got != c.want {
			t.Errorf("keepFree(%d, %v, %d, %d) = %d, want %d", c.abs, c.pct, c.cached, c.size, got, c.want)
		}
	}
}

func TestParseKeepFree(t *testing.T) {
	for _, c := range []struct {
		s   string
		n   int64
		pct float64
		bad bool
	}{
		{"1%", 0, 1, false}, {" 2.5 %", 0, 2.5, false}, {"2G", 2 << 30, 0, false}, {"0", 0, -1, false},
		{"0%", 0, 0, true}, {"101%", 0, 0, true}, {"x", 0, 0, true}, {"-1M", 0, 0, true}, {"", 0, 0, true},
	} {
		n, p, err := ParseKeepFree(c.s)
		if (err != nil) != c.bad || !c.bad && (n != c.n || p != c.pct) {
			t.Errorf("ParseKeepFree(%q) = %d, %v, %v; want %d, %v", c.s, n, p, err, c.n, c.pct)
		}
	}
}

// free returns what is free on the small disk.
func (e *env) free() int64 {
	var s unix.Statfs_t
	if err := unix.Statfs(e.cache, &s); err != nil {
		return -1
	}
	return int64(s.Bavail) * int64(s.Bsize)
}

// minFree samples what is free until the function that it returns is called,
// which returns the least.
func (e *env) minFree() func() int64 {
	stop, least := make(chan struct{}), make(chan int64, 1)
	end := sync.OnceFunc(func() { close(stop) })
	e.t.Cleanup(end)
	go func() {
		n := e.free()
		for {
			select {
			case <-stop:
				least <- n
				return
			case <-time.After(200 * time.Microsecond):
				n = min(n, e.free())
			}
		}
	}()
	return func() int64 { end(); return <-least }
}

// reserveEnv has a cache on a disk of 32 MiB, of which 2 MiB are kept free,
// and a --cache-size that is far more.
func reserveEnv(t *testing.T, fs string) *env {
	cfg := Config{BlockSize: 64 << 10, CacheSize: 1 << 40, KeepFree: 2 << 20}
	if fs == "ext4" {
		return newDiskEnv(t, cfg, fs) // 64 MiB
	}
	return newSmallEnv(t, cfg, "size=32m")
}

func (e *env) space() string {
	return strings.TrimSpace(strings.TrimPrefix(grepLine(e.fs.Status(), "space "), "space"))
}

// More is read than the disk has room for: old data goes, though --cache-size
// is far away, and the reserve stays free.
func TestReserveRead(t *testing.T) {
	for _, fs := range []string{"tmpfs", "ext4"} {
		t.Run(fs, func(t *testing.T) {
			e := reserveEnv(t, fs)
			const n = 24
			for i := range n {
				must(t, os.WriteFile(e.b(fmt.Sprint("f", i)), pattern(int64(i), 4<<20), 0644))
			}
			e.mount()
			least := e.minFree()
			for i := range 2 * n {
				b, err := os.ReadFile(e.m(fmt.Sprint("f", i%n)))
				if err != nil || !bytes.Equal(b, pattern(int64(i%n), 4<<20)) {
					t.Fatalf("f%d: %d bytes, %v", i%n, len(b), err)
				}
			}
			if f := least(); f < 1<<20 {
				t.Errorf("only %d bytes were free", f)
			}
			waitFor(t, func() bool { return e.space() == "ok" })
			if e.fs.evictions.Load() == 0 || e.fs.cachedBlocks.Load()*e.fs.bs < 8<<20 {
				t.Errorf("%d evicted, %d cached", e.fs.evictions.Load(), e.fs.cachedBlocks.Load())
			}
			e.unmount()
		})
	}
}

// More is written than the disk has room for: the writes wait for the flusher,
// though the flush delay is long, and all of it gets to backing.
func TestReserveWrite(t *testing.T) {
	for _, fs := range []string{"tmpfs", "ext4"} {
		t.Run(fs, func(t *testing.T) {
			e := reserveEnv(t, fs)
			e.mount()
			least := e.minFree()
			want := pattern(1, 100<<20)
			f, err := os.Create(e.m("big"))
			must(t, err)
			defer f.Close() // an open file is in the way of the unmount
			for off := 0; off < len(want); off += 300 << 10 {
				_, err := f.Write(want[off:min(off+300<<10, len(want))])
				must(t, err)
			}
			must(t, f.Close())
			for i := range 20 {
				must(t, os.WriteFile(e.m(fmt.Sprint("f", i)), want[i<<20:(i+4)<<20], 0644))
			}
			if f := least(); f < 1<<20 {
				t.Errorf("only %d bytes were free", f)
			}
			e.sync()
			e.backingIs("big", want)
			for i := range 20 {
				e.backingIs(fmt.Sprint("f", i), want[i<<20:(i+4)<<20])
			}
			e.unmount()
		})
	}
}

// Nothing can make space: a write fails at once. What removes, renames or
// flushes still works, also when others take all but a bit of the reserve.
func TestReservePaused(t *testing.T) {
	e := reserveEnv(t, "tmpfs")
	must(t, os.WriteFile(e.b("in backing"), pattern(9, 3<<20), 0644))
	e.mount()
	must(t, os.WriteFile(e.m("first"), pattern(1, 1<<20), 0644))
	must(t, os.WriteFile(e.m("small"), []byte("small"), 0644))
	e.ctl("pause")
	f, err := os.Create(e.m("big"))
	must(t, err)
	defer f.Close()
	want := pattern(1, 64<<10)
	n := 0
	for ; ; n++ {
		t0 := time.Now()
		_, err := f.WriteAt(want, int64(n)*64<<10)
		if err == nil {
			continue
		}
		if d := time.Since(t0); !errors.Is(err, unix.ENOSPC) || d > 2*time.Second {
			t.Errorf("%v after %v", err, d)
		}
		break
	}
	if got := int64(n) * 64 << 10; got < 24<<20 || e.free() < 2<<20-256<<10 {
		t.Errorf("%d bytes written, %d free", got, e.free())
	}
	if s := e.space(); s != "full" {
		t.Errorf("space: %s", s)
	}
	// Cached blocks can be written, and all can be read.
	_, err = f.WriteAt([]byte("change"), 100)
	must(t, err)
	if b, err := os.ReadFile(e.m("in backing")); err != nil || !bytes.Equal(b, pattern(9, 3<<20)) {
		t.Errorf("%d bytes, %v", len(b), err)
	}
	if e.fs.uncachedReads.Load() == 0 {
		t.Error("what was read is stored")
	}
	must(t, os.Mkdir(e.m("dir"), 0755)) // half of the reserve is for names
	e.leaveFree(512 << 10)
	t0 := time.Now()
	for _, err := range []error{
		os.Mkdir(e.m("no"), 0755), os.WriteFile(e.m("no"), nil, 0644), os.Symlink("x", e.m("no")),
		os.Link(e.m("small"), e.m("no")), unix.Mknod(e.m("no"), unix.S_IFIFO|0600, 0),
		unix.Setxattr(e.m("small"), "user.no", []byte("x"), 0),
	} {
		if !errors.Is(err, unix.ENOSPC) {
			t.Errorf("%v", err)
		}
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("that took %v", d)
	}
	if _, err := os.Lstat(e.m("no")); err == nil {
		t.Error("it was made")
	}
	for i := range 300 { // each is a record in the journal
		must(t, os.Rename(e.m("small"), e.m("renamed")))
		must(t, os.Chmod(e.m("renamed"), os.FileMode(0600+i%2)))
		must(t, os.Rename(e.m("renamed"), e.m("small")))
	}
	must(t, os.Truncate(e.m("small"), 3))
	must(t, f.Sync())
	must(t, os.Remove(e.m("first")))
	if s := grepLine(e.fs.Status(), "space_errors"); strings.HasSuffix(s, " 0") || s == "" {
		t.Errorf("%q", s)
	}
	must(t, f.Close())
	// Removing makes space at once.
	must(t, os.Remove(e.m("big")))
	must(t, os.WriteFile(e.m("again"), pattern(4, 1<<20), 0644))
	e.ctl("resume")
	e.sync()
	e.backingIs("again", pattern(4, 1<<20))
	e.backingIs("small", []byte("sma"))
	same(t, "backing", describe(t, e.back), describe(t, e.mnt))
	e.unmount()
}

// Another program fills the disk: clean data goes, changes stay, and it ends.
// When there is space again, all goes on.
func TestReserveOthersFill(t *testing.T) {
	e := reserveEnv(t, "tmpfs")
	for i := range 5 {
		must(t, os.WriteFile(e.b(fmt.Sprint("f", i)), pattern(int64(i), 4<<20), 0644))
	}
	e.mount()
	for i := range 4 {
		os.ReadFile(e.m(fmt.Sprint("f", i)))
	}
	e.ctl("pause")
	e.edit("f0", 100, []byte("a change"))
	waitFor(t, func() bool {
		e.fillDisk() // also what the last round made free
		time.Sleep(100 * time.Millisecond)
		return e.fs.cachedBlocks.Load() == e.fs.dirtyBlocks.Load()
	})
	e.fillDisk()
	n := e.fs.evictions.Load()
	want := pattern(0, 4<<20)
	copy(want[100:], "a change")
	for i := range 4 {
		w := want
		if i > 0 {
			w = pattern(int64(i), 4<<20)
		}
		if b, err := os.ReadFile(e.m(fmt.Sprint("f", i))); err != nil || !bytes.Equal(b, w) {
			t.Errorf("f%d: %d bytes, %v", i, len(b), err)
		}
	}
	f, err := os.OpenFile(e.m("f1"), os.O_WRONLY, 0)
	must(t, err)
	defer f.Close()
	t0 := time.Now()
	if _, err := f.Write(want); !errors.Is(err, unix.ENOSPC) || time.Since(t0) > 2*time.Second {
		t.Errorf("%v after %v", err, time.Since(t0))
	}
	must(t, f.Close())
	time.Sleep(700 * time.Millisecond)
	if got := e.fs.evictions.Load(); got > n+10 {
		t.Errorf("it goes on evicting: %d, %d", n, got)
	}
	e.emptyDisk()
	must(t, os.WriteFile(e.m("f1"), want, 0644))
	os.ReadFile(e.m("f4")) // the kernel has no pages of it
	waitFor(t, func() bool { return e.space() == "ok" })
	if e.fs.cachedBlocks.Load()*e.fs.bs < 8<<20 {
		t.Errorf("%d blocks cached", e.fs.cachedBlocks.Load())
	}
	e.ctl("resume")
	e.sync()
	e.backingIs("f0", want)
	e.backingIs("f1", want)
	e.unmount()
}

// Below twice the reserve prefetch stops. Above it, it goes on.
func TestReservePrefetch(t *testing.T) {
	e := newSmallEnv(t, Config{BlockSize: 64 << 10, CacheSize: 1 << 40, KeepFree: 4 << 20, ReadAhead: 8}, "size=32m")
	want := pattern(1, 8<<20)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	f, err := os.Open(e.m("f"))
	must(t, err)
	defer f.Close()
	b := make([]byte, 64<<10)
	read := func(from int) {
		t.Helper()
		for i := from; i < from+8; i++ {
			_, err := f.ReadAt(b, int64(i)*64<<10)
			must(t, err)
			if !bytes.Equal(b, want[i*64<<10:(i+1)*64<<10]) {
				t.Fatal("wrong data")
			}
		}
	}
	e.leaveFree(6 << 20) // more than R, less than 2R
	read(0)
	time.Sleep(300 * time.Millisecond)
	if n := e.fs.prefetchByte.Load(); n != 0 {
		t.Errorf("%d bytes prefetched", n)
	}
	if s := e.space(); s != "low" {
		t.Errorf("space: %s", s)
	}
	e.emptyDisk()
	read(8)
	waitFor(t, func() bool { return e.fs.prefetchByte.Load() > 0 })
	must(t, f.Close())
	e.unmount()
}

// A quota is not in what statfs says: the error tells.
func TestReserveQuota(t *testing.T) {
	statfsCache = func(p string, s *unix.Statfs_t) error {
		err := unix.Statfs(p, s)
		s.Blocks, s.Bavail = 1<<30, 1<<29
		return err
	}
	e := newSmallEnv(t, Config{BlockSize: 64 << 10, CacheSize: 1 << 40, KeepFree: 1 << 20}, "size=16m")
	t.Cleanup(func() { e.unmount(); statfsCache = unix.Statfs })
	for i := range 6 {
		must(t, os.WriteFile(e.b(fmt.Sprint("f", i)), pattern(int64(i), 4<<20), 0644))
	}
	e.mount()
	for i := range 6 {
		if b, err := os.ReadFile(e.m(fmt.Sprint("f", i))); err != nil || !bytes.Equal(b, pattern(int64(i), 4<<20)) {
			t.Errorf("f%d: %d bytes, %v", i, len(b), err)
		}
	}
	for i := range 6 {
		must(t, os.WriteFile(e.m(fmt.Sprint("new", i)), pattern(int64(i), 4<<20), 0644))
	}
	e.sync()
	for i := range 6 {
		e.backingIs(fmt.Sprint("new", i), pattern(int64(i), 4<<20))
	}
	e.unmount()
}

// The last inodes are for what cachefs itself must write.
func TestReserveInodes(t *testing.T) {
	e := newSmallEnv(t, Config{KeepFree: 1 << 20}, "size=32m,nr_inodes=600")
	e.mount()
	n := 0
	for ; n < 1000; n++ {
		if err := unix.Mknod(e.m(fmt.Sprint("f", n)), unix.S_IFIFO|0600, 0); err != nil {
			if err != unix.ENOSPC {
				t.Fatal(err)
			}
			break
		}
	}
	var s unix.Statfs_t
	must(t, unix.Statfs(e.cache, &s))
	if s.Ffree < minInodes-5 || s.Ffree > minInodes+5 {
		t.Errorf("%d inodes are free after %d files", s.Ffree, n)
	}
	for i := range 5 {
		must(t, os.Remove(e.m(fmt.Sprint("f", i))))
	}
	must(t, unix.Mknod(e.m("again"), unix.S_IFIFO|0600, 0))
	e.sync()
	same(t, "backing", describe(t, e.back), describe(t, e.mnt))
	e.unmount()
}

// A percentage as --cache-size does not count what is kept free.
func TestReservePercentage(t *testing.T) {
	const M = 1 << 20
	free := int64(100 * M)
	statfsCache = func(p string, s *unix.Statfs_t) error {
		*s = unix.Statfs_t{Bsize: 4096, Blocks: 1000 * M / 4096, Bavail: uint64(free / 4096)}
		return nil
	}
	defer func() { statfsCache = unix.Statfs }()
	fs := &FS{cfg: Config{CachePercent: 50, KeepFree: 30 * M}, bs: M}
	fs.space.fs = fs
	fs.cachedBlocks.Store(200)
	if got := fs.percentCapacity(); got != 135*M {
		t.Errorf("%d MiB, want 135", got/M)
	}
	free = 10 * M
	if got := fs.percentCapacity(); got != 100*M {
		t.Errorf("%d MiB, want 100: the half of what is cached", got/M)
	}
	fs.cfg.KeepFree, fs.cfg.KeepFreePercent = 0, 1
	free = 100 * M
	if got := fs.percentCapacity(); got != (100*M-1000*M/16+200*M)/2 {
		t.Errorf("%d bytes", got)
	}
}

// A client that waits for space can be interrupted, and waits no longer than
// spaceIdle if the flusher gets nowhere.
func TestReserveWait(t *testing.T) {
	defer func(d time.Duration) { spaceIdle = d }(spaceIdle)
	spaceIdle = 300 * time.Millisecond
	e := reserveEnv(t, "tmpfs")
	must(t, os.Mkdir(e.b("d"), 0755))
	e.mount()
	must(t, os.WriteFile(e.m("d/f"), pattern(1, 1<<20), 0644))
	must(t, os.RemoveAll(e.b("d"))) // the upload fails, and is tried again
	must(t, os.WriteFile(e.b("d"), nil, 0644))
	e.fillDisk()
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	var w spaceWait
	if err := e.fs.waitSpace(ctx, &w, 1, spaceFull, time.Minute); err != syscall.EINTR {
		t.Errorf("%v", err)
	}
	for _, max := range []time.Duration{2 * time.Second, 100 * time.Millisecond} { // the second time at once
		w = spaceWait{}
		t0 := time.Now()
		if err := e.fs.waitSpace(context.Background(), &w, 1, spaceFull, time.Minute); err != syscall.ENOSPC || time.Since(t0) > max {
			t.Errorf("%v after %v", err, time.Since(t0))
		}
	}
	e.emptyDisk()
	must(t, os.Remove(e.b("d")))
	must(t, os.Mkdir(e.b("d"), 0755))
	e.sync()
	e.backingIs("d/f", pattern(1, 1<<20))
	e.unmount()
}

// Many clients at the same time on a disk that is too small, while another
// program fills it now and then: no deadlock, and nothing is wrong or lost.
func TestReserveStress(t *testing.T) {
	e := reserveEnv(t, "tmpfs")
	e.mount()
	var wg sync.WaitGroup
	end := time.Now().Add(4 * time.Second)
	wants := make([]map[string][]byte, 8)
	for g := range wants {
		want := map[string][]byte{}
		wants[g] = want
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(g)))
			for time.Now().Before(end) {
				name := fmt.Sprintf("%d-%d", g, r.Intn(6))
				full := func(err error) bool {
					if err != nil && !errors.Is(err, unix.ENOSPC) {
						t.Errorf("%s: %v", name, err)
					}
					return err != nil
				}
				b, have := want[name]
				switch k := r.Intn(10); {
				case k < 5:
					f, err := os.OpenFile(e.m(name), os.O_RDWR|os.O_CREATE, 0644)
					if full(err) {
						continue
					}
					data := randBytes(r, 1+r.Intn(1<<20))
					off := 0
					if len(b) > 0 {
						off = r.Intn(len(b))
					}
					n, err := f.WriteAt(data, int64(off))
					full(err)
					b = append([]byte(nil), b...)
					if n > 0 && len(b) < off+n {
						b = append(b, make([]byte, off+n-len(b))...)
					}
					copy(b[min(off, len(b)):], data[:n])
					want[name] = b
					if err := f.Close(); err != nil {
						t.Error(err)
					}
				case !have:
				case k < 8:
					got, err := os.ReadFile(e.m(name))
					if err != nil || !bytes.Equal(got, b) {
						t.Errorf("%s: %d bytes, want %d: %v", name, len(got), len(b), err)
					}
				default:
					if err := os.Remove(e.m(name)); err != nil {
						t.Error(err)
					}
					delete(want, name)
				}
			}
		}()
	}
	for time.Now().Before(end) {
		p := filepath.Join(filepath.Dir(e.cache), "fill")
		os.WriteFile(p, make([]byte, 28<<20), 0600)
		time.Sleep(300 * time.Millisecond)
		os.Remove(p)
		time.Sleep(300 * time.Millisecond)
	}
	wg.Wait()
	e.sync()
	for _, want := range wants {
		for name, b := range want {
			e.backingIs(name, b)
		}
	}
	e.unmount()
}
