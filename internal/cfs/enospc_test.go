// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// smallDisk mounts a small tmpfs with the options opts, and returns where.
func smallDisk(t *testing.T, opts string) string {
	t.Helper()
	d := t.TempDir()
	if out, err := exec.Command("mount", "-t", "tmpfs", "-o", opts, "tmpfs", d).CombinedOutput(); err != nil {
		t.Skipf("mount: %v %s", err, out)
	}
	t.Cleanup(func() { exec.Command("umount", "-l", d).Run() })
	return d
}

// fillDisk uses all the space of the file system of dir. The file dir/fill
// has it.
func fillDisk(t *testing.T, dir string) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(dir, "fill"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0600)
	must(t, err)
	defer f.Close()
	for n := 1 << 20; n > 0; {
		if _, err := f.Write(make([]byte, n)); err != nil {
			n /= 2
		}
	}
}

// newSmallEnv is newEnv with the cache on a small tmpfs.
func newSmallEnv(t *testing.T, cfg Config, opts string) *env {
	t.Helper()
	d := smallDisk(t, opts)
	e := newEnv(t, cfg)
	e.cache = filepath.Join(d, "cache")
	must(t, os.Mkdir(e.cache, 0755))
	return e
}

func (e *env) fillDisk() { e.t.Helper(); fillDisk(e.t, filepath.Dir(e.cache)) }

func (e *env) emptyDisk() {
	e.t.Helper()
	must(e.t, os.Remove(filepath.Join(filepath.Dir(e.cache), "fill")))
}

// noEmptyMeta checks that no meta file is empty.
func (e *env) noEmptyMeta() {
	e.t.Helper()
	must(e.t, filepath.WalkDir(e.file("meta"), func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && !strings.HasSuffix(p, ".d") && statOf(e.t, p).Size == 0 {
			e.t.Errorf("%s is empty", p)
		}
		return err
	}))
}

// A file that cannot be made because the disk is full leaves nothing.
func TestCreateOnFullDisk(t *testing.T) {
	for _, fs := range []string{"tmpfs", "ext4"} {
		t.Run(fs, func(t *testing.T) {
			var e *env
			if fs == "tmpfs" {
				e = newSmallEnv(t, Config{}, "size=2m")
			} else {
				d := filepath.Join(t.TempDir(), "disk")
				extMount(t, d)
				e = newEnv(t, Config{})
				e.cache = filepath.Join(d, "cache")
				must(t, os.Mkdir(e.cache, 0755))
			}
			must(t, os.WriteFile(e.b("old"), []byte("old"), 0644))
			e.mount()
			must(t, os.WriteFile(e.m("before"), []byte("before"), 0644))
			e.fillDisk()
			made := ""
			for i := range 20 {
				n := string(rune('a' + i))
				if i%2 == 0 {
					n = strings.Repeat(n, 100)
				}
				switch f, err := os.OpenFile(e.m(n), os.O_CREATE|os.O_WRONLY, 0644); {
				case err == nil:
					f.Close()
					made += n + " "
				case !errors.Is(err, unix.ENOSPC):
					t.Errorf("create: %v", err)
				default:
					if _, err := os.Lstat(e.file("data/" + n)); err == nil {
						t.Errorf("%s is left", n)
					}
					if err := unix.Mknod(e.m(n), unix.S_IFREG|0644, 0); err == nil {
						made += n + " "
					} else if err != unix.ENOSPC {
						t.Errorf("mknod: %v", err)
					}
				}
			}
			if len(strings.Fields(made)) > 10 {
				t.Fatalf("the disk was not full: %s", made)
			}
			e.noEmptyMeta()
			e.emptyDisk()
			must(t, os.WriteFile(e.m("after"), []byte("after"), 0644))
			e.sync()
			if got, want := readdirNames(t, e.b(".")), readdirNames(t, e.m(".")); got != want {
				t.Errorf("backing has %s, want %s", got, want)
			}
			e.backingIs("after", []byte("after"))
			e.unmount()
		})
	}
}

// A meta file that a power failure (or an older version on a full disk) left
// empty is not damage, and the changes of the file get to backing.
func TestEmptyMetaOfChangedFile(t *testing.T) {
	e := newEnv(t, Config{})
	e.unsummed = true
	want := pattern(1, 3*64<<10)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	copy(want[64<<10:], pattern(2, 64<<10))
	e.edit("f", 64<<10, want[64<<10:128<<10])
	must(t, os.WriteFile(e.m("new"), []byte("part of a block"), 0644))
	must(t, os.Truncate(e.m("new"), 300<<10))
	must(t, e.fs.j.Sync())
	e.killed()
	for _, n := range []string{"f", "new"} {
		p, _ := e.metaFile(n)
		must(t, os.Truncate(p, 0))
	}
	e.mount()
	if e.fs.hold.Load() != nil {
		t.Error("the changes are held")
	}
	e.sync()
	e.backingIs("f", want)
	e.backingIs("new", append([]byte("part of a block"), make([]byte, 300<<10-15)...))
}

// An operation on names that cannot be written in the journal, because the
// disk is full, fails and changes nothing. All others get to backing.
func TestNamespaceOnFullDisk(t *testing.T) {
	e := newSmallEnv(t, Config{}, "size=2m")
	long := strings.Repeat("n", 200)
	for _, n := range []string{"f", "g", "attr", "linked", "victim", "x", "y"} {
		must(t, os.WriteFile(e.b(n), []byte("content of "+n), 0644))
	}
	must(t, os.Mkdir(e.b("dir"), 0755))
	e.mount()
	describe(t, e.mnt)
	xattr := unix.Setxattr(e.m("attr"), "user.k", []byte("0"), 0) == nil
	must(t, os.Rename(e.m("x"), e.m("x."+long)))
	e.fillDisk()

	type op struct {
		name string
		do   func() error
	}
	round := func(i int) []op {
		a, b := "x."+long, "y."+long
		if i%2 == 1 {
			a, b = b, a
		}
		s := func(n string) string { return e.m(n + string(rune('a'+i%26)) + long) }
		ops := []op{
			{"rename", func() error { return os.Rename(e.m(a), e.m(b)) }},
			{"chmod", func() error { return os.Chmod(e.m("attr"), os.FileMode(0600+i%2)) }},
			{"chown", func() error { return os.Chown(e.m("attr"), i, i) }},
			{"utimes", func() error {
				return unix.UtimesNano(e.m("attr"), []unix.Timespec{{Sec: int64(i)}, {Sec: int64(i)}})
			}},
			{"mkdir", func() error { return os.Mkdir(s("dir"), 0755) }},
			{"rmdir", func() error { return os.Remove(s("dir")) }},
			{"symlink", func() error { return os.Symlink(long, s("symlink")) }},
			{"unlink", func() error { return os.Remove(s("symlink")) }},
			{"mknod", func() error { return unix.Mknod(s("fifo"), unix.S_IFIFO|0600, 0) }},
			{"rename over", func() error { return os.Rename(s("fifo"), e.m("victim")) }},
			{"link", func() error { return os.Link(e.m("linked"), s("link")) }},
			{"unlink", func() error { return os.Remove(s("link")) }},
		}
		if xattr {
			ops = append(ops,
				op{"setxattr", func() error { return unix.Setxattr(e.m("attr"), "user.k", []byte(long), 0) }},
				op{"removexattr", func() error { return unix.Removexattr(e.m("attr"), "user.k") }})
		}
		return ops
	}
	failed := map[string]bool{}
	for i := 0; ; i++ {
		if i == 60 {
			t.Errorf("not all have failed: %v", failed)
			break
		}
		did := 0
		for _, o := range round(i) {
			was := describe(t, e.mnt)
			switch err := o.do(); {
			case err == nil:
				if describe(t, e.mnt) != was {
					did++
				}
			case errors.Is(err, unix.ENOSPC):
				failed[o.name] = true
				same(t, "after a failed "+o.name, describe(t, e.mnt), was)
			case errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EEXIST):
				// The operation before it, that makes or removes it, has failed.
			default:
				t.Fatalf("%s: %v", o.name, err)
			}
		}
		if did == 0 {
			break
		}
	}
	for _, n := range []string{"rename", "chmod", "chown", "utimes", "mkdir", "symlink", "mknod", "link"} {
		if !failed[n] {
			t.Errorf("%s has not failed", n)
		}
	}
	e.emptyDisk()
	want := describe(t, e.mnt)
	e.sync()
	same(t, "backing", describe(t, e.back), want)
	e.unmount()
	e.mount()
	same(t, "the next mount", describe(t, e.mnt), want)
}

// A write error in the journal after the cache was changed: the change still
// gets to backing, and no record that it replaces is lost before.
func TestJournalWriteError(t *testing.T) {
	defer func() { journalWrite = (*os.File).Write }()
	fail := func(f *os.File, b []byte) (int, error) {
		f.Write(b[:len(b)/2])
		return len(b) / 2, unix.EIO
	}
	d := t.TempDir()
	j := openTestJournal(t, d)
	appendAll(t, j, mknod("a", 1), data("a", 1), mknod("b", 2), data("b", 2), mknod("c", 3))
	journalWrite = fail
	if j.Append(data("c", 3)) == nil {
		t.Error("appended")
	}
	wantOps(t, j, "mknod a", "data a", "mknod b", "data b", "mknod c")
	for _, r := range []*Record{renameOver("a", "b", 1, 2), unlink("c", 3), mknod("d", 4)} {
		if j.AppendDone(r) == nil {
			t.Errorf("%s %s: no error", r.Op, r.P)
		}
	}
	want := pendingOps(j)
	if j.Sync() == nil {
		t.Error("synced")
	}
	checkCounters(t, j)
	journalWrite = (*os.File).Write
	must(t, j.Sync())
	l, err := loadJournal(d)
	must(t, err)
	wantOps(t, l, want)

	// And in a mount.
	e := newEnv(t, Config{})
	e.mount()
	must(t, os.WriteFile(e.m("a"), []byte("new"), 0644))
	must(t, os.WriteFile(e.m("b"), []byte("old"), 0644))
	journalWrite = fail
	must(t, os.Rename(e.m("a"), e.m("b")))
	f, err := os.Open(e.m("b"))
	must(t, err)
	if err := f.Sync(); !errors.Is(err, unix.EIO) {
		t.Errorf("fsync: %v", err)
	}
	f.Close()
	journalWrite = (*os.File).Write
	e.sync()
	same(t, "backing", describe(t, e.back), describe(t, e.mnt))
}
