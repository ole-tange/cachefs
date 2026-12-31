// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSealLine(t *testing.T) {
	line := []byte(`{"s":1,"o":"noop"}`)
	b, own := sealLine(line, 0x1234)
	if want := fmt.Sprintf(`{"s":1,"o":"noop","ck":"00001234%08x"}`+"\n", own); string(b) != want {
		t.Fatalf("%s, want %s", b, want)
	}
	body, ck := openLine(b[:len(b)-1])
	if string(body) != string(line) || ck != (lineCk{true, 0x1234, own, true}) {
		t.Fatalf("%s %+v", body, ck)
	}
	for i := range (len(b) - 1) * 8 {
		c := bytes.Clone(b[:len(b)-1])
		c[i/8] ^= 1 << (i % 8)
		if _, ck := openLine(c); ck.good {
			t.Errorf("byte %d bit %d: %s is good", i/8, i%8, c)
		}
	}
	for _, sep := range []string{" ", ":"} {
		s := sealNum(120, sep)
		if n, sealed, err := openNum(s, sep); n != 120 || !sealed || err != nil {
			t.Errorf("%q: %d %v %v", s, n, sealed, err)
		}
		if n, sealed, err := openNum("120", sep); n != 120 || sealed || err != nil {
			t.Errorf("%d %v %v", n, sealed, err)
		}
		for i := range len(s) * 8 {
			c := []byte(s)
			c[i/8] ^= 1 << (i % 8)
			if n, _, err := openNum(string(c), sep); err == nil {
				t.Errorf("%q is %d", c, n)
			}
		}
	}
}

// pendingCache leaves a cache with a few pending changes.
func pendingCache(t *testing.T) *env {
	e := newEnv(t, Config{})
	for _, f := range []string{"a", "b", "c"} {
		must(t, os.WriteFile(e.b(f), []byte("old "+f), 0644))
	}
	e.mount()
	must(t, os.Remove(e.m("a")))
	must(t, os.WriteFile(e.m("b"), []byte("new b"), 0644))
	must(t, os.Rename(e.m("c"), e.m("d")))
	must(t, os.Mkdir(e.m("dir"), 0755))
	must(t, os.WriteFile(e.m("dir/f"), []byte("f"), 0644))
	e.unmount()
	return e
}

// refused checks that the cache is not mounted because of damage.
func (e *env) refused(what string) {
	e.t.Helper()
	err := e.newErr(false)
	var d *DamagedError
	if !errors.As(err, &d) {
		e.t.Errorf("%s: not refused: %v", what, err)
	}
}

func (e *env) file(name string) string { return filepath.Join(e.cache, name) }

// Every byte of the journal and journal.pos, after a clean unmount and
// after a crash: the damage is seen.
func TestJournalEachByte(t *testing.T) {
	e := pendingCache(t)
	manifest, err := os.ReadFile(e.file("manifest"))
	must(t, err)
	must(t, os.WriteFile(e.file("journal.pos"), []byte(sealNum(0, " ")+"\n"), 0600))
	for _, clean := range []bool{true, false} {
		for _, name := range []string{"journal", "journal.pos"} {
			good, err := os.ReadFile(e.file(name))
			must(t, err)
			for i := range good {
				if name == "journal.pos" && i == len(good)-1 {
					continue // the newline says nothing
				}
				if clean {
					must(t, os.WriteFile(e.file("manifest"), manifest, 0600))
				} else {
					os.Remove(e.file("manifest"))
				}
				for _, bit := range []byte{1 << (i % 8), good[i]} { // one bit, and 0
					b := bytes.Clone(good)
					b[i] ^= bit
					must(t, os.WriteFile(e.file(name), b, 0600))
					e.refused(fmt.Sprintf("clean %v: byte %d of %s", clean, i, name))
				}
			}
			must(t, os.WriteFile(e.file(name), good, 0600))
		}
	}
	// Nothing was changed by that.
	e.unspoiled(manifest)
}

// unspoiled mounts the cache of pendingCache and writes the changes.
func (e *env) unspoiled(manifest []byte) {
	t := e.t
	t.Helper()
	must(t, os.WriteFile(e.file("manifest"), manifest, 0600))
	os.Remove(e.file("journal.pos"))
	e.mount()
	if h := e.fs.hold.Load(); h != nil {
		t.Fatal(h)
	}
	e.sync()
	for f, want := range map[string]string{"b": "new b", "d": "old c", "dir/f": "f"} {
		e.backingIs(f, []byte(want))
	}
	if _, err := os.Lstat(e.b("a")); err == nil {
		t.Error("a is still there")
	}
}

// Lines of the journal that are missing, doubled or in another order.
func TestJournalLinesLost(t *testing.T) {
	e := pendingCache(t)
	manifest, err := os.ReadFile(e.file("manifest"))
	must(t, err)
	good, err := os.ReadFile(e.file("journal"))
	must(t, err)
	lines := strings.SplitAfter(strings.TrimSuffix(string(good), "\n"), "\n")
	lines[len(lines)-1] += "\n"
	n := len(lines)
	if n < 6 {
		t.Fatalf("%d lines", n)
	}
	try := func(clean bool, what string, ls ...string) {
		t.Helper()
		if clean {
			must(t, os.WriteFile(e.file("manifest"), manifest, 0600))
		} else {
			os.Remove(e.file("manifest"))
		}
		must(t, os.WriteFile(e.file("journal"), []byte(strings.Join(ls, "")), 0600))
		e.refused(fmt.Sprintf("clean %v: %s", clean, what))
	}
	without := func(i, j int) []string { return append(append([]string{}, lines[:i]...), lines[j:]...) }
	for _, clean := range []bool{true, false} {
		for i := range n - 1 {
			try(clean, fmt.Sprintf("line %d lost", i), without(i, i+1)...)
			swapped := append([]string{}, lines...)
			swapped[i], swapped[i+1] = swapped[i+1], swapped[i]
			try(clean, fmt.Sprintf("lines %d and %d swapped", i, i+1), swapped...)
			try(clean, fmt.Sprintf("line %d twice", i), append(append([]string{}, lines[:i+1]...), lines[i:]...)...)
			if i < n-2 {
				try(clean, fmt.Sprintf("lines %d and %d lost", i, i+1), without(i, i+2)...)
			}
		}
		// A line of an older version among them.
		plain := append([]string{}, lines...)
		plain[2] = plainJournal([]byte(plain[2]))
		try(clean, "line 2 without checksum", plain...)
	}
	// Only the manifest tells that the end is lost.
	try(true, "last line lost", lines[:n-1]...)
	try(true, "all lost")
	must(t, os.WriteFile(e.file("manifest"), manifest, 0600))
	must(t, os.Remove(e.file("journal")))
	e.refused("no journal")
	try(true, "half a line lost", string(good[:len(good)-20]))
	must(t, os.WriteFile(e.file("journal"), good, 0600))
	e.unspoiled(manifest)
}

// With --force, a journal with a lost line is used, held, and gets a right
// chain.
func TestJournalForce(t *testing.T) {
	e := pendingCache(t)
	b, err := os.ReadFile(e.file("journal"))
	must(t, err)
	lines := strings.SplitAfter(string(b), "\n")
	must(t, os.WriteFile(e.file("journal"), []byte(strings.Join(append(lines[:1:1], lines[2:]...), "")), 0600))
	e.refused("line 1 lost")
	e.cfg.Force = true
	e.mount()
	e.cfg.Force = false
	e.isHeld("damaged", "missing or in another order")
	if s, err := scanJournal(e.file("journal")); err != nil || len(s.bad) > 0 || len(s.good) != len(lines)-2 {
		t.Fatalf("%+v %v", s, err)
	}
	e.ctl("resume")
	e.sync()
	e.backingIs("d", []byte("old c"))
}

// What a crash leaves after lines with checksums is no damage.
func TestTornSealedJournal(t *testing.T) {
	e := pendingCache(t)
	os.Remove(e.file("manifest"))
	os.Remove(e.file("clean"))
	good, err := os.ReadFile(e.file("journal"))
	must(t, err)
	next, _ := sealLine([]byte(`{"s":99,"t":5,"o":"unlink","p":"b"}`), 1)
	for i := range next[:len(next)-1] {
		must(t, os.WriteFile(e.file("journal"), append(bytes.Clone(good), next[:i]...), 0600))
		if s, err := scanJournal(e.file("journal")); err != nil || len(s.bad) > 0 {
			t.Fatalf("%d bytes of the next line: %+v %v", i, s, err)
		}
	}
	must(t, os.WriteFile(e.file("journal"), append(append(bytes.Clone(good), next[:9]...), make([]byte, 5000)...), 0600))
	e.mount()
	if h := e.fs.hold.Load(); h != nil {
		t.Fatal(h)
	}
	e.sync()
	e.backingIs("b", []byte("new b"))
}

// Files that the manifest knows and that are gone.
func TestManifest(t *testing.T) {
	t.Run("paused", func(t *testing.T) {
		e := pendingCache(t)
		e.cfg.FlushDelay = time.Millisecond
		must(t, e.mustNew().removeAll("hold"))
		e.mount()
		e.ctl("pause")
		e.unmount()
		must(t, os.Remove(e.file("paused")))
		e.mount()
		if !e.fs.paused.Load() || !e.exists("paused") {
			t.Fatal("not paused again")
		}
		e.ctl("resume")
		e.flushesAlone()
		e.unmount()
		e.mount()
		if e.fs.paused.Load() {
			t.Error("still paused")
		}
	})
	t.Run("journal.pos", func(t *testing.T) {
		e := newEnv(t, Config{})
		e.mount()
		must(t, os.WriteFile(e.m("f"), []byte("f"), 0644))
		e.sync()
		must(t, os.WriteFile(e.m("g"), []byte("g"), 0644))
		e.unmount()
		must(t, os.Remove(e.file("journal.pos")))
		e.refused("journal.pos lost")
	})
	t.Run("journal.done", func(t *testing.T) {
		e := pendingCache(t)
		// As if records were done, but not the oldest.
		must(t, os.WriteFile(e.file("journal.done"), []byte(sealNum(4, ":")+"\n"+sealNum(5, ":")+"\n"), 0600))
		must(t, e.mustNewSession().writeManifest())
		for _, b := range []string{"", sealNum(4, ":") + "\n"} {
			must(t, os.WriteFile(e.file("journal.done"), []byte(b), 0600))
			e.refused("journal.done cut")
		}
		must(t, os.Remove(e.file("journal.done")))
		e.refused("journal.done lost")
	})
	t.Run("damaged", func(t *testing.T) {
		e := pendingCache(t)
		b, err := os.ReadFile(e.file("manifest"))
		must(t, err)
		b[20] ^= 1
		must(t, os.WriteFile(e.file("manifest"), b, 0600))
		e.unspoiled(b)
	})
	t.Run("copied", func(t *testing.T) {
		e := pendingCache(t)
		e.move(goCopy)
		e.mount()
		e.sync()
		e.backingIs("b", []byte("new b"))
	})
}

func (fs *FS) removeAll(names ...string) error {
	for _, n := range names {
		if err := os.RemoveAll(filepath.Join(fs.cfg.CacheDir, n)); err != nil {
			return err
		}
	}
	return nil
}

// mustNewSession is mustNew with the identity of the last mount.
func (e *env) mustNewSession() *FS {
	f := e.mustNew()
	f.ident = e.identity()
	return f
}

// journal.done has lost the line of a record: it counts as done all the
// same if a later one about the same path or file is. Else an unlink would
// remove what was made after it.
func TestJournalDoneLost(t *testing.T) {
	d := t.TempDir()
	j := openTestJournal(t, d)
	data := &Record{Op: OpData, P: "dir/f", Ino: 7}
	appendAll(t, j, mknod("first", 1), unlink("dir/f", 6), mknod("dir/f", 7), mknod("other", 8), data)
	for _, i := range []int{1, 2, 4} {
		j.pending[i].state = recRunning
		must(t, j.Done(j.pending[i], nil, 0))
	}
	must(t, j.Close())
	p := filepath.Join(d, "journal.done")
	b, err := os.ReadFile(p)
	must(t, err)
	lines := strings.SplitAfter(string(b), "\n")
	if len(lines) != 4 || !strings.HasPrefix(lines[2], "5:") {
		t.Fatalf("%q", lines)
	}
	for _, keep := range []string{string(b), "7:00000000\n" + lines[2], lines[2]} {
		must(t, os.WriteFile(p, []byte(keep), 0600))
		j, err := loadJournal(d)
		must(t, err)
		if got := pendingOps(j); !strings.Contains(got, "first") || !strings.Contains(got, "other") || strings.Contains(got, "dir/f") {
			t.Errorf("%q: pending: %s", keep, got)
		}
	}
	// Torn in a crash: 5 is not what it says.
	must(t, os.WriteFile(p, []byte("5"), 0600))
	j, err = loadJournal(d)
	must(t, err)
	if n := j.PendingCount(); n != 5 {
		t.Errorf("%d pending", n)
	}
}

// A full disk: a line that cannot be written leaves nothing behind, and
// the journal goes on when there is room.
func TestJournalDiskFull(t *testing.T) {
	d := smallDisk(t, "size=40k")
	fill := filepath.Join(d, "fill")
	must(t, os.WriteFile(fill, make([]byte, 16<<10), 0600))
	j := openTestJournal(t, d)
	n, failed := 0, 0
	for i := range 500 {
		if failed == 20 {
			must(t, os.Remove(fill))
			failed++
		}
		if err := j.Append(mknod(fmt.Sprintf("a name that takes some room %d", i), uint64(i+1))); err != nil {
			failed++
			continue
		}
		n++
		if s, err := scanJournal(j.path); err != nil || len(s.bad) > 0 || len(s.good) != n {
			t.Fatalf("after %d: %+v %v", n, s.bad, err)
		}
		if n > 200 {
			break
		}
	}
	if failed < 20 {
		t.Fatalf("the disk was not full (%d)", failed)
	}
	// No record is merged or forgotten while the disk is full, unless the
	// operation is done already. Then it is written later.
	fillDisk(t, d)
	was, want := "", ""
	for i := range 100 {
		was = pendingOps(j)
		to := fmt.Sprintf("a new name for the last file %d", i)
		if j.Append(rename(j.pending[n-1].P, to, 0)) != nil {
			want = to
			break
		}
	}
	if want == "" {
		t.Fatal("the disk was not full")
	}
	if got := pendingOps(j); got != was {
		t.Errorf("a failed append changed the records:\n%s\nwas:\n%s", got, was)
	}
	for i := 0; j.Unwritten() == 0; i++ { // there may be space for a few short lines
		want = fmt.Sprintf("the name after that %d", i)
		if err := j.AppendDone(rename(j.pending[n-1].P, want, 0)); (err == nil) != (j.Unwritten() == 0) || i == 100 {
			t.Fatalf("%v, %d not written", err, j.Unwritten())
		}
	}
	if j.Sync() == nil {
		t.Error("synced, but a line is only in memory")
	}
	must(t, os.Remove(fill))
	must(t, j.Close())
	j, err := loadJournal(d)
	must(t, err)
	if got := j.pending[n-1].P; got != want || len(j.pending) != n {
		t.Errorf("%q, want %q; %d records, want %d", got, want, len(j.pending), n)
	}
}
