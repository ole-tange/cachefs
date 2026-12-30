// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// others makes files in backing that stay as they are, so that it is still
// known when the test has changed all the rest.
func (e *env) others() {
	e.t.Helper()
	for i := range 3 {
		must(e.t, os.WriteFile(e.b(fmt.Sprint("other", i+1)), []byte("the same"), 0644))
	}
}

// wrongBacking checks that a mount is refused, with a message that has each of
// say, and changes neither the cache nor backing.
func (e *env) wrongBacking(say ...string) {
	t := e.t
	t.Helper()
	back, cache := exact(t, e.back), exact(t, e.cache)
	cfg := e.cfg
	cfg.Backing, cfg.CacheDir, cfg.Logger = e.back, e.cache, testLogger()
	if cfg.BlockSize == 0 {
		cfg.BlockSize = 64 << 10
	}
	_, err := New(cfg)
	if err == nil {
		t.Fatal("mounted")
	}
	for _, s := range append(say, "does not look like") {
		if !strings.Contains(err.Error(), s) {
			t.Fatalf("no %q in: %v", s, err)
		}
	}
	same(t, "backing", exact(t, e.back), back)
	same(t, "cache", exact(t, e.cache), cache)
}

const hereFiles = 40

func fillHere(t *testing.T, dir, text string) {
	t.Helper()
	for i := range hereFiles {
		p := filepath.Join(dir, fmt.Sprintf("d%d/f%d", i%4, i))
		must(t, os.MkdirAll(filepath.Dir(p), 0755))
		must(t, os.WriteFile(p, []byte(text+p[len(dir):]), 0644))
		ts := time.Unix(1e9+int64(len(text)*1000+i), 0)
		must(t, os.Chtimes(p, ts, ts))
	}
}

// hereEnv has a cache that knows all of backing, with pending changes.
func hereEnv(t *testing.T) *env {
	e := newEnv(t, Config{})
	fillHere(t, e.back, "right")
	e.mount()
	for i := range 4 {
		readdirNames(t, e.m(fmt.Sprintf("d%d", i)))
	}
	_, err := os.ReadFile(e.m("d1/f1"))
	must(t, err)
	must(t, os.WriteFile(e.m("d0/f0"), []byte("changed"), 0644))
	must(t, os.WriteFile(e.m("d0/new"), []byte("new"), 0644))
	return e
}

func TestWrongBacking(t *testing.T) {
	for _, c := range []struct {
		name  string
		other func(t *testing.T, e *env, dir string) // fills the directory
		say   string                                 // "": accepted
	}{
		{"empty", func(t *testing.T, e *env, dir string) {}, "are gone"},
		{"other names", func(t *testing.T, e *env, dir string) {
			for i := range hereFiles {
				must(t, os.WriteFile(filepath.Join(dir, fmt.Sprint("x", i)), []byte("x"), 0644))
			}
		}, "are gone"},
		{"same names, all else", func(t *testing.T, e *env, dir string) { fillHere(t, dir, "wrong!") }, "none of"},
		{"a quarter is there", func(t *testing.T, e *env, dir string) {
			run(t, "cp", "-a", e.b("d1"), dir)
			must(t, os.Remove(filepath.Join(dir, "d1/f5")))
		}, "are gone"},
		{"a copy", func(t *testing.T, e *env, dir string) { run(t, "cp", "-a", e.back+"/.", dir) }, ""},
		{"a quarter is gone", func(t *testing.T, e *env, dir string) {
			run(t, "cp", "-a", e.back+"/.", dir)
			must(t, os.RemoveAll(filepath.Join(dir, "d2")))
		}, ""},
		{"half is changed", func(t *testing.T, e *env, dir string) {
			fillHere(t, dir, "wrong!")
			run(t, "cp", "-a", e.b("d1"), e.b("d3"), dir)
		}, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := hereEnv(t)
			e.unmount()
			right := e.back
			e.back = right + ".other"
			must(t, os.Mkdir(e.back, 0755))
			c.other(t, e2(e, right), e.back)
			if c.say == "" {
				e.mount()
				e.unmount()
				return
			}
			e.wrongBacking(c.say)
			// With --force nothing is written before the user says so.
			e.cfg.Force = true
			was := exact(t, e.back)
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			waitFor(t, func() bool { return e.fs.hold.Load().decided() })
			same(t, "backing", exact(t, e.back), was)
			e.unmount()
			// The right one needs no --force, but the hold stays.
			e.cfg.Force = false
			e.back = right
			e.mount()
			e.ctl("resume")
			waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
			if b, _ := os.ReadFile(e.b("d0/new")); string(b) != "new" {
				t.Fatalf("new: %q; %v", b, e.fs.hold.Load())
			}
			e.backingIs("d0/f0", []byte("changed"))
		})
	}
}

// e2 is e with the directory back.
func e2(e *env, back string) *env { return &env{t: e.t, back: back} }

// Few or no files that tell something.
func TestWrongBackingSmall(t *testing.T) {
	remount := func(t *testing.T, e *env) {
		e.unmount()
		e.mount()
		e.unmount()
	}
	t.Run("nothing known", func(t *testing.T) {
		e := newEnv(t, Config{})
		must(t, os.WriteFile(e.b("f"), []byte("f"), 0644))
		e.mount()
		remount(t, e)
	})
	t.Run("new files only", func(t *testing.T) {
		e := newEnv(t, Config{})
		e.mount()
		must(t, os.WriteFile(e.m("f"), []byte("f"), 0644))
		remount(t, e)
		must(t, os.WriteFile(e.b("stranger"), []byte("x"), 0644))
		e.wrongBacking("it was empty")
	})
	t.Run("empty files, written by us", func(t *testing.T) {
		e := newEnv(t, Config{})
		e.mount()
		must(t, os.WriteFile(e.m("f"), nil, 0644))
		must(t, os.Mkdir(e.m("d"), 0755))
		e.sync()
		time.Sleep(1100 * time.Millisecond)
		remount(t, e)
	})
	t.Run("written by us", func(t *testing.T) {
		e := newEnv(t, Config{})
		e.mount()
		must(t, os.WriteFile(e.m("f"), []byte("f"), 0644))
		e.sync()
		time.Sleep(1100 * time.Millisecond)
		must(t, os.Rename(e.m("f"), e.m("g")))
		must(t, os.Chmod(e.m("g"), 0600))
		remount(t, e)
		must(t, os.WriteFile(e.b("f"), []byte("else"), 0644))
		e.wrongBacking("none of 1 files")
	})
	t.Run("one file, changed by us", func(t *testing.T) {
		e := newEnv(t, Config{})
		must(t, os.WriteFile(e.b("f"), []byte("f"), 0644))
		e.mount()
		must(t, os.WriteFile(e.m("f"), []byte("changed"), 0644))
		must(t, os.Rename(e.m("f"), e.m("g")))
		remount(t, e)
		// Not refused, but not written either.
		must(t, os.WriteFile(e.b("f"), []byte("another file"), 0644))
		e.cfg.FlushDelay = time.Millisecond
		e.mount()
		e.isHeld(whyChanged)
	})
	t.Run("all removed by us", func(t *testing.T) {
		e := newEnv(t, Config{})
		e.others()
		e.mount()
		for i := range 3 {
			must(t, os.Remove(e.m(fmt.Sprint("other", i+1))))
		}
		must(t, os.WriteFile(e.m("f"), []byte("f"), 0644))
		remount(t, e)
	})
}

// Something else is at the path of backing while cachefs runs.
func TestBackingGone(t *testing.T) {
	for _, bind := range []bool{false, true} {
		t.Run(fmt.Sprint("bind=", bind), func(t *testing.T) {
			if os.Geteuid() != 0 {
				t.Skip("needs mount")
			}
			// back is where a bind mount of disk is.
			e := newEnv(t, Config{})
			disk := e.back + ".disk"
			must(t, os.Mkdir(disk, 0755))
			fillHere(t, disk, "right")
			mount := func() {
				t.Helper()
				if err := unix.Mount(disk, e.back, "", unix.MS_BIND, ""); err != nil {
					t.Skip(err)
				}
			}
			mount()
			t.Cleanup(func() { unix.Unmount(e.back, unix.MNT_DETACH) })
			sub := ""
			if bind {
				// Then the directory itself is missing, not empty.
				sub = "/d0"
			}
			top := e.back
			e.back += sub
			e.mount()
			t.Cleanup(func() { e.back = top })
			dir := "d0/"
			if bind {
				dir = ""
			} else {
				readdirNames(t, e.m("d0"))
			}
			readdirNames(t, e.m(""))
			must(t, os.WriteFile(e.m(dir+"f0"), []byte("changed"), 0644))
			must(t, os.WriteFile(e.m(dir+"new"), []byte("new"), 0644))
			must(t, os.Mkdir(e.m("newdir"), 0755))
			n := e.fs.j.PendingCount()
			must(t, unix.Unmount(top, unix.MNT_DETACH))

			if s := e.ctl("sync"); !strings.Contains(s, "nothing is written to backing") {
				t.Fatal(s)
			}
			if s := e.ctl("status"); !strings.Contains(s, "\nbacking_gone ") {
				t.Fatal(s)
			}
			if _, err := os.ReadFile(e.m(dir + "f8")); err != unix.EIO && !strings.Contains(fmt.Sprint(err), "input/output error") {
				t.Fatalf("read: %v", err)
			}
			if !bind {
				if _, err := os.ReadDir(e.m("d1")); err == nil {
					t.Fatal("d1 was listed")
				}
			}
			if got, _ := os.ReadDir(top); len(got) > 0 {
				t.Fatalf("written below the mount point: %v", got)
			}
			if e.fs.j.PendingCount() != n {
				t.Fatalf("%d pending, were %d", e.fs.j.PendingCount(), n)
			}
			mount()
			time.Sleep(awayRetry)
			e.sync()
			e.backingIs(dir+"f0", []byte("changed"))
			e.backingIs(dir+"new", []byte("new"))
			if s := e.ctl("status"); strings.Contains(s, "\nbacking_gone ") {
				t.Fatal(s)
			}
			if b, err := os.ReadFile(e.m(dir + "f8")); err != nil || !strings.HasPrefix(string(b), "right") {
				t.Fatalf("%q %v", b, err)
			}
		})
	}
}
