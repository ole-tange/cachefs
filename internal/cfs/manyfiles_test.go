// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func openFds() int {
	d, _ := os.ReadDir("/proc/self/fd")
	return len(d)
}

// watchFds samples the number of open fds until stop is called and
// returns the largest.
func watchFds() (stop func() int) {
	var max atomic.Int64
	done := make(chan struct{})
	go func() {
		for {
			if n := int64(openFds()); n > max.Load() {
				max.Store(n)
			}
			select {
			case <-done:
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return func() int { close(done); return int(max.Load()) }
}

// Reading many files quickly must not use up the open files: closed
// files waiting for their meta file, and closed files in the prefetch
// grace, each hold fds. Before they were bounded, 20,000 files read by
// 16 readers failed with EMFILE under a limit of 20,000.
func TestManyFilesReadFdsBounded(t *testing.T) {
	n := 20000
	if testing.Short() {
		n = 4000
	}
	e := newEnv(t, Config{BlockSize: 4096, ReadAhead: 2})
	body := func(i int) []byte {
		return append([]byte(strconv.Itoa(i)+"\n"), bytes.Repeat([]byte{byte(i)}, 20000)...)
	}
	for i := 0; i < n; i++ {
		if i%100 == 0 {
			must(t, os.Mkdir(e.b(fmt.Sprintf("d%03d", i/100)), 0755))
		}
		must(t, os.WriteFile(e.b(fmt.Sprintf("d%03d/%d", i/100, i)), body(i), 0644))
	}
	e.mount()
	for d := 0; d < (n+99)/100; d++ {
		_, err := os.ReadDir(e.m(fmt.Sprintf("d%03d", d)))
		must(t, err)
	}
	base := openFds()
	stop := watchFds()
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += 16 {
				p := e.m(fmt.Sprintf("d%03d/%d", i/100, i))
				b, err := os.ReadFile(p)
				if err != nil || !bytes.Equal(b, body(i)) {
					t.Errorf("%s: %d bytes, %v", p, len(b), err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	max := stop()
	t.Logf("%d files read, at most %d fds (%d before)", n, max, base)
	// Lingering states (maxLingering) plus files in their grace
	// (maxGraces, 2 fds each) plus the readers and some slack.
	if lim := base + 4*maxLingering + 2*maxGraces + 200; max > lim {
		t.Fatalf("%d fds open at most, want at most %d", max, lim)
	}
}

// Many files open for writing at once must work: 150,000 by default
// (CFS_TEST_OPEN_FILES=n changes it; -short uses 10,000). cachefs
// holds one fd per open file, so the open files limit is raised
// (RaiseNofile); the test is skipped if it cannot be raised far enough
// for the test's own fds plus cachefs's.
func TestManyFilesOpenForWriting(t *testing.T) {
	n := 150000
	if testing.Short() {
		n = 10000
	}
	if s := os.Getenv("CFS_TEST_OPEN_FILES"); s != "" {
		v, err := strconv.Atoi(s)
		must(t, err)
		n = v
	}
	if lim := RaiseNofile(); lim < uint64(2*n+2000) {
		t.Skipf("open files limit %d is too low for %d files open at once (needs root or a higher hard limit)", lim, n)
	}
	e := newEnv(t, Config{BlockSize: 4096})
	dirs := (n + 999) / 1000
	for d := 0; d < dirs; d++ {
		must(t, os.Mkdir(e.b(fmt.Sprintf("d%03d", d)), 0755))
	}
	e.mount()
	name := func(i int) string { return fmt.Sprintf("d%03d/f%d", i/1000, i) }
	files := make([]*os.File, n)
	t0 := time.Now()
	var wg sync.WaitGroup
	const workers = 32
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += workers {
				f, err := os.OpenFile(e.m(name(i)), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
				if err != nil {
					t.Errorf("open %d: %v", i, err)
					return
				}
				files[i] = f
				if _, err := f.WriteString(strconv.Itoa(i) + "\n"); err != nil {
					t.Errorf("write %d: %v", i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	t.Logf("%d files open for writing after %v (%d fds)", n, time.Since(t0).Round(time.Millisecond), openFds())
	defer func() {
		for _, f := range files {
			if f != nil {
				f.Close()
			}
		}
	}()
	if t.Failed() {
		t.FailNow()
	}
	// All are still open: a second write to each goes through.
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < n; i += workers {
				if _, err := files[i].WriteString("x\n"); err != nil {
					t.Errorf("second write %d: %v", i, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	for i, f := range files {
		if err := f.Close(); err != nil {
			t.Errorf("close %d: %v", i, err)
		}
		files[i] = nil
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("written and closed after %v", time.Since(t0).Round(time.Millisecond))
	e.sync()
	t.Logf("synced after %v", time.Since(t0).Round(time.Millisecond))
	for i := 0; i < n; i++ {
		want := strconv.Itoa(i) + "\nx\n"
		b, err := os.ReadFile(e.b(name(i)))
		if err != nil || string(b) != want {
			t.Fatalf("backing %s: %q %v, want %q", name(i), b, err, want)
		}
	}
}

// Reading files in parallel right after mount, in directories that are
// being listed meanwhile, must never see a placeholder half made:
// lookups do not take the directory lock when the entry exists, so a
// placeholder made in place could be read as empty (before its size
// was set) or dropped as "changed in backing" (before its meta file
// and times were written). Placeholders are now made in cache/tmp and
// renamed into place.
func TestParallelReadsWhileListing(t *testing.T) {
	rounds := 4
	if testing.Short() {
		rounds = 1
	}
	for r := 0; r < rounds; r++ {
		e := newEnv(t, Config{BlockSize: 4096})
		const n = 4000
		for i := 0; i < n; i++ {
			if i%400 == 0 {
				must(t, os.Mkdir(e.b(fmt.Sprintf("d%02d", i/400)), 0755))
			}
			must(t, os.WriteFile(e.b(fmt.Sprintf("d%02d/%d", i/400, i)), []byte(strconv.Itoa(i)), 0644))
		}
		e.mount()
		var wg sync.WaitGroup
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := w; i < n; i += 16 {
					p := e.m(fmt.Sprintf("d%02d/%d", i/400, i))
					if b, err := os.ReadFile(p); err != nil || string(b) != strconv.Itoa(i) {
						t.Errorf("round %d: %s: %q %v", r, p, b, err)
						return
					}
				}
			}(w)
		}
		// List some directories meanwhile.
		for d := 0; d < n/400; d += 2 {
			if _, err := os.ReadDir(e.m(fmt.Sprintf("d%02d", d))); err != nil {
				t.Error(err)
			}
		}
		wg.Wait()
		if t.Failed() {
			t.FailNow()
		}
		left, _ := os.ReadDir(filepath.Join(e.cache, "tmp"))
		if len(left) != 0 {
			t.Fatalf("round %d: %d entries left in cache/tmp", r, len(left))
		}
		e.unmount()
	}
}

// A name that is looked up while its directory is being listed exists,
// also when the listing ends between the look in the cache and the look
// at whether the directory is listed.
func TestLookupWhileListing(t *testing.T) {
	e := newEnv(t, Config{})
	const dirs, files = 300, 8
	for d := range dirs {
		must(t, os.Mkdir(e.b(fmt.Sprint(d)), 0755))
		for f := range files {
			must(t, os.WriteFile(e.b(fmt.Sprintf("%d/%d", d, f)), nil, 0644))
		}
	}
	e.mount()
	for d := range dirs {
		var wg sync.WaitGroup
		wg.Add(1 + files)
		go func() {
			defer wg.Done()
			os.ReadDir(e.m(fmt.Sprint(d)))
		}()
		for f := range files {
			go func() {
				defer wg.Done()
				if _, err := os.Lstat(e.m(fmt.Sprintf("%d/%d", d, f))); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
	}
}
