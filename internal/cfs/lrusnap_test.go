// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type lruDumpEnt struct {
	k                    lruKey
	pf                   int
	cold, behind, marker bool
}

// dump returns the LRU front to back, the marker included.
func (l *lru) dump() []lruDumpEnt {
	l.mu.Lock()
	defer l.mu.Unlock()
	var d []lruDumpEnt
	for e := l.l.Front(); e != nil; e = e.Next() {
		en := e.Value.(*lruEnt)
		d = append(d, lruDumpEnt{en.key, en.pf, en.cold, en.behind, en.marker})
	}
	return d
}

// sameLRU fails unless a and b hold the same extents in the same order
// with the same bookkeeping.
func sameLRU(t *testing.T, a, b *lru) {
	t.Helper()
	da, db := a.dump(), b.dump()
	if !reflect.DeepEqual(da, db) {
		n := min(len(da), len(db))
		for i := 0; i < n; i++ {
			if da[i] != db[i] {
				t.Fatalf("LRU differs at %d of %d/%d: %+v, want %+v", i, len(db), len(da), db[i], da[i])
			}
		}
		t.Fatalf("LRU has %d entries, want %d", len(db), len(da))
	}
	if a.hot != b.hot || a.behind != b.behind {
		t.Fatalf("hot %d behind %d, want hot %d behind %d", b.hot, b.behind, a.hot, a.behind)
	}
	if len(a.m) != len(b.m) || len(a.byIno) != len(b.byIno) {
		t.Fatalf("maps: %d/%d, want %d/%d", len(b.m), len(b.byIno), len(a.m), len(a.byIno))
	}
	for k, e := range b.m {
		if e.Value.(*lruEnt).key != k || b.byIno[k.ino][k.ext] != e {
			t.Fatalf("index of %v is wrong", k)
		}
	}
}

// randLRU builds an LRU by random use: client reads and writes,
// prefetch, deleted files and evictions.
func randLRU(r *rand.Rand, ops int) *lru {
	l := newLRU(4)
	l.setColdInsert(r.Float64())
	inos := []uint64{1, 2, 3, 77, 1 << 20, 1<<40 + 5, 1<<64 - 1}
	for i := 0; i < 20; i++ {
		inos = append(inos, uint64(r.Int63()))
	}
	for i := 0; i < ops; i++ {
		ino := inos[r.Intn(len(inos))]
		b := r.Int63n(400)
		if r.Intn(50) == 0 {
			b = r.Int63() / 2
		}
		switch x := r.Intn(100); {
		case x < 30:
			l.touch(ino, b)
		case x < 50:
			l.touchRead(ino, b)
		case x < 90:
			l.insertCold(ino, b)
		case x < 92:
			l.removeIno(ino)
		case x < 97:
			l.popOldest()
		default:
			l.setColdInsert(r.Float64())
		}
	}
	return l
}

func writeSnapBytes(t *testing.T, l *lru, h lruSnapHdr) []byte {
	t.Helper()
	p := filepath.Join(t.TempDir(), "lru.snap")
	if _, _, err := writeLRUSnapFile(p, l, h); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	must(t, err)
	return b
}

func TestLRUSnapRoundTrip(t *testing.T) {
	want := lruSnapHdr{bs: 64 << 10, extBlocks: 4, cacheID: 0x1234567890abcdef}
	for seed := int64(0); seed < 30; seed++ {
		r := rand.New(rand.NewSource(seed))
		ops := []int{0, 1, 5, 100, 3000}[seed%5]
		l := randLRU(r, ops)
		h := want
		h.clean, h.dirty = uint64(r.Intn(1000)), uint64(r.Intn(1000))
		b := writeSnapBytes(t, l, h)
		l2, h2, err := decodeLRUSnap(bytes.NewReader(b), want)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		if h2.clean != h.clean || h2.dirty != h.dirty || h2.records != uint64(l.len()) {
			t.Fatalf("seed %d: header %+v", seed, h2)
		}
		l2.coldFrac = l.coldFrac
		sameLRU(t, l, l2)
		cold := 0
		for _, d := range l2.dump() {
			if d.cold {
				cold++
			}
		}
		if seed == 4 {
			t.Logf("%d extents, %d cold, marker after %d: %d bytes", l.len(), cold, l.len()-cold-l.behind, len(b))
		}
		// It goes on working.
		for i := 0; i < 200; i++ {
			l2.insertCold(5, int64(i))
			l2.touch(6, int64(i))
		}
		l2.check(t)
	}
}

func TestLRUSnapRefused(t *testing.T) {
	want := lruSnapHdr{bs: 64 << 10, extBlocks: 4, cacheID: 42}
	r := rand.New(rand.NewSource(1))
	l := randLRU(r, 2000)
	h := want
	h.clean, h.dirty = 100, 7
	good := writeSnapBytes(t, l, h)
	if _, _, err := decodeLRUSnap(bytes.NewReader(good), want); err != nil {
		t.Fatal(err)
	}
	refused := func(what string, b []byte, w lruSnapHdr) {
		t.Helper()
		if _, _, err := decodeLRUSnap(bytes.NewReader(b), w); err == nil {
			t.Fatalf("%s: accepted", what)
		}
	}
	for _, c := range []struct {
		what string
		mod  func(*lruSnapHdr)
	}{
		{"other cache", func(w *lruSnapHdr) { w.cacheID = 43 }},
		{"no cache id", func(w *lruSnapHdr) { w.cacheID = 0 }},
		{"block size", func(w *lruSnapHdr) { w.bs = 128 << 10 }},
		{"extent size", func(w *lruSnapHdr) { w.extBlocks = 16 }},
	} {
		w := want
		c.mod(&w)
		refused(c.what, good, w)
	}
	// Header fields that do not fit the body.
	for _, c := range []struct {
		what string
		mod  func(*lruSnapHdr)
	}{
		{"records+1", func(h *lruSnapHdr) { h.records++ }},
		{"records-1", func(h *lruSnapHdr) { h.records-- }},
		{"marker", func(h *lruSnapHdr) { h.marker = h.records + 1 }},
		{"clean", func(h *lruSnapHdr) { h.clean++ }},
	} {
		hh, err := decodeLRUSnapHdr(good, want)
		must(t, err)
		c.mod(&hh)
		b := append(hh.encode(), good[lruSnapHdrSize:]...)
		refused(c.what, b, want)
	}
	// Another version.
	b := bytes.Clone(good)
	b[4]++
	refused("version", b, want)
	// Truncated anywhere, or with data after the end.
	for n := 0; n < len(good); n++ {
		refused(fmt.Sprintf("truncated to %d of %d", n, len(good)), good[:n], want)
	}
	refused("trailing byte", append(bytes.Clone(good), 0), want)
	// A changed byte is refused, or (bytes of the gzip header that no
	// checksum covers) gives the same LRU.
	for i := range good {
		b := bytes.Clone(good)
		b[i] ^= 1 << (i % 8)
		l2, _, err := decodeLRUSnap(bytes.NewReader(b), want)
		if err != nil {
			continue
		}
		if i < lruSnapHdrSize || i >= lruSnapHdrSize+10 {
			t.Fatalf("byte %d changed: accepted", i)
		}
		l2.coldFrac = l.coldFrac
		sameLRU(t, l, l2)
	}
	// A cold extent in front of the marker.
	l3 := newLRU(4)
	l3.touch(1, 0)
	l3.mu.Lock()
	l3.l.Front().Value.(*lruEnt).cold = true
	l3.mu.Unlock()
	refused("cold in front", writeSnapBytes(t, l3, want), want)
}

// metaCounts counts the cached and dirty blocks in the meta files of
// an unmounted cache, as scanMeta does.
func (e *env) metaCounts(bs int64) (cached, dirty int64) {
	e.t.Helper()
	dirs, err := os.ReadDir(filepath.Join(e.cache, "meta"))
	must(e.t, err)
	for _, d := range dirs {
		sub := filepath.Join(e.cache, "meta", d.Name())
		files, _ := os.ReadDir(sub)
		for _, f := range files {
			ino, err := strconv.ParseUint(f.Name(), 16, 64)
			if err != nil {
				continue
			}
			var s unix.Stat_t
			if unix.Stat(filepath.Join(sub, f.Name()+".d"), &s) != nil || s.Ino != ino {
				continue
			}
			buf, err := os.ReadFile(filepath.Join(sub, f.Name()))
			must(e.t, err)
			h, words, err := decodeMeta(buf, ino, bs)
			if err != nil || h.flags&fData == 0 {
				continue
			}
			for _, w := range words {
				switch wordState(w) {
				case bClean:
					cached++
				case bDirty:
					cached++
					dirty++
				}
			}
		}
	}
	return
}

func (e *env) exists(name string) bool {
	_, err := os.Lstat(filepath.Join(e.cache, name))
	return err == nil
}

// stableLRU waits until prefetch and the kernel's read-ahead are done
// and returns the LRU.
func (e *env) stableLRU() []lruDumpEnt {
	e.t.Helper()
	var last []lruDumpEnt
	for i := 0; i < 100; i++ {
		time.Sleep(50 * time.Millisecond)
		d := e.fs.lru.dump()
		if e.pfIdle() && reflect.DeepEqual(d, last) {
			return d
		}
		last = d
	}
	e.t.Fatal("the LRU does not settle")
	return nil
}

// crash stops the file system without the clean unmount: no LRU
// snapshot and no clean marker. The meta files are persisted first, so
// what the test wrote is there.
func (e *env) crash() {
	e.t.Helper()
	e.unsummed = true
	must(e.t, e.srv.Unmount())
	e.srv.Wait()
	f := e.fs
	f.Interrupt()
	f.wg.Wait()
	f.pf.shutdown()
	f.checkpoint(true)
	f.j.Close()
	e.srv, e.fs = nil, nil
}

// lruSnapFiles fills backing with files and uses them in all the ways
// that leave traces in the LRU.
func lruSnapFiles(t *testing.T, e *env) map[string][]byte {
	r := rand.New(rand.NewSource(7))
	files := map[string][]byte{}
	for i := 0; i < 12; i++ {
		name := fmt.Sprintf("f%02d", i)
		files[name] = randBytes(r, 1<<20)
		must(t, os.WriteFile(e.b(name), files[name], 0644))
	}
	e.mount()
	for i := 0; i < 6; i++ {
		name := fmt.Sprintf("f%02d", i)
		got, err := os.ReadFile(e.m(name))
		must(t, err)
		if !bytes.Equal(got, files[name]) {
			t.Fatalf("%s differs", name)
		}
	}
	// The start of a file: the read-ahead behind it is cold.
	for i := 6; i < 10; i++ {
		f, err := os.Open(e.m(fmt.Sprintf("f%02d", i)))
		must(t, err)
		buf := make([]byte, 4096)
		for off := int64(0); off < 3*64<<10; off += 64 << 10 {
			_, err = f.ReadAt(buf, off)
			must(t, err)
		}
		f.Close()
	}
	// Written: dirty.
	w := randBytes(r, 200<<10)
	f, err := os.OpenFile(e.m("f10"), os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt(w, 300<<10)
	must(t, err)
	must(t, f.Close())
	copy(files["f10"][300<<10:], w)
	files["new"] = randBytes(r, 333<<10)
	must(t, os.WriteFile(e.m("new"), files["new"], 0644))
	// Read and deleted.
	_, err = os.ReadFile(e.m("f11"))
	must(t, err)
	must(t, os.Remove(e.m("f11")))
	delete(files, "f11")
	return files
}

func (e *env) checkFiles(files map[string][]byte) {
	e.t.Helper()
	for name, want := range files {
		got, err := os.ReadFile(e.m(name))
		must(e.t, err)
		if !bytes.Equal(got, want) {
			e.t.Fatalf("%s differs", name)
		}
	}
}

// After a clean unmount the LRU, its cold segment and the block
// counters come back from lru.snap as they were, without the scan.
func TestLRUSnapCleanRemount(t *testing.T) {
	const bs = 64 << 10
	e := newEnv(t, Config{BlockSize: bs, ReadAhead: 2, ExtentBlocks: 2})
	files := lruSnapFiles(t, e)
	if e.fs.lruFrom != "scan" {
		t.Fatalf("first mount: LRU from %q", e.fs.lruFrom)
	}
	before := e.stableLRU()
	cold, pf := 0, 0
	for _, d := range before {
		if d.cold {
			cold++
		}
		pf += d.pf
	}
	if cold == 0 || pf == 0 {
		t.Fatalf("no cold extents (%d) or prefetched blocks (%d) to test with", cold, pf)
	}
	cached, dirty := e.fs.cachedBlocks.Load(), e.fs.dirtyBlocks.Load()
	if dirty == 0 {
		t.Fatal("nothing dirty")
	}
	t.Logf("%d extents, %d cold, %d prefetched blocks unread; %d blocks cached, %d dirty", len(before)-1, cold, pf, cached, dirty)
	e.unmount()
	if !e.exists("clean") || !e.exists("lru.snap") || e.exists("lru.snap.tmp") || !e.exists("cacheid") {
		t.Fatal("clean unmount did not leave clean, lru.snap and cacheid")
	}
	if c, d := e.metaCounts(bs); c != cached || d != dirty {
		t.Fatalf("meta files: %d cached, %d dirty; counters %d, %d", c, d, cached, dirty)
	}
	for round := 0; round < 2; round++ {
		e.mount()
		if e.fs.lruFrom != "snapshot" {
			t.Fatalf("round %d: LRU from %q", round, e.fs.lruFrom)
		}
		if e.exists("clean") || e.exists("lru.snap") {
			t.Fatal("clean or lru.snap still there while mounted")
		}
		if got := e.fs.lru.dump(); !reflect.DeepEqual(got, before) {
			t.Fatalf("round %d: LRU differs:\n%v\nwant\n%v", round, got, before)
		}
		if c, d := e.fs.cachedBlocks.Load(), e.fs.dirtyBlocks.Load(); c != cached || d != dirty {
			t.Fatalf("round %d: %d cached, %d dirty, want %d, %d", round, c, d, cached, dirty)
		}
		e.fs.lru.check(t)
		e.unmount()
	}
	e.mount()
	f0 := e.fetched()
	e.checkFiles(files)
	if e.fetched() > f0+12<<20 {
		t.Fatalf("fetched %d bytes", e.fetched()-f0)
	}
	e.sync()
	for name, want := range files {
		got, err := os.ReadFile(e.b(name))
		must(t, err)
		if !bytes.Equal(got, want) {
			t.Fatalf("backing %s differs", name)
		}
	}
	e.unmount()
}

// Without a clean unmount the full scan runs, and the counters are
// those of the meta files.
func TestLRUSnapCrash(t *testing.T) {
	const bs = 64 << 10
	e := newEnv(t, Config{BlockSize: bs, ReadAhead: 2, ExtentBlocks: 2})
	files := lruSnapFiles(t, e)
	e.unmount()

	// A crash after the mount: no clean marker.
	e.mount()
	if e.fs.lruFrom != "snapshot" {
		t.Fatalf("LRU from %q", e.fs.lruFrom)
	}
	files["crash"] = bytes.Repeat([]byte("x"), 100<<10)
	must(t, os.WriteFile(e.m("crash"), files["crash"], 0644))
	must(t, os.Remove(e.m("f00")))
	delete(files, "f00")
	_, err := os.ReadFile(e.m("f09"))
	must(t, err)
	e.crash()
	if e.exists("clean") || e.exists("lru.snap") {
		t.Fatal("clean or lru.snap after a crash")
	}
	cached, dirty := e.metaCounts(bs)
	e.mount()
	if e.fs.lruFrom != "scan" {
		t.Fatalf("after a crash: LRU from %q", e.fs.lruFrom)
	}
	if c, d := e.fs.cachedBlocks.Load(), e.fs.dirtyBlocks.Load(); c != cached || d != dirty {
		t.Fatalf("%d cached, %d dirty, want %d, %d", c, d, cached, dirty)
	}
	e.checkFiles(files)
	e.unmount()

	// A stale lru.snap without clean, a clean without lru.snap, a
	// broken lru.snap, one of another cache: all scan.
	for _, c := range []struct {
		what string
		mod  func()
	}{
		{"stale lru.snap", func() { os.Remove(filepath.Join(e.cache, "clean")) }},
		{"no lru.snap", func() { os.Remove(filepath.Join(e.cache, "lru.snap")) }},
		{"broken lru.snap", func() {
			p := filepath.Join(e.cache, "lru.snap")
			b, err := os.ReadFile(p)
			must(t, err)
			b[len(b)-20] ^= 0xff
			must(t, os.WriteFile(p, b, 0600))
		}},
		{"other cache", func() {
			must(t, os.WriteFile(filepath.Join(e.cache, "cacheid"), []byte("0123456789abcdef\n"), 0600))
		}},
	} {
		if !e.exists("clean") || !e.exists("lru.snap") {
			t.Fatalf("%s: no clean unmount before", c.what)
		}
		cached, dirty := e.metaCounts(bs)
		c.mod()
		e.mount()
		if e.fs.lruFrom != "scan" {
			t.Fatalf("%s: LRU from %q", c.what, e.fs.lruFrom)
		}
		if e.exists("clean") || e.exists("lru.snap") {
			t.Fatalf("%s: clean or lru.snap still there", c.what)
		}
		if c2, d2 := e.fs.cachedBlocks.Load(), e.fs.dirtyBlocks.Load(); c2 != cached || d2 != dirty {
			t.Fatalf("%s: %d cached, %d dirty, want %d, %d", c.what, c2, d2, cached, dirty)
		}
		e.checkFiles(files)
		e.unmount()
	}
	e.mount()
	if e.fs.lruFrom != "snapshot" {
		t.Fatalf("LRU from %q", e.fs.lruFrom)
	}
	e.sync()
	e.unmount()
	for name, want := range files {
		got, err := os.ReadFile(e.b(name))
		must(t, err)
		if !bytes.Equal(got, want) {
			t.Fatalf("backing %s differs", name)
		}
	}
	if _, err := os.Stat(e.b("f00")); err == nil {
		t.Fatal("f00 not deleted in backing")
	}
}

// The mount removes clean and lru.snap before it changes anything in
// the cache: before the journal is opened (and rewritten) and before
// the meta files are touched.
func TestLRUSnapRemovedFirst(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("a"), []byte("hello"), 0644))
	e.mount()
	_, err := os.ReadFile(e.m("a"))
	must(t, err)
	// Pending records, so the mount has a journal to load.
	must(t, os.WriteFile(e.m("b"), []byte("world"), 0644))
	must(t, os.Rename(e.m("b"), e.m("c")))
	e.unmount()
	if !e.exists("clean") {
		t.Fatal("no clean marker")
	}
	snapshot := func() map[string]string {
		m := map[string]string{}
		filepath.Walk(e.cache, func(p string, fi os.FileInfo, err error) error {
			if err == nil && !fi.IsDir() {
				m[p] = fmt.Sprintf("%d %d", fi.Size(), fi.ModTime().UnixNano())
			}
			return nil
		})
		return m
	}
	called := false
	testHookLRUSnapTaken = func(f *FS) {
		if f.cfg.CacheDir != e.cache {
			return
		}
		called = true
		if e.exists("clean") || e.exists("lru.snap") || e.exists("manifest") {
			t.Error("clean, lru.snap or manifest not removed first")
		}
		if f.j != nil {
			t.Error("journal opened before the clean marker was removed")
		}
	}
	t.Cleanup(func() { testHookLRUSnapTaken = nil })
	pre := snapshot()
	e.mount()
	if !called {
		t.Fatal("hook not called")
	}
	if e.fs.lruFrom != "snapshot" {
		t.Fatalf("LRU from %q", e.fs.lruFrom)
	}
	// Nothing but the marker and the snapshot is gone, and the journal
	// is rewritten (so it is changed after the hook).
	post := snapshot()
	for p := range pre {
		if _, ok := post[p]; !ok && !strings.HasSuffix(p, "/clean") && !strings.HasSuffix(p, "/lru.snap") && !strings.HasSuffix(p, "/manifest") {
			t.Errorf("%s gone at mount", p)
		}
	}
	got, err := os.ReadFile(e.m("c"))
	must(t, err)
	if string(got) != "world" {
		t.Fatalf("c: %q", got)
	}
	e.unmount()
}

// Mount time with many cached files: from lru.snap and with the scan.
// CFS_TEST_SNAP_FILES sets the number of files (default 2000).
func TestLRUSnapMountTime(t *testing.T) {
	n := 2000
	if s := os.Getenv("CFS_TEST_SNAP_FILES"); s != "" {
		n, _ = strconv.Atoi(s)
	} else if testing.Short() {
		t.Skip("-short")
	}
	e := newEnv(t, Config{BlockSize: 4096, CheckpointInterval: 200 * time.Millisecond, CloseGrace: time.Millisecond})
	for i := 0; i < n; i++ {
		d := e.b(fmt.Sprintf("d%03d", i%1000))
		if i < 1000 {
			must(t, os.Mkdir(d, 0755))
		}
		must(t, os.WriteFile(filepath.Join(d, strconv.Itoa(i)), []byte(strconv.Itoa(i)), 0644))
	}
	e.mount()
	t0 := time.Now()
	// List the directories first: reading files in parallel in
	// directories that are being listed in the background can show a
	// file as empty (a race that has nothing to do with lru.snap).
	for i := 0; i < min(n, 1000); i++ {
		_, err := os.ReadDir(e.m(fmt.Sprintf("d%03d", i)))
		must(t, err)
	}
	fds := func() int {
		d, _ := os.ReadDir("/proc/self/fd")
		return len(d)
	}
	// cachefs keeps the files open a while after the last close: read
	// in batches, so the test stays within the limit of open files.
	const batch = 2000
	maxFds := 0
	for b := 0; b < n; b += batch {
		var wg sync.WaitGroup
		for w := 0; w < 16; w++ {
			wg.Add(1)
			go func(w int) {
				defer wg.Done()
				for i := b + w; i < min(b+batch, n); i += 16 {
					p := e.m(fmt.Sprintf("d%03d/%d", i%1000, i))
					if b, err := os.ReadFile(p); err != nil || string(b) != strconv.Itoa(i) {
						t.Errorf("%s: %q %v", p, b, err)
						return
					}
				}
			}(w)
		}
		wg.Wait()
		maxFds = max(maxFds, fds())
		for fds() > 4*batch {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if t.Failed() {
		t.FailNow()
	}
	t.Logf("%d files read in %v (at most %d open fds)", n, time.Since(t0).Round(time.Millisecond), maxFds)
	ext, cached := e.fs.lru.len(), e.fs.cachedBlocks.Load()
	if ext < n {
		t.Fatalf("%d extents for %d files", ext, n)
	}
	t0 = time.Now()
	e.unmount()
	t.Logf("unmount with lru.snap: %v", time.Since(t0).Round(time.Millisecond))
	fi, err := os.Stat(filepath.Join(e.cache, "lru.snap"))
	must(t, err)
	dropCaches := func() string {
		unix.Sync()
		if os.WriteFile("/proc/sys/vm/drop_caches", []byte("3\n"), 0200) == nil {
			return "cold page cache"
		}
		return "warm page cache"
	}
	how := dropCaches()
	t0 = time.Now()
	e.mount()
	dSnap := time.Since(t0)
	if e.fs.lruFrom != "snapshot" || e.fs.lru.len() != ext || e.fs.cachedBlocks.Load() != cached {
		t.Fatalf("LRU from %q: %d extents, %d blocks", e.fs.lruFrom, e.fs.lru.len(), e.fs.cachedBlocks.Load())
	}
	e.unmount()
	os.Remove(filepath.Join(e.cache, "clean"))
	how2 := dropCaches()
	t0 = time.Now()
	e.mount()
	dScan := time.Since(t0)
	if e.fs.lruFrom != "scan" || e.fs.lru.len() != ext || e.fs.cachedBlocks.Load() != cached {
		t.Fatalf("LRU from %q: %d extents, %d blocks", e.fs.lruFrom, e.fs.lru.len(), e.fs.cachedBlocks.Load())
	}
	e.unmount()
	t.Logf("%d cached extents: lru.snap %d bytes; mount with lru.snap %v (%s), with the scan %v (%s)",
		ext, fi.Size(), dSnap.Round(time.Millisecond), how, dScan.Round(time.Millisecond), how2)
}

// BenchmarkLRUSnap measures writing and reading a snapshot of 1M
// extents, with the extents of a file together and in random order.
func BenchmarkLRUSnap(b *testing.B) {
	const n = 1 << 20
	for _, order := range []string{"together", "random"} {
		b.Run(order, func(b *testing.B) {
			r := rand.New(rand.NewSource(1))
			l := newLRU(16)
			ino := uint64(1 << 20)
			for i := 0; i < n; {
				ino += uint64(1 + r.Intn(50))
				for k := 0; k < 1+r.Intn(8) && i < n; k++ {
					ext := int64(k)
					if order == "random" {
						l.touch(uint64(r.Int63n(n/4))+1<<20, r.Int63n(64)*16)
					} else {
						l.touch(ino, ext*16)
					}
					i++
				}
			}
			for i := 0; i < n/20; i++ {
				l.insertCold(ino+uint64(i/8), int64(i%8)*16)
			}
			want := lruSnapHdr{bs: 1 << 20, extBlocks: 16, cacheID: 1}
			p := filepath.Join(b.TempDir(), "lru.snap")
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				t0 := time.Now()
				_, size, err := writeLRUSnapFile(p, l, want)
				if err != nil {
					b.Fatal(err)
				}
				t1 := time.Now()
				l2, _, err := readLRUSnapFile(p, want)
				if err != nil {
					b.Fatal(err)
				}
				b.Logf("%d extents: %.1f MB, write %v, read %v", l2.len(), float64(size)/1e6, t1.Sub(t0).Round(time.Millisecond), time.Since(t1).Round(time.Millisecond))
			}
		})
	}
}
