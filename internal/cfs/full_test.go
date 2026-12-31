// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// full returns all that is listed in .cachefs/full, directories with a / at
// the end.
func (e *env) full() string {
	e.t.Helper()
	root := e.m(".cachefs/full")
	var got []string
	must(e.t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		p = strings.TrimPrefix(p, root+"/")
		if d.IsDir() {
			p += "/"
		}
		got = append(got, p)
		return nil
	}))
	return strings.Join(got, " ")
}

// listFull is cachefs ls --full.
func (e *env) listFull() string {
	e.t.Helper()
	var got []string
	must(e.t, ListFull(context.Background(), e.cache, func(name string) { got = append(got, name) }))
	return strings.Join(got, " ")
}

func (e *env) wantFull(when, want string) {
	e.t.Helper()
	// Not an answer from just before the change: the kernel keeps names for
	// a clock tick (10 ms at most).
	time.Sleep(20 * time.Millisecond)
	if got := e.full(); got != want {
		e.t.Errorf("%s: full: %q, want %q", when, got, want)
	}
}

func readSome(t *testing.T, p string, off int64, n int) {
	t.Helper()
	f, err := os.Open(p)
	must(t, err)
	defer f.Close()
	_, err = f.ReadAt(make([]byte, n), off)
	must(t, err)
}

func TestFull(t *testing.T) {
	const bs = 64 << 10
	e := newEnv(t, Config{BlockSize: bs, NoStream: true})
	data := randBytes(rand.New(rand.NewSource(1)), 3*bs+100)
	must(t, os.MkdirAll(e.b("a/b/c"), 0755))
	must(t, os.MkdirAll(e.b("none/x"), 0755))
	for _, p := range []string{"a/b/c/whole", "a/part", "none/x/unread", "none/x/part", "top"} {
		must(t, os.WriteFile(e.b(p), data, 0644))
	}
	must(t, os.WriteFile(e.b("a/empty"), nil, 0644))
	must(t, os.WriteFile(e.b("a/hole"), nil, 0644))
	must(t, os.Truncate(e.b("a/hole"), 2*bs)) // zeros in backing must be fetched too
	e.mount()
	e.wantFull("nothing known", "") // it does not look in BACKING
	_, err := os.ReadDir(e.m(""))
	must(t, err)
	e.wantFull("nothing read", "a/ none/")
	if n := e.fetched(); n != 0 {
		t.Errorf("listing fetched %d bytes", n)
	}

	read := func(p string) {
		t.Helper()
		_, err := os.ReadFile(e.m(p))
		must(t, err)
	}
	read("a/b/c/whole")
	readSome(t, e.m("a/part"), 0, 10)
	readSome(t, e.m("none/x/part"), 3*bs, 10)
	read("a/empty")
	e.wantFull("one read", "a/ a/b/ a/b/c/ a/b/c/whole none/ none/x/")
	read("a/hole")
	read("top")
	e.wantFull("three read", "a/ a/b/ a/b/c/ a/b/c/whole a/hole none/ none/x/ top")

	// The rest of a file makes it full.
	readSome(t, e.m("a/part"), 0, len(data))
	e.wantFull("rest read", "a/ a/b/ a/b/c/ a/b/c/whole a/hole a/part none/ none/x/ top")

	// Made here: written, extended (the new end is zeros), only a hole.
	must(t, os.WriteFile(e.m("new"), data[:10], 0644))
	must(t, os.Truncate(e.m("new"), 5*bs))
	must(t, os.WriteFile(e.m("zeros"), nil, 0644))
	must(t, os.Truncate(e.m("zeros"), 5*bs))
	e.wantFull("written", "a/ a/b/ a/b/c/ a/b/c/whole a/hole a/part new none/ none/x/ top")

	// Cut to what is cached, and to nothing.
	must(t, os.Truncate(e.m("a/part"), 0))
	readSome(t, e.m("none/x/unread"), 0, 10)
	must(t, os.Truncate(e.m("none/x/unread"), bs))
	// Names follow at once, also those that the kernel knows.
	must(t, os.Rename(e.m("a/b"), e.m("moved")))
	must(t, os.Remove(e.m("top")))
	want := "a/ a/hole moved/ moved/c/ moved/c/whole new none/ none/x/ none/x/unread"
	e.wantFull("renamed", want)
	for _, p := range []string{"a/b", "a/b/c/whole", "top", "a/part", "a/empty", "zeros", "none/x/part"} {
		if _, err := os.Stat(e.m(".cachefs/full/" + p)); !os.IsNotExist(err) {
			t.Errorf("%s: %v", p, err)
		}
	}
	if got, err := os.ReadFile(e.m(".cachefs/full/moved/c/whole")); err != nil || !bytes.Equal(got, data) {
		t.Errorf("read after the rename: %v", err)
	}

	// The same after a remount, and without one.
	// Once BACKING has the zeros at the end of "new", they would be fetched.
	e.sync()
	want = strings.Replace(want, " new", "", 1)
	e.wantFull("synced", want)
	e.unmount()
	files := "a/hole moved/c/whole none/x/unread"
	if got := e.listFull(); got != files {
		t.Errorf("ListFull: %q, want %q", got, files)
	}
	e.mount()
	e.wantFull("remounted", want)

	// Evicted.
	e.fs.evictExtent(lruKey{e.fs.lruInoOf(t, "moved/c/whole"), 0})
	e.wantFull("evicted", "a/ a/hole moved/ moved/c/ none/ none/x/ none/x/unread")
	if err := ListFull(context.Background(), e.cache, nil); !errors.Is(err, ErrInUse) {
		t.Errorf("ListFull while mounted: %v", err)
	}
}

// The files in "full" are those of the mount, but cannot be changed.
func TestFullFiles(t *testing.T) {
	const bs = 64 << 10
	e := newEnv(t, Config{BlockSize: bs, NoStream: true})
	data := randBytes(rand.New(rand.NewSource(2)), 2*bs)
	must(t, os.Mkdir(e.b("d"), 0750))
	must(t, os.WriteFile(e.b("d/f"), data, 0640))
	must(t, os.Link(e.b("d/f"), e.b("d/g")))
	must(t, os.WriteFile(e.b("other"), data, 0640)) // so that BACKING is known again
	e.mount()
	_, err := os.ReadFile(e.m("d/f"))
	must(t, err)
	e.wantFull("read", "d/ d/f d/g")

	full := e.m(".cachefs/full/")
	a, err := os.Stat(e.m("d/f"))
	must(t, err)
	b, err := os.Stat(full + "/d/f")
	must(t, err)
	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) || b.Mode() != 0440 || os.SameFile(a, b) {
		t.Errorf("mount %v, full %v", a, b)
	}
	if n := b.Sys().(*syscall.Stat_t).Nlink; n != 2 {
		t.Errorf("%d links", n)
	}
	if d, err := os.Stat(full + "/d"); err != nil || d.Mode() != fs.ModeDir|0550 {
		t.Errorf("directory: %v %v", d, err)
	}

	for what, err := range map[string]error{
		"write":     os.WriteFile(full+"/d/f", nil, 0644),
		"truncate":  os.Truncate(full+"/d/f", 0),
		"create":    os.WriteFile(full+"/d/new", nil, 0644),
		"mkdir":     os.Mkdir(full+"/d/new", 0755),
		"remove":    os.Remove(full + "/d/f"),
		"removeall": os.RemoveAll(full + "/d"),
		"rename":    os.Rename(full+"/d/f", full+"/d/h"),
		"move out":  os.Rename(full+"/d/f", e.m("h")),
		"move in":   os.Rename(e.m("d/f"), full+"/d/h"),
		"link":      os.Link(full+"/d/f", e.m("h")),
		"chmod":     os.Chmod(full+"/d/f", 0777),
		"times":     os.Chtimes(full+"/d/f", time.Now(), time.Now()),
	} {
		if err == nil {
			t.Errorf("%s: no error", what)
		}
	}
	e.wantFull("nothing changed", "d/ d/f d/g")

	// A write in the mount is seen here, also through an open file.
	f, err := os.Open(full + "/d/f")
	must(t, err)
	defer f.Close()
	buf := make([]byte, len(data))
	_, err = f.ReadAt(buf, 0)
	must(t, err)
	w, err := os.OpenFile(e.m("d/g"), os.O_WRONLY, 0)
	must(t, err)
	_, err = w.WriteAt([]byte("changed"), 10)
	must(t, err)
	must(t, w.Close())
	copy(data[10:], "changed")
	if got, err := os.ReadFile(full + "/d/f"); err != nil || !bytes.Equal(got, data) {
		t.Errorf("after a write: %v, right: %v", err, bytes.Equal(got, data))
	}
	e.sync()

	// Evicted while it is open: fetched again, not zeros.
	e.fs.evictExtent(lruKey{e.fs.lruInoOf(t, "d/f"), 0})
	e.wantFull("evicted", "d/")
	must(t, unix.Fadvise(int(f.Fd()), 0, 0, unix.FADV_DONTNEED)) // the kernel has it too
	if _, err = f.ReadAt(buf, 0); err != nil || !bytes.Equal(buf, data) {
		t.Errorf("after an eviction: %v, right: %v", err, bytes.Equal(buf, data))
	}
	e.wantFull("fetched again", "d/ d/f d/g")
	must(t, f.Close())

	// The backing file was changed while it was not mounted.
	e.unmount()
	data = append(data, "more"...)
	must(t, os.WriteFile(e.b("d/f"), data, 0640))
	e.mount()
	if got, err := os.ReadFile(full + "/d/f"); err != nil || !bytes.Equal(got, data) {
		t.Errorf("after a change in backing: %v, right: %v", err, bytes.Equal(got, data))
	}
}

// ListFull refuses a cache whose files have other inode numbers now.
func TestFullOfMovedCache(t *testing.T) {
	e := newEnv(t, Config{})
	e.mount()
	must(t, os.WriteFile(e.m("f"), []byte("x"), 0644))
	e.sync()
	e.unmount()
	if got := e.listFull(); got != "f" {
		t.Errorf("before: %q", got)
	}
	to := e.cache + ".copy"
	run(t, "cp", "-a", e.cache, to)
	if err := ListFull(context.Background(), to, func(string) {}); err == nil || !strings.Contains(err.Error(), "mount it first") {
		t.Errorf("copied: %v", err)
	}
}

// How long it takes with many files. CFS_BENCH_FULL is their number.
func TestFullManyFiles(t *testing.T) {
	n := 2000
	fmt.Sscan(os.Getenv("CFS_BENCH_FULL"), &n)
	e := newEnv(t, Config{})
	e.mount()
	for i := range n {
		if i%100 == 0 {
			must(t, os.MkdirAll(e.m(fmt.Sprintf("%d/%d", i/10000, i/100)), 0755))
		}
		var data []byte
		if i%200 >= 100 { // every other directory has none
			data = []byte("x")
		}
		must(t, os.WriteFile(e.m(fmt.Sprintf("%d/%d/%d", i/10000, i/100, i)), data, 0644))
	}
	t0 := time.Now()
	got := len(strings.Fields(e.full()))
	t.Logf("find: %v", time.Since(t0))
	if want := n/2 + n/100 + (n+9999)/10000; got != want {
		t.Errorf("%d names, want %d", got, want)
	}
	e.sync()
	e.unmount()
	t0 = time.Now()
	if got := len(strings.Fields(e.listFull())); got != n/2 {
		t.Errorf("ListFull: %d names, want %d", got, n/2)
	}
	t.Logf("ls --full: %v", time.Since(t0))
}
