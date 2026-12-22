// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func statOf(t *testing.T, p string) *unix.Stat_t {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return &st
}

// patchMeta changes the meta file of the cache file at rel (unmounted).
func (e *env) patchMeta(rel string, fn func(buf []byte)) {
	e.t.Helper()
	ino := statOf(e.t, filepath.Join(e.cache, "data", rel)).Ino
	p := filepath.Join(e.cache, "meta", fmt.Sprintf("%03x", ino&0xfff), fmt.Sprintf("%x", ino))
	buf, err := os.ReadFile(p)
	must(e.t, err)
	fn(buf)
	must(e.t, os.WriteFile(p, buf, 0600))
}

// sameAsBacking checks that the names have the content they have in
// backing, looked up and read in this order, and that two names are one
// file exactly when they are in backing, with the right link count.
func (e *env) sameAsBacking(names ...string) {
	e.t.Helper()
	for _, n := range names {
		want, err := os.ReadFile(e.b(n))
		must(e.t, err)
		got, err := os.ReadFile(e.m(n))
		must(e.t, err)
		if string(got) != string(want) {
			e.t.Errorf("%s = %q, in backing %q", n, got, want)
		}
	}
	for i, n := range names {
		for _, o := range names[:i] {
			got := statOf(e.t, e.m(n)).Ino == statOf(e.t, e.m(o)).Ino
			want := statOf(e.t, e.b(n)).Ino == statOf(e.t, e.b(o)).Ino
			if got != want {
				e.t.Errorf("%s and %s one file: %v, in backing %v", n, o, got, want)
			}
		}
		// Not through the mount: the kernel keeps attributes.
		var st unix.Stat_t
		bt, err := lstatx(filepath.Join(e.cache, "data", n), &st)
		must(e.t, err)
		e.fs.fixStat(&st, bt)
		if want := statOf(e.t, e.b(n)).Nlink; st.Nlink != want {
			e.t.Errorf("%s has %d links, in backing %d", n, st.Nlink, want)
		}
	}
}

// twoPairs makes a/x = a/y and b/x = b/y in backing.
func (e *env) twoPairs(suffix string) {
	e.t.Helper()
	for _, d := range []string{"a", "b"} {
		must(e.t, os.MkdirAll(e.b(d), 0755))
		must(e.t, os.WriteFile(e.b(d+"/x"), []byte(strings.Repeat(d, 4)+suffix), 0644))
		must(e.t, os.Link(e.b(d+"/x"), e.b(d+"/y")))
	}
}

// Backing was made anew (restored from a backup) and an inode number
// was given to another file: a name of that file must not become a name
// of the old file's cache file, whichever is read first.
func TestHardLinkIndexReusedInode(t *testing.T) {
	for _, order := range []string{"a/x a/y b/x b/y", "b/x b/y a/x a/y", "b/y a/x b/x a/y"} {
		t.Run(order, func(t *testing.T) {
			e := newEnv(t, Config{})
			e.twoPairs(" one")
			e.mount()
			if b, _ := os.ReadFile(e.m("a/x")); string(b) != "aaaa one" {
				t.Fatalf("got %q", b)
			}
			binoKey := e.fs.binoKey
			e.unmount()
			a, b := statOf(t, e.b("a/x")), statOf(t, e.b("b/x"))
			time.Sleep(20 * time.Millisecond)
			must(t, os.RemoveAll(e.b("a")))
			must(t, os.RemoveAll(e.b("b")))
			e.twoPairs(" two")
			// Size and mtime are as before, as after a restore.
			for d, st := range map[string]*unix.Stat_t{"a": a, "b": b} {
				must(t, os.Chtimes(e.b(d+"/x"), time.Unix(st.Atim.Unix()), time.Unix(st.Mtim.Unix())))
			}
			// Pretend b/x got the old inode number of a/x.
			key := binoKey(statOf(t, e.b("b/x")))
			links := filepath.Join(e.cache, "links")
			must(t, os.Rename(filepath.Join(links, binoKey(a)), filepath.Join(links, key)))
			e.patchMeta("a/x", func(buf []byte) {
				binary.LittleEndian.PutUint16(buf[88:], uint16(len(key)))
				copy(buf[90:90+maxBino], make([]byte, maxBino))
				copy(buf[90:], key)
				binary.LittleEndian.PutUint64(buf[224:], statOf(t, e.b("b/x")).Ino)
			})
			e.mount()
			e.sameAsBacking(strings.Fields(order)...)
			// A change goes to the right file.
			must(t, os.WriteFile(e.m("b/y"), []byte("changed"), 0644))
			e.sync()
			e.sameAsBacking("a/x", "a/y", "b/x", "b/y")
			e.unmount()
			e.mount()
			e.sameAsBacking("b/x", "a/x", "a/y", "b/y")
		})
	}
}

// Two names of one cache file are not the same file in backing any more.
func TestHardLinkNamesSeparated(t *testing.T) {
	for _, list := range []bool{false, true} {
		for _, order := range []string{"a/x b/x a/y b/y", "b/x a/x b/y a/y", "a/y a/x b/x b/y", "b/x b/y a/x a/y"} {
			t.Run(fmt.Sprint(order, " list=", list), func(t *testing.T) {
				e := newEnv(t, Config{})
				e.twoPairs("")
				e.mount()
				for _, n := range []string{"a/x", "a/y"} {
					if b, _ := os.ReadFile(e.m(n)); string(b) != "aaaa" {
						t.Fatalf("got %q", b)
					}
				}
				readdirNames(t, e.m("a"))
				e.unmount()
				time.Sleep(20 * time.Millisecond)
				must(t, unix.Renameat2(unix.AT_FDCWD, e.b("a/x"), unix.AT_FDCWD, e.b("b/x"), unix.RENAME_EXCHANGE))
				e.mount()
				if list {
					readdirNames(t, e.m("a"))
					readdirNames(t, e.m("b"))
				}
				e.sameAsBacking(strings.Fields(order)...)
			})
		}
	}
}

// What differs from the snapshot because of our own changes, or because
// a link was made by somebody else, is still the same file.
func TestHardLinkOwnChangesStayOneFile(t *testing.T) {
	setup := func(t *testing.T) *env {
		e := newEnv(t, Config{})
		e.twoPairs("")
		must(t, os.Mkdir(e.b("c"), 0755))
		must(t, os.Link(e.b("a/x"), e.b("c/z")))
		e.mount()
		if b, _ := os.ReadFile(e.m("a/x")); string(b) != "aaaa" {
			t.Fatalf("got %q", b)
		}
		return e
	}
	write := func(t *testing.T, e *env, s string) {
		f, err := os.OpenFile(e.m("a/x"), os.O_WRONLY|os.O_APPEND, 0)
		must(t, err)
		_, err = f.WriteString(s)
		must(t, err)
		must(t, f.Close())
	}
	one := func(t *testing.T, e *env, want string, names ...string) {
		t.Helper()
		ino := statOf(t, e.m("a/x")).Ino
		for _, n := range names {
			if b, _ := os.ReadFile(e.m(n)); string(b) != want {
				t.Errorf("%s = %q, want %q", n, b, want)
			}
			if statOf(t, e.m(n)).Ino != ino {
				t.Errorf("%s and a/x are two files", n)
			}
		}
	}
	t.Run("pending", func(t *testing.T) {
		e := setup(t)
		write(t, e, " more")
		one(t, e, "aaaa more", "a/y")
		e.unmount()
		e.mount()
		one(t, e, "aaaa more", "c/z")
		e.sync()
		e.sameAsBacking("a/x", "a/y", "c/z")
	})
	t.Run("flushed", func(t *testing.T) {
		e := setup(t)
		must(t, os.Chmod(e.m("a/x"), 0600))
		write(t, e, " more")
		must(t, os.Chtimes(e.m("a/x"), time.Unix(1e9, 0), time.Unix(1e9, 0)))
		// Without the final snapshots of sync.
		e.ctl("flush")
		waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
		one(t, e, "aaaa more", "a/y")
		e.sameAsBacking("a/x", "a/y", "c/z")
	})
	t.Run("snapshot lost", func(t *testing.T) {
		// Flushed, but stopped before the snapshot was taken.
		e := setup(t)
		e.unmount()
		var snap []byte
		e.patchMeta("a/x", func(buf []byte) { snap = append(snap, buf[200:240]...) })
		e.mount()
		time.Sleep(20 * time.Millisecond)
		write(t, e, " more")
		must(t, os.Chmod(e.m("a/x"), 0600))
		e.sync()
		e.unmount()
		e.patchMeta("a/x", func(buf []byte) { copy(buf[200:240], snap) })
		e.mount()
		one(t, e, "aaaa more", "c/z", "a/y")
		e.sameAsBacking("a/x", "a/y", "c/z")
	})
	t.Run("new link in backing", func(t *testing.T) {
		e := setup(t)
		e.unmount()
		time.Sleep(20 * time.Millisecond)
		must(t, os.Link(e.b("a/x"), e.b("c/new")))
		e.mount()
		one(t, e, "aaaa", "c/new", "c/z")
		e.sameAsBacking("a/x", "a/y", "c/z", "c/new")
	})
}

// The state of a file that was removed is no use, but looking at it must
// not lock it twice.
func TestHeaderOfRemovedFile(t *testing.T) {
	bt := btime{sec: 1}
	fs := &FS{states: map[uint64]*fileState{5: {metaHdr: metaHdr{bt: bt}, removed: true}}}
	done := make(chan bool)
	go func() {
		fs.headerNow(5, bt)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("headerNow hangs")
	}
}

// A data record whose cached data cannot be found, although the file is
// still in the cache, is kept and shown, until the file is deleted. Here
// its "<ino>.d" link was lost while the cache is mounted. The next mount
// makes the link again, and holds the changes.
func TestUploadHeldWhenDataNotFound(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("f"), []byte("old"), 0644))
	e.mount()
	must(t, os.WriteFile(e.m("f"), []byte("changed"), 0644))
	e.unmount()
	e.mount()
	ino := statOf(t, filepath.Join(e.cache, "data/f")).Ino
	must(t, os.Remove(filepath.Join(e.cache, "meta", fmt.Sprintf("%03x", ino&0xfff), fmt.Sprintf("%x.d", ino))))
	must(t, os.Rename(e.m("f"), e.m("g"))) // the record says f
	e.ctl("flush")
	held := func() bool {
		return strings.Contains(grepLine(e.fs.Status(), "flush_error"), "kept in the journal")
	}
	waitFor(t, held)
	// Another file does not wait for it, and does not hide the error.
	must(t, os.WriteFile(e.m("other"), []byte("other"), 0644))
	e.ctl("flush")
	waitFor(t, func() bool { b, _ := os.ReadFile(e.b("other")); return string(b) == "other" })
	if !held() || e.fs.skippedUploads.Load() != 0 {
		t.Fatal(e.fs.Status())
	}
	e.unmount()
	e.mount()
	if n := pendingOps(e.fs.j); !strings.Contains(n, OpData) {
		t.Fatalf("the record is gone: %q", n)
	}
	if b, _ := os.ReadFile(e.m("g")); string(b) != "changed" {
		t.Fatalf("g is %q", b)
	}
	e.isHeld("damaged")
	// Nothing to upload when the file is deleted.
	must(t, os.Remove(e.m("g")))
	e.ctl("resume")
	e.syncSoon()
	if e.fs.skippedUploads.Load() != 1 || held() {
		t.Fatal(e.fs.Status())
	}
	if names := readdirNames(t, e.b("")); names != "other" {
		t.Fatalf("backing: %s", names)
	}
}

// copyCache copies a cache directory as rsync -aH does: the files get
// new inode numbers, and those in a directory come before what is in the
// directories below it.
func copyCache(t *testing.T, from, to string) {
	t.Helper()
	type dir struct {
		to string
		fi os.FileInfo
	}
	var dirs []dir // they get mode and times when they are full
	seen := map[uint64]string{}
	var walk func(p string) error
	walk = func(p string) error {
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		q := to + strings.TrimPrefix(p, from)
		if fi.IsDir() {
			dirs = append(dirs, dir{q, fi})
			if err := os.MkdirAll(q, 0700); err != nil {
				return err
			}
			names, err := os.ReadDir(p)
			if err != nil {
				return err
			}
			for _, below := range []bool{false, true} {
				for _, n := range names {
					if n.IsDir() != below {
						continue
					}
					if err := walk(filepath.Join(p, n.Name())); err != nil {
						return err
					}
				}
			}
			return nil
		}
		ino := statOf(t, p).Ino
		if o := seen[ino]; o != "" {
			return os.Link(o, q)
		}
		seen[ino] = q
		if fi.Mode()&os.ModeSymlink != 0 {
			l, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(l, q)
		}
		if fi.Mode()&os.ModeNamedPipe != 0 {
			return unix.Mkfifo(q, uint32(fi.Mode().Perm()))
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(q, b, fi.Mode().Perm()); err != nil {
			return err
		}
		return os.Chtimes(q, fi.ModTime(), fi.ModTime())
	}
	must(t, walk(from))
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		must(t, os.Chmod(d.to, d.fi.Mode().Perm()))
		must(t, os.Chtimes(d.to, d.fi.ModTime(), d.fi.ModTime()))
	}
}

// syncSoon is sync that does not wait for a record that is held.
func (e *env) syncSoon() {
	e.t.Helper()
	if err := e.fs.SyncAll(10 * time.Second); err != nil {
		e.t.Fatalf("%v: %s\n%s", err, pendingOps(e.fs.j), e.fs.Status())
	}
}

// A data record of a file that is gone is skipped, never held.
func TestUploadSkippedWhenGone(t *testing.T) {
	write := func(e *env, name, s string) { must(e.t, os.WriteFile(e.m(name), []byte(s), 0644)) }
	for _, c := range []struct {
		name string
		do   func(e *env)
		lost []string // records lost in a crash
		want string   // backing: name=content
	}{
		{"deleted", func(e *env) { must(t, os.Remove(e.m("f"))) }, nil, "g=g"},
		{"recreated", func(e *env) {
			must(t, os.Remove(e.m("f")))
			write(e, "f", "new")
		}, nil, "f=new g=g"},
		{"replaced", func(e *env) { must(t, os.Rename(e.m("g"), e.m("f"))) }, nil, "f=g"},
		{"moved and replaced", func(e *env) {
			must(t, os.Rename(e.m("f"), e.m("h")))
			write(e, "f", "new")
			must(t, os.Rename(e.m("g"), e.m("h")))
		}, nil, "f=new h=g"},
		{"link removed", func(e *env) {
			must(t, os.Link(e.m("f"), e.m("l")))
			must(t, os.Remove(e.m("f")))
			must(t, os.Remove(e.m("l")))
		}, nil, "g=g"},
		{"crash after delete", func(e *env) { must(t, os.Remove(e.m("f"))) }, []string{OpUnlink}, "f=f g=g"},
		{"crash after replace", func(e *env) { must(t, os.Rename(e.m("g"), e.m("f"))) }, []string{OpRename}, "f=f g=g"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("f"), []byte("f"), 0644))
			must(t, os.WriteFile(e.b("g"), []byte("g"), 0644))
			e.mount()
			write(e, "f", "changed")
			c.do(e)
			e.crash()
			p := filepath.Join(e.cache, "journal")
			b, err := os.ReadFile(p)
			must(t, err)
			var keep []string
			for _, l := range strings.SplitAfter(string(b), "\n") {
				drop := false
				for _, op := range c.lost {
					drop = drop || strings.Contains(l, `"o":"`+op+`"`)
				}
				if !drop {
					keep = append(keep, l)
				}
			}
			must(t, os.WriteFile(p, []byte(strings.Join(keep, "")), 0600))
			e.mount()
			if n := pendingOps(e.fs.j); !strings.Contains(n, OpData+" f") {
				t.Fatalf("no data record for f: %q", n)
			}
			e.syncSoon()
			if n := e.fs.skippedUploads.Load(); n != 1 {
				t.Errorf("%d uploads skipped, want 1", n)
			}
			var got []string
			for _, n := range strings.Fields(readdirNames(t, e.b(""))) {
				b, _ := os.ReadFile(e.b(n))
				got = append(got, n+"="+string(b))
			}
			if s := strings.Join(got, " "); s != c.want {
				t.Errorf("backing %q, want %q", s, c.want)
			}
		})
	}
}

// NamesNow follows a file through the records after its data record.
func TestNamesNow(t *testing.T) {
	d := data("d/f", 7)
	link := func(p, target string) *Record { return &Record{Op: OpLink, P: p, P2: target, Ino: 7} }
	for _, c := range []struct {
		recs []*Record
		want string
	}{
		{nil, "d/f"},
		{[]*Record{rename("d/f", "d/g", 7)}, "d/g"},
		{[]*Record{rename("d", "e", 3), rename("e/f", "x", 7)}, "x"},
		{[]*Record{unlink("d/f", 7)}, ""},
		{[]*Record{unlink("d/f", 7), mknod("d/f", 8), data("d/f", 8)}, ""},
		{[]*Record{mknod("d/f", 8)}, ""}, // the unlink got lost
		{[]*Record{renameOver("t", "d/f", 8, 7)}, ""},
		{[]*Record{rename("d/f", "g", 7), mknod("d/f", 8), renameOver("t", "g", 9, 7)}, ""},
		{[]*Record{link("l", "d/f"), unlink("d/f", 7)}, "l"},
		{[]*Record{link("l", "d/f"), rename("l", "m", 7)}, "m d/f"},
		// rename(2) between two names of one file does nothing.
		{[]*Record{{Op: OpRename, P: "other", P2: "d/f", Ino: 7}}, "d/f"},
		{[]*Record{{Op: OpRename, P: "d/f", P2: "g", Flags: renameExchange, Ino: 7}}, "g"},
		{[]*Record{{Op: OpRename, P: "g", P2: "d", Flags: renameExchange}}, "g/f"},
	} {
		j := &Journal{}
		j.pending = append([]*Record{unlink("d/f", 6), d}, c.recs...)
		if got := strings.Join(j.NamesNow(d), " "); got != c.want {
			t.Errorf("%s: %q, want %q", pendingOps(j), got, c.want)
		}
	}
}

// A name of an open file is removed or replaced. What is written to the
// file then must reach backing under its other name, also if that was
// never looked up.
func TestHardLinkNameGoneWhileOpen(t *testing.T) {
	for _, how := range []string{"removed", "replaced"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("a"), []byte("0123456789"), 0644))
			must(t, os.Link(e.b("a"), e.b("b")))
			e.mount()
			f, err := os.OpenFile(e.m("a"), os.O_RDWR, 0)
			must(t, err)
			if how == "removed" {
				must(t, os.Remove(e.m("a")))
			} else {
				must(t, os.WriteFile(e.m("new"), []byte("other"), 0644))
				must(t, os.Rename(e.m("new"), e.m("a")))
			}
			_, err = f.WriteAt([]byte("XX"), 2)
			must(t, err)
			must(t, f.Close())
			e.fs.FlushInBackground()
			waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
			if b, err := os.ReadFile(e.b("b")); err != nil || string(b) != "01XX456789" {
				t.Errorf("b in backing: %q %v", b, err)
			}
		})
	}
}
