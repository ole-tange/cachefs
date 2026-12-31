// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

// newSmallEnv is newEnv with the cache on a small tmpfs. It keeps nothing free
// unless cfg says so.
func newSmallEnv(t *testing.T, cfg Config, opts string) *env {
	t.Helper()
	if cfg.KeepFree == 0 && cfg.KeepFreePercent == 0 {
		cfg.KeepFreePercent = -1
	}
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
			e := newDiskEnv(t, Config{}, fs)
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
	var fail atomic.Bool
	journalWrite = func(f *os.File, b []byte) (int, error) {
		if !fail.Load() {
			return f.Write(b)
		}
		f.Write(b[:len(b)/2])
		return len(b) / 2, unix.EIO
	}
	d := t.TempDir()
	j := openTestJournal(t, d)
	appendAll(t, j, mknod("a", 1), data("a", 1), mknod("b", 2), data("b", 2), mknod("c", 3))
	fail.Store(true)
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
	fail.Store(false)
	must(t, j.Sync())
	l, err := loadJournal(d)
	must(t, err)
	wantOps(t, l, want)

	// And in a mount.
	e := newEnv(t, Config{})
	t.Cleanup(func() { e.unmount(); journalWrite = (*os.File).Write })
	e.mount()
	must(t, os.WriteFile(e.m("a"), []byte("new"), 0644))
	must(t, os.WriteFile(e.m("b"), []byte("old"), 0644))
	fail.Store(true)
	must(t, os.Rename(e.m("a"), e.m("b")))
	f, err := os.Open(e.m("b"))
	must(t, err)
	if err := f.Sync(); !errors.Is(err, unix.EIO) {
		t.Errorf("fsync: %v", err)
	}
	f.Close()
	fail.Store(false)
	e.sync()
	same(t, "backing", describe(t, e.back), describe(t, e.mnt))
}

// A log is moved away and made anew, and that gets to backing on a full
// disk. After a crash it is not done again: that would move the new log
// over the old one.
func TestNothingReplayedAfterFullDisk(t *testing.T) {
	e := newSmallEnv(t, Config{}, "size=2m")
	e.mount()
	must(t, os.WriteFile(e.m("log"), []byte("the old log"), 0644))
	e.sync()
	must(t, os.Rename(e.m("log"), e.m("log.1")))
	must(t, os.WriteFile(e.m("log"), []byte("the new log"), 0644))
	e.fillDisk()
	e.sync()
	e.backingIs("log", []byte("the new log"))
	e.killed()
	e.emptyDisk()
	e.mount()
	e.sync()
	e.backingIs("log", []byte("the new log"))
	e.backingIs("log.1", []byte("the old log"))
}

// While it cannot be written down that a record is applied, no other about
// the same names starts, and a sync is an error.
func TestAppliedRecordNotNoted(t *testing.T) {
	d := t.TempDir()
	j := openTestJournal(t, d)
	block := func(d string) {
		for _, n := range []string{"journal.pos", "journal.done"} {
			os.Remove(filepath.Join(d, n))
			must(t, os.MkdirAll(filepath.Join(d, n, "x"), 0700))
		}
	}
	unblock := func(d string) {
		for _, n := range []string{"journal.pos", "journal.done"} {
			must(t, os.RemoveAll(filepath.Join(d, n)))
		}
	}
	next := func(want string) *Record {
		t.Helper()
		r := j.Next(64, func(*Record) bool { return true })
		got := "none"
		if r != nil {
			got = r.Op + " " + r.P
		}
		if got != want {
			t.Fatalf("next is %s, want %s", got, want)
		}
		return r
	}
	// Two names swap the file: no compaction.
	appendAll(t, j, unlink("a", 1), rename("b", "a", 2), mknod("b", 3), unlink("c", 4), unlink("d", 5))
	block(d)
	if j.Done(next("unlink a"), nil, 0) == nil {
		t.Error("no error")
	}
	r := next("unlink c") // the rename must wait
	if err := j.Done(r, nil, 0); err != nil {
		t.Errorf("a second message: %v", err)
	}
	if j.PosError(0) == nil || j.PosError(time.Hour) != nil {
		t.Errorf("%v %v", j.PosError(0), j.PosError(time.Hour))
	}
	r = next("unlink d")
	next("none")
	unblock(d)
	time.Sleep(110 * time.Millisecond)
	must(t, j.Done(next("rename b"), nil, 0))
	if err := j.PosError(0); err != nil {
		t.Error(err)
	}
	next("mknod b")
	l, err := loadJournal(d)
	must(t, err)
	wantOps(t, l, "mknod b", "unlink d")
	must(t, j.Done(r, nil, 0))
	l, err = loadJournal(d)
	must(t, err)
	wantOps(t, l, "mknod b")

	// And in a mount.
	defer func(d time.Duration) { posWait = d }(posWait)
	posWait = 100 * time.Millisecond
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("log"), []byte("the old log"), 0644))
	e.mount()
	os.ReadDir(e.mnt)
	block(e.cache)
	must(t, os.Rename(e.m("log"), e.m("log.1")))
	must(t, os.WriteFile(e.m("log"), []byte("the new log"), 0644))
	if s := e.ctl("sync"); !strings.Contains(s, "cannot be written down") {
		t.Errorf("sync: %q", s)
	}
	unblock(e.cache)
	e.sync()
	e.backingIs("log", []byte("the new log"))
	e.backingIs("log.1", []byte("the old log"))
}

// leaveFree makes n bytes of the small disk free.
func (e *env) leaveFree(n int64) {
	e.t.Helper()
	p := filepath.Join(filepath.Dir(e.cache), "fill")
	os.Remove(p)
	var s unix.Statfs_t
	must(e.t, unix.Statfs(filepath.Dir(p), &s))
	if n = int64(s.Bavail)*s.Bsize - n; n > 0 {
		if err := os.WriteFile(p, make([]byte, n), 0600); !errors.Is(err, unix.ENOSPC) {
			must(e.t, err)
		}
	}
}

// Random reads and writes while the disk is full now and then, and kills:
// what was written gets to backing, and nothing else is changed there. Not
// zeros either, where a write stopped halfway.
func TestRandomOnFullDisk(t *testing.T) {
	for _, how := range []string{"alloc", "no alloc", "zeros left"} {
		for seed := range testSeeds(t, 30) {
			t.Run(fmt.Sprintf("%s %d", how, seed), func(t *testing.T) {
				noAlloc = how != "alloc"
				defer func() { noAlloc, cachePwrite = false, unix.Pwrite }()
				r := rand.New(rand.NewSource(seed))
				if how == "zeros left" {
					cachePwrite = zerosLeft(rand.New(rand.NewSource(seed)))
				}
				randomOnFullDisk(t, r)
			})
		}
	}
}

// zerosLeft returns a pwrite that fails now and then as ext4 does: it leaves
// blocks of zeros where it did not write.
func zerosLeft(r *rand.Rand) func(fd int, b []byte, off int64) (int, error) {
	var mu sync.Mutex
	full := false
	return func(fd int, b []byte, off int64) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		if !full && (r.Intn(4) > 0 || !pwriteFails.Load()) {
			return unix.Pwrite(fd, b, off)
		}
		if full = !full; !full {
			return 0, unix.ENOSPC
		}
		var st unix.Stat_t
		unix.Fstat(fd, &st)
		n := r.Intn(len(b))
		if z := b[n:min(int64(len(b)), max(st.Size-off, int64(n)))]; allUnused(fd, off+int64(n), int64(len(z))) {
			unix.Pwrite(fd, make([]byte, len(z)), off+int64(n))
		}
		if n == 0 {
			full = false
			return 0, unix.ENOSPC
		}
		return unix.Pwrite(fd, b[:n], off)
	}
}

// pwriteFails: zerosLeft may fail.
var pwriteFails atomic.Bool

// allUnused reports whether there is a hole at [off, off+n) of the file.
func allUnused(fd int, off, n int64) bool {
	at, err := unix.Seek(fd, off, unix.SEEK_DATA)
	return err != nil || at >= off+n
}

func randomOnFullDisk(t *testing.T, r *rand.Rand) {
	bs := []int64{4096, 16 << 10, 64 << 10}[r.Intn(3)]
	e := newSmallEnv(t, Config{BlockSize: bs, ReadAhead: -1, NoStream: true}, "size=4m")
	e.unsummed = true
	want := randBytes(r, 8*int(bs)+r.Intn(int(2*bs)))
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	failed, short := 0, 0
	for step := range 60 {
		pwriteFails.Store(true)
		if r.Intn(3) == 0 {
			e.leaveFree(r.Int63n(4 * bs))
		} else if r.Intn(6) == 0 {
			e.leaveFree(2 << 20)
		}
		f, err := os.OpenFile(e.m("f"), os.O_RDWR, 0)
		if errors.Is(err, unix.ENOSPC) { // to list the directory again takes space
			failed++
			continue
		}
		must(t, err)
		off := r.Intn(len(want) + 1000)
		n := 1 + r.Intn(int(3*bs))
		if r.Intn(2) == 0 {
			off -= off % int(bs)
			n = int(bs) * (1 + r.Intn(3))
		}
		b := make([]byte, n)
		if r.Intn(2) == 0 {
			n, err := unix.Pread(int(f.Fd()), b, int64(off))
			must(t, err) // also without space to store what is read
			if !bytes.Equal(b[:n], want[min(off, len(want)):min(off+len(b), len(want))]) {
				t.Fatalf("step %d: wrong data read, %d bytes at %d", step, n, off)
			}
		} else {
			r.Read(b)
			n, err := unix.Pwrite(int(f.Fd()), b, int64(off))
			if err != nil {
				if err != unix.ENOSPC {
					t.Fatal(err)
				}
				failed++
				n = 0
			} else if n < len(b) {
				short++
			}
			if n > 0 {
				if len(want) < off+n {
					want = append(want, make([]byte, off+n-len(want))...)
				}
				copy(want[off:], b[:n])
			}
		}
		must(t, f.Close())
		pwriteFails.Store(false)
		switch r.Intn(12) {
		case 0, 2:
			e.sync()
			e.backingIs("f", want)
			// Fetch again, so that there is something to go wrong.
			for {
				k, _, ok := e.fs.lru.popOldest()
				if !ok {
					break
				}
				e.fs.evictExtent(k)
			}
		case 1:
			e.killed()
			e.leaveFree(2 << 20)
			e.mount()
			if e.fs.hold.Load() != nil {
				t.Fatal("held")
			}
			if b, err := os.ReadFile(e.m("f")); err != nil || !bytes.Equal(b, want) {
				t.Fatalf("step %d: wrong after a kill: %v", step, err)
			}
		}
	}
	e.leaveFree(2 << 20)
	e.sync()
	e.backingIs("f", want)
	t.Logf("block size %d: %d failed, %d short, %d reads not stored", bs, failed, short, e.fs.uncachedReads.Load())
	e.unmount()
}

// Data that the disk did not take is an error for the client that wants it to
// be durable, though the kernel tells that only once, and the checkpointer was
// first.
func TestFsyncAfterLostData(t *testing.T) {
	var fail atomic.Bool
	cacheSync = func(fd int) error {
		if fail.Swap(false) {
			return unix.EIO
		}
		return unix.Fdatasync(fd)
	}
	e := newEnv(t, Config{CheckpointInterval: time.Hour})
	t.Cleanup(func() { e.unmount(); cacheSync = unix.Fdatasync })
	must(t, os.WriteFile(e.b("other"), pattern(3, 1000), 0644))
	e.mount()
	f, err := os.Create(e.m("f"))
	must(t, err)
	_, err = f.Write(pattern(1, 100<<10))
	must(t, err)
	fail.Store(true)
	if e.fs.checkpoint(false) {
		t.Error("the checkpoint says that all is written")
	}
	e.fs.checkpoint(false) // the kernel says that all is well
	for range 2 {
		if err := f.Sync(); !errors.Is(err, unix.EIO) {
			t.Errorf("fsync: %v", err)
		}
	}
	must(t, f.Close())
	e.fs.checkpoint(false)
	f, err = os.OpenFile(e.m("f"), os.O_RDWR, 0)
	must(t, err)
	if err := f.Sync(); !errors.Is(err, unix.EIO) {
		t.Errorf("fsync after it was opened again: %v", err)
	}
	// Others are fine, and this one when backing has it.
	o, err := os.OpenFile(e.m("other"), os.O_RDWR, 0)
	must(t, err)
	_, err = o.Write([]byte("change"))
	must(t, err)
	must(t, o.Sync())
	must(t, o.Close())
	e.sync()
	e.backingIs("f", pattern(1, 100<<10))
	must(t, f.Sync())
	must(t, f.Close())
}

// The same for the journal: it is written anew before it counts as durable.
func TestJournalAfterLostLines(t *testing.T) {
	defer func() { journalSync = (*os.File).Sync }()
	d := t.TempDir()
	j := openTestJournal(t, d)
	appendAll(t, j, mknod("a", 1), mknod("b", 2), rename("c", "d", 3))
	any := func(*Record) bool { return true }
	a, b := j.Next(64, any), j.Next(64, any)
	must(t, j.Done(b, nil, 0))
	journalSync = func(*os.File) error { return unix.EIO }
	if err := j.Sync(); !errors.Is(err, unix.EIO) {
		t.Errorf("%v", err)
	}
	journalSync = func(*os.File) error { return nil }
	was := statOf(t, j.path).Ino
	must(t, j.Sync())
	if statOf(t, j.path).Ino == was {
		t.Error("the journal was not written again")
	}
	appendAll(t, j, unlink("e", 5))
	l, err := loadJournal(d)
	must(t, err)
	wantOps(t, l, "mknod a", "rename c d", "unlink e")
	must(t, j.Done(a, nil, 0))
	l, err = loadJournal(d)
	must(t, err)
	wantOps(t, l, "rename c d", "unlink e")
	checkCounters(t, j)
}

// newDiskEnv is newEnv with the cache on a small file system of this type.
func newDiskEnv(t *testing.T, cfg Config, fs string) *env {
	t.Helper()
	if fs == "tmpfs" {
		return newSmallEnv(t, cfg, "size=2m")
	}
	d := filepath.Join(t.TempDir(), "disk")
	extMount(t, d)
	if cfg.KeepFree == 0 && cfg.KeepFreePercent == 0 {
		cfg.KeepFreePercent = -1
	}
	e := newEnv(t, cfg)
	e.cache = filepath.Join(d, "cache")
	must(t, os.Mkdir(e.cache, 0755))
	return e
}

// A cache on a full disk can be mounted, and its changes are written to
// backing.
func TestMountOnFullDisk(t *testing.T) {
	for _, fs := range []string{"tmpfs", "ext4", "no inodes"} {
		for _, killed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, killed %v", fs, killed), func(t *testing.T) {
				var e *env
				if fs == "no inodes" {
					e = newSmallEnv(t, Config{}, "size=2m,nr_inodes=200")
				} else {
					e = newDiskEnv(t, Config{}, fs)
				}
				e.unsummed = killed
				must(t, os.WriteFile(e.b("changed"), pattern(1, 200<<10), 0644))
				must(t, os.WriteFile(e.b("old name"), []byte("a"), 0644))
				e.mount()
				os.ReadFile(e.m("changed"))
				e.edit("changed", 70<<10, []byte("a change"))
				must(t, os.WriteFile(e.m("new"), pattern(2, 100<<10), 0644))
				// Compaction merges some of these.
				must(t, os.Rename(e.m("old name"), e.m("second name")))
				must(t, os.Rename(e.m("second name"), e.m("last name")))
				must(t, os.WriteFile(e.m("old name"), []byte("b"), 0644))
				want := describe(t, e.mnt)
				if killed {
					e.killed()
				} else {
					e.unmount()
				}
				e.fillDisk()
				if fs == "no inodes" {
					e.emptyDisk()
					for i := 0; ; i++ {
						if os.WriteFile(filepath.Join(filepath.Dir(e.cache), fmt.Sprint("used", i)), nil, 0600) != nil {
							break
						}
					}
				}
				e.mount()
				if h := e.fs.hold.Load(); h != nil {
					t.Fatal(h)
				}
				must(t, os.Remove(e.m("last name")))
				e.sync()
				if fs != "no inodes" {
					e.emptyDisk()
				} else {
					must(t, os.Remove(filepath.Join(filepath.Dir(e.cache), "used0")))
					must(t, os.Remove(filepath.Join(filepath.Dir(e.cache), "used1")))
				}
				want = strings.Join(slices.DeleteFunc(strings.Split(want, "\n"), func(l string) bool { return strings.HasPrefix(l, "last name") }), "\n")
				same(t, "backing", describe(t, e.back), want)
				e.unmount()
				e.mount()
				same(t, "the next mount", describe(t, e.mnt), want)
				e.unmount()
			})
		}
	}
}

// Without space for a new journal, the old one is used as it is, but for half a
// line at its end.
func TestJournalOpenedOnFullDisk(t *testing.T) {
	defer func() { noCompactOnAppend = false }()
	d := smallDisk(t, "size=1m")
	j := openTestJournal(t, d)
	noCompactOnAppend = true
	appendAll(t, j, mknod("x", 9), rename("a", "b", 1), rename("b", "c", 1), mknod("a", 2), unlink("y", 8))
	all := func(*Record) bool { return true }
	x := j.Next(64, all)
	j.Next(64, all)
	y := j.Next(64, all)
	must(t, j.Done(y, nil, 0)) // unlink y, out of order
	must(t, j.Done(x, nil, 0))
	noCompactOnAppend = false
	must(t, j.Close())
	f, err := os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0)
	must(t, err)
	_, err = f.WriteString(`{"s":9,"o":"mkn`)
	must(t, err)
	must(t, f.Close())
	fillDisk(t, d)
	was := statOf(t, j.path).Ino
	j = openTestJournal(t, d)
	if statOf(t, j.path).Ino != was {
		t.Fatal("it is a new file: the disk is not full")
	}
	wantOps(t, j, "rename a b", "rename b c", "mknod a")
	must(t, os.Remove(filepath.Join(d, "fill")))
	appendAll(t, j, unlink("z", 7))
	s, err := scanJournal(j.path)
	must(t, err)
	if len(s.bad) > 0 || len(s.good) != 6 {
		t.Errorf("%d lines, %q", len(s.good), s.bad)
	}
	must(t, j.Close())
	j = openTestJournal(t, d)
	wantOps(t, j, "rename a c", "mknod a", "unlink z")
}

// What cannot be stored in the cache is still read.
func TestReadOnFullDisk(t *testing.T) {
	e := newSmallEnv(t, Config{BlockSize: 1 << 20}, "size=4m")
	want := pattern(1, 5<<20+1234)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	must(t, os.WriteFile(e.b("cached"), want[:1<<20], 0644))
	e.mount()
	os.ReadFile(e.m("cached"))
	must(t, unix.Access(e.m("f"), unix.R_OK))
	e.fillDisk()
	for _, f := range []string{"f", "cached"} {
		if b, err := os.ReadFile(e.m(f)); err != nil || !bytes.Equal(b, want[:len(b)]) || len(b) < 1<<20 {
			t.Errorf("%s: %d bytes, %v", f, len(b), err)
		}
	}
	if b, err := os.ReadFile(e.m("f")); err != nil || !bytes.Equal(b, want) {
		t.Errorf("read again: %d bytes, %v", len(b), err)
	}
	e.emptyDisk()
	if b, err := os.ReadFile(e.m("f")); err != nil || !bytes.Equal(b, want) {
		t.Errorf("with space: %d bytes, %v", len(b), err)
	}
	e.unmount()
}
