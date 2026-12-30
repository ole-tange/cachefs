// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

type env struct {
	t     *testing.T
	back  string
	cache string
	mnt   string
	fs    *FS
	srv   *fuse.Server
	cfg   Config

	// spoiled: the test has damaged data or checksums in the cache.
	// unsummed: not all blocks have a checksum, because they are from an
	// older version or a crash.
	spoiled, unsummed bool
	// mayFind: codes of errors that fsck may find after what the test did.
	mayFind string
}

func newEnv(t *testing.T, cfg Config) *env {
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse")
	}
	d := t.TempDir()
	e := &env{t: t, back: filepath.Join(d, "back"), cache: filepath.Join(d, "cache"), mnt: filepath.Join(d, "mnt"), cfg: cfg}
	// CFS_TEST_BACKING puts the backing directory on another file
	// system (sshfs, NFS, another cachefs mount, ...).
	if root := os.Getenv("CFS_TEST_BACKING"); root != "" {
		b, err := os.MkdirTemp(root, "back")
		if err != nil {
			t.Fatal(err)
		}
		e.back = b
		t.Cleanup(func() { os.RemoveAll(b) })
	}
	for _, p := range []string{e.back, e.cache, e.mnt} {
		os.Mkdir(p, 0755)
	}
	t.Cleanup(func() { e.unmount() })
	return e
}

func (e *env) mount() {
	e.t.Helper()
	cfg := e.cfg
	cfg.Backing = e.back
	cfg.CacheDir = e.cache
	if cfg.BlockSize == 0 {
		cfg.BlockSize = 64 << 10
	}
	if cfg.FlushDelay == 0 {
		cfg.FlushDelay = time.Hour // only explicit syncs
	}
	cfg.Logger = testLogger()
	f, err := New(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	srv, err := mountForTest(f, e.mnt)
	if err != nil {
		e.t.Fatal(err)
	}
	f.Start()
	e.fs, e.srv = f, srv
}

func testLogger() *log.Logger {
	if testing.Verbose() {
		return log.New(os.Stderr, "cachefs: ", log.Lmicroseconds)
	}
	return log.New(io.Discard, "", 0)
}

func mountForTest(f *FS, mnt string) (*fuse.Server, error) {
	ttl := time.Hour
	return fs.Mount(mnt, f.Root(), &fs.Options{
		EntryTimeout: &ttl, AttrTimeout: &ttl, NegativeTimeout: &ttl,
		NullPermissions: true,
		MountOptions: fuse.MountOptions{
			DirectMount: true, Options: []string{"default_permissions"}, MaxWrite: 1 << 20,
		},
	})
}

func (e *env) unmount() {
	if e.srv == nil {
		return
	}
	if err := e.srv.Unmount(); err != nil {
		// Probably a file left open by a failed test: detach and
		// leave the server behind.
		e.t.Errorf("unmount: %v", err)
		unix.Unmount(e.mnt, unix.MNT_DETACH)
		e.srv, e.fs = nil, nil
		return
	}
	e.srv.Wait()
	e.fs.Stop()
	if e.fs.forced {
		e.mayFind += " R-NOREC J-REPLAY B-COUNT" // records were lost
	}
	if n := e.fs.sumErrors.Load(); n != 0 && !e.spoiled {
		e.t.Errorf("%d blocks did not fit their checksum", n)
	}
	e.srv, e.fs = nil, nil
	if e.exists("clean") && !e.spoiled {
		e.checkSums()
		e.noErrors()
	}
}

func (e *env) m(p string) string { return filepath.Join(e.mnt, p) }
func (e *env) b(p string) string { return filepath.Join(e.back, p) }

func (e *env) sync() {
	e.t.Helper()
	if s := e.ctl("sync"); !strings.HasPrefix(s, "ok") {
		e.t.Fatalf("sync: %q", s)
	}
}

func (e *env) fetched() int64 { return e.fs.fetchedByte.Load() }

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func randBytes(r *rand.Rand, n int) []byte {
	b := make([]byte, n)
	r.Read(b)
	return b
}

// Partial caching: tail only fetches the last blocks.
func TestTailFetchesOnlyTail(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ReadAhead: 1})
	data := randBytes(rand.New(rand.NewSource(1)), 10<<20)
	must(t, os.WriteFile(e.b("big"), data, 0644))
	e.mount()
	f, err := os.Open(e.m("big"))
	must(t, err)
	buf := make([]byte, 100)
	_, err = f.ReadAt(buf, int64(len(data)-100))
	must(t, err)
	f.Close()
	if !bytes.Equal(buf, data[len(data)-100:]) {
		t.Fatal("tail data differs")
	}
	if got := e.fetched(); got > 256<<10 {
		t.Fatalf("fetched %d bytes for a 100 byte tail", got)
	}
	// Whole file reads correctly.
	got, err := os.ReadFile(e.m("big"))
	must(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("full read differs")
	}
	// Second read is served from the cache.
	before := e.fetched()
	e.unmount() // drop the kernel page cache too
	e.mount()
	got, err = os.ReadFile(e.m("big"))
	must(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("cached read differs")
	}
	if e.fetched() != 0 {
		t.Fatalf("re-read fetched %d bytes (before restart %d)", e.fetched(), before)
	}
}

// Renaming a directory keeps the cached files cached, and the rename
// reaches the backing directory on sync.
func TestRenameDirKeepsCache(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.MkdirAll(e.b("a/b/c"), 0755))
	data := randBytes(rand.New(rand.NewSource(2)), 1<<20)
	must(t, os.WriteFile(e.b("a/b/c/f"), data, 0644))
	e.mount()
	got, err := os.ReadFile(e.m("a/b/c/f"))
	must(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("data differs")
	}
	must(t, os.Rename(e.m("a/b"), e.m("a/x")))
	e.unmount()
	e.mount()
	got, err = os.ReadFile(e.m("a/x/c/f"))
	must(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("data differs after rename")
	}
	if e.fetched() != 0 {
		t.Fatalf("fetched %d bytes after rename", e.fetched())
	}
	if _, err := os.Stat(e.b("a/b/c/f")); err != nil {
		t.Fatal("backing changed before sync")
	}
	e.sync()
	if _, err := os.Stat(e.b("a/x/c/f")); err != nil {
		t.Fatalf("backing not renamed: %v", err)
	}
}

// Uncached files in a renamed (unlisted) directory can still be read
// before the rename reaches the backing directory.
func TestReadAfterPendingRename(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.MkdirAll(e.b("d/sub"), 0755))
	must(t, os.WriteFile(e.b("d/sub/f"), []byte("hello"), 0644))
	e.mount()
	must(t, os.Rename(e.m("d"), e.m("e")))
	got, err := os.ReadFile(e.m("e/sub/f"))
	must(t, err)
	if string(got) != "hello" {
		t.Fatalf("got %q", got)
	}
}

// Write-behind: changes reach backing only on sync (or after the delay)
// and survive a restart in between.
func TestWriteBehindAndRestart(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("old"), []byte("old content"), 0644))
	e.mount()
	must(t, os.WriteFile(e.m("new"), []byte("new content"), 0640))
	f, err := os.OpenFile(e.m("old"), os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt([]byte("NEW"), 0)
	must(t, err)
	must(t, f.Sync())
	f.Close()
	if _, err := os.Stat(e.b("new")); err == nil {
		t.Fatal("new file in backing before sync")
	}
	e.unmount()
	e.mount()
	e.sync()
	b, _ := os.ReadFile(e.b("new"))
	if string(b) != "new content" {
		t.Fatalf("backing new = %q", b)
	}
	b, _ = os.ReadFile(e.b("old"))
	if string(b) != "NEW content" {
		t.Fatalf("backing old = %q", b)
	}
	fi, _ := os.Stat(e.b("new"))
	if fi.Mode().Perm() != 0640 {
		t.Fatalf("mode %v", fi.Mode())
	}
}

func TestFlushDelay(t *testing.T) {
	e := newEnv(t, Config{FlushDelay: 300 * time.Millisecond})
	e.mount()
	must(t, os.WriteFile(e.m("f"), []byte("x"), 0644))
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Stat(e.b("f")); err == nil {
		t.Fatal("written too early")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if b, err := os.ReadFile(e.b("f")); err == nil && string(b) == "x" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("not written after delay")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLinksXattrsModes(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.Mkdir(e.b("d"), 0755))
	must(t, os.WriteFile(e.b("d/f"), []byte("data"), 0600))
	must(t, os.Link(e.b("d/f"), e.b("d/g")))
	must(t, os.Symlink("f", e.b("d/s")))
	xattrs := unix.Setxattr(e.b("d/f"), "user.k", []byte("v"), 0) == nil
	e.mount()
	var b1, b2 syscall.Stat_t
	must(t, syscall.Stat(e.b("d/f"), &b1))
	must(t, syscall.Stat(e.b("d/g"), &b2))
	if b1.Ino != b2.Ino {
		t.Skip("backing does not show hard links as one inode (sshfs)")
	}
	var st1, st2 syscall.Stat_t
	must(t, syscall.Stat(e.m("d/f"), &st1))
	must(t, syscall.Stat(e.m("d/g"), &st2))
	if st1.Ino != st2.Ino || st1.Nlink != 2 {
		t.Fatalf("hard link: ino %d/%d nlink %d", st1.Ino, st2.Ino, st1.Nlink)
	}
	if l, _ := os.Readlink(e.m("d/s")); l != "f" {
		t.Fatalf("symlink %q", l)
	}
	buf := make([]byte, 10)
	if xattrs {
		n, err := unix.Getxattr(e.m("d/f"), "user.k", buf)
		must(t, err)
		if string(buf[:n]) != "v" {
			t.Fatalf("xattr %q", buf[:n])
		}
	}
	// Writes through one name are visible through the other.
	must(t, os.WriteFile(e.m("d/g"), []byte("DATA"), 0600))
	if b, _ := os.ReadFile(e.m("d/f")); string(b) != "DATA" {
		t.Fatalf("via other name: %q", b)
	}
	must(t, os.Chmod(e.m("d/f"), 0640))
	must(t, os.Link(e.m("d/f"), e.m("d/h")))
	if xattrs {
		must(t, unix.Setxattr(e.m("d/f"), "user.k2", []byte("v2"), 0))
	}
	must(t, os.Remove(e.m("d/g")))
	e.sync()
	if b, _ := os.ReadFile(e.b("d/h")); string(b) != "DATA" {
		t.Fatalf("backing h %q", b)
	}
	var bs1, bs2 syscall.Stat_t
	must(t, syscall.Stat(e.b("d/f"), &bs1))
	must(t, syscall.Stat(e.b("d/h"), &bs2))
	if bs1.Ino != bs2.Ino || bs1.Mode&0777 != 0640 {
		t.Fatalf("backing link/mode wrong: %d %d %o", bs1.Ino, bs2.Ino, bs1.Mode)
	}
	if _, err := os.Stat(e.b("d/g")); err == nil {
		t.Fatal("g not removed in backing")
	}
	if xattrs {
		n, err := unix.Getxattr(e.b("d/f"), "user.k2", buf)
		if err != nil || string(buf[:n]) != "v2" {
			t.Fatalf("backing xattr %q %v", buf[:n], err)
		}
	}
}

func TestUnlinkOpenFile(t *testing.T) {
	e := newEnv(t, Config{})
	data := randBytes(rand.New(rand.NewSource(3)), 300<<10)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	e.mount()
	f, err := os.Open(e.m("f"))
	must(t, err)
	must(t, os.Remove(e.m("f")))
	got, err := io.ReadAll(f)
	must(t, err)
	f.Close()
	if !bytes.Equal(got, data) {
		t.Fatal("read of unlinked open file differs")
	}
	e.sync()
	if _, err := os.Stat(e.b("f")); err == nil {
		t.Fatal("not removed in backing")
	}
}

func TestEviction(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, CacheSize: 1 << 20, ExtentBlocks: 2})
	r := rand.New(rand.NewSource(4))
	var files [][]byte
	for i := 0; i < 8; i++ {
		d := randBytes(r, 512<<10)
		files = append(files, d)
		must(t, os.WriteFile(e.b(fmt.Sprint("f", i)), d, 0644))
	}
	e.mount()
	for round := 0; round < 2; round++ {
		for i, d := range files {
			got, err := os.ReadFile(e.m(fmt.Sprint("f", i)))
			must(t, err)
			if !bytes.Equal(got, d) {
				t.Fatalf("file %d differs", i)
			}
			e.fs.evictIfNeeded()
		}
	}
	if c := e.fs.cachedBlocks.Load() * e.fs.bs; c > 1<<20 {
		t.Fatalf("cache holds %d bytes, capacity 1 MiB", c)
	}
	if e.fs.evictions.Load() == 0 {
		t.Fatal("nothing evicted")
	}
	e.unmount()
	e.mount()
	for i, d := range files {
		got, err := os.ReadFile(e.m(fmt.Sprint("f", i)))
		must(t, err)
		if !bytes.Equal(got, d) {
			t.Fatalf("file %d differs after restart", i)
		}
	}
}

// TestRandomOps applies random operations to the mount and to a plain
// reference directory and compares them, including the backing
// directory after a sync. Restarts and evictions happen in between.
func TestRandomOps(t *testing.T) {
	n := int64(6)
	if v := os.Getenv("CFS_TEST_SEEDS"); v != "" {
		fmt.Sscan(v, &n)
	}
	for seed := int64(1); seed <= n; seed++ {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			randomOps(t, seed, func(e *env, _ *rand.Rand) {
				e.unmount()
				e.mount()
			})
		})
	}
}

func randomOps(t *testing.T, seed int64, remount func(e *env, r *rand.Rand)) {
	e := newEnv(t, Config{BlockSize: 16 << 10, CacheSize: 256 << 10, ExtentBlocks: 2, ReadAhead: 1})
	ref := t.TempDir()
	r := rand.New(rand.NewSource(seed))
	// Initial content in backing and reference.
	for i := 0; i < 6; i++ {
		d := fmt.Sprintf("d%d", i%3)
		os.MkdirAll(filepath.Join(e.back, d), 0755)
		os.MkdirAll(filepath.Join(ref, d), 0755)
		data := randBytes(r, r.Intn(200<<10))
		name := filepath.Join(d, fmt.Sprint("f", i))
		must(t, os.WriteFile(e.b(name), data, 0644))
		must(t, os.WriteFile(filepath.Join(ref, name), data, 0644))
	}
	e.mount()

	paths := func(root string, dirs bool) []string {
		var res []string
		filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err != nil || p == root {
				return nil
			}
			if fi.IsDir() == dirs {
				rel, _ := filepath.Rel(root, p)
				res = append(res, rel)
			}
			return nil
		})
		sort.Strings(res)
		return res
	}
	trace := os.Getenv("CFS_TEST_TRACE") != ""
	both := func(op string, f func(root string) error) {
		if trace {
			t.Logf("step op %s", op)
		}
		e1 := f(e.mnt)
		e2 := f(ref)
		if (e1 == nil) != (e2 == nil) {
			t.Fatalf("%s: mount err %v, reference err %v", op, e1, e2)
		}
	}
	for step := 0; step < 400; step++ {
		if step%20 == 0 {
			e.liveSums()
			e.fs.checkpoint(r.Intn(2) == 0)
			e.liveSums()
		}
		files := paths(ref, false)
		dirs := append([]string{""}, paths(ref, true)...)
		pickFile := func() string {
			if len(files) == 0 {
				return "nofile"
			}
			return files[r.Intn(len(files))]
		}
		pickDir := func() string { return dirs[r.Intn(len(dirs))] }
		switch k := r.Intn(100); {
		case k < 25: // write at random offset
			p := pickFile()
			off := int64(r.Intn(300 << 10))
			data := randBytes(r, r.Intn(70<<10)+1)
			both("write "+p, func(root string) error {
				f, err := os.OpenFile(filepath.Join(root, p), os.O_WRONLY, 0)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = f.WriteAt(data, off)
				return err
			})
		case k < 40: // read and compare a range
			p := pickFile()
			off := int64(r.Intn(250 << 10))
			n := r.Intn(100<<10) + 1
			var a, b []byte
			both("read "+p, func(root string) error {
				f, err := os.Open(filepath.Join(root, p))
				if err != nil {
					return err
				}
				defer f.Close()
				buf := make([]byte, n)
				m, err := f.ReadAt(buf, off)
				if err == io.EOF {
					err = nil
				}
				if root == ref {
					b = buf[:m]
				} else {
					a = buf[:m]
				}
				return err
			})
			if !bytes.Equal(a, b) {
				t.Fatalf("step %d: read %s [%d,+%d) differs (%d vs %d bytes)", step, p, off, n, len(a), len(b))
			}
		case k < 50: // truncate
			p := pickFile()
			sz := int64(r.Intn(250 << 10))
			both("truncate "+p, func(root string) error { return os.Truncate(filepath.Join(root, p), sz) })
		case k < 58: // create
			p := filepath.Join(pickDir(), fmt.Sprint("n", step))
			data := randBytes(r, r.Intn(100<<10))
			both("create "+p, func(root string) error { return os.WriteFile(filepath.Join(root, p), data, 0644) })
		case k < 64: // unlink
			p := pickFile()
			both("unlink "+p, func(root string) error { return os.Remove(filepath.Join(root, p)) })
		case k < 69: // mkdir
			p := filepath.Join(pickDir(), fmt.Sprint("D", step))
			both("mkdir "+p, func(root string) error { return os.Mkdir(filepath.Join(root, p), 0755) })
		case k < 79: // rename file or dir
			var src string
			if r.Intn(2) == 0 {
				src = pickFile()
			} else {
				src = pickDir()
			}
			if src == "" {
				continue
			}
			dst := filepath.Join(pickDir(), fmt.Sprint("r", step))
			if strings.HasPrefix(dst+"/", src+"/") {
				continue
			}
			both("rename "+src+" "+dst, func(root string) error {
				return os.Rename(filepath.Join(root, src), filepath.Join(root, dst))
			})
		case k < 82: // rename over existing file
			a, b := pickFile(), pickFile()
			if a == b {
				continue
			}
			both("rename-over "+a+" "+b, func(root string) error {
				return os.Rename(filepath.Join(root, a), filepath.Join(root, b))
			})
		case k < 85: // rmdir (may fail if not empty)
			d := pickDir()
			if d == "" {
				continue
			}
			both("rmdir "+d, func(root string) error { return os.Remove(filepath.Join(root, d)) })
		case k < 88: // hard link
			if os.Getenv("CFS_TEST_NOLINKS") != "" {
				continue
			}
			p := pickFile()
			dst := filepath.Join(pickDir(), fmt.Sprint("L", step))
			both("link "+p, func(root string) error { return os.Link(filepath.Join(root, p), filepath.Join(root, dst)) })
		case k < 91:
			if trace {
				t.Logf("sync")
			}
			e.sync()
		case k < 93:
			if trace {
				t.Logf("remount")
			}
			remount(e, r)
		case k < 96:
			e.fs.evictIfNeeded()
		default: // append
			p := pickFile()
			data := randBytes(r, r.Intn(40<<10)+1)
			both("append "+p, func(root string) error {
				f, err := os.OpenFile(filepath.Join(root, p), os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					return err
				}
				defer f.Close()
				_, err = f.Write(data)
				return err
			})
		}
	}
	compareTrees(t, "mount", e.mnt, ref)
	e.sync()
	back := e.back
	// CFS_TEST_BACKING_REAL names the directory behind CFS_TEST_BACKING
	// on the server side, to compare without the client's caches.
	if real := os.Getenv("CFS_TEST_BACKING_REAL"); real != "" {
		back = filepath.Join(real, filepath.Base(e.back))
	}
	compareTrees(t, "backing", back, ref)
	e.unmount()
	e.mount()
	compareTrees(t, "mount after restart", e.mnt, ref)
}

func compareTrees(t *testing.T, what, got, want string) {
	t.Helper()
	list := func(root string) map[string]os.FileInfo {
		m := map[string]os.FileInfo{}
		filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
			if err == nil && p != root {
				rel, _ := filepath.Rel(root, p)
				m[rel] = fi
			}
			return nil
		})
		return m
	}
	a, b := list(got), list(want)
	for p, fb := range b {
		fa, ok := a[p]
		if !ok {
			t.Fatalf("%s: %s missing", what, p)
		}
		if fa.IsDir() != fb.IsDir() {
			t.Fatalf("%s: %s type differs", what, p)
		}
		if !fb.IsDir() {
			da, err := os.ReadFile(filepath.Join(got, p))
			must(t, err)
			db, _ := os.ReadFile(filepath.Join(want, p))
			if !bytes.Equal(da, db) {
				t.Fatalf("%s: %s content differs (%d vs %d bytes)", what, p, len(da), len(db))
			}
		}
	}
	for p := range a {
		if _, ok := b[p]; !ok {
			t.Fatalf("%s: unexpected %s", what, p)
		}
	}
}

// ctl touches an action file and returns its answer, or reads another
// control file.
func (e *env) ctl(name string) string {
	e.t.Helper()
	p := e.m(".cachefs/" + name)
	var terr error
	if ctlIsAction(name) {
		terr = unix.Utimes(p, nil)
	}
	b, err := os.ReadFile(p)
	must(e.t, err)
	if !ctlIsAction(name) {
		return string(b)
	}
	l := strings.SplitN(string(b), "\n", 3)
	if len(l) != 3 || !strings.HasPrefix(l[1], "last run ") {
		e.t.Fatalf("%s: %q", name, b)
	}
	if strings.HasPrefix(l[2], "error") != (terr == unix.EIO) || terr != nil && terr != unix.EIO {
		e.t.Fatalf("%s: touch: %v, but the answer is %q", name, terr, l[2])
	}
	return l[2]
}

// Reading, stat and opening an action file change nothing. Each way to
// change it runs it exactly once: a second resume could release a hold.
func TestCtlActions(t *testing.T) {
	e := newEnv(t, Config{FlushDelay: time.Hour})
	e.mount()
	must(t, os.WriteFile(e.m("a"), []byte("a"), 0644))
	for _, name := range []string{"pause", "resume", "flush", "sync"} {
		p := e.m(".cachefs/" + name)
		b, err := os.ReadFile(p)
		must(t, err)
		fi, err := os.Stat(p)
		must(t, err)
		if !strings.Contains(string(b), "not run since the mount") || fi.Size() != int64(len(b)) {
			t.Fatalf("%s: size %d, content %q", name, fi.Size(), b)
		}
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		must(t, err)
		f.Close()
		if os.Chmod(p, 0600) == nil {
			t.Fatalf("chmod %s worked", name)
		}
	}
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(e.b("a")); err == nil {
		t.Fatal("reading wrote to backing")
	}
	if s := e.ctl("status"); !strings.Contains(s, "paused               false") {
		t.Fatalf("reading paused: %s", s)
	}

	// Each resume of a hold and a pause releases one of them only.
	p := e.m(".cachefs/resume")
	for _, cmd := range []string{`touch "$1"`, `touch -c "$1"`, `> "$1"`, `echo 1 > "$1"`, `echo 1 >> "$1"`,
		`(echo 1 && echo 2) > "$1"`, `(echo 1 && echo 2) >> "$1"`, `truncate -s 0 "$1"`, `echo 1 | tee "$1"`} {
		must(t, e.fs.SetPaused(true))
		h := &hold{Final: true, Why: "test"}
		e.fs.hold.Store(h)
		if out, err := exec.Command("bash", "-c", cmd, "bash", p).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v: %s", cmd, err, out)
		}
		if e.fs.paused.Load() {
			t.Fatalf("%s: did not resume", cmd)
		}
		if e.fs.hold.Load() != h {
			t.Fatalf("%s: ran twice and released the hold", cmd)
		}
		// Nothing can be written now, and the caller is told.
		if out, err := exec.Command("bash", "-c", strings.ReplaceAll(cmd, "$1", "$2"), "bash", p, e.m(".cachefs/sync")).CombinedOutput(); err == nil {
			t.Fatalf("%s: sync of held changes did not fail: %s", cmd, out)
		}
		e.fs.hold.Store(nil)
	}
	e.fs.ctl.mu.Lock()
	n := len(e.fs.ctl.writers)
	e.fs.ctl.mu.Unlock()
	if n > 1 { // the release of the last one may still come
		t.Fatalf("%d handles are kept", n)
	}
	if _, err := os.Stat(e.b("a")); err == nil {
		t.Fatal("written while held")
	}
	if out, err := exec.Command("touch", e.m(".cachefs/sync")).CombinedOutput(); err != nil {
		t.Fatalf("touch sync: %v: %s", err, out)
	}
	if _, err := os.Stat(e.b("a")); err != nil {
		t.Fatalf("sync did not write to backing: %v", err)
	}
}

func TestPauseFlushResume(t *testing.T) {
	e := newEnv(t, Config{FlushDelay: 50 * time.Millisecond})
	e.mount()
	e.ctl("pause")
	must(t, os.WriteFile(e.m("a"), []byte("a"), 0644))
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(e.b("a")); err == nil {
		t.Fatal("written while paused")
	}
	if !strings.Contains(e.ctl("status"), "paused               true") {
		t.Fatalf("status: %s", e.ctl("status"))
	}
	// The pause survives a remount.
	e.unmount()
	e.mount()
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(e.b("a")); err == nil {
		t.Fatal("written while paused after remount")
	}
	// Background flush works while paused and returns at once.
	e.ctl("flush")
	waitFor(t, func() bool { _, err := os.Stat(e.b("a")); return err == nil })
	must(t, os.WriteFile(e.m("b"), []byte("b"), 0644))
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(e.b("b")); err == nil {
		t.Fatal("written while paused after flush")
	}
	e.ctl("resume")
	waitFor(t, func() bool { _, err := os.Stat(e.b("b")); return err == nil })
}

func waitFor(t *testing.T, f func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !f() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// After a remount, a file changed in backing by someone else is
// re-fetched at its first open; in offline mode the cache is trusted.
func TestValidateAfterRemount(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprint("offline=", offline), func(t *testing.T) {
			e := newEnv(t, Config{Offline: offline})
			must(t, os.WriteFile(e.b("f"), []byte("version 1"), 0644))
			e.others()
			e.mount()
			if b, _ := os.ReadFile(e.m("f")); string(b) != "version 1" {
				t.Fatalf("got %q", b)
			}
			readdirNames(t, e.m(""))
			e.unmount()
			time.Sleep(10 * time.Millisecond)
			must(t, os.WriteFile(e.b("f"), []byte("version 2, longer"), 0644))
			e.mount()
			b, _ := os.ReadFile(e.m("f"))
			want := "version 2, longer"
			if offline {
				want = "version 1"
			}
			if string(b) != want {
				t.Fatalf("got %q, want %q", b, want)
			}
		})
	}
}

// Our own changes to backing (upload, chmod, rename) must not look like
// changes by someone else after a remount.
func TestNoRefetchAfterOwnChanges(t *testing.T) {
	e := newEnv(t, Config{})
	data := randBytes(rand.New(rand.NewSource(5)), 200<<10)
	must(t, os.WriteFile(e.b("a"), data, 0644))
	e.mount()
	got, _ := os.ReadFile(e.m("a"))
	if !bytes.Equal(got, data) {
		t.Fatal("differs")
	}
	must(t, os.WriteFile(e.m("b"), data, 0644))
	e.sync()
	must(t, os.Chmod(e.m("a"), 0600))
	must(t, os.Rename(e.m("b"), e.m("c")))
	must(t, os.Rename(e.m("a"), e.m("d")))
	e.sync()
	e.unmount()
	e.mount()
	for _, n := range []string{"c", "d"} {
		got, _ := os.ReadFile(e.m(n))
		if !bytes.Equal(got, data) {
			t.Fatalf("%s differs", n)
		}
	}
	if f := e.fetched(); f != 0 {
		t.Fatalf("re-fetched %d bytes", f)
	}
}

func TestRenameFlags(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("x"), []byte("x"), 0644))
	must(t, os.WriteFile(e.b("y"), []byte("y"), 0644))
	e.mount()
	if err := unix.Renameat2(unix.AT_FDCWD, e.m("x"), unix.AT_FDCWD, e.m("y"), unix.RENAME_NOREPLACE); err != unix.EEXIST {
		t.Fatalf("noreplace over existing: %v", err)
	}
	must(t, unix.Renameat2(unix.AT_FDCWD, e.m("x"), unix.AT_FDCWD, e.m("z"), unix.RENAME_NOREPLACE))
	must(t, unix.Renameat2(unix.AT_FDCWD, e.m("y"), unix.AT_FDCWD, e.m("z"), unix.RENAME_EXCHANGE))
	e.sync()
	for n, want := range map[string]string{"y": "x", "z": "y"} {
		if b, _ := os.ReadFile(e.b(n)); string(b) != want {
			t.Fatalf("backing %s = %q, want %q", n, b, want)
		}
	}
	if _, err := os.Stat(e.b("x")); err == nil {
		t.Fatal("x still in backing")
	}
	if e.fs.Status() == "" || strings.Contains(e.fs.Status(), "flush_error          \"r") {
		t.Fatal(e.fs.Status())
	}
}

// Two files that swapped names, and are written to backing after a remount,
// are not fetched again: the snapshot of the first one is made anew.
func TestExchangeKeepsCached(t *testing.T) {
	e := newEnv(t, Config{})
	r := rand.New(rand.NewSource(1))
	x := randBytes(r, 8000)
	must(t, os.WriteFile(e.b("x"), x, 0644))
	must(t, os.WriteFile(e.b("y"), randBytes(r, 3000), 0644))
	e.mount()
	must(t, e.fs.SetPaused(true))
	os.ReadFile(e.m("x"))
	must(t, unix.Renameat2(unix.AT_FDCWD, e.m("x"), unix.AT_FDCWD, e.m("y"), unix.RENAME_EXCHANGE))
	e.unmount()
	e.mount()
	must(t, e.fs.SetPaused(false))
	e.sync()
	e.unmount()
	e.mount()
	if got, _ := os.ReadFile(e.m("y")); !bytes.Equal(got, x) {
		t.Error("y differs")
	}
	if f := e.fetched(); f != 0 {
		t.Errorf("fetched %d bytes again", f)
	}
}

func readdirNames(t *testing.T, p string) string {
	t.Helper()
	es, err := os.ReadDir(p)
	must(t, err)
	var n []string
	for _, e := range es {
		n = append(n, e.Name())
	}
	sort.Strings(n)
	return strings.Join(n, " ")
}

// After a remount, the first readdir notices names added to and
// removed from backing by someone else, without losing local changes.
func TestValidateDirAfterRemount(t *testing.T) {
	for _, offline := range []bool{false, true} {
		t.Run(fmt.Sprint("offline=", offline), func(t *testing.T) {
			e := newEnv(t, Config{Offline: offline})
			must(t, os.Mkdir(e.b("d"), 0755))
			must(t, os.WriteFile(e.b("d/a"), []byte("a"), 0644))
			must(t, os.WriteFile(e.b("d/b"), []byte("b"), 0644))
			must(t, os.Mkdir(e.b("d/sub"), 0755))
			must(t, os.WriteFile(e.b("d/sub/x"), []byte("x"), 0644))
			e.others()
			e.mount()
			readdirNames(t, e.m(""))
			if got := readdirNames(t, e.m("d")); got != "a b sub" {
				t.Fatalf("first listing %q", got)
			}
			readdirNames(t, e.m("d/sub"))
			must(t, os.WriteFile(e.m("d/local"), []byte("l"), 0644)) // not synced
			e.unmount()
			// Some backings (sshfs) have 1 s timestamps.
			time.Sleep(1100 * time.Millisecond)
			must(t, os.WriteFile(e.b("d/new"), []byte("n"), 0644))
			must(t, os.Remove(e.b("d/b")))
			must(t, os.RemoveAll(e.b("d/sub")))
			e.mount()
			want := "a local new"
			if offline {
				want = "a b local sub"
			}
			if got := readdirNames(t, e.m("d")); got != want {
				t.Fatalf("listing after remount %q, want %q", got, want)
			}
			if offline {
				return
			}
			if b, _ := os.ReadFile(e.m("d/new")); string(b) != "n" {
				t.Fatalf("new = %q", b)
			}
			e.sync()
			if got := readdirNames(t, e.b("d")); got != "a local new" {
				t.Fatalf("backing %q", got)
			}
		})
	}
}

// Our own changes must not make a directory look changed after a
// remount.
func TestNoDirMergeAfterOwnChanges(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.MkdirAll(e.b("d/e"), 0755))
	must(t, os.WriteFile(e.b("d/a"), []byte("a"), 0644))
	e.mount()
	readdirNames(t, e.m("d"))
	readdirNames(t, e.m("d/e"))
	must(t, os.WriteFile(e.m("d/b"), []byte("b"), 0644))
	must(t, os.Rename(e.m("d/a"), e.m("d/e/a")))
	must(t, os.Mkdir(e.m("d/f"), 0755))
	must(t, os.Chmod(e.m("d/e"), 0700))
	readdirNames(t, e.m("d/f"))
	e.sync()
	e.unmount()
	e.mount()
	readdirNames(t, e.m(""))
	readdirNames(t, e.m("d"))
	readdirNames(t, e.m("d/e"))
	readdirNames(t, e.m("d/f"))
	if n := e.fs.dirMerges.Load(); n != 0 {
		t.Fatalf("%d directories re-checked against backing", n)
	}
}

func TestNoUploadOfDeletedOpenFile(t *testing.T) {
	e := newEnv(t, Config{FlushDelay: time.Hour})
	e.mount()
	f, err := os.Create(e.m("tmp"))
	must(t, err)
	_, err = f.Write(bytes.Repeat([]byte("x"), 3<<20))
	must(t, err)
	must(t, os.Remove(e.m("tmp")))
	e.ctl("sync")
	st := e.ctl("status")
	// The data record is either skipped at flush or, as the create is
	// still queued, removed with it by compaction.
	if !strings.Contains(st, "uploaded_bytes       0\n") {
		t.Fatalf("status: %s", st)
	}
	if _, err := os.Stat(e.b("tmp")); err == nil {
		t.Fatal("deleted file still in backing")
	}
	f.Close()
}

// TestRenameStorm does random nested renames of new and existing
// entries while flushing is paused, so the journal is compacted, and
// checks that backing ends up identical to the mount (also after the
// journal is compacted again at load).
func TestRenameStorm(t *testing.T) {
	seeds := 3
	if v, err := strconv.Atoi(os.Getenv("CFS_TEST_SEEDS")); err == nil {
		seeds = v
	}
	for seed := int64(1); seed <= int64(seeds); seed++ {
		for _, restart := range []bool{false, true} {
			t.Run(fmt.Sprint("seed=", seed, ",restart=", restart), func(t *testing.T) {
				renameStorm(t, seed, restart)
			})
		}
	}
}

func renameStorm(t *testing.T, seed int64, restart bool) {
	e := newEnv(t, Config{FlushDelay: time.Hour})
	r := rand.New(rand.NewSource(seed))
	must(t, os.MkdirAll(e.b("tmp/old"), 0755))
	must(t, os.WriteFile(e.b("tmp/old/f"), []byte("old"), 0644))
	e.mount()
	e.ctl("pause")
	var all []string
	list := func() {
		all = all[:0]
		filepath.Walk(e.m("tmp"), func(p string, fi os.FileInfo, err error) error {
			if err == nil {
				all = append(all, p)
			}
			return nil
		})
	}
	n := 0
	for i := 0; i < 600; i++ {
		list()
		switch r.Intn(4) {
		case 0:
			d := all[r.Intn(len(all))]
			if fi, err := os.Stat(d); err == nil && fi.IsDir() {
				n++
				if r.Intn(2) == 0 {
					os.Mkdir(filepath.Join(d, fmt.Sprint(n)), 0755)
				} else {
					os.WriteFile(filepath.Join(d, fmt.Sprint(n)), []byte(fmt.Sprint(n)), 0644)
				}
			}
		default:
			src := all[r.Intn(len(all))]
			if src == e.m("tmp") {
				continue
			}
			d := all[r.Intn(len(all))]
			if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
				continue
			}
			n++
			dst := filepath.Join(d, fmt.Sprint(n))
			if r.Intn(5) == 0 {
				// Replace an existing entry of the same kind.
				dst = all[r.Intn(len(all))]
			}
			os.Rename(src, dst) // errors (into itself etc.) are fine
		}
	}
	if !strings.Contains(e.ctl("status"), "compacted_ops") {
		t.Fatal("no compaction stats")
	}
	t.Logf("%s", grepLine(e.ctl("status"), "compacted_ops"))
	if restart {
		e.unmount()
		e.mount()
	}
	e.ctl("resume")
	e.sync()
	compareTrees(t, "backing", e.b("tmp"), e.m("tmp"))
}

func grepLine(s, k string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(l, k) {
			return l
		}
	}
	return ""
}

// An append that is the first access after remount must land after the
// new content when the backing file changed meanwhile.
func TestAppendAfterBackingChange(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 16 << 10})
	must(t, os.WriteFile(e.b("f"), bytes.Repeat([]byte("a"), 50000), 0644))
	e.others()
	e.mount()
	readdirNames(t, e.m(""))
	if b, _ := os.ReadFile(e.m("f")); len(b) != 50000 {
		t.Fatalf("got %d bytes", len(b))
	}
	e.unmount()
	time.Sleep(10 * time.Millisecond)
	want := bytes.Repeat([]byte("b"), 70000)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	f, err := os.OpenFile(e.m("f"), os.O_APPEND|os.O_WRONLY, 0)
	must(t, err)
	_, err = f.Write([]byte("tail"))
	must(t, err)
	f.Close()
	want = append(want, "tail"...)
	b, _ := os.ReadFile(e.m("f"))
	if !bytes.Equal(b, want) {
		t.Fatalf("mount: %d bytes, want %d", len(b), len(want))
	}
	e.sync()
	b, _ = os.ReadFile(e.b("f"))
	if !bytes.Equal(b, want) {
		t.Fatalf("backing: %d bytes, want %d", len(b), len(want))
	}
}

// A backing file replaced behind our back (new inode) is logged and
// counted when we upload to it.
func TestUploadNoticesReplacedBackingFile(t *testing.T) {
	e := newEnv(t, Config{FlushDelay: time.Hour})
	e.mount()
	f, err := os.Create(e.m("f"))
	must(t, err)
	defer f.Close()
	_, err = f.Write([]byte("one"))
	must(t, err)
	e.sync()
	// Replaced while we have it open (and validated).
	must(t, os.WriteFile(e.b("f.new"), []byte("one"), 0644))
	must(t, os.Rename(e.b("f.new"), e.b("f")))
	_, err = f.WriteAt([]byte("two"), 0)
	must(t, err)
	e.sync()
	if l := grepLine(e.ctl("status"), "backing_ino_changes"); !strings.HasSuffix(l, " 1") {
		t.Fatalf("status: %s", l)
	}
}

// An inode number that changed while size, mtime and ctime did not is
// the backing renumbering (sshfs does that when the kernel forgot the
// inode), not a replacement.
func TestRenumberedBackingInoIsNotReplaced(t *testing.T) {
	e := newEnv(t, Config{FlushDelay: time.Hour})
	e.mount()
	must(t, os.WriteFile(e.b("f"), []byte("one"), 0644))
	var b unix.Stat_t
	must(t, unix.Lstat(e.b("f"), &b))
	var h metaHdr
	e.fs.setSnap(&h, &b)
	h.snapIno = b.Ino + 1000
	e.fs.checkBackingIno(&h, &b, "f")
	if n := e.fs.inoChanges.Load(); n != 0 {
		t.Fatalf("renumbering counted as replacement: %d", n)
	}
	h.snapSize++
	e.fs.checkBackingIno(&h, &b, "f")
	if n := e.fs.inoChanges.Load(); n != 1 {
		t.Fatalf("replacement not counted: %d", n)
	}
}

func TestOpenPrefetchesParentListings(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 16 << 10})
	must(t, os.MkdirAll(e.b("foo/sub/sab"), 0755))
	for _, d := range []string{"foo", "foo/sub", "foo/sub/sab"} {
		for i := 0; i < 20; i++ {
			must(t, os.WriteFile(e.b(fmt.Sprintf("%s/x%d", d, i)), []byte("x"), 0644))
		}
	}
	must(t, os.WriteFile(e.b("foo/sub/sab/bar"), []byte("bar"), 0644))
	e.mount()
	b, err := os.ReadFile(e.m("foo/sub/sab/bar"))
	must(t, err)
	if string(b) != "bar" {
		t.Fatalf("got %q", b)
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, d := range []string{"", "foo", "foo/sub", "foo/sub/sab"} {
		for !e.fs.isListed(d) {
			if time.Now().After(deadline) {
				t.Fatalf("%q not listed in the background", d)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if _, err := os.Stat(filepath.Join(e.cache, "data/foo/sub/x7")); err != nil {
		t.Fatalf("placeholder missing: %v", err)
	}
}

func TestListingWithConcurrentLookups(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 16 << 10})
	must(t, os.MkdirAll(e.b("big"), 0755))
	for i := 0; i < 500; i++ {
		must(t, os.WriteFile(e.b(fmt.Sprintf("big/f%03d", i)), []byte(fmt.Sprint(i)), 0644))
	}
	e.mount()
	var wg sync.WaitGroup
	for k := 0; k < 4; k++ {
		wg.Add(1)
		go func(k int) {
			defer wg.Done()
			for i := k; i < 500; i += 7 {
				b, err := os.ReadFile(e.m(fmt.Sprintf("big/f%03d", i)))
				if err != nil || string(b) != fmt.Sprint(i) {
					t.Errorf("f%03d: %q %v", i, b, err)
				}
			}
		}(k)
	}
	ents, err := os.ReadDir(e.m("big"))
	must(t, err)
	wg.Wait()
	if len(ents) != 500 {
		t.Fatalf("listed %d entries, want 500", len(ents))
	}
	ents, _ = os.ReadDir(e.m("big"))
	if len(ents) != 500 {
		t.Fatalf("second listing %d entries, want 500", len(ents))
	}
}

// sshfs numbers inodes anew at each mount: a backing file with only a
// new inode number is the same file.
func TestNewBackingInodeAcrossMountsKeepsCache(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 16 << 10})
	data := bytes.Repeat([]byte("v"), 100000)
	must(t, os.WriteFile(e.b("vid"), data, 0644))
	e.mount()
	if b, _ := os.ReadFile(e.m("vid")); !bytes.Equal(b, data) {
		t.Fatal("first read differs")
	}
	e.unmount()
	// Pretend the backing had another inode number in the last mount.
	e.patchMeta("vid", func(buf []byte) { buf[224] ^= 0x55 })
	e.mount()
	before := e.fetched()
	if b, _ := os.ReadFile(e.m("vid")); !bytes.Equal(b, data) {
		t.Fatal("second read differs")
	}
	if n := e.fetched() - before; n != 0 {
		t.Fatalf("fetched %d bytes again: cache was dropped", n)
	}
}

// Reading a file fetches blocks into the cache file and evicting them
// punches holes into it. Neither is a change: the file must keep the
// mtime it has in backing (found by test/stress-race.sh).
func TestFetchAndEvictKeepMtime(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, CacheSize: 256 << 10, ExtentBlocks: 2})
	data := randBytes(rand.New(rand.NewSource(6)), 1<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	old := time.Date(2020, 1, 2, 3, 4, 5, 6, time.UTC)
	must(t, os.Chtimes(e.b("f"), old, old))
	e.mount()
	got, err := os.ReadFile(e.m("f"))
	must(t, err)
	if !bytes.Equal(got, data) {
		t.Fatal("content differs")
	}
	e.fs.evictIfNeeded()
	if e.fs.evictions.Load() == 0 {
		t.Fatal("nothing evicted")
	}
	// The kernel caches attributes; a remount shows the cache's.
	e.unmount()
	e.mount()
	fi, err := os.Stat(e.m("f"))
	must(t, err)
	if !fi.ModTime().Equal(old) {
		t.Fatalf("mtime %v after read and eviction, backing has %v", fi.ModTime().UTC(), old)
	}
}

// "seq 153 > tmp/153; rm tmp/153" before a flush must leave nothing to
// flush: the create, its data and changes, and the unlink cancel out.
// Same for mkdir + rmdir. Also after a restart (compaction at load).
func TestCreateThenRemoveIsNotFlushed(t *testing.T) {
	for _, mode := range []string{"append", "restart", "oldjournal"} {
		restart := mode != "append"
		t.Run(mode, func(t *testing.T) {
			noCompactOnAppend = mode == "oldjournal"
			defer func() { noCompactOnAppend = false }()
			e := newEnv(t, Config{BlockSize: 16 << 10})
			must(t, os.MkdirAll(e.b("tmp"), 0755))
			e.mount()
			must(t, os.WriteFile(e.m("keep"), []byte("k"), 0644))
			base := e.fs.j.PendingCount()
			for i := 0; i < 20; i++ {
				p := e.m(fmt.Sprintf("tmp/%d", i))
				must(t, os.WriteFile(p, []byte(strings.Repeat("x", i*1000)), 0644))
				must(t, os.Chmod(p, 0600))
				must(t, os.Chtimes(p, time.Unix(1e9, 0), time.Unix(1e9, 0)))
				must(t, os.Symlink("target", p+".l"))
				must(t, os.Mkdir(p+".d", 0755))
				must(t, os.Remove(p))
				must(t, os.Remove(p+".l"))
				must(t, os.Remove(p+".d"))
			}
			if restart {
				e.unmount()
				e.mount()
			}
			if n := e.fs.j.PendingCount(); n > base && !(mode == "oldjournal" && n <= 2) {
				t.Fatalf("%d records pending, want %d (only those for keep)", n, base)
			}
			e.sync()
			ents, _ := os.ReadDir(e.b("tmp"))
			if len(ents) != 0 {
				t.Fatalf("backing tmp has %d entries", len(ents))
			}
			if b, _ := os.ReadFile(e.b("keep")); string(b) != "k" {
				t.Fatalf("keep: %q", b)
			}
		})
	}
}

// A read is redone only if the blocks it read were evicted meanwhile,
// not when other parts of the file were (a stream evicting its own old
// blocks while it reads on).
func TestReadRetriesOnlyForOwnRange(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ExtentBlocks: 2, NoStream: true})
	data := randBytes(rand.New(rand.NewSource(17)), 2<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	// The hook is set before the mount and cleared after the
	// unmount, so the FUSE goroutines see it without a race.
	var target atomic.Int64
	target.Store(-1)
	afterReadHook = func(st *fileState) {
		if x := target.Swap(-1); x >= 0 {
			e.fs.evictExtent(lruKey{st.ino, x})
		}
	}
	e.mount()
	defer func() {
		e.unmount()
		afterReadHook = nil
	}()
	f, err := os.Open(e.m("f"))
	must(t, err)
	defer f.Close()
	must(t, unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_RANDOM))
	read := func(off int64, n int) {
		t.Helper()
		buf := make([]byte, n)
		_, err := f.ReadAt(buf, off)
		must(t, err)
		if !bytes.Equal(buf, data[off:off+int64(n)]) {
			t.Fatalf("read at %d differs", off)
		}
	}
	read(0, 256<<10) // extents 0 and 1
	// Extent 0 goes while extent 8 is read: no reason to read again.
	target.Store(0)
	read(1<<20, 128<<10)
	if r := e.fs.readRetries.Load(); r != 0 || e.fs.evictions.Load() == 0 {
		t.Fatalf("%d retries, %d evictions", r, e.fs.evictions.Load())
	}
	// The extent being read goes: read again (and get the data).
	target.Store(10)
	read(10*128<<10, 64<<10)
	if r := e.fs.readRetries.Load(); r != 1 {
		t.Fatalf("%d retries after evicting the extent read", r)
	}
}

// TestCachePercent checks that a percentage capacity is
// CachePercent × (free space + cached) and is recomputed when the free
// space changes.
func TestCachePercent(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, CachePercent: 50, CacheResize: 50 * time.Millisecond})
	data := randBytes(rand.New(rand.NewSource(31)), 4<<20)
	must(t, os.WriteFile(e.b("f"), data, 0644))
	e.mount()
	rf := openRandom(t, e.m("f"))
	readAt(t, rf, data, 0, len(data))
	rf.Close()
	want := func() int64 {
		c, err := e.fs.percentCapacity()
		must(t, err)
		return c
	}
	near := func(a, b int64) bool { d := a - b; return d < 64<<20 && -d < 64<<20 }
	time.Sleep(200 * time.Millisecond)
	if got, w := e.fs.capacity.Load(), want(); !near(got, w) {
		t.Fatalf("capacity %d, want about %d", got, w)
	}
	before := e.fs.capacity.Load()
	// Take 512 MiB of the free space: the capacity falls by 256 MiB.
	filler := filepath.Join(filepath.Dir(e.cache), "filler")
	f, err := os.Create(filler)
	must(t, err)
	if err := unix.Fallocate(int(f.Fd()), 0, 0, 512<<20); err != nil {
		f.Close()
		t.Skipf("fallocate: %v", err)
	}
	f.Close()
	defer os.Remove(filler)
	time.Sleep(200 * time.Millisecond)
	if got := e.fs.capacity.Load(); !near(got, before-256<<20) {
		t.Fatalf("capacity %d after taking 512 MiB, want about %d", got, before-256<<20)
	}
	if st := e.ctl("status"); !strings.Contains(st, fmt.Sprintf("capacity_bytes       %d\n", e.fs.capacity.Load())) {
		t.Fatalf("status:\n%s", st)
	}
}

// A temp file that is written, changed, renamed, moved with its
// directory and then removed never reaches backing, however many other
// records came in between. A hard link keeps it; once its create has
// been flushed, the removal is flushed too.
func TestShortLivedFileIsNotFlushed(t *testing.T) {
	for _, mode := range []string{"append", "oldjournal"} {
		t.Run(mode, func(t *testing.T) {
			noCompactOnAppend = mode == "oldjournal"
			defer func() { noCompactOnAppend = false }()
			e := newEnv(t, Config{BlockSize: 16 << 10})
			must(t, os.MkdirAll(e.b("work/sub"), 0755))
			must(t, os.WriteFile(e.b("work/sub/keep"), []byte("k"), 0644))
			must(t, os.WriteFile(e.b("flushed"), []byte("f"), 0644))
			e.mount()
			// Created and flushed before it is removed.
			must(t, os.WriteFile(e.m("early"), []byte("e"), 0644))
			e.sync()
			if _, err := os.Stat(e.b("early")); err != nil {
				t.Fatal(err)
			}
			base := e.fs.j.PendingCount()

			tmp := e.m("work/sub/.tmp")
			must(t, os.WriteFile(tmp, bytes.Repeat([]byte("x"), 40000), 0644))
			for i := 0; i < 200; i++ {
				must(t, os.WriteFile(e.m(fmt.Sprintf("other%d", i)), []byte("o"), 0644))
			}
			must(t, os.Chmod(tmp, 0600))
			must(t, os.Chtimes(tmp, time.Unix(1e9, 0), time.Unix(1e9, 0)))
			unix.Setxattr(tmp, "user.k", []byte("v"), 0) // if supported
			must(t, os.Rename(tmp, e.m("work/sub/.tmp2")))
			must(t, os.Rename(e.m("work/sub"), e.m("work/moved")))
			must(t, os.Rename(e.m("work"), e.m("work2")))
			f, err := os.OpenFile(e.m("work2/moved/.tmp2"), os.O_WRONLY|os.O_APPEND, 0)
			must(t, err)
			_, err = f.Write([]byte("more"))
			must(t, err)
			must(t, f.Close())
			must(t, os.Remove(e.m("work2/moved/.tmp2")))

			// A file with a second name stays under that name.
			must(t, os.WriteFile(e.m("linked"), []byte("data"), 0644))
			must(t, os.Link(e.m("linked"), e.m("work2/name2")))
			must(t, os.Remove(e.m("linked")))
			// Removing what was flushed before is flushed.
			must(t, os.Remove(e.m("early")))

			if mode == "oldjournal" {
				e.unmount()
				e.mount()
			}
			// 200 others (create, data), 2 directory renames, the
			// hard-linked file (create, data, link, unlink) and the
			// removal of early: none of .tmp.
			if n, want := e.fs.j.PendingCount(), base+2*200+2+4+1; n != want {
				t.Fatalf("%d records pending, want %d", n, want)
			}
			e.sync()
			ents, _ := os.ReadDir(e.b("work2/moved"))
			if len(ents) != 1 || ents[0].Name() != "keep" {
				t.Fatalf("backing work2/moved: %v", ents)
			}
			if b, _ := os.ReadFile(e.b("work2/name2")); string(b) != "data" {
				t.Fatalf("hard link in backing: %q", b)
			}
			for _, p := range []string{"linked", "early", "work", "work2/moved/.tmp", "work2/moved/.tmp2"} {
				if _, err := os.Lstat(e.b(p)); err == nil {
					t.Fatalf("%s still in backing", p)
				}
			}
			if b, _ := os.ReadFile(e.b("flushed")); string(b) != "f" {
				t.Fatalf("flushed: %q", b)
			}
		})
	}
}

// A list kept up to date the safe way, over and over while backing is
// far behind: write .vidlist.PID, move .vidlist to .vidlist.old (over
// the one before) and the new one into place with RENAME_NOREPLACE,
// touch a stamp. Each replaced version never reaches backing, however
// many cycles: only the last two do, the stamp gets one utimes. Also
// when a sync comes in the middle, when the journal is written by an
// older version (compacted at load) and when the replaced file is open.
func TestReplacedFilesAreNotFlushed(t *testing.T) {
	for _, mode := range []string{"append", "midsync", "oldjournal", "open"} {
		t.Run(mode, func(t *testing.T) {
			noCompactOnAppend = mode == "oldjournal"
			defer func() { noCompactOnAppend = false }()
			e := newEnv(t, Config{BlockSize: 16 << 10})
			must(t, os.MkdirAll(e.b("video"), 0755))
			must(t, os.WriteFile(e.b("video/.vidlist"), []byte("v0"), 0644))
			must(t, os.WriteFile(e.b("video/.vidlist.old"), []byte("v-1"), 0644))
			must(t, os.WriteFile(e.b("video/.vidlist.update"), nil, 0644))
			must(t, os.WriteFile(e.b("other"), nil, 0644))
			e.mount()
			base := e.fs.j.PendingCount()
			var open *os.File
			const n = 30
			for i := 1; i <= n; i++ {
				stamp := time.Unix(int64(1e9+i), 0)
				must(t, os.Chtimes(e.m("video/.vidlist.update"), stamp, stamp))
				tmp := e.m(fmt.Sprint("video/.vidlist.", 1000+i))
				must(t, os.WriteFile(tmp, []byte(strings.Repeat(fmt.Sprint("v", i, "\n"), 1000)), 0644))
				must(t, os.Rename(e.m("video/.vidlist"), e.m("video/.vidlist.old")))
				must(t, unix.Renameat2(unix.AT_FDCWD, tmp, unix.AT_FDCWD, e.m("video/.vidlist"), unix.RENAME_NOREPLACE))
				must(t, os.WriteFile(e.m("other"), []byte(fmt.Sprint(i)), 0644))
				if mode == "midsync" && i == n/2 {
					e.sync()
				}
				if mode == "open" && i == n/2 {
					f, err := os.Open(e.m("video/.vidlist"))
					must(t, err)
					open = f
				}
			}
			if mode == "oldjournal" {
				e.unmount()
				e.mount()
			}
			// The stamp, cycles 1 and 2 (the move of v0 to .old and
			// the unlink of v-1), the last two cycles (create, data,
			// renames), other.
			pend := e.fs.j.PendingCount()
			t.Logf("%d pending: %s", pend, pendingOps(e.fs.j))
			if pend > base+12 {
				t.Fatalf("%d records pending, want at most %d", pend, base+12)
			}
			if open != nil {
				// Replaced and gone from the journal, still readable.
				b, err := io.ReadAll(open)
				must(t, err)
				if want := strings.Repeat(fmt.Sprint("v", n/2, "\n"), 1000); string(b) != want {
					t.Fatalf("open replaced file: %q", b[:20])
				}
				open.Close()
			}
			e.sync()
			for p, want := range map[string]string{
				".vidlist":     strings.Repeat(fmt.Sprint("v", n, "\n"), 1000),
				".vidlist.old": strings.Repeat(fmt.Sprint("v", n-1, "\n"), 1000),
			} {
				if b, _ := os.ReadFile(e.b("video/" + p)); string(b) != want {
					t.Fatalf("backing %s: %.10q", p, b)
				}
			}
			if names := readdirNames(t, e.b("video")); names != ".vidlist .vidlist.old .vidlist.update" {
				t.Fatalf("backing video: %s", names)
			}
			fi, err := os.Stat(e.b("video/.vidlist.update"))
			must(t, err)
			if fi.ModTime().Unix() != 1e9+n {
				t.Fatalf("stamp mtime %v", fi.ModTime())
			}
			if b, _ := os.ReadFile(e.b("other")); string(b) != fmt.Sprint(n) {
				t.Fatalf("other: %q", b)
			}
			if st := e.fs.Status(); !strings.Contains(st, "flush_error          \"\"\n") {
				t.Fatal(st)
			}
		})
	}
}
