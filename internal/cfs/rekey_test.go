// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type copier struct {
	name string
	copy func(t *testing.T, from, to string)
}

func copyCmd(args ...string) copier {
	return copier{strings.Join(args, " "), func(t *testing.T, from, to string) {
		if args[0] == "rsync" {
			needRsync(t)
		}
		run(t, args[0], append(args[1:], from+"/.", to)...)
	}}
}

var goCopy = copier{"go", copyCache}

// moveTo copies the unmounted cache to dir and removes the old one, so
// that its inode numbers are free for the next copy.
func (e *env) moveTo(how copier, dir string) {
	e.t.Helper()
	must(e.t, os.MkdirAll(dir, 0755))
	how.copy(e.t, e.cache, dir)
	must(e.t, os.RemoveAll(e.cache))
	e.cache = dir
}

func (e *env) move(how copier) {
	e.t.Helper()
	e.moveTo(how, e.cache+"+")
}

// describe lists a tree: type, mode, owner, links, content, times of
// files and user xattrs. Names of one file have the same first name.
func describe(t *testing.T, root string) string {
	t.Helper()
	var out []string
	first := map[uint64]string{}
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		must(t, err)
		rel, _ := filepath.Rel(root, p)
		if rel == "." {
			return nil
		}
		st := statOf(t, p)
		s := fmt.Sprintf("%s %o %d:%d", rel, st.Mode, st.Uid, st.Gid)
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFLNK:
			l, err := os.Readlink(p)
			must(t, err)
			s += " -> " + l
		case unix.S_IFREG:
			b, err := os.ReadFile(p)
			must(t, err)
			if first[st.Ino] == "" {
				first[st.Ino] = rel
			}
			s += fmt.Sprintf(" %d bytes %x, %d links, is %s", len(b), hash(b), st.Nlink, first[st.Ino])
			if len(b) > 0 {
				// Creating a file sets no time in backing.
				s += ", " + fmtNs(unix.TimespecToNsec(st.Mtim))
			}
		}
		buf := make([]byte, 100)
		if n, err := unix.Lgetxattr(p, "user.k", buf); err == nil {
			s += " user.k=" + string(buf[:n])
		}
		out = append(out, s)
		return nil
	}))
	sort.Strings(out)
	return strings.Join(out, "\n")
}

func hash(b []byte) uint32 {
	h := uint32(2166136261)
	for _, c := range b {
		h = (h ^ uint32(c)) * 16777619
	}
	return h
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	in := func(s string, l []string) bool {
		i := sort.SearchStrings(l, s)
		return i < len(l) && l[i] == s
	}
	var d []string
	for _, s := range g {
		if !in(s, w) {
			d = append(d, "got  "+s)
		}
	}
	for _, s := range w {
		if !in(s, g) {
			d = append(d, "want "+s)
		}
	}
	t.Fatalf("%s:\n%s", what, strings.Join(d, "\n"))
}

// manyChanges fills backing, caches some of it, and leaves pending
// changes of every kind. It returns how the tree must look.
func (e *env) manyChanges() string {
	t := e.t
	t.Helper()
	r := rand.New(rand.NewSource(3))
	for _, d := range []string{"dir/sub", "old/deep", "keep/in", "away", "rmme", "plain"} {
		must(t, os.MkdirAll(e.b(d), 0755))
	}
	for i, n := range []string{"edit", "append", "cut", "gone", "from", "over", "target", "linked", "mode", "xattr", "times", "dir/a", "dir/sub/b",
		"old/deep/c", "keep/in/d", "away/e", "plain/f", "plain/g", "swap1", "swap2"} {
		must(t, os.WriteFile(e.b(n), randBytes(r, 100<<10+i*30000), 0644))
	}
	must(t, os.Link(e.b("plain/f"), e.b("plain/f2")))
	must(t, os.Symlink("plain", e.b("sym")))
	e.mount()
	// Everything but plain/g and swap2 is cached.
	for _, n := range []string{"edit", "append", "cut", "gone", "from", "over", "target", "linked", "mode", "xattr", "times", "dir/a", "dir/sub/b",
		"old/deep/c", "keep/in/d", "away/e", "plain/f", "swap1"} {
		_, err := os.ReadFile(e.m(n))
		must(t, err)
	}
	write := func(name string, off int64, data []byte) {
		t.Helper()
		f, err := os.OpenFile(e.m(name), os.O_WRONLY|os.O_CREATE, 0640)
		must(t, err)
		_, err = f.WriteAt(data, off)
		must(t, err)
		must(t, f.Close())
	}
	write("edit", 70000, []byte("a local change"))
	write("append", statOf(t, e.m("append")).Size, randBytes(r, 150<<10))
	must(t, os.Truncate(e.m("cut"), 70000))
	must(t, os.Truncate(e.m("cut"), 130000))
	must(t, os.Remove(e.m("gone")))
	must(t, os.Rename(e.m("from"), e.m("dir/to")))
	must(t, os.Rename(e.m("over"), e.m("target")))
	must(t, os.Link(e.m("linked"), e.m("dir/link")))
	write("linked", 5, []byte("in both names"))
	must(t, os.Chmod(e.m("mode"), 0600))
	must(t, unix.Setxattr(e.m("xattr"), "user.k", []byte("v"), 0))
	must(t, os.Chtimes(e.m("times"), time.Time{}, time.Unix(1e9, 5)))
	must(t, os.Mkdir(e.m("new"), 0750))
	write("new/file", 0, randBytes(r, 90000))
	write("new/empty", 0, nil)
	must(t, os.Symlink("file", e.m("new/sym")))
	must(t, os.Mkdir(e.m("new/nothing"), 0700))
	must(t, os.Remove(e.m("rmme")))
	must(t, os.RemoveAll(e.m("away")))
	must(t, os.Rename(e.m("old"), e.m("moved")))
	write("moved/deep/c", 3, []byte("changed after its directory moved"))
	must(t, os.Rename(e.m("keep/in"), e.m("new/in")))
	must(t, os.Chmod(e.m("dir/sub"), 0700))
	must(t, unix.Renameat2(unix.AT_FDCWD, e.m("swap1"), unix.AT_FDCWD, e.m("swap2"), unix.RENAME_EXCHANGE))
	// A temporary file that replaces another one.
	write("tmp", 0, []byte("a new version"))
	must(t, os.Rename(e.m("tmp"), e.m("plain/g")))
	return describe(t, e.mnt)
}

// flushMoved lets the pending changes go to backing, where nothing else
// has changed: nothing holds them.
func (e *env) flushMoved(want string) {
	t := e.t
	t.Helper()
	same(t, "mount after the move", describe(t, e.mnt), want)
	if _, err := os.Stat(e.b("gone")); err != nil {
		t.Fatal(err)
	}
	e.sync()
	if e.exists("hold") {
		t.Fatal("the hold is left")
	}
	if s := e.fs.Status(); e.fs.skippedUploads.Load() != 0 || !strings.Contains(s, "flush_error          \"\"") {
		t.Fatal(s)
	}
	same(t, "backing", describe(t, e.back), want)
	same(t, "mount after the flush", describe(t, e.mnt), want)
	e.unmount()
	e.mount()
	e.mountedAs(false, "snapshot")
	same(t, "mount after a remount", describe(t, e.mnt), want)
}

// Cached data is used after a move, and can be evicted.
func TestRekeyKeepsCache(t *testing.T) {
	for _, how := range []copier{goCopy, copyCmd("rsync", "-aHS"), copyCmd("rsync", "-aH"), copyCmd("cp", "-a")} {
		t.Run(how.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{ExtentBlocks: 2, CacheSize: 100 << 20, NoStream: true})
			r := rand.New(rand.NewSource(1))
			must(t, os.MkdirAll(e.b("d/e"), 0755))
			want := map[string][]byte{}
			for i := range 20 {
				n := fmt.Sprintf("d/f%d", i)
				if i%2 == 0 {
					n = fmt.Sprintf("d/e/f%d", i)
				}
				want[n] = randBytes(r, 300<<10)
				must(t, os.WriteFile(e.b(n), want[n], 0644))
			}
			must(t, os.WriteFile(e.b("d/part"), randBytes(r, 10<<20), 0644))
			e.mount()
			e.checkFiles(want)
			f, err := os.Open(e.m("d/part"))
			must(t, err)
			_, err = f.ReadAt(make([]byte, 10), 5<<20)
			must(t, err)
			f.Close()
			e.stableLRU()
			cached := e.fs.cachedBlocks.Load()
			e.unmount()
			e.move(how)
			e.mount()
			e.mountedAs(true, "scan")
			if n := e.fs.cachedBlocks.Load(); n != cached || e.fs.dirtyBlocks.Load() != 0 {
				t.Fatalf("%d blocks cached, %d dirty, want %d", n, e.fs.dirtyBlocks.Load(), cached)
			}
			if e.fs.hold.Load() != nil || e.exists("hold") {
				t.Fatal("held without pending changes")
			}
			if s := e.ctl("status"); !strings.Contains(s, "\nmoved ") {
				t.Fatal(s)
			}
			lru := e.ctl("lru")
			for n := range want {
				if !strings.Contains(lru, " "+n+"\n") {
					t.Fatalf("%s is not in the LRU:\n%s", n, lru)
				}
			}
			if strings.Contains(lru, " ino ") {
				t.Fatal(lru)
			}
			e.checkFiles(want)
			if n := e.fetched(); n != 0 {
				t.Fatalf("%d bytes fetched", n)
			}
			// What was not cached takes no space.
			if st := statOf(t, filepath.Join(e.cache, "data/d/part")); st.Blocks*512 > 1<<20 {
				t.Fatalf("d/part takes %d bytes", st.Blocks*512)
			}
			e.fs.capacity.Store(1 << 20)
			e.fs.evictIfNeeded()
			cachedBytes, _ := e.metaCounts(e.fs.bs)
			if n := e.fs.cachedBlocks.Load(); n*e.fs.bs > 1<<20 || n == 0 || cachedBytes != n {
				t.Fatalf("%d blocks cached after eviction, %d in the meta files", n, cachedBytes)
			}
			var used int64
			for n := range want {
				used += statOf(t, filepath.Join(e.cache, "data", n)).Blocks * 512
			}
			if used > 2<<20 {
				t.Fatalf("%d bytes used after eviction", used)
			}
			e.fs.capacity.Store(100 << 20)
			e.unmount()
			e.mount()
			e.mountedAs(false, "snapshot")
			if s := e.ctl("status"); strings.Contains(s, "\nmoved ") {
				t.Fatal(s)
			}
			e.checkFiles(want)
			if e.fetched() == 0 {
				t.Fatal("nothing was evicted")
			}
		})
	}
}

// Pending changes of every kind survive a move, also in a copy without
// hard links.
func TestRekeyPending(t *testing.T) {
	for _, how := range []copier{goCopy, copyCmd("rsync", "-aHS"), copyCmd("rsync", "-aH"), copyCmd("rsync", "-aHSX"), copyCmd("rsync", "-a"), copyCmd("cp", "-a"),
		copyCmd("cp", "-r", "--preserve=mode,ownership,timestamps")} {
		t.Run(how.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			want := e.manyChanges()
			e.unmount()
			e.move(how)
			e.mount()
			e.mountedAs(true, "scan")
			e.flushMoved(want)
		})
	}
	t.Run("twice", func(t *testing.T) {
		e := newEnv(t, Config{})
		want := e.manyChanges()
		for _, how := range []copier{goCopy, copyCmd("cp", "-a"), goCopy} {
			e.unmount()
			e.move(how)
			e.mount()
			e.mountedAs(true, "scan")
		}
		e.unmount()
		e.move(goCopy) // twice without a mount
		e.move(goCopy)
		e.mount()
		e.flushMoved(want)
	})
}

// extMount makes a small ext4 file system, with these options for mkfs,
// and mounts it at dir.
func extMount(t *testing.T, dir string, opts ...string) {
	t.Helper()
	img := dir + ".img"
	must(t, os.WriteFile(img, nil, 0600))
	must(t, os.Truncate(img, 64<<20))
	must(t, os.MkdirAll(dir, 0755))
	for _, c := range [][]string{append(append([]string{"mkfs.ext4", "-q", "-F"}, opts...), img), {"mount", "-o", "loop", img, dir}} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Skipf("%v: %v %s", c, err, out)
		}
	}
	t.Cleanup(func() { run(t, "umount", dir) })
}

// Two new file systems use the same inode numbers, for other files.
func TestRekeySameNumbers(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("not root")
	}
	e := newEnv(t, Config{})
	a, b := e.cache+"-a", e.cache+"-b"
	extMount(t, a)
	extMount(t, b)
	t.Cleanup(e.unmount) // before the file systems
	e.cache = a + "/cache"
	must(t, os.Mkdir(e.cache, 0755))
	want := e.manyChanges()
	e.unmount()
	inos := func() map[uint64]string {
		m := map[uint64]string{}
		filepath.WalkDir(filepath.Join(e.cache, "data"), func(p string, _ fs.DirEntry, err error) error {
			must(t, err)
			m[statOf(t, p).Ino] = p[len(e.cache):]
			return nil
		})
		return m
	}
	was := inos()
	e.moveTo(copyCmd("cp", "-a"), b+"/cache")
	other := 0
	for ino, p := range inos() {
		if was[ino] != "" && was[ino] != p {
			other++
		}
	}
	if other == 0 {
		t.Fatal("no inode number was given to another file")
	}
	e.mount()
	e.mountedAs(true, "scan")
	// What is gone must not have the number of another file.
	now := inos()
	gone := 0
	for _, r := range e.fs.j.pending {
		for _, ino := range []uint64{r.Ino, r.Pd, r.P2d, r.RIno} {
			if ino>>63 != 0 {
				gone++
			} else if ino != 0 && now[ino] == "" {
				t.Fatalf("no file has inode %d: %+v", ino, *r)
			}
		}
	}
	if gone == 0 {
		t.Fatal("no records about files that are gone")
	}
	e.flushMoved(want)
}

// A backup is restored over the cache, which has been used since.
func TestRekeyRestoredInPlace(t *testing.T) {
	for _, how := range []copier{copyCmd("rsync", "-aH", "--delete"), copyCmd("rsync", "-aHS", "--delete")} {
		t.Run(how.name, func(t *testing.T) {
			e := newEnv(t, Config{CheckpointInterval: time.Hour})
			want := e.manyChanges()
			e.unmount()
			backup := e.cache + ".backup"
			run(t, "cp", "-a", e.cache, backup)
			time.Sleep(1100 * time.Millisecond) // rsync compares seconds
			e.mount()
			must(t, os.WriteFile(e.m("edit"), []byte("later"), 0644))
			must(t, os.WriteFile(e.m("later"), []byte("later"), 0644))
			must(t, os.Rename(e.m("later"), e.m("append")))
			must(t, os.RemoveAll(e.m("new")))
			_, err := os.ReadFile(e.m("swap1"))
			must(t, err)
			e.fs.capacity.Store(200 << 10)
			e.fs.evictIfNeeded()
			e.unmount()
			how.copy(t, backup, e.cache)
			e.mount()
			e.mountedAs(true, "scan")
			e.flushMoved(want)
		})
	}
}

// An older version, which does not notice the move, has used the copy.
func TestRekeyAfterOlderVersion(t *testing.T) {
	for _, identity := range []bool{true, false} {
		t.Run(fmt.Sprintf("identity %v", identity), func(t *testing.T) {
			e := newEnv(t, Config{})
			e.manyChanges()
			e.unmount()
			testHookNoRekey = true
			defer func() { testHookNoRekey = false }()
			if !identity {
				e.olderVersion()
			}
			e.move(goCopy)
			id, _ := os.ReadFile(filepath.Join(e.cache, "identity"))
			// Offline, it changes another block of a changed file.
			e.cfg.Offline = true
			e.mount()
			f, err := os.OpenFile(e.m("linked"), os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteAt(bytes.Repeat([]byte("x"), 64<<10), 128<<10)
			must(t, err)
			must(t, f.Close())
			e.unmount()
			e.cfg.Offline = false
			e.mount()
			// It reads some of a file, and changes one with a pending
			// chmod.
			f, err = os.Open(e.m("plain/f"))
			must(t, err)
			_, err = f.ReadAt(make([]byte, 10), 300<<10)
			must(t, err)
			must(t, f.Close())
			must(t, os.WriteFile(e.m("mode"), []byte("new"), 0644))
			must(t, os.WriteFile(e.m("new/more"), []byte("more"), 0644))
			e.unmount()
			testHookNoRekey = false
			e.olderVersion()
			if identity {
				must(t, os.WriteFile(filepath.Join(e.cache, "identity"), id, 0600))
			}
			// How it must look: as in data/, where nothing pending
			// was overwritten.
			want := strings.Split(describe(t, filepath.Join(e.cache, "data")), "\n")
			hasLine := func(name, s string) bool {
				for _, l := range want {
					if strings.HasPrefix(l, name+" ") && strings.Contains(l, s) {
						return true
					}
				}
				return false
			}
			e.mount()
			e.mountedAs(true, "scan")
			for _, n := range []string{"edit", "append", "cut", "dir/to", "linked", "dir/link", "target", "new/file", "new/more", "mode", "moved/deep/c", "plain/g"} {
				got, err := os.ReadFile(e.m(n))
				must(t, err)
				if s := fmt.Sprintf(" %d bytes %x,", len(got), hash(got)); !hasLine(n, s) {
					t.Errorf("%s: %s", n, s)
				}
			}
			was := e.fetched()
			_, err = os.ReadFile(e.m("plain/f"))
			must(t, err)
			// With the identity file it is known that the clean marker
			// is not from this copy.
			if n := e.fetched() - was; n != 0 && !identity {
				t.Errorf("%d bytes fetched of plain/f", n)
			}
			// A file that the older version made may have got the inode
			// number of a changed file, whose meta file is lost then.
			if h := e.fs.hold.Load(); h != nil && h.Doubt > 0 {
				t.Logf("inode number reused: %v", h)
				e.ctl("resume")
			}
			e.sync()
			if e.fs.skippedUploads.Load() != 0 {
				t.Fatal(e.fs.Status())
			}
			same(t, "backing", describe(t, e.back), describe(t, e.mnt))
		})
	}
}

// A crash at each step, and a copy made then.
func TestRekeyCrash(t *testing.T) {
	var steps []string
	testHookRekey = func(step string) error { steps = append(steps, step); return nil }
	defer func() { testHookRekey = nil }()
	e := newEnv(t, Config{})
	e.manyChanges()
	e.unmount()
	e.move(goCopy)
	e.mount()
	e.unmount()
	if len(steps) < 10 {
		t.Fatalf("steps: %q", steps)
	}
	crash := errors.New("crash")
	for _, how := range []copier{goCopy, copyCmd("cp", "-r", "--preserve=mode,ownership,timestamps")} {
		for _, step := range steps {
			for _, again := range []string{"here", "copied"} {
				t.Run(how.name+", "+step+", "+again, func(t *testing.T) {
					e := newEnv(t, Config{})
					want := e.manyChanges()
					e.unmount()
					e.move(how)
					testHookRekey = func(s string) error {
						if s == step {
							return crash
						}
						return nil
					}
					cfg := e.cfg
					cfg.Backing, cfg.CacheDir, cfg.BlockSize, cfg.Logger = e.back, e.cache, 64<<10, testLogger()
					if _, err := New(cfg); !errors.Is(err, crash) {
						t.Fatalf("New: %v", err)
					}
					if again == "copied" {
						e.move(goCopy)
						// And it crashes there too.
						cfg.CacheDir = e.cache
						New(cfg)
					}
					testHookRekey = nil
					e.mount()
					if e.exists("rekey") {
						t.Fatal("rekey/ is left")
					}
					e.flushMoved(want)
				})
			}
		}
	}
}

// The copy was made while files were renamed into place, and missed one.
func TestRekeyCopyMissedMeta(t *testing.T) {
	e := newEnv(t, Config{})
	data := e.aFile()
	f, err := os.OpenFile(e.m("f"), os.O_WRONLY, 0)
	must(t, err)
	copy(data[100:], "changed")
	_, err = f.WriteAt(data[100:107], 100)
	must(t, err)
	must(t, f.Close())
	e.unmount()
	e.move(goCopy)
	testHookRekey = func(s string) error {
		if s == "meta in" {
			return errors.New("crash")
		}
		return nil
	}
	defer func() { testHookRekey = nil }()
	if _, err := New(Config{Backing: e.back, CacheDir: e.cache, BlockSize: 64 << 10, Logger: testLogger()}); err == nil {
		t.Fatal("no crash")
	}
	testHookRekey = nil
	e.move(goCopy)
	must(t, os.RemoveAll(filepath.Join(e.cache, "rekey/meta")))
	e.mount()
	e.mountedAs(true, "scan")
	e.readsAs("f", data)
	if n := e.fs.dirtyBlocks.Load(); n != 1 {
		t.Fatalf("%d dirty blocks: the meta file is lost", n)
	}
}

// Another name of a changed file with hard links in backing is still the
// same file after a move.
func TestRekeyHardLinks(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("a"), []byte("old"), 0644))
	must(t, os.Link(e.b("a"), e.b("b")))
	e.mount()
	must(t, os.WriteFile(e.m("a"), []byte("new"), 0644))
	e.unmount()
	e.move(goCopy)
	must(t, os.Link(e.b("a"), e.b("c")))
	e.mount()
	for _, n := range []string{"c", "b"} {
		e.readsAs(n, []byte("new"))
		if a, b := statOf(t, e.m("a")).Ino, statOf(t, e.m(n)).Ino; a != b {
			t.Fatalf("a is inode %d, %s is %d", a, n, b)
		}
	}
}

// rsync skips a data file whose size and mtime are the same, also when
// blocks were fetched into it since the last copy: its new meta file must
// not be believed then.
func TestRekeyIncrementalRsync(t *testing.T) {
	needRsync(t)
	for _, args := range []string{"-aH", "-aHS"} {
		for _, c := range []struct {
			name         string
			older, again bool
		}{{"identity", false, false}, {"no identity", true, false}, {"copied again", false, true}} {
			t.Run(args+", "+c.name, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, Config{})
				r := rand.New(rand.NewSource(1))
				names := []string{"part", "later", "other", "all"}
				for _, n := range names {
					must(t, os.WriteFile(e.b(n), randBytes(r, 1<<20), 0644))
				}
				e.mount()
				readdirNames(t, e.m(""))
				f, err := os.Open(e.m("part"))
				must(t, err)
				_, err = f.ReadAt(make([]byte, 10), 0)
				must(t, err)
				f.Close()
				for _, n := range []string{"all", "other"} {
					_, err = os.ReadFile(e.m(n))
					must(t, err)
				}
				e.unmount()
				backup := e.cache + ".backup"
				run(t, "rsync", args, "--delete", e.cache+"/.", backup)
				time.Sleep(1100 * time.Millisecond)
				// other gets new content with the same size and mtime.
				mtime := statOf(t, e.b("other")).Mtim
				must(t, os.WriteFile(e.b("other"), randBytes(r, 1<<20), 0644))
				must(t, os.Chtimes(e.b("other"), time.Time{}, time.Unix(mtime.Unix())))
				e.mount()
				for _, n := range names {
					_, err = os.ReadFile(e.m(n))
					must(t, err)
				}
				e.unmount()
				if c.older {
					e.olderVersion()
				}
				run(t, "rsync", args, "--delete", e.cache+"/.", backup)
				e.cache = backup
				if c.again {
					// Now all data files are as new as the identity
					// file, and no birth time shows that other is an
					// older one.
					names = []string{"part", "later", "all"}
					e.move(copyCmd("cp", "-a"))
				}
				e.mount()
				e.mountedAs(true, "scan")
				for _, n := range names {
					want, err := os.ReadFile(e.b(n))
					must(t, err)
					was := e.fetched()
					e.readsAs(n, want)
					if n == "all" && e.fetched() != was {
						t.Fatalf("%s was fetched again", n)
					}
				}
			})
		}
	}
}

// spoil changes cached data, not its time.
func (e *env) spoil(name string) {
	p := filepath.Join(e.cache, "data", name)
	st := statOf(e.t, p)
	f, err := os.OpenFile(p, os.O_WRONLY, 0)
	must(e.t, err)
	_, err = f.WriteAt([]byte("wrong"), 0)
	must(e.t, err)
	must(e.t, f.Close())
	must(e.t, os.Chtimes(p, time.Time{}, time.Unix(st.Mtim.Unix())))
}

// A copy made while the cache was mounted: only pending changes count,
// also those that the copy of the journal does not know.
func TestRekeyLiveCopy(t *testing.T) {
	for _, c := range []struct {
		name string
		drop []string // ops whose records are not in the copy
	}{{"journal", nil}, {"no data records", []string{OpData}}, {"no creates", []string{OpData, OpMknod, OpMkdir}}} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, Config{})
			r := rand.New(rand.NewSource(1))
			must(t, os.WriteFile(e.b("clean"), randBytes(r, 300<<10), 0644))
			must(t, os.WriteFile(e.b("edit"), randBytes(r, 300<<10), 0644))
			e.mount()
			for _, n := range []string{"clean", "edit"} {
				_, err := os.ReadFile(e.m(n))
				must(t, err)
			}
			f, err := os.OpenFile(e.m("edit"), os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteAt([]byte("changed"), 100<<10)
			must(t, err)
			f.Close()
			must(t, os.MkdirAll(e.m("new/dir"), 0750))
			must(t, os.WriteFile(e.m("new/dir/f"), randBytes(r, 100<<10), 0600))
			want := describe(t, e.mnt)
			e.fs.checkpoint(true)
			to := e.cache + "2"
			copyCache(t, e.cache, to)
			e.unmount()
			e.cache = to
			p := filepath.Join(to, "journal")
			b, err := os.ReadFile(p)
			must(t, err)
			var keep string
			for _, l := range strings.SplitAfter(string(b), "\n") {
				lost := false
				for _, op := range c.drop {
					lost = lost || strings.Contains(l, `"o":"`+op+`"`)
				}
				if !lost {
					keep += l
				}
			}
			must(t, os.WriteFile(p, []byte(keep), 0600))
			// Clean data in a live copy can be anything.
			e.spoil("clean")

			e.mount()
			e.mountedAs(true, "scan")
			if n := e.fs.cachedBlocks.Load(); n != e.fs.dirtyBlocks.Load() || n != 3 {
				t.Fatalf("%d blocks cached, %d dirty, want 3", n, e.fs.dirtyBlocks.Load())
			}
			same(t, "mount", describe(t, e.mnt), want)
			e.sync()
			same(t, "backing", describe(t, e.back), want)
			same(t, "mount after the flush", describe(t, e.mnt), want)
		})
	}
}

// A copy begun while unmounted, during which the cache was mounted: the
// clean marker that comes first is believed only with the last one.
func TestRekeyCopyOvertakenByMount(t *testing.T) {
	e := newEnv(t, Config{})
	data := e.aFile()
	e.unmount()
	if err := os.Remove(filepath.Join(e.cache, "tmp/clean")); err != nil {
		t.Fatal(err) // as the mount does
	}
	e.move(goCopy)
	e.spoil("f")
	e.mount()
	e.mountedAs(true, "scan")
	e.readsAs("f", data)
}

// Backing was changed by others while the cache was away.
func TestRekeyBackingChanged(t *testing.T) {
	e := newEnv(t, Config{})
	for _, d := range []string{"a/gone", "a/here", "b"} {
		must(t, os.MkdirAll(e.b(d), 0755))
	}
	for _, n := range []string{"a/cached", "a/seen", "a/gone/x", "a/here/x", "a/replaced", "a/dirty", "a/deleted", "b/f", "b/g", "b/moved"} {
		must(t, os.WriteFile(e.b(n), []byte("old "+n), 0644))
	}
	must(t, os.Symlink("x", e.b("a/link")))
	e.mount()
	must(t, filepath.WalkDir(e.mnt, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() && d.Name() != "seen" {
			_, err = os.ReadFile(p)
		}
		return err
	}))
	must(t, os.WriteFile(e.m("a/dirty"), []byte("local"), 0644))
	must(t, os.Remove(e.m("a/deleted")))
	must(t, os.Rename(e.m("b/moved"), e.m("a/moved")))
	must(t, os.WriteFile(e.m("a/new"), []byte("local new"), 0644))
	e.unmount()
	e.move(goCopy)
	time.Sleep(20 * time.Millisecond)
	must(t, os.Remove(e.b("a/cached")))
	must(t, os.RemoveAll(e.b("a/gone")))
	must(t, os.Remove(e.b("b/g")))
	must(t, os.Remove(e.b("a/link")))
	must(t, os.Symlink("y", e.b("a/link")))
	must(t, os.WriteFile(e.b("a/tmp"), []byte("another file"), 0644))
	must(t, os.Rename(e.b("a/tmp"), e.b("a/replaced")))
	must(t, os.WriteFile(e.b("a/added"), []byte("added"), 0644))
	must(t, os.Mkdir(e.b("a/addeddir"), 0755))
	must(t, os.WriteFile(e.b("a/addeddir/x"), []byte("x"), 0644))
	must(t, os.Chmod(e.b("a/seen"), 0600))
	e.mount()
	// A name that is looked up before the directory is listed.
	if _, err := os.Lstat(e.m("a/deleted")); !os.IsNotExist(err) {
		t.Fatalf("a/deleted is back: %v", err)
	}
	if got := readdirNames(t, e.m("a")); got != "added addeddir dirty here link moved new replaced seen" {
		t.Fatalf("a: %s", got)
	}
	if got := readdirNames(t, e.m("b")); got != "f" {
		t.Fatalf("b: %s", got)
	}
	e.readsAs("a/replaced", []byte("another file"))
	e.readsAs("a/addeddir/x", []byte("x"))
	e.readsAs("a/dirty", []byte("local"))
	e.readsAs("a/moved", []byte("old b/moved"))
	if l, _ := os.Readlink(e.m("a/link")); l != "y" {
		t.Fatalf("a/link -> %s", l)
	}
	e.sync()
	same(t, "backing", describe(t, e.back), describe(t, e.mnt))
}

// A new directory whose parent is gone from backing keeps its entries.
func TestRekeyParentGone(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.MkdirAll(e.b("a/b"), 0755))
	e.mount()
	must(t, os.Mkdir(e.m("a/b/new"), 0755))
	must(t, os.Symlink("x", e.m("a/b/new/link")))
	e.unmount()
	e.move(goCopy)
	must(t, os.RemoveAll(e.b("a")))
	e.mount()
	if got := readdirNames(t, e.m("")); got != "a" {
		t.Fatalf("root: %q", got)
	}
	if got := readdirNames(t, e.m("a/b/new")); got != "link" {
		t.Fatalf("a/b/new: %q", got)
	}
}

// Changed data without a known name (a copy without hard links, and no
// record) is not thrown away.
func TestRekeyUnplaced(t *testing.T) {
	e := newEnv(t, Config{})
	e.mount()
	must(t, os.WriteFile(e.m("f"), []byte("only here"), 0644))
	e.unmount()
	e.move(copyCmd("cp", "-r", "--preserve=mode,ownership,timestamps"))
	must(t, os.Truncate(filepath.Join(e.cache, "journal"), 0))
	e.mount()
	es, err := os.ReadDir(filepath.Join(e.cache, "unplaced"))
	must(t, err)
	if len(es) != 1 {
		t.Fatalf("%d files in unplaced", len(es))
	}
	b, err := os.ReadFile(filepath.Join(e.cache, "unplaced", es[0].Name()))
	must(t, err)
	if string(b) != "only here" {
		t.Fatalf("%q", b)
	}
}

// The meta file of a file with pending changes is lost: an older version
// removes it when a new file gets its inode number.
func TestRekeyLostMeta(t *testing.T) {
	e := newEnv(t, Config{})
	r := rand.New(rand.NewSource(1))
	must(t, os.WriteFile(e.b("f"), randBytes(r, 1<<20), 0644))
	e.mount()
	f, err := os.OpenFile(e.m("f"), os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt(randBytes(r, 100<<10), 300<<10)
	must(t, err)
	f.Close()
	want := describe(t, e.mnt)
	e.fs.capacity.Store(0) // blocks that are not cached
	e.fs.evictIfNeeded()
	e.unmount()
	ino := statOf(t, filepath.Join(e.cache, "data/f")).Ino
	e.move(copyCmd("cp", "-a"))
	for _, suf := range []string{"", ".d"} {
		must(t, os.Remove(filepath.Join(e.cache, "meta", fmt.Sprintf("%03x", ino&0xfff), fmt.Sprintf("%x%s", ino, suf))))
	}
	e.mount()
	same(t, "mount", describe(t, e.mnt), want)
	e.isHeld("not known", `one: "f"`)
	e.ctl("resume")
	e.sync()
	same(t, "backing", describe(t, e.back), want)
}

// Without root, owner and mode are in the meta files only, and those of
// directories cannot be found again.
func TestRekeyNotRoot(t *testing.T) {
	const nobody = 65534
	if os.Geteuid() == 0 {
		// Once more as another user, with files of root in backing.
		d, err := os.MkdirTemp("", "cachefs-notroot")
		must(t, err)
		defer os.RemoveAll(d)
		must(t, os.Chmod(d, 0777))
		bin := filepath.Join(d, "test")
		run(t, "cp", os.Args[0], bin)
		must(t, os.Chmod(bin, 0755))
		b := filepath.Join(d, "b")
		must(t, os.MkdirAll(filepath.Join(b, "d/ro"), 0755))
		must(t, os.WriteFile(filepath.Join(b, "d/ro/root"), []byte("root's"), 0644))
		must(t, os.WriteFile(filepath.Join(b, "d/ro/mine"), []byte("mine"), 0444))
		must(t, os.WriteFile(filepath.Join(b, "d/ro/new"), []byte("not cached"), 0640))
		must(t, os.Chown(filepath.Join(b, "d/ro/mine"), nobody, nobody))
		must(t, os.Chmod(filepath.Join(b, "d/ro"), 0555))
		must(t, os.Chown(filepath.Join(b, "d"), nobody, nobody))
		must(t, os.Chown(b, nobody, nobody))
		cmd := exec.Command(bin, "-test.run=^TestRekeyNotRoot$", "-test.v")
		cmd.Dir = d
		cmd.Env = append(os.Environ(), "TMPDIR="+d, "CFS_TEST_NOTROOT="+b)
		// It may mount, also where /dev/fuse is only for root.
		cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: nobody, Gid: nobody},
			AmbientCaps: []uintptr{unix.CAP_SYS_ADMIN, unix.CAP_DAC_OVERRIDE}}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if bytes.Contains(out, []byte("--- SKIP")) {
			t.Skipf("%s", out)
		}
		return
	}
	back := os.Getenv("CFS_TEST_NOTROOT")
	if back == "" {
		t.Skip("needs files of another user, which root makes")
	}
	e := newEnv(t, Config{})
	e.back = back
	cfg := Config{Backing: e.back, CacheDir: e.cache, BlockSize: 64 << 10, Logger: testLogger()}
	f, err := New(cfg)
	must(t, err)
	if srv, err := mountForTest(f, e.mnt); err != nil {
		t.Skipf("cannot mount: %v", err)
	} else {
		srv.Unmount()
	}
	f.Stop()
	e.mount()
	want := describe(t, e.mnt)
	same(t, "first mount", want, describe(t, e.back))
	must(t, os.Mkdir(e.m("d/nd"), 0500))
	must(t, os.Chmod(e.m("d/nd"), 0100))
	must(t, os.Chmod(e.m("d/ro/mine"), 0040))
	stat := func() string {
		var s []string
		for _, n := range []string{"", "d", "d/nd", "d/ro", "d/ro/mine", "d/ro/root", "d/ro/new"} {
			st := statOf(t, e.m(n))
			s = append(s, fmt.Sprintf("%s %o %d:%d", n, st.Mode, st.Uid, st.Gid))
		}
		return strings.Join(s, "\n")
	}
	want = stat()
	e.unmount()
	e.move(goCopy)
	e.mount()
	e.mountedAs(true, "scan")
	same(t, "after the move", stat(), want)
	e.sync()
	same(t, "after the flush", stat(), want)
}

func TestChangedNames(t *testing.T) {
	names := func(m map[string]bool) string {
		var s []string
		for n := range m {
			s = append(s, n)
		}
		sort.Strings(s)
		return strings.Join(s, " ")
	}
	j := &Journal{pending: []*Record{
		unlink("d/x", 1), rename("d/y", "d/z", 2), {Op: OpChmod, P: "d/c"}, mknod("d/sub/n", 3),
		rename("d", "e", 4), {Op: OpMkdir, P: "d"}, mknod("d/new", 5), rename("top", "e/in", 6),
	}}
	for dir, want := range map[string]string{"": "d e top", "e": "in x y z", "e/sub": "n", "d": "new", "other": ""} {
		if got := names(j.ChangedNames(dir)); got != want {
			t.Errorf("%q: %q, want %q", dir, got, want)
		}
	}
	for dir, want := range map[string]bool{"": true, "e": true, "e/sub": true, "e/sub/n": false, "d": true, "other": false} {
		if got := j.MakesBelow(dir); got != want {
			t.Errorf("below %q: %v", dir, got)
		}
	}
}

// A record gets a number that is not in journal.done: it would count as
// done after a crash.
func TestJournalNumbersNotReused(t *testing.T) {
	d := t.TempDir()
	j := openTestJournal(t, d)
	appendAll(t, j, mknod("a", 1), mknod("b", 2), mknod("c", 3))
	j.pending[1].state, j.pending[2].state = recRunning, recRunning
	must(t, j.Done(j.pending[1], nil, 0))
	must(t, j.Done(j.pending[2], nil, 0))
	must(t, j.Close())
	p := filepath.Join(d, "journal.done")
	done, err := os.ReadFile(p)
	must(t, err)
	// The journal is written anew without b and c. That journal.done is
	// empty then does not reach the disk before a power failure.
	reopen := func() {
		j = openTestJournal(t, d)
		must(t, os.WriteFile(p, done, 0600))
	}
	reopen()
	must(t, j.Close())
	reopen()
	appendAll(t, j, mknod("d", 4), mknod("e", 5))
	must(t, j.Close())
	reopen()
	defer j.Close()
	wantOps(t, j, "mknod a", "mknod d", "mknod e")
}

// By hand: CFS_TEST_REKEY_FILES=100000 go test -v -run TestRekeyTime
func TestRekeyTime(t *testing.T) {
	var n int
	if fmt.Sscan(os.Getenv("CFS_TEST_REKEY_FILES"), &n); n == 0 {
		t.Skip("CFS_TEST_REKEY_FILES is not set")
	}
	e := newEnv(t, Config{})
	for i := range n {
		p := e.b(fmt.Sprintf("d%d/f%d", i/1000, i))
		if i%1000 == 0 {
			must(t, os.MkdirAll(filepath.Dir(p), 0755))
		}
		must(t, os.WriteFile(p, []byte(p), 0644))
	}
	e.mount()
	for i := range n {
		_, err := os.ReadFile(e.m(fmt.Sprintf("d%d/f%d", i/1000, i)))
		must(t, err)
	}
	e.unmount()
	e.move(copyCmd("cp", "-a"))
	unix.Sync()
	os.WriteFile("/proc/sys/vm/drop_caches", []byte("3"), 0)
	t0 := time.Now()
	e.mount()
	t.Logf("%d files: mounted in %v", n, time.Since(t0))
	e.mountedAs(true, "scan")
	if c := e.fs.cachedBlocks.Load(); c != int64(n) {
		t.Fatalf("%d blocks cached", c)
	}
}

// An older version takes the ".d" files of a copy without hard links for
// deleted files and removes them. The changes are still in data/, and
// must not be replaced by what is in backing.
func TestRekeyLinksRemovedByOlderVersion(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("f"), []byte("old"), 0644))
	must(t, os.WriteFile(e.b("other"), []byte("not changed"), 0644))
	e.mount()
	e.readsAs("f", []byte("old"))
	must(t, e.fs.SetPaused(true))
	must(t, os.WriteFile(e.m("f"), []byte("changed"), 0644))
	must(t, os.WriteFile(e.m("new"), []byte("made here"), 0644))
	e.unmount()
	e.olderVersion()
	e.move(copyCmd("cp", "-r"))
	os.Remove(filepath.Join(e.cache, "clean")) // copied while mounted
	testHookNoRekey = true
	defer func() { testHookNoRekey = false }()
	e.mount() // still paused
	e.readsAs("other", []byte("not changed"))
	e.unmount()
	testHookNoRekey = false
	e.olderVersion()
	must(t, os.Remove(filepath.Join(e.cache, "paused")))
	e.mount()
	e.isHeld()
	e.readsAs("f", []byte("changed"))
	e.readsAs("new", []byte("made here"))
	e.ctl("resume")
	e.sync()
	for n, want := range map[string]string{"f": "changed", "new": "made here"} {
		if got, err := os.ReadFile(e.b(n)); err != nil || string(got) != want {
			t.Errorf("%s in backing: %q %v", n, got, err)
		}
	}
}

// In a copy without hard links the names of the cached files are found by
// their size, mtime and data.
func TestRekeyWithoutHardLinks(t *testing.T) {
	for _, how := range []copier{copyCmd("rsync", "-a"), copyCmd("rsync", "-aS"), copyCmd("cp", "-r", "--preserve=mode,ownership,timestamps")} {
		t.Run(how.name, func(t *testing.T) {
			e := newEnv(t, Config{NoStream: true, ExtentBlocks: 1})
			r := rand.New(rand.NewSource(1))
			when := time.Unix(1e9, 0)
			want := map[string][]byte{}
			for _, n := range []string{"alone", "like1", "like2", "like3", "same1", "same2", "part"} {
				want[n] = randBytes(r, 300<<10)
				if n == "same2" {
					want[n] = want["same1"]
				}
				must(t, os.WriteFile(e.b(n), want[n], 0644))
				if n != "alone" && n != "part" {
					must(t, os.Chtimes(e.b(n), when, when))
				}
			}
			e.mount()
			for n := range want {
				if n != "part" && n != "like3" { // like3 is not cached
					e.readsAs(n, want[n])
				}
			}
			f, err := os.Open(e.m("part"))
			must(t, err)
			_, err = f.ReadAt(make([]byte, 10), 200<<10)
			must(t, err)
			f.Close()
			e.unmount()
			e.move(how)
			e.mount()
			e.mountedAs(true, "scan")
			lru := e.ctl("lru")
			for _, n := range []string{"alone", "like1", "like2", "part"} {
				if !strings.Contains(lru, " "+n+"\n") {
					t.Errorf("%s is not cached:\n%s", n, lru)
				}
			}
			if strings.Contains(lru, " like3\n") || strings.Contains(lru, " ino ") {
				t.Error(lru)
			}
			for _, n := range []string{"alone", "like1", "like2"} {
				e.readsAs(n, want[n])
			}
			if n := e.fetched(); n != 0 {
				t.Errorf("%d bytes fetched", n)
			}
			e.checkFiles(want)
			if e.fs.hold.Load() != nil || e.exists("unplaced") {
				t.Error("held, or data without a name")
			}
		})
	}
}

// The names in rekey/commit need not be UTF-8.
func TestRekeyCommitNames(t *testing.T) {
	c := rekeyCommit{Keep: []fileName{fileName("a\xe6")}, Relink: []relink{{P: fileName("\xf8"), Ino: 1}}}
	b, err := json.Marshal(&c)
	must(t, err)
	var got rekeyCommit
	must(t, json.Unmarshal(b, &got))
	if string(got.Keep[0]) != "a\xe6" || string(got.Relink[0].P) != "\xf8" {
		t.Errorf("got %q %q", got.Keep, got.Relink[0].P)
	}
}
