// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// exact lists a tree with content and all times: nothing may touch it.
func exact(t *testing.T, root string) string {
	t.Helper()
	var out []string
	must(t, filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		must(t, err)
		st := statOf(t, p)
		s := fmt.Sprintf("%s %o %d %d %s %s", p, st.Mode, st.Nlink, st.Size, fmtNs(unix.TimespecToNsec(st.Mtim)), fmtNs(unix.TimespecToNsec(st.Ctim)))
		if d.Type().IsRegular() {
			b, err := os.ReadFile(p)
			must(t, err)
			s += fmt.Sprintf(" %x", hash(b))
		}
		out = append(out, s)
		return nil
	}))
	return strings.Join(out, "\n")
}

// isHeld waits until the changes are compared with backing, and checks
// that nothing gets them there, also not in later mounts. The messages
// must have each of say.
func (e *env) isHeld(say ...string) {
	t := e.t
	t.Helper()
	was := exact(t, e.back)
	n := e.fs.j.PendingCount()
	delay := e.cfg.FlushDelay
	defer func() { e.cfg.FlushDelay = delay }()
	e.cfg.FlushDelay = time.Millisecond
	for i := range 2 {
		if e.fs.cfg.Nearline {
			e.fs.extendAwake()
		}
		waitFor(t, func() bool { return e.fs.hold.Load() == nil || e.fs.hold.Load().decided() })
		if e.fs.hold.Load() == nil {
			t.Fatalf("mount %d: not held", i) // a sync might not end
		}
		for _, s := range []string{e.ctl("sync"), e.ctl("flush"), e.ctl("status")} {
			for _, x := range append(say, "nothing is written to backing: ", "resume") {
				if !strings.Contains(s, x) {
					t.Fatalf("mount %d: no %q in:\n%s", i, x, s)
				}
			}
		}
		if !strings.Contains(e.ctl("status"), "\nheld ") || !strings.Contains(e.ctl("status"), "flushing             false") {
			t.Fatal(e.ctl("status"))
		}
		if e.fs.cfg.Nearline {
			e.fs.touchBacking("test", "")
		}
		time.Sleep(50 * time.Millisecond)
		e.unmount()
		e.mount()
	}
	time.Sleep(700 * time.Millisecond) // the flusher looks every 500 ms
	if m := e.fs.j.PendingCount(); m != n || e.fs.flushedOps.Load() != 0 {
		t.Fatalf("%d records pending, were %d", m, n)
	}
	same(t, "backing", exact(t, e.back), was)
}

// flushesAlone waits until all is written to backing without any help.
func (e *env) flushesAlone() {
	t := e.t
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for e.fs.j.PendingCount() > 0 {
		if h := e.fs.hold.Load(); h.decided() || time.Now().After(deadline) {
			t.Fatalf("not written: %v\n%s", h, pendingOps(e.fs.j))
		}
		time.Sleep(10 * time.Millisecond)
	}
	if e.exists("hold") {
		t.Fatal("the hold is left")
	}
	if s := e.ctl("status"); strings.Contains(s, "\nheld ") || !strings.Contains(s, "flush_error          \"\"") {
		t.Fatal(s)
	}
}

// Kinds of changes that manyChanges does not have.
func (e *env) moreChanges() {
	t := e.t
	t.Helper()
	must(t, os.Mkdir(e.b("more"), 0755))
	for _, n := range []string{"l1", "l2", "l3"} {
		must(t, os.Symlink("to "+n, e.b("more/"+n)))
	}
	for _, n := range []string{"h1", "x", "o1", "o2", "o3", "e"} {
		must(t, os.WriteFile(e.b("more/"+n), []byte(n), 0644))
	}
	must(t, os.Link(e.b("more/h1"), e.b("more/h2")))
	must(t, unix.Setxattr(e.b("more/x"), "user.k", []byte("v"), 0))
	must(t, os.MkdirAll(e.b("more/tree/a/b"), 0755))
	must(t, os.WriteFile(e.b("more/tree/a/f"), []byte("f"), 0644))
	must(t, os.Mkdir(e.b("more/empty"), 0755))
	must(t, os.Mkdir(e.b("more/dir"), 0755))
}

func (e *env) doMoreChanges() {
	t := e.t
	t.Helper()
	must(t, os.Remove(e.m("more/l1")))
	must(t, os.Rename(e.m("more/l2"), e.m("more/l3")))
	must(t, os.Remove(e.m("more/h2")))
	must(t, unix.Removexattr(e.m("more/x"), "user.k"))
	must(t, unix.Mkfifo(e.m("more/fifo"), 0600))
	// Files replaced again and again, and one removed after that.
	for i := range 3 {
		must(t, os.WriteFile(e.m("more/t"), []byte(fmt.Sprint("version ", i)), 0644))
		must(t, os.Rename(e.m("more/t"), e.m("more/o1")))
	}
	must(t, os.Rename(e.m("more/o2"), e.m("more/o3")))
	must(t, os.Chtimes(e.m("more/o3"), time.Time{}, time.Unix(1e9, 0)))
	must(t, os.Remove(e.m("more/o3")))
	must(t, os.WriteFile(e.m("more/o3"), []byte("after it was removed"), 0644))
	must(t, os.WriteFile(e.m("more/e"), nil, 0644))
	must(t, os.Remove(e.m("more/e")))
	must(t, os.Rename(e.m("more/tree/a/f"), e.m("more/f")))
	must(t, os.RemoveAll(e.m("more/tree")))
	must(t, os.Mkdir(e.m("more/tree"), 0755))
	must(t, unix.Rename(e.m("more/dir"), e.m("more/empty")))
	must(t, os.Symlink("new", e.m("more/ln")))
	must(t, os.Chtimes(e.m("more"), time.Time{}, time.Unix(1e9, 0)))
}

// The plain case: the cache is unmounted, copied, and mounted. All kinds
// of changes go to backing by themselves.
func TestHoldPlainMove(t *testing.T) {
	for _, how := range []copier{goCopy, copyCmd("rsync", "-aHS")} {
		t.Run(how.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			e.moreChanges()
			e.manyChanges()
			e.doMoreChanges()
			want := describe(t, e.mnt)
			e.unmount()
			e.move(how)
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			e.mountedAs(true, "scan")
			e.flushesAlone()
			same(t, "backing", describe(t, e.back), want)
			same(t, "mount", describe(t, e.mnt), want)
		})
	}
}

// Also when the flusher was stopped in the middle, anywhere, maybe in
// the middle of a file.
func TestHoldPlainMoveWhileFlushing(t *testing.T) {
	for seed := range int64(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(seed))
			e := newEnv(t, Config{SlowFlush: true})
			must(t, os.WriteFile(e.b("big"), randBytes(r, 20<<20), 0644))
			e.moreChanges()
			e.manyChanges()
			must(t, os.WriteFile(e.m("big"), randBytes(r, 30<<20), 0644))
			must(t, os.WriteFile(e.m("big2"), randBytes(r, 30<<20), 0644))
			e.doMoreChanges()
			want := describe(t, e.mnt)
			n := e.fs.j.PendingCount()
			left := r.Intn(n)
			e.ctl("flush")
			for e.fs.j.PendingCount() > left {
				time.Sleep(time.Millisecond)
			}
			e.fs.Interrupt()
			e.unmount()
			e.move(goCopy)
			e.cfg = Config{FlushDelay: time.Millisecond}
			e.mount()
			t.Logf("%d of %d left", e.fs.j.PendingCount(), n)
			e.flushesAlone()
			same(t, "backing", describe(t, e.back), want)
		})
	}
}

// Backing has times in whole seconds and no birth times, as sshfs.
func TestHoldCoarseTimes(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("not root")
	}
	seconds := func(s string) string { return regexp.MustCompile(`(:\d\d)\.\d{9}`).ReplaceAllString(s, "$1") }
	for _, flushed := range []int{0, 15, 30} { // before the move
		t.Run(fmt.Sprint(flushed), func(t *testing.T) {
			e := newEnv(t, Config{SlowFlush: true})
			extMount(t, e.back, "-I", "128")
			t.Cleanup(e.unmount) // before the file system
			must(t, os.Remove(e.b("lost+found")))
			e.moreChanges()
			e.manyChanges()
			e.doMoreChanges()
			want := seconds(describe(t, e.mnt))
			if left := e.fs.j.PendingCount() - flushed; flushed > 0 {
				e.ctl("flush")
				for e.fs.j.PendingCount() > left {
					time.Sleep(time.Millisecond)
				}
			}
			e.fs.Interrupt()
			e.unmount()
			if st := statOf(t, e.b("edit")); st.Mtim.Nsec != 0 || st.Ctim.Nsec != 0 {
				t.Fatalf("%+v", st)
			}
			e.move(goCopy)
			e.cfg = Config{FlushDelay: time.Millisecond}
			e.mount()
			t.Logf("%d pending", e.fs.j.PendingCount())
			if id := e.identity(); id.Backing.Born != 0 {
				t.Fatalf("%+v", id)
			}
			e.flushesAlone()
			same(t, "backing", seconds(describe(t, e.back)), want)

			must(t, e.fs.SetPaused(true)) // or it may be written before the unmount
			must(t, os.WriteFile(e.m("edit"), []byte("local"), 0644))
			e.unmount()
			must(t, os.Remove(filepath.Join(e.cache, "paused")))
			e.move(goCopy)
			must(t, os.WriteFile(e.b("edit"), []byte("newer, longer"), 0644))
			e.mount()
			e.isHeld(whyChanged, `"edit"`)
		})
	}
}

// Random changes, moved again and again with some of them flushed: they
// always fit, and nothing is lost.
func TestHoldRandomOps(t *testing.T) {
	n := int64(6)
	if v := os.Getenv("CFS_TEST_SEEDS"); v != "" {
		fmt.Sscan(v, &n)
	}
	for seed := range n {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			t.Parallel()
			randomOps(t, seed, func(e *env, r *rand.Rand) {
				if left := e.fs.j.PendingCount(); left > 0 && r.Intn(4) > 0 {
					left = r.Intn(left)
					e.ctl("flush")
					for e.fs.j.PendingCount() > left {
						time.Sleep(100 * time.Microsecond)
					}
				}
				e.fs.Interrupt()
				e.unmount()
				e.move(goCopy)
				e.mount()
				for h := e.fs.hold.Load(); h != nil; h = e.fs.hold.Load() {
					if h.decided() {
						t.Fatalf("held: %v\n%s", h, pendingOps(e.fs.j))
					}
					time.Sleep(time.Millisecond)
				}
			})
		})
	}
}

// The upload of a file is stopped halfway.
func TestHoldPlainMoveInUpload(t *testing.T) {
	for _, made := range []bool{false, true} {
		t.Run(fmt.Sprintf("made here %v", made), func(t *testing.T) {
			e := newEnv(t, Config{})
			r := rand.New(rand.NewSource(1))
			if !made {
				must(t, os.WriteFile(e.b("f"), randBytes(r, 40<<20), 0644))
			}
			e.mount()
			want := randBytes(r, 60<<20)
			must(t, os.WriteFile(e.m("f"), want, 0644))
			e.ctl("flush")
			for e.fs.uploaded.Load() < 1<<20 {
				time.Sleep(100 * time.Microsecond)
			}
			e.fs.Interrupt()
			e.unmount()
			if n := statOf(t, e.b("f")).Size; n == 0 || n >= int64(len(want)) {
				t.Skipf("not stopped halfway: %d bytes", n)
			}
			e.move(goCopy)
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			e.flushesAlone()
			got, err := os.ReadFile(e.b("f"))
			must(t, err)
			if hash(got) != hash(want) {
				t.Fatal("backing differs")
			}
		})
	}
}

// staleCases: change is pending in the backup. The original goes on:
// first it writes that to backing, then it does later.
var staleCases = []struct {
	name          string
	change, later func(t *testing.T, m func(string) string)
	say           []string
}{
	{"edit, changed again", func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("first change"), 0644))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("second"), 0644))
	}, []string{whyChanged, `"f"`}},
	{"edit with the old time, changed with the old time", func(t *testing.T, m func(string) string) {
		st := statOf(t, m("f"))
		must(t, os.WriteFile(m("f"), []byte("our f"), 0644))
		must(t, os.Chtimes(m("f"), time.Time{}, time.Unix(st.Mtim.Unix())))
	}, func(t *testing.T, m func(string) string) {
		st := statOf(t, m("f"))
		must(t, os.WriteFile(m("f"), []byte("new f"), 0644))
		must(t, os.Chtimes(m("f"), time.Time{}, time.Unix(st.Mtim.Unix())))
	}, []string{whyChanged, `"f"`}},
	{"edit, removed", func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("first change"), 0644))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.Remove(m("f")))
	}, []string{whyGone, `"f"`}},
	{"unlink, new file", func(t *testing.T, m func(string) string) {
		must(t, os.Remove(m("f")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("a new file"), 0644))
	}, []string{whyChanged, `"f"`}},
	{"unlink, new link", func(t *testing.T, m func(string) string) {
		must(t, os.Remove(m("l")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.Symlink("another", m("l")))
	}, []string{whyChanged, `"l"`}},
	{"rename, renamed", func(t *testing.T, m func(string) string) {
		must(t, os.Rename(m("f"), m("new")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("a new file"), 0644))
		must(t, os.Rename(m("new"), m("newer")))
	}, []string{whyChanged, `"f"`}},
	{"replace, changed", func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("tmp"), []byte("first change"), 0644))
		must(t, os.Rename(m("tmp"), m("f")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("second"), 0644))
	}, []string{whyChanged, `"f"`}},
	{"create, changed", func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("new"), []byte("first"), 0644))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("new"), []byte("second one"), 0644))
	}, []string{whyExists, `"new"`}},
	{"create in a new directory, changed", func(t *testing.T, m func(string) string) {
		must(t, os.Mkdir(m("nd"), 0755))
		must(t, os.WriteFile(m("nd/new"), []byte("first"), 0644))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("nd/new"), []byte("second one"), 0644))
	}, []string{whyExists, `"nd/new"`}},
	{"link, another file", func(t *testing.T, m func(string) string) {
		must(t, os.Link(m("f"), m("new")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.Remove(m("new")))
		must(t, os.WriteFile(m("new"), []byte("another"), 0644))
	}, []string{whyExists, `"new"`}},
	{"rmdir, made again", func(t *testing.T, m func(string) string) {
		must(t, os.RemoveAll(m("d")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.Mkdir(m("d"), 0755))
		must(t, os.WriteFile(m("d/later"), nil, 0644))
	}, []string{"new files", `"d"`}},
	{"times, changed", func(t *testing.T, m func(string) string) {
		must(t, os.Chtimes(m("f"), time.Time{}, time.Unix(1e9, 0)))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("second"), 0644))
	}, []string{whyChanged, `"f"`}},
	{"create in a directory, removed", func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("d/new"), []byte("first"), 0644))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.RemoveAll(m("d")))
	}, []string{whyGone, `"d"`}},
	{"new symlink, changed", func(t *testing.T, m func(string) string) {
		must(t, os.Symlink("x", m("nl")))
	}, func(t *testing.T, m func(string) string) {
		must(t, os.Remove(m("nl")))
		must(t, os.Symlink("y", m("nl")))
	}, []string{whyExists, `"nl"`}},
}

// staleBackup makes the changes, copies the cache, and lets the original
// go on. It leaves the backup unmounted.
func (e *env) staleBackup(change, later func(t *testing.T, m func(string) string)) {
	t := e.t
	t.Helper()
	must(t, os.Mkdir(e.b("d"), 0755))
	for _, n := range []string{"f", "g", "d/x"} {
		must(t, os.WriteFile(e.b(n), []byte("old "+n), 0644))
	}
	must(t, os.Symlink("old", e.b("l")))
	e.others()
	e.mount()
	for i := range 3 {
		// With cached data they are kept when the cache is rekeyed.
		e.readsAs(fmt.Sprint("other", i+1), []byte("the same"))
	}
	readdirNames(t, e.m("d"))
	e.readsAs("f", []byte("old f"))
	change(t, e.m)
	e.unmount()
	orig := e.cache
	e.cache = orig + ".backup"
	copyCache(t, orig, e.cache)
	backup := e.cache
	e.cache = orig
	e.mount()
	e.sync()
	time.Sleep(10 * time.Millisecond)
	later(t, e.m)
	e.sync()
	e.unmount()
	e.cache = backup
}

// A backup of the cache is used, but backing is newer: nothing of it is
// overwritten, until the user says so.
func TestHoldStaleBackup(t *testing.T) {
	for _, c := range staleCases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			if c.name == "edit, removed" {
				e.mayFind = "R-NOREC" // the change stays in the cache
			}
			e.staleBackup(c.change, c.later)
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			e.isHeld(c.say...)
			if s := e.ctl("resume"); !strings.Contains(s, "written now") {
				t.Fatal(s)
			}
			if e.fs.hold.Load() != nil || e.exists("hold") {
				t.Fatal("still held")
			}
			if c.name == "create in a directory, removed" || c.name == "rmdir, made again" {
				return // cannot be done
			}
			waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
			if e.ctl("status"); strings.Contains(e.ctl("status"), "\nheld ") {
				t.Fatal(e.ctl("status"))
			}
		})
	}
}

// A backup whose changes the original has written since, in place, and
// nothing after that: they are known.
func TestHoldAppliedByOriginal(t *testing.T) {
	e := newEnv(t, Config{})
	want := ""
	e.staleBackup(func(t *testing.T, m func(string) string) {
		must(t, os.WriteFile(m("f"), []byte("changed"), 0644))
		must(t, os.Chtimes(m("g"), time.Time{}, time.Unix(1e9, 0)))
		must(t, os.RemoveAll(m("d")))
		must(t, os.Remove(m("l")))
		must(t, os.Mkdir(m("n"), 0755))
		must(t, os.WriteFile(m("n/new"), []byte("new"), 0644))
		must(t, os.WriteFile(m("n/empty"), nil, 0644))
		must(t, os.Symlink("x", m("n/link")))
		must(t, os.Link(m("n/new"), m("n/new2")))
		must(t, os.Link(m("f"), m("f2")))
		must(t, unix.Mkfifo(m("fifo"), 0600))
		want = describe(t, e.mnt)
	}, func(*testing.T, func(string) string) {})
	same(t, "backing", describe(t, e.back), want)
	e.cfg.FlushDelay = time.Millisecond
	e.mount()
	e.mountedAs(true, "scan")
	e.flushesAlone()
	same(t, "backing", describe(t, e.back), want)
}

// The user's own pause and the hold do not mix.
func TestHoldAndPause(t *testing.T) {
	e := newEnv(t, Config{})
	c := staleCases[0]
	e.staleBackup(func(t *testing.T, m func(string) string) {
		c.change(t, m)
		e.ctl("pause")
	}, c.later)
	e.cfg.FlushDelay = time.Millisecond
	e.mount()
	e.isHeld(whyChanged)
	status := func(paused, held bool) {
		t.Helper()
		s := e.ctl("status")
		if strings.Contains(s, "paused               true") != paused || strings.Contains(s, "\nheld ") != held ||
			e.exists("paused") != paused || e.exists("hold") != held {
			t.Fatalf("want paused %v, held %v:\n%s", paused, held, s)
		}
	}
	status(true, true)
	// It ends the pause, and tells of the hold.
	if s := e.ctl("resume"); !strings.Contains(s, whyChanged) || !strings.Contains(s, "resume") {
		t.Fatal(s)
	}
	status(false, true)
	e.isHeld(whyChanged)
	e.ctl("pause")
	status(true, true)
	must(t, e.fs.SetPaused(false)) // --resume
	status(false, true)
	e.unmount()
	e.mount()
	status(false, true)
	if s := e.ctl("resume"); !strings.Contains(s, "written now") {
		t.Fatal(s)
	}
	status(false, false)
	waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
	if b, _ := os.ReadFile(e.b("f")); string(b) != "first change" {
		t.Fatalf("%q", b)
	}

	// Changes that fit are not written while paused.
	e.ctl("pause")
	must(t, os.WriteFile(e.m("g"), []byte("new g"), 0644))
	e.unmount()
	e.move(goCopy)
	e.mount()
	waitFor(t, func() bool { return e.fs.hold.Load() == nil })
	time.Sleep(700 * time.Millisecond)
	status(true, false)
	if e.fs.j.PendingCount() == 0 {
		t.Fatal("written while paused")
	}
	e.sync()
}

// A journal of an older version does not tell what a removed file looked
// like.
func TestHoldOldJournal(t *testing.T) {
	strip := regexp.MustCompile(`,"(rs|rm|mt|n)":("[^"]*"|\d+)`)
	for _, c := range []struct {
		name   string
		change func(t *testing.T, m func(string) string)
		held   bool
	}{
		{"unlink", func(t *testing.T, m func(string) string) { must(t, os.Remove(m("f"))) }, true},
		{"unlink symlink", func(t *testing.T, m func(string) string) { must(t, os.Remove(m("l"))) }, true},
		{"replace", func(t *testing.T, m func(string) string) {
			must(t, os.WriteFile(m("t"), []byte("new"), 0644))
			must(t, os.Rename(m("t"), m("f")))
		}, true},
		{"others", func(t *testing.T, m func(string) string) {
			must(t, os.WriteFile(m("f"), []byte("changed"), 0644))
			must(t, os.WriteFile(m("new"), []byte("new"), 0644))
			must(t, os.Rename(m("f"), m("moved")))
			must(t, os.Chmod(m("g"), 0600))
		}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("f"), []byte("old"), 0644))
			must(t, os.WriteFile(e.b("g"), []byte("old"), 0644))
			must(t, os.Symlink("old", e.b("l")))
			e.mount()
			c.change(t, e.m)
			want := describe(t, e.mnt)
			e.unmount()
			e.move(goCopy)
			e.setJournal(strip.ReplaceAllString(e.journal(), ""))
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			if c.held {
				e.isHeld(whyUnknown)
				e.ctl("resume")
				e.sync()
			} else {
				e.flushesAlone()
			}
			same(t, "backing", describe(t, e.back), want)
		})
	}
}

// Backing was restored to a new directory. Its files have the old size
// and mtime, but a new ctime.
func TestHoldRestoredBacking(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for _, newer := range []bool{false, true} {
			t.Run(fmt.Sprintf("moved %v, newer %v", moved, newer), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, Config{})
				e.moreChanges()
				e.manyChanges()
				e.doMoreChanges()
				want := describe(t, e.mnt)
				e.unmount()
				e.restoreBacking()
				if newer {
					must(t, os.WriteFile(e.b("edit"), []byte("newer"), 0644))
				}
				if moved {
					e.move(goCopy)
				}
				e.cfg.FlushDelay = time.Millisecond
				e.mount()
				if (e.fs.moved != "") != moved {
					t.Fatalf("moved: %q", e.fs.moved)
				}
				if newer {
					e.isHeld("1 pending changes", whyChanged, `"edit"`)
					return
				}
				e.flushesAlone()
				same(t, "backing", describe(t, e.back), want)
			})
		}
	}
}

// Backing is not mounted: there is an empty directory, where new files
// would fit.
func TestHoldBackingNotMounted(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved %v", moved), func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("f"), []byte("f"), 0644))
			e.mount()
			must(t, os.WriteFile(e.m("new"), []byte("new"), 0644))
			e.unmount()
			must(t, os.Rename(e.back, e.back+".disk"))
			must(t, os.Mkdir(e.back, 0755))
			if moved {
				e.move(goCopy)
			}
			e.cfg.FlushDelay = time.Millisecond
			e.wrongBacking("mounted?")
			e.cfg.Force = true
			e.mount()
			e.isHeld("is it mounted?")
			e.unmount()
			e.cfg.Force = false
			must(t, os.Remove(e.back))
			must(t, os.Rename(e.back+".disk", e.back))
			e.mount()
			e.flushesAlone()
			if b, _ := os.ReadFile(e.b("new")); string(b) != "new" {
				t.Fatalf("%q", b)
			}
		})
	}
}

// With --offline nothing is compared with backing, so nothing that was
// pending when the cache was moved is written. A later mount without it
// does that.
func TestHoldOffline(t *testing.T) {
	for _, stale := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale %v", stale), func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("f"), []byte("old"), 0644))
			e.mount()
			must(t, os.WriteFile(e.m("f"), []byte("changed"), 0644))
			e.unmount()
			e.move(goCopy)
			if stale {
				must(t, os.WriteFile(e.b("f"), []byte("newer"), 0644))
			}
			e.cfg.Offline = true
			e.mount()
			e.isHeld("--offline")
			e.unmount()
			e.cfg.Offline = false
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			if stale {
				e.isHeld(whyChanged, `"f"`)
				return
			}
			e.flushesAlone()
			if b, _ := os.ReadFile(e.b("f")); string(b) != "changed" {
				t.Fatalf("%q", b)
			}
		})
	}
	t.Run("resume", func(t *testing.T) {
		e := newEnv(t, Config{Offline: true})
		e.mount()
		must(t, os.WriteFile(e.m("new"), []byte("new"), 0644))
		e.unmount()
		e.move(goCopy)
		e.mount()
		e.isHeld("--offline")
		e.ctl("resume")
		e.sync()
		if b, _ := os.ReadFile(e.b("new")); string(b) != "new" {
			t.Fatalf("%q", b)
		}
	})
}

// With --nearline a move does not wake the disks. The changes are
// compared when something else, or a sync, touches backing.
func TestHoldNearline(t *testing.T) {
	for _, stale := range []bool{false, true} {
		for _, by := range []string{"sync", "flush", "touch"} {
			t.Run(fmt.Sprintf("stale %v, %s", stale, by), func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, Config{})
				must(t, os.WriteFile(e.b("f"), []byte("old"), 0644))
				must(t, os.WriteFile(e.b("cold"), []byte("cold"), 0644))
				e.mount()
				must(t, os.WriteFile(e.m("f"), []byte("changed"), 0644))
				e.unmount()
				e.move(goCopy)
				e.cfg.Nearline, e.cfg.NearlineAwake = true, nlAwake
				if stale {
					must(t, os.WriteFile(e.b("f"), []byte("newer"), 0644))
				}
				e.mount()
				time.Sleep(700 * time.Millisecond)
				if h := e.fs.hold.Load(); h == nil || h.decided() || e.fs.nearlineWakes.Load() != 0 {
					t.Fatalf("compared while asleep: %v", h)
				}
				if s := e.ctl("status"); !strings.Contains(s, "\nheld ") {
					t.Fatal(s)
				}
				if by == "touch" {
					e.readsAs("cold", []byte("cold"))
				} else if s := e.ctl(by); strings.HasPrefix(s, "error") != (stale && by == "sync") {
					t.Fatal(s)
				}
				if stale {
					e.isHeld(whyChanged, `"f"`)
					return
				}
				e.flushesAlone()
				if b, _ := os.ReadFile(e.b("f")); string(b) != "changed" {
					t.Fatalf("%q", b)
				}
			})
		}
	}
}

// Backing cannot be asked: held, but tried again.
func TestHoldBackingError(t *testing.T) {
	e := newEnv(t, Config{})
	e.mount()
	must(t, os.WriteFile(e.m("new"), []byte("new"), 0644))
	e.unmount()
	e.move(goCopy)
	backingLstat = func(string, *unix.Stat_t) error { return unix.EIO }
	defer func() { backingLstat = unix.Lstat }()
	defer e.unmount()
	e.cfg.FlushDelay = time.Millisecond
	e.mount()
	e.isHeld("cannot be compared", "input/output error")
	e.unmount()
	backingLstat = unix.Lstat
	e.mount()
	e.flushesAlone()
}

// Many changes and a slow backing: compared in parallel, and the mount
// answers meanwhile. An unmount does not wait for it.
func TestHoldSlowBacking(t *testing.T) {
	const files = 2000
	e := newEnv(t, Config{})
	e.mount()
	for i := range files {
		must(t, os.WriteFile(e.m(fmt.Sprint(i)), nil, 0644))
	}
	e.unmount()
	e.move(goCopy)
	var calls atomic.Int64
	backingLstat = func(p string, st *unix.Stat_t) error {
		calls.Add(1)
		time.Sleep(20 * time.Millisecond)
		return unix.Lstat(p, st)
	}
	defer func() { backingLstat = unix.Lstat }()
	defer e.unmount()
	t0 := time.Now()
	e.mount()
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("mounted in %v", d)
	}
	waitFor(t, func() bool { return calls.Load() > 100 })
	if s := e.ctl("status"); !strings.Contains(s, "compared with it first") {
		t.Fatal(s)
	}
	t0 = time.Now()
	e.unmount()
	if d := time.Since(t0); d > 2*time.Second || calls.Load() >= files {
		t.Fatalf("unmounted in %v after %d calls", d, calls.Load())
	}
	e.mount()
	calls.Store(0)
	t0 = time.Now()
	waitFor(t, func() bool { return e.fs.hold.Load() == nil })
	if d := time.Since(t0); d > files*20*time.Millisecond/16 {
		t.Fatalf("compared in %v", d)
	}
}

// A hold goes with the cache when it is moved again, and also what the
// first copy lacked.
func TestHoldMovedAgain(t *testing.T) {
	e := newEnv(t, Config{})
	e.staleBackup(staleCases[0].change, staleCases[0].later)
	must(t, e.mustNew().holdPending(false, 3, "lost"))
	e.cfg.FlushDelay = time.Millisecond
	e.mount()
	e.isHeld(whyChanged, "changes of 3 files", `"lost"`)
	e.unmount()
	e.move(goCopy)
	// Now the file is as the changes expect it, but they may have been
	// made after someone looked at it.
	e.mount()
	e.isHeld(whyChanged, "changes of 3 files", `"lost"`)
	// The last pending change goes: nothing is left to hold.
	must(t, os.Remove(e.m("f")))
	must(t, os.Remove(e.m("g")))
	e.unmount()
	e.setJournal("")
	e.mount()
	if e.fs.hold.Load() != nil || e.exists("hold") {
		t.Fatal("held without pending changes")
	}
}

// mustNew returns an FS that only knows where the cache is.
func (e *env) mustNew() *FS {
	return &FS{cfg: Config{CacheDir: e.cache}, metaDir: filepath.Join(e.cache, "meta")}
}

// A file that was found changed, before its pending changes were compared
// with backing, gets a new snapshot. The changes must not fit that.
func TestHoldChangedWhileHeld(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("f"), []byte("old"), 0644))
	e.others()
	e.mount()
	readdirNames(t, e.m(""))
	e.readsAs("f", []byte("old"))
	must(t, os.Chmod(e.m("f"), 0600))
	e.unmount()
	e.move(goCopy)
	must(t, os.WriteFile(e.b("f"), []byte("newer"), 0644))
	backingLstat = func(string, *unix.Stat_t) error { return unix.EIO }
	defer func() { backingLstat = unix.Lstat }()
	defer e.unmount()
	e.mount()
	waitFor(t, func() bool { return e.fs.hold.Load().decided() })
	e.readsAs("f", []byte("newer"))
	e.unmount()
	backingLstat = unix.Lstat
	e.mount()
	e.isHeld(whyChanged, `"f"`)
}

// fitsModel checks that the pending records of j fit back, a model of
// backing, as the check of held changes sees them.
func fitsModel(t *testing.T, j *Journal, back simFS) {
	t.Helper()
	tree := newNSTree()
	look := func(r *Record, n *nsNode, gone bool) *simObj {
		if n == nil || !n.old || n == tree.root {
			return nil
		}
		o := back[n.back]
		if o == nil && !gone {
			t.Fatalf("%s %s %s: nothing is at %s\npending: %s\nbacking: %s", r.Op, r.P, r.P2, n.back, pendingOps(j), back)
		}
		return o
	}
	for _, r := range pendingCopy(j) {
		s := tree.step(r)
		if s.lost || s.taken != "" && back[s.taken] != nil {
			t.Fatalf("%s %s %s: lost %v, takes %q\npending: %s\nbacking: %s", r.Op, r.P, r.P2, s.lost, s.taken, pendingOps(j), back)
		}
		victim := s.over
		switch r.Op {
		case OpUnlink, OpRmdir:
			victim = s.obj
		case OpRename:
			if r.Flags&renameExchange != 0 {
				victim = nil
			}
		}
		if victim != s.obj {
			look(r, s.obj, false)
		}
		if victim != s.over {
			look(r, s.over, false)
		}
		// What is replaced or removed may never have got to backing: the
		// records that made it are cancelled.
		o := look(r, victim, true)
		if o == nil {
			continue
		}
		var want Record
		noteModelVictim(&want, o)
		if r.RSize != want.RSize || r.RMtime != want.RMtime || r.Mtime != want.Mtime || r.Name != want.Name {
			t.Fatalf("%s %s %s: removes %+v, but backing has %+v\npending: %s", r.Op, r.P, r.P2, *r, *o, pendingOps(j))
		}
	}
}

// noteModelVictim is noteVictim in the model.
func noteModelVictim(r *Record, o *simObj) {
	switch {
	case o == nil:
	case o.kind == 'f':
		r.RSize, r.RMtime, r.Mtime = int64(o.ino), 1000+int64(o.ino), 2000+int64(o.ino)
	case o.kind == 'l':
		r.Name = "t"
	}
}

// Compaction keeps what a removal says about the file it removes, and
// records that are compacted and partly flushed are still about what is
// in backing.
func TestHoldCompactedJournal(t *testing.T) {
	init := simFS{"x": {kind: 'd', ino: 1}, "y": {kind: 'd', ino: 2}, "x/a": {kind: 'f', ino: 3}, "y/b": {kind: 'f', ino: 4}, "c": {kind: 'f', ino: 5}}
	all := func(*Record) bool { return true }
	checked := 0
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		dir := t.TempDir()
		j := openTestJournal(t, dir)
		cache, back := init.clone(), init.clone()
		for _, rec := range cloneRecords(randomJournal(r, init, 100)) {
			victim, same := (*simObj)(nil), false
			switch {
			case rec.Op == OpUnlink:
				victim = cache[rec.P]
			case rec.Op == OpRename && rec.Flags&renameExchange == 0:
				victim = cache[rec.P2]
				same = victim == cache[rec.P]
			}
			must(t, cache.apply(rec))
			if same {
				continue // not in the journal
			}
			noteModelVictim(rec, victim)
			must(t, j.Append(rec))
			for r.Intn(3) == 0 && seed%2 == 0 {
				if x := j.Next(64, all); x != nil {
					must(t, back.apply(x))
					must(t, j.Done(x, nil, 0))
				}
			}
			if r.Intn(20) == 0 {
				must(t, j.Close())
				j = openTestJournal(t, dir)
				fitsModel(t, j, back)
				checked += j.PendingCount()
			}
		}
		must(t, j.Close())
	}
	t.Logf("%d records checked", checked)
}

// A file with pending changes loses another name. That gives it a new
// ctime in backing.
func TestHoldOtherNameGone(t *testing.T) {
	for _, how := range []string{"unlink", "replace"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("a"), []byte("a"), 0644))
			must(t, os.Link(e.b("a"), e.b("b")))
			must(t, os.WriteFile(e.b("c"), []byte("c"), 0644))
			e.mount()
			e.readsAs("b", []byte("a"))
			e.readsAs("a", []byte("a"))
			if how == "unlink" {
				must(t, os.Remove(e.m("b")))
			} else {
				must(t, os.Rename(e.m("c"), e.m("b")))
			}
			n := e.fs.j.LastSeq()
			must(t, os.WriteFile(e.m("a"), []byte("changed"), 0644))
			want := describe(t, e.mnt)
			e.fs.flushUntil.Store(n)
			waitFor(t, func() bool { return e.fs.j.PendingCount() == 1 })
			e.unmount()
			e.move(goCopy)
			e.cfg.FlushDelay = time.Millisecond
			e.mount()
			if e.fs.j.PendingCount() != 1 {
				t.Fatal(pendingOps(e.fs.j))
			}
			e.flushesAlone()
			same(t, "backing", describe(t, e.back), want)
		})
	}
}

// rename(2) does nothing with two names of one file.
func TestHoldRenameToSameFile(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("a"), []byte("a"), 0644))
	must(t, os.Link(e.b("a"), e.b("b")))
	e.mount()
	must(t, unix.Rename(e.m("a"), e.m("b")))
	must(t, os.WriteFile(e.m("a"), []byte("changed"), 0644))
	want := describe(t, e.mnt)
	e.unmount()
	e.move(goCopy)
	e.cfg.FlushDelay = time.Millisecond
	e.mount()
	e.flushesAlone()
	same(t, "backing", describe(t, e.back), want)
}

// A held file that was changed in backing is written as a whole at
// resume, not as a mix of both versions.
func TestHoldResumeWritesWholeFile(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, now := range [][]byte{[]byte("short"), randBytes(r, 200<<10), randBytes(r, 900<<10)} {
		t.Run(fmt.Sprint(len(now)), func(t *testing.T) {
			e := newEnv(t, Config{})
			want := randBytes(r, 500<<10)
			must(t, os.WriteFile(e.b("f"), want, 0644))
			e.mount()
			e.readsAs("f", want)
			f, err := os.OpenFile(e.m("f"), os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteAt([]byte("ours"), 100<<10)
			must(t, err)
			must(t, f.Close())
			copy(want[100<<10:], "ours")
			e.unmount()
			e.move(goCopy)
			must(t, os.WriteFile(e.b("f"), now, 0644))
			e.mount()
			e.isHeld(whyChanged)
			e.ctl("resume")
			e.sync()
			got, err := os.ReadFile(e.b("f"))
			must(t, err)
			if !bytes.Equal(got, want) {
				t.Fatalf("backing has a mix: %d bytes, want %d", len(got), len(want))
			}
			e.readsAs("f", want)
			if n := e.fs.dirtyBlocks.Load(); n != 0 {
				t.Fatalf("%d dirty blocks left", n)
			}
		})
	}
}
