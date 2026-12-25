// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// daemon is a running cachefs.
type daemon struct {
	t   *testing.T
	cmd *exec.Cmd
	mnt string
	log bytes.Buffer
	eof chan struct{}
}

func start(t *testing.T, bin, back, cache, mnt string, opts ...string) *daemon {
	t.Helper()
	d := &daemon{t: t, mnt: mnt, eof: make(chan struct{})}
	d.cmd = exec.Command(bin, append(opts, back, cache, mnt)...)
	stderr, err := d.cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := d.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ready := make(chan bool, 1)
	go func() {
		defer close(d.eof)
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
			fmt.Fprintln(&d.log, sc.Text())
			if strings.HasSuffix(sc.Text(), ": ready") {
				ready <- true
			}
		}
		ready <- false
	}()
	select {
	case ok := <-ready:
		if ok {
			return d
		}
	case <-time.After(time.Minute):
	}
	d.kill()
	t.Fatalf("not ready:\n%s", d.log.String())
	return nil
}

// kill is kill -9 and a lazy unmount.
func (d *daemon) kill() {
	d.cmd.Process.Kill()
	<-d.eof
	d.cmd.Wait()
	if syscall.Unmount(d.mnt, syscall.MNT_DETACH) != nil {
		exec.Command("fusermount3", "-uz", d.mnt).Run()
	}
}

func (d *daemon) stop() {
	d.t.Helper()
	d.cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-d.eof:
		d.cmd.Wait()
	case <-time.After(30 * time.Second):
		d.t.Error("does not stop")
		d.kill()
	}
}

// sync writes all changes to backing.
func (d *daemon) sync() {
	d.t.Helper()
	got := make(chan string, 1)
	go func() {
		name := filepath.Join(d.mnt, ".cachefs/sync")
		if err := os.Chtimes(name, time.Now(), time.Now()); err != nil {
			b, _ := os.ReadFile(name)
			got <- fmt.Sprintf("%v: %s", err, b)
			return
		}
		got <- "ok"
	}()
	select {
	case s := <-got:
		if strings.HasPrefix(s, "ok") {
			return
		}
		d.kill()
		d.t.Fatalf("sync: %s\n%s", s, d.log.String())
	case <-time.After(30 * time.Second):
		d.kill()
		d.t.Fatalf("sync hangs\n%s", d.log.String())
	}
}

// checkCache checks that fsck finds no error in the unmounted cache.
func checkCache(t *testing.T, cache string) {
	t.Helper()
	var out, stderr bytes.Buffer
	if code := fsckMain([]string{"--read-data", cache}, &out, &stderr); code != 0 {
		t.Errorf("fsck: exit code %d\n%s%s", code, out.String(), stderr.String())
	} else if testing.Verbose() {
		t.Logf("fsck:\n%s", out.String())
	}
}

func writeAt(t *testing.T, name string, off int64, b []byte) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt(b, off); err != nil {
		t.Fatal(err)
	}
}

// What was written just before kill -9 gets to backing after the next
// mount, though the meta files were not written yet.
func TestKillAfterWrite(t *testing.T) {
	const bs = 4096
	fill := func(c string, n int) []byte { return bytes.Repeat([]byte(c), n) }
	for _, c := range []struct {
		name   string
		old    []byte // nil: a new file
		cached bool   // read before
		wait   bool   // until the meta file is written
		off    int64
		data   []byte
	}{
		{name: "new", data: fill("n", 2*bs)},
		{name: "cached", old: fill("o", 3*bs), cached: true, off: bs, data: fill("n", bs)},
		{name: "cached, later", old: fill("o", 3*bs), cached: true, wait: true, off: bs, data: fill("n", bs)},
		{name: "not cached", old: fill("o", 3*bs), off: bs, data: fill("n", bs)},
		{name: "part of a block", old: fill("o", 3*bs), off: bs + 10, data: fill("n", 100)},
		{name: "append", old: fill("o", 3*bs+10), off: 3*bs + 10, data: fill("n", 2*bs)},
		{name: "far behind the end", old: fill("o", bs+10), off: 20*bs + 7, data: fill("n", 10)},
		{name: "zeros", old: fill("o", 3*bs), off: bs, data: make([]byte, bs)},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, bin, back, cache, mnt := setup(t)
			want := append([]byte(nil), c.old...)
			if n := c.off + int64(len(c.data)); int64(len(want)) < n {
				want = append(want, make([]byte, n-int64(len(want)))...)
			}
			copy(want[c.off:], c.data)
			if c.old != nil {
				if err := os.WriteFile(filepath.Join(back, "x"), c.old, 0o644); err != nil {
					t.Fatal(err)
				}
			}
			opts := []string{"--block-size=4K", "--flush-delay=1h", "--read-ahead=0"}
			d := start(t, bin, back, cache, mnt, opts...)
			if c.cached {
				os.ReadFile(filepath.Join(mnt, "x"))
			}
			if c.wait {
				time.Sleep(3 * time.Second)
			}
			writeAt(t, filepath.Join(mnt, "x"), c.off, c.data)
			d.kill()
			checkCache(t, cache)
			d = start(t, bin, back, cache, mnt, opts...)
			if b, _ := os.ReadFile(filepath.Join(mnt, "x")); !bytes.Equal(b, want) {
				t.Error("the mount does not show what was written")
			}
			d.sync()
			d.stop()
			if b, _ := os.ReadFile(filepath.Join(back, "x")); !bytes.Equal(b, want) {
				t.Errorf("backing is not what was written\n%s", d.log.String())
			}
		})
	}
}

// A file with two names is written by one, and that is removed: the change
// is still there after kill -9.
func TestKillAfterUnlinkOfLink(t *testing.T) {
	for _, cached := range []bool{false, true} {
		_, bin, back, cache, mnt := setup(t)
		if err := os.WriteFile(filepath.Join(back, "x"), []byte("old data"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(back, "x"), filepath.Join(back, "y")); err != nil {
			t.Fatal(err)
		}
		opts := []string{"--block-size=4K", "--flush-delay=1h", "--read-ahead=0"}
		d := start(t, bin, back, cache, mnt, opts...)
		// The record has the name that was looked up last.
		for _, n := range []string{"y", "x"} {
			if _, err := os.Stat(filepath.Join(mnt, n)); err != nil {
				t.Fatal(err)
			}
		}
		if cached {
			os.ReadFile(filepath.Join(mnt, "x"))
			time.Sleep(3 * time.Second) // until the meta file is written
		}
		writeAt(t, filepath.Join(mnt, "x"), 0, []byte("NEW"))
		if err := os.Remove(filepath.Join(mnt, "x")); err != nil {
			t.Fatal(err)
		}
		d.kill()
		checkCache(t, cache)
		d = start(t, bin, back, cache, mnt, opts...)
		if b, err := os.ReadFile(filepath.Join(mnt, "y")); string(b) != "NEW data" {
			t.Errorf("cached %v: the mount shows %q %v", cached, b, err)
		}
		d.sync()
		d.stop()
		checkCache(t, cache)
		if b, err := os.ReadFile(filepath.Join(back, "y")); string(b) != "NEW data" {
			t.Errorf("cached %v: backing has %q %v\n%s", cached, b, err, d.log.String())
		}
	}
}

// Random changes, and kill -9 at random times: nothing is called damaged,
// nothing that a system call reported as done is lost, and backing gets
// all of it.
// CFS_TEST_SEEDS sets how many runs are done.
func TestKillRandom(t *testing.T) {
	seeds, _ := strconv.Atoi(os.Getenv("CFS_TEST_SEEDS"))
	for seed := range int64(max(seeds, 3)) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			killRandom(t, seed)
		})
	}
}

func killRandom(t *testing.T, seed int64) {
	_, bin, back, cache, mnt := setup(t)
	r := rand.New(rand.NewSource(seed))
	want := map[string][]byte{}
	for i := range 12 {
		b := make([]byte, r.Intn(60000))
		r.Read(b)
		name := fmt.Sprintf("f%d", i)
		if i == 0 && seed%2 == 0 {
			// Its meta file does not fit in one page.
			b = make([]byte, 1100*4096+r.Intn(9000))
			r.Read(b)
		}
		os.WriteFile(filepath.Join(back, name), b, 0o644)
		want[name] = b
	}
	did := map[string][]string{} // for the message
	note := func(name, f string, a ...any) { did[name] = append(did[name], fmt.Sprintf(f, a...)) }
	opts := []string{"--block-size=4K", "--flush-delay=300ms", "--read-ahead=0"}
	if seed%3 == 0 {
		opts = append(opts, "--cache-size=300K") // blocks are evicted
	}
	for round := range 12 {
		for name := range want {
			note(name, "mount %d", round)
		}
		d := start(t, bin, back, cache, mnt, opts...)
		for name, b := range want {
			if got, err := os.ReadFile(filepath.Join(mnt, name)); err != nil || !bytes.Equal(got, b) {
				first, n := diff(got, b)
				t.Logf("differs at %d, %d bytes; sizes %d, want %d; changes: %q", first, n, len(got), len(b), did[name])
				d.kill()
				t.Fatalf("round %d: %s is wrong (%v)\n%s", round, name, err, d.log.String())
			}
			if r.Intn(2) == 0 {
				break
			}
		}
		for end := time.Now().Add(time.Duration(r.Intn(1500)) * time.Millisecond); time.Now().Before(end); {
			name := fmt.Sprintf("f%d", r.Intn(16))
			p := filepath.Join(mnt, name)
			switch b, have := want[name]; {
			case r.Intn(8) == 0 && have:
				if err := os.Remove(p); err != nil {
					t.Fatal(err)
				}
				delete(want, name)
				did[name] = []string{"removed"}
			case r.Intn(8) == 0 && have:
				to := fmt.Sprintf("f%d", r.Intn(16))
				if err := os.Rename(p, filepath.Join(mnt, to)); err != nil {
					t.Fatal(err)
				}
				delete(want, name)
				want[to] = b
				did[to] = append(did[name], name+" -> "+to)
			case r.Intn(8) == 0 && have:
				n := r.Intn(len(b) + 5000)
				if err := os.Truncate(p, int64(n)); err != nil {
					t.Fatal(err)
				}
				note(name, "truncate %d", n)
				want[name] = append(append([]byte(nil), b...), make([]byte, 5000)...)[:n]
			default:
				data := make([]byte, 1+r.Intn(9000))
				r.Read(data)
				off := r.Intn(len(b) + 1)
				writeAt(t, p, int64(off), data)
				note(name, "write %d at %d of %d", len(data), off, len(b))
				n := append([]byte(nil), b...)
				if len(n) < off+len(data) {
					n = append(n, make([]byte, off+len(data)-len(n))...)
				}
				copy(n[off:], data)
				want[name] = n
				if r.Intn(10) == 0 {
					fsync(t, p)
				}
			}
			time.Sleep(time.Duration(r.Intn(30)) * time.Millisecond)
		}
		d.kill()
		if s := d.log.String(); healthy(s) != "" || strings.Contains(s, "nothing is written") {
			t.Fatalf("round %d: %s\n%s", round, healthy(s), s)
		}
		checkCache(t, cache)
		if r.Intn(2) == 0 {
			// The next mount does what is needed.
			var out bytes.Buffer
			if code := fsckMain([]string{"--repair", "--read-data", cache}, &out, &out); code != 0 || !strings.Contains(out.String(), "Nothing to repair.") {
				t.Errorf("fsck --repair: exit code %d\n%s", code, out.String())
			}
		}
		if round%4 == 3 {
			// After a clean unmount nothing that the crash left counts.
			d = start(t, bin, back, cache, mnt, opts...)
			d.stop()
			if s := healthy(d.log.String()); s != "" {
				t.Error(s)
			}
			checkCache(t, cache)
		}
	}
	d := start(t, bin, back, cache, mnt, opts...)
	d.sync()
	d.stop()
	if s := d.log.String(); healthy(s) != "" {
		t.Error(s)
	}
	checkCache(t, cache)
	// Once more, to compare all that is cached with its checksum.
	d = start(t, bin, back, cache, mnt, opts...)
	for name, b := range want {
		if got, err := os.ReadFile(filepath.Join(mnt, name)); err != nil || !bytes.Equal(got, b) {
			t.Errorf("%s is wrong after a clean unmount: %v", name, err)
		}
	}
	d.stop()
	if s := d.log.String(); healthy(s) != "" {
		t.Error(s)
	}
	checkCache(t, cache)
	ents, _ := os.ReadDir(back)
	got := map[string]bool{}
	for _, e := range ents {
		got[e.Name()] = true
	}
	delete(got, "f") // made by setup
	if len(got) != len(want) {
		t.Errorf("backing has %d files, want %d", len(got), len(want))
	}
	for name, b := range want {
		if g, err := os.ReadFile(filepath.Join(back, name)); err != nil || !bytes.Equal(g, b) {
			first, n := diff(g, b)
			t.Errorf("%s in backing is wrong (%v): differs at %d, %d bytes; sizes %d, want %d; changes: %q", name, err, first, n, len(g), len(b), did[name])
		}
	}
}

// healthy returns what in the log s says that the cache is damaged, or that
// something does not fit its checksum; "": nothing.
func healthy(s string) string {
	for _, l := range strings.Split(s, "\n") {
		if strings.Contains(l, "damaged") || strings.Contains(l, "checksum") {
			return l
		}
	}
	return ""
}

func fsync(t *testing.T, name string) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
}

// A cache with changes that an older version made (CFS_TEST_OLD_BINARY, for
// instance that of version 20261256), unmounted or killed: this version
// shows them and writes them to backing. The older version refuses the
// cache then.
func TestCacheOfOlderVersion(t *testing.T) {
	old := os.Getenv("CFS_TEST_OLD_BINARY")
	if old == "" {
		t.Skip("CFS_TEST_OLD_BINARY is not set")
	}
	for _, kill := range []bool{false, true} {
		t.Run(fmt.Sprint("kill=", kill), func(t *testing.T) {
			_, bin, back, cache, mnt := setup(t)
			r := rand.New(rand.NewSource(1))
			want := map[string][]byte{}
			for i := range 10 {
				b := make([]byte, r.Intn(300000))
				r.Read(b)
				name := fmt.Sprintf("f%d", i)
				if err := os.WriteFile(filepath.Join(back, name), b, 0o644); err != nil {
					t.Fatal(err)
				}
				want[name] = b
			}
			opts := []string{"--block-size=4K", "--flush-delay=1h", "--read-ahead=0"}
			d := start(t, old, back, cache, mnt, opts...)
			for name, b := range want {
				os.ReadFile(filepath.Join(mnt, name))
				if name >= "f5" {
					continue // stays as it is
				}
				at := r.Intn(len(b))
				writeAt(t, filepath.Join(mnt, name), int64(at), []byte("changed"))
				b = append(b[:at:at], append([]byte("changed"), b[min(at+7, len(b)):]...)...)
				want[name] = b
			}
			writeAt(t, filepath.Join(mnt, "new"), 0, []byte("new"))
			want["new"] = []byte("new")
			if err := os.Rename(filepath.Join(mnt, "f1"), filepath.Join(mnt, "moved")); err != nil {
				t.Fatal(err)
			}
			want["moved"] = want["f1"]
			delete(want, "f1")
			if err := os.Remove(filepath.Join(mnt, "f6")); err != nil {
				t.Fatal(err)
			}
			delete(want, "f6")
			if kill {
				d.kill()
			} else {
				d.stop()
			}
			checkCache(t, cache)
			check := func(dir string) {
				t.Helper()
				for name, b := range want {
					if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || !bytes.Equal(got, b) {
						t.Errorf("%s in %s is wrong: %v", name, dir, err)
					}
				}
				for _, name := range []string{"f1", "f6"} {
					if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
						t.Errorf("%s is still in %s", name, dir)
					}
				}
			}
			for range 2 {
				d = start(t, bin, back, cache, mnt, opts...)
				check(mnt)
				d.stop()
				if s := healthy(d.log.String()); s != "" {
					t.Error(s)
				}
				checkCache(t, cache)
			}
			d = start(t, bin, back, cache, mnt, opts...)
			d.sync()
			check(mnt)
			d.stop()
			checkCache(t, cache)
			check(back)
			out, err := exec.Command(old, append(opts, back, cache, mnt)...).CombinedOutput()
			if err == nil || !strings.Contains(string(out), "supports at most format 3") {
				t.Errorf("the older version: %v: %s", err, out)
			}
		})
	}
}

// diff returns the first offset where a and b differ, and at how many.
func diff(a, b []byte) (first, n int) {
	first = -1
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			if n++; first < 0 {
				first = i
			}
		}
	}
	return
}

func TestCacheInUse(t *testing.T) {
	dir, bin, back, cache, mnt := setup(t)
	d := start(t, bin, back, cache, mnt)
	defer d.stop()
	mnt2 := filepath.Join(dir, "mnt2")
	os.Mkdir(mnt2, 0o755)
	out, err := exec.Command(bin, back, cache, mnt2).CombinedOutput()
	if err == nil || !strings.Contains(string(out), "in use by another cachefs") {
		t.Errorf("%v: %s", err, out)
	}
}
