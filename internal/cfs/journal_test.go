// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Unit tests of journal compaction: no FUSE needed.

func openTestJournal(t *testing.T, dir string) *Journal {
	t.Helper()
	j, err := OpenJournal(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { j.Close() })
	return j
}

func appendAll(t *testing.T, j *Journal, rs ...*Record) {
	t.Helper()
	for _, r := range rs {
		if err := j.Append(r); err != nil {
			t.Fatal(err)
		}
	}
}

// pendingOps describes the pending records as "op p" or "op p p2".
func pendingOps(j *Journal) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []string
	for _, r := range j.pending {
		s := r.Op + " " + r.P
		if r.P2 != "" {
			s += " " + r.P2
		}
		out = append(out, s)
	}
	return strings.Join(out, ", ")
}

func wantOps(t *testing.T, j *Journal, want ...string) {
	t.Helper()
	if got := pendingOps(j); got != strings.Join(want, ", ") {
		t.Fatalf("pending:\n got  %s\n want %s", got, strings.Join(want, ", "))
	}
}

func checkCounters(t *testing.T, j *Journal) {
	t.Helper()
	j.mu.Lock()
	defer j.mu.Unlock()
	renames, data := 0, map[uint64]int{}
	for _, r := range j.pending {
		if r.Op == OpRename {
			renames++
		}
		if r.Op == OpData {
			data[r.Ino]++
		}
	}
	if renames != j.renames {
		t.Errorf("renames = %d, counted %d", j.renames, renames)
	}
	if len(data) != len(j.dataPend) {
		t.Errorf("dataPend = %v, counted %v", j.dataPend, data)
	}
	for ino, n := range data {
		if j.dataPend[ino] != n {
			t.Errorf("dataPend[%d] = %d, counted %d", ino, j.dataPend[ino], n)
		}
	}
}

// changes returns all kinds of change records of the file at p.
func changes(p string, ino uint64) []*Record {
	return []*Record{
		{Op: OpData, P: p, Ino: ino},
		{Op: OpChmod, P: p, Mode: 0600, Ino: ino},
		{Op: OpChown, P: p, Uid: 1, Gid: 1, Ino: ino},
		{Op: OpUtimes, P: p, Atime: 1, Mtime: 1, Ino: ino},
		{Op: OpSetxattr, P: p, Name: "user.a", Val: []byte("v"), Ino: ino},
		{Op: OpRmxattr, P: p, Name: "user.b", Ino: ino},
	}
}

func mknod(p string, ino uint64) *Record {
	return &Record{Op: OpMknod, P: p, Mode: 0100644, Ino: ino}
}

func unlink(p string, ino uint64) *Record {
	return &Record{Op: OpUnlink, P: p, Ino: ino}
}

func rename(a, b string, ino uint64) *Record {
	return &Record{Op: OpRename, P: a, P2: b, Ino: ino, NW: true}
}

// The user's example: backing is far behind, a file is created and
// written, thousands of other records follow, then it is removed.
// Backing never learns the file existed.
func TestCompactCreateUnlinkFarApart(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	for i := 0; i < 1000; i++ {
		appendAll(t, j, mknod(fmt.Sprintf("old/%d", i), uint64(1000+i)))
	}
	appendAll(t, j, mknod("tmp/x", 5))
	appendAll(t, j, changes("tmp/x", 5)...)
	for i := 0; i < 4000; i++ {
		appendAll(t, j, &Record{Op: OpData, P: fmt.Sprintf("old/%d", i%1000), Ino: uint64(1000 + i%1000)})
	}
	appendAll(t, j, &Record{Op: OpChmod, P: "tmp/x", Mode: 0644, Ino: 5})
	before := j.Merged()
	appendAll(t, j, unlink("tmp/x", 5))
	if got := pendingOps(j); strings.Contains(got, "tmp/x") {
		t.Fatalf("records of tmp/x left: %s", got)
	}
	if n := j.PendingCount(); n != 5000 {
		t.Fatalf("%d pending, want 5000", n)
	}
	if d := j.Merged() - before; d != 9 {
		t.Fatalf("merged %d, want 9 (create, 7 changes, unlink)", d)
	}
	if j.HasData(5) {
		t.Fatal("data of the removed file still counted")
	}
	checkCounters(t, j)
}

// Records of other objects, also in the same directory, stay.
func TestCompactCreateUnlinkKeepsOthers(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("d/x", 5),
		mknod("d/y", 6),
		&Record{Op: OpData, P: "d/x", Ino: 5},
		&Record{Op: OpData, P: "d/y", Ino: 6},
		&Record{Op: OpChmod, P: "d", Mode: 0700, Ino: 2},
		&Record{Op: OpUtimes, P: "", Ino: 1},
		&Record{Op: OpSetxattr, P: "d", Name: "user.x", Ino: 2},
		unlink("d/x", 5),
	)
	wantOps(t, j, "mknod d/y", "data d/y", "chmod d", "utimes ", "setxattr d")
	checkCounters(t, j)
}

// The file was renamed (twice, the second time to another directory)
// before it was removed: it is followed by its path back to its
// create.
func TestCompactCreateUnlinkAfterRename(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j, mknod("a", 5))
	appendAll(t, j, changes("a", 5)...)
	appendAll(t, j,
		mknod("a2", 6), // keeps the renames from being merged
		rename("a", "b", 5),
		&Record{Op: OpData, P: "a2", Ino: 6},
	)
	appendAll(t, j, changes("b", 5)...)
	appendAll(t, j,
		mknod("a", 7), // a new file at the old name
		rename("b", "d/c", 5),
		&Record{Op: OpChmod, P: "d/c", Mode: 0600, Ino: 5},
		unlink("d/c", 5),
	)
	wantOps(t, j, "mknod a2", "data a2", "mknod a")
	checkCounters(t, j)
}

// A rename merged with the create (nothing in between) is cancelled
// as well.
func TestCompactCreateRenameUnlink(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j, mknod("a", 5), rename("a", "b", 5), unlink("b", 5))
	wantOps(t, j)
	checkCounters(t, j)
}

// The directory holding the file was renamed (several levels up, and
// twice) before the file was removed: the directory renames stay, the
// file never reaches backing.
func TestCompactCreateUnlinkAfterDirRename(t *testing.T) {
	for _, withMkdir := range []bool{false, true} {
		t.Run(fmt.Sprint("mkdir=", withMkdir), func(t *testing.T) {
			j := openTestJournal(t, t.TempDir())
			var want []string
			if withMkdir {
				appendAll(t, j, &Record{Op: OpMkdir, P: "d", Mode: 0755, Ino: 10})
				want = append(want, "mkdir d")
			}
			appendAll(t, j, mknod("d/sub/x", 5))
			appendAll(t, j, changes("d/sub/x", 5)...)
			appendAll(t, j,
				rename("d", "e", 10),
				&Record{Op: OpChmod, P: "e", Mode: 0700, Ino: 10},
				&Record{Op: OpData, P: "e/sub/x", Ino: 5},
				rename("e/sub", "f", 11),
				&Record{Op: OpUtimes, P: "f", Ino: 11},
				unlink("f/x", 5),
			)
			want = append(want, "rename d e", "chmod e", "rename e/sub f", "utimes f")
			wantOps(t, j, want...)
			checkCounters(t, j)
		})
	}
}

// A hard link made in between: the unlink only removes one name, the
// file stays, nothing is cancelled.
func TestCompactUnlinkWithHardLink(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpData, P: "a", Ino: 5},
		&Record{Op: OpLink, P: "b", P2: "a", Ino: 5},
		&Record{Op: OpData, P: "b", Ino: 5},
		unlink("a", 5),
	)
	wantOps(t, j, "mknod a", "data a", "link b a", "data b", "unlink a")
	// b got a change via its own name, which must reach the file.
	appendAll(t, j, unlink("b", 5))
	wantOps(t, j, "mknod a", "data a", "link b a", "data b", "unlink a", "unlink b")
	checkCounters(t, j)
}

// A hard link of a renamed file: the link names the file by the name
// it had then.
func TestCompactUnlinkWithHardLinkAfterRename(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpData, P: "a", Ino: 5},
		rename("a", "b", 5),
		&Record{Op: OpLink, P: "c", P2: "b", Ino: 5},
		rename("b", "d", 5),
		unlink("d", 5),
	)
	wantOps(t, j, "mknod a", "data a", "rename a b", "link c b", "rename b d", "unlink d")
	checkCounters(t, j)
}

// A second name made and removed again never needs to exist; the file
// stays under its first name. After that the file itself can go.
func TestCompactLinkUnlink(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		&Record{Op: OpLink, P: "b", P2: "a", Ino: 5}, // a is in backing
		&Record{Op: OpData, P: "a", Ino: 5},
		rename("b", "c", 5),
		unlink("c", 5),
	)
	wantOps(t, j, "data a")
	checkCounters(t, j)

	j = openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpLink, P: "b", P2: "a", Ino: 5},
		unlink("b", 5),
		&Record{Op: OpData, P: "a", Ino: 5},
		unlink("a", 5),
	)
	wantOps(t, j)
	checkCounters(t, j)
}

// A record about the file's inode under a name that was not followed
// (it should not happen) stops the cancellation.
func TestCompactUnlinkInodeElsewhere(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpData, P: "zz", Ino: 5},
		unlink("a", 5),
	)
	wantOps(t, j, "mknod a", "data zz", "unlink a")

	// The create is of another inode than the unlink.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j, mknod("a", 5), unlink("a", 6))
	wantOps(t, j, "mknod a", "unlink a")

	// Without inodes (symlinks, journals of older versions) the path
	// alone decides.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j,
		&Record{Op: OpSymlink, P: "a", Name: "t"},
		&Record{Op: OpRename, P: "a", P2: "b", NW: true},
		&Record{Op: OpChown, P: "b", Uid: 1},
		unlink("b", 0),
	)
	wantOps(t, j)
}

// A rename that replaced something becomes the removal of what it
// replaced; renames that swapped something must stay, so the create
// must too.
func TestCompactUnlinkAfterReplacingRename(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpRename, P: "a", P2: "b", Ino: 5, RIno: 4}, // b existed
		unlink("b", 5),
	)
	// The rename's seq, now removing what was at b.
	wantOps(t, j, "unlink b")
	if r := j.Head(); r.Seq != 2 || r.Ino != 4 {
		t.Fatalf("got %+v", r)
	}
	checkCounters(t, j)

	j = openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpRename, P: "a", P2: "b", Ino: 5, Flags: renameExchange},
		unlink("b", 5),
	)
	wantOps(t, j, "mknod a", "rename a b", "unlink b")

	// RENAME_NOREPLACE only ever moves onto a new name.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpData, P: "a", Ino: 5},
		&Record{Op: OpRename, P: "a", P2: "b", Ino: 5, Flags: renameNoreplace, NW: true},
		unlink("b", 5),
	)
	wantOps(t, j)

	// A directory above it swapped with another one.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("d/a", 5),
		&Record{Op: OpRename, P: "d", P2: "e", Ino: 10, Flags: renameExchange},
		unlink("e/a", 5),
	)
	wantOps(t, j, "mknod d/a", "rename d e", "unlink e/a")
}

// The create is running or done in backing: the unlink must follow.
func TestCompactUnlinkCreateInFlight(t *testing.T) {
	all := func(*Record) bool { return true }
	for _, state := range []string{"running", "applied", "popped"} {
		t.Run(state, func(t *testing.T) {
			j := openTestJournal(t, t.TempDir())
			appendAll(t, j, mknod("other", 9), mknod("a", 5))
			o := j.Next(100, all)
			c := j.Next(100, all)
			if o == nil || o.P != "other" || c == nil || c.P != "a" {
				t.Fatalf("handed out %+v, %+v", o, c)
			}
			if state != "running" {
				must(t, j.Done(c, nil, 0)) // out of order
			}
			if state == "popped" {
				must(t, j.Done(o, nil, 0))
			}
			appendAll(t, j, &Record{Op: OpData, P: "a", Ino: 5}, unlink("a", 5))
			want := []string{"mknod other", "mknod a", "data a", "unlink a"}
			if state == "popped" {
				want = want[2:]
			}
			wantOps(t, j, want...)
			checkCounters(t, j)
		})
	}
}

// A change of the file that is being uploaded right now: the create is
// done, so nothing is cancelled.
func TestCompactUnlinkDataInFlight(t *testing.T) {
	all := func(*Record) bool { return true }
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j, mknod("a", 5), &Record{Op: OpData, P: "a", Ino: 5})
	c := j.Next(100, all)
	must(t, j.Done(c, nil, 0))
	d := j.Next(100, all)
	if d == nil || d.Op != OpData {
		t.Fatalf("got %+v, want the data record", d)
	}
	appendAll(t, j, unlink("a", 5))
	wantOps(t, j, "data a", "unlink a")
}

// rmdir: the directory was made, renamed, changed, and a file in it
// came and went.
func TestCompactMkdirRmdir(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		&Record{Op: OpMkdir, P: "d", Mode: 0755, Ino: 10},
		&Record{Op: OpChmod, P: "d", Mode: 0700, Ino: 10},
		mknod("d/x", 5),
		&Record{Op: OpData, P: "d/x", Ino: 5},
		rename("d", "e", 10),
		unlink("e/x", 5),
		&Record{Op: OpUtimes, P: "e", Ino: 10},
		&Record{Op: OpRmdir, P: "e", Ino: 10},
	)
	wantOps(t, j)
	checkCounters(t, j)

	// Something inside that is still pending: keep all.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j,
		&Record{Op: OpMkdir, P: "d", Mode: 0755, Ino: 10},
		&Record{Op: OpLink, P: "d/x", P2: "y", Ino: 5},
		rename("d/x", "z", 5),
		&Record{Op: OpRmdir, P: "d", Ino: 10},
	)
	wantOps(t, j, "mkdir d", "link d/x y", "rename d/x z", "rmdir d")
}

// A cancellation is written as one line, whatever it cancels: a torn
// write keeps all of it or nothing, and a reload gives the same pending
// records.
func TestCompactRemoveOnDisk(t *testing.T) {
	for _, withRename := range []bool{false, true} {
		t.Run(fmt.Sprint("rename=", withRename), func(t *testing.T) {
			dir := t.TempDir()
			j, err := OpenJournal(dir)
			must(t, err)
			appendAll(t, j, mknod("keep", 9), mknod("a", 5), &Record{Op: OpData, P: "a", Ino: 5})
			p := "a"
			if withRename {
				appendAll(t, j, rename("a", "b", 5), &Record{Op: OpChmod, P: "b", Ino: 5})
				p = "b"
			}
			appendAll(t, j, unlink(p, 5))
			must(t, j.Close())

			lines := journalLines(t, dir)
			last := lines[len(lines)-1]
			want := `"o":"noop","p":"","c":[2]}`
			if withRename {
				want = `"o":"noop","p":"","c":[4,3,2]}`
			}
			if len(lines) != 4+2*boolInt(withRename) || !strings.HasSuffix(last, want) {
				t.Fatalf("journal:\n%s", strings.Join(lines, "\n"))
			}
			for _, l := range lines {
				if strings.Contains(l, `"o":"unlink"`) {
					t.Fatal("unlink written")
				}
			}

			j = openTestJournal(t, dir)
			wantOps(t, j, "mknod keep")
			checkCounters(t, j)
		})
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// journalLines returns the lines of the journal file in dir, without their
// checksums.
func journalLines(t *testing.T, dir string) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "journal"))
	must(t, err)
	return strings.Split(strings.TrimSuffix(plainJournal(b), "\n"), "\n")
}

// Journals written without compaction (older versions) are compacted
// when loaded.
func TestCompactRemoveAtLoad(t *testing.T) {
	noCompactOnAppend = true
	dir := t.TempDir()
	j, err := OpenJournal(dir)
	if err != nil {
		noCompactOnAppend = false
		t.Fatal(err)
	}
	appendAll(t, j,
		&Record{Op: OpMkdir, P: "d", Ino: 10},
		mknod("d/x", 5),
		&Record{Op: OpData, P: "d/x", Ino: 5},
		rename("d", "e", 10),
		rename("e/x", "y", 5),
		&Record{Op: OpLink, P: "l", P2: "y", Ino: 5},
		unlink("l", 5),
		&Record{Op: OpUtimes, P: "y", Ino: 5},
		unlink("y", 5),
	)
	noCompactOnAppend = false
	wantOps(t, j, "mkdir d", "mknod d/x", "data d/x", "rename d e", "rename e/x y", "link l y", "unlink l", "utimes y", "unlink y")
	must(t, j.Close())
	j = openTestJournal(t, dir)
	wantOps(t, j, "mkdir d", "rename d e")
	checkCounters(t, j)
}

// ---- A model of backing, to replay journals in ----

// simObj is an object in the model of backing.
type simObj struct {
	kind   byte   // 'f' file, 'd' directory, 'l' symlink
	data   uint64 // the inode whose content was uploaded last
	at, mt int64
	mode   uint32
	ino    uint64 // in the model of the cache only, not compared
}

// simFS maps paths to objects; hard links share an object.
type simFS map[string]*simObj

func (s simFS) clone() simFS {
	c := simFS{}
	seen := map[*simObj]*simObj{}
	for p, o := range s {
		if seen[o] == nil {
			x := *o
			seen[o] = &x
		}
		c[p] = seen[o]
	}
	return c
}

func (s simFS) String() string {
	var out []string
	for p, o := range s {
		out = append(out, fmt.Sprintf("%s=%c/%d/%d/%d/%o", p, o.kind, o.data, o.at, o.mt, o.mode))
	}
	sort.Strings(out)
	return strings.Join(out, " ")
}

func (s simFS) hasChildren(p string) bool {
	for q := range s {
		if strictlyBelow(q, p) {
			return true
		}
	}
	return false
}

func (s simFS) parentOK(p string) error {
	if d := parentPath(p); d != "" && (s[d] == nil || s[d].kind != 'd') {
		return fmt.Errorf("no directory %q", d)
	}
	return nil
}

// apply replays r the way the flusher does (applyNS, upload). It is
// strict where the flusher is lenient after a crash: a rename or an
// upload of a missing object is an error, as is anything the flusher
// would retry for ever.
func (s simFS) apply(r *Record) error {
	switch r.Op {
	case OpNoop:
	case OpMkdir, OpMknod, OpSymlink:
		if s[r.P] != nil {
			return nil // EEXIST ignored, O_CREAT opens it
		}
		if err := s.parentOK(r.P); err != nil {
			return err
		}
		k := byte('f')
		if r.Op == OpMkdir {
			k = 'd'
		} else if r.Op == OpSymlink {
			k = 'l'
		}
		s[r.P] = &simObj{kind: k, mode: r.Mode & 07777, ino: r.Ino}
	case OpLink:
		if s[r.P] != nil {
			return nil
		}
		if s[r.P2] == nil {
			return fmt.Errorf("link to missing %q", r.P2)
		}
		s[r.P] = s[r.P2]
	case OpUnlink:
		if o := s[r.P]; o != nil && o.kind == 'd' {
			return fmt.Errorf("unlink of directory %q", r.P)
		}
		delete(s, r.P)
	case OpRmdir:
		if o := s[r.P]; o != nil {
			if o.kind != 'd' || s.hasChildren(r.P) {
				return fmt.Errorf("rmdir %q", r.P)
			}
		}
		delete(s, r.P)
	case OpRename:
		src, dst := s[r.P], s[r.P2]
		if src == nil {
			return fmt.Errorf("rename of missing %q", r.P)
		}
		if err := s.parentOK(r.P2); err != nil {
			return err
		}
		if r.Flags&renameExchange != 0 {
			if dst == nil {
				return fmt.Errorf("exchange with missing %q", r.P2)
			}
			m := simFS{}
			for q, o := range s {
				if n, ok := replacePrefix(q, r.P, r.P2); ok {
					m[n] = o
				} else if n, ok := replacePrefix(q, r.P2, r.P); ok {
					m[n] = o
				} else {
					m[q] = o
				}
			}
			for q := range s {
				delete(s, q)
			}
			for q, o := range m {
				s[q] = o
			}
			return nil
		}
		if dst != nil {
			if r.Flags&renameNoreplace != 0 {
				return fmt.Errorf("rename: %q exists", r.P2)
			}
			if src == dst {
				return nil // two names of one file: nothing happens
			}
			if (src.kind == 'd') != (dst.kind == 'd') || dst.kind == 'd' && s.hasChildren(r.P2) {
				return fmt.Errorf("rename %q over %q", r.P, r.P2)
			}
			delete(s, r.P2)
		}
		m := map[string]*simObj{}
		for q, o := range s {
			if n, ok := replacePrefix(q, r.P, r.P2); ok {
				m[n] = o
				delete(s, q)
			}
		}
		for q, o := range m {
			s[q] = o
		}
	case OpData:
		o := s[r.P]
		if o == nil || o.kind != 'f' {
			return fmt.Errorf("data for missing %q", r.P)
		}
		o.data = r.Ino
	case OpUtimes:
		if o := s[r.P]; o != nil {
			if !r.AOmit {
				o.at = r.Atime
			}
			if !r.MOmit {
				o.mt = r.Mtime
			}
		}
	case OpChmod:
		if o := s[r.P]; o != nil {
			o.mode = r.Mode & 07777
		}
	case OpChown, OpSetxattr, OpRmxattr:
	default:
		return fmt.Errorf("unknown op %q", r.Op)
	}
	return nil
}

// replay applies rs to a copy of init.
func replay(init simFS, rs []*Record) (simFS, error) {
	s := init.clone()
	for _, r := range rs {
		if err := s.apply(r); err != nil {
			return s, fmt.Errorf("seq %d %s %s %s: %v", r.Seq, r.Op, r.P, r.P2, err)
		}
	}
	return s, nil
}

func pendingCopy(j *Journal) []*Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []*Record
	for _, r := range j.pending {
		x := *r
		out = append(out, &x)
	}
	return out
}

func cloneRecords(rs []*Record) []*Record {
	out := make([]*Record, len(rs))
	for i, r := range rs {
		x := *r
		out[i] = &x
	}
	return out
}

// checkCompaction appends recs (compacted as they come) and checks that
// replaying what is pending gives the same backing as replaying all of
// recs, from init. Then it cuts the journal file at every line end and
// in the middle of every line, as a crash can, and checks that loading
// it gives a journal that replays to the same as the records appended
// before the cut. It returns the journal, open.
func checkCompaction(t *testing.T, init simFS, recs []*Record) *Journal {
	t.Helper()
	want, err := replay(init, recs)
	if err != nil {
		t.Fatalf("uncompacted: %v", err)
	}
	dir := t.TempDir()
	j := openTestJournal(t, dir)
	var ends []int64
	for _, r := range cloneRecords(recs) {
		must(t, j.Append(r))
		fi, err := os.Stat(filepath.Join(dir, "journal"))
		must(t, err)
		if len(ends) > 0 && fi.Size() <= ends[len(ends)-1] {
			t.Fatalf("append of %s %s wrote no line", r.Op, r.P)
		}
		ends = append(ends, fi.Size())
	}
	got, err := replay(init, pendingCopy(j))
	if err != nil {
		t.Fatalf("compacted: %v\npending: %s", err, pendingOps(j))
	}
	if got.String() != want.String() {
		t.Fatalf("backing differs:\n compacted   %s\n uncompacted %s\n pending: %s", got, want, pendingOps(j))
	}
	checkCounters(t, j)

	b, err := os.ReadFile(filepath.Join(dir, "journal"))
	must(t, err)
	var cuts []int64
	prev := int64(0)
	for _, e := range ends {
		cuts = append(cuts, (prev+e)/2, e-1, e)
		prev = e
	}
	for _, c := range cuts {
		n := 0 // records whose line is complete (the newline may be missing)
		for n < len(ends) && ends[n]-1 <= c {
			n++
		}
		d := t.TempDir()
		must(t, os.WriteFile(filepath.Join(d, "journal"), b[:c], 0600))
		jc, err := OpenJournal(d)
		must(t, err)
		w, err := replay(init, recs[:n])
		if err != nil {
			t.Fatal(err)
		}
		g, err := replay(init, pendingCopy(jc))
		if err != nil {
			t.Fatalf("cut at %d (%d records): %v\npending: %s", c, n, err, pendingOps(jc))
		}
		if g.String() != w.String() {
			t.Fatalf("cut at %d (%d records): backing differs:\n loaded %s\n want   %s", c, n, g, w)
		}
		checkCounters(t, jc)
		jc.Close()
	}
	return j
}

// ---- A rename that replaces a file is an unlink of that file ----

func renameOver(a, b string, ino, rino uint64) *Record {
	return &Record{Op: OpRename, P: a, P2: b, Ino: ino, RIno: rino}
}

func data(p string, ino uint64) *Record {
	return &Record{Op: OpData, P: p, Ino: ino}
}

// The replaced file never reaches backing; the rename stays and moves
// onto a free name.
func TestCompactReplace(t *testing.T) {
	init := simFS{"d": {kind: 'd'}}
	j := checkCompaction(t, init, []*Record{
		mknod("d/t1", 5), data("d/t1", 5),
		rename("d/t1", "d/f", 5),
		&Record{Op: OpChmod, P: "d/f", Mode: 0600, Ino: 5},
		mknod("d/other", 7), data("d/other", 7),
		mknod("d/t2", 6), data("d/t2", 6),
		renameOver("d/t2", "d/f", 6, 5),
	})
	wantOps(t, j, "mknod d/other", "data d/other", "mknod d/t2", "data d/t2", "rename d/t2 d/f")
	if j.Merged() != 4 {
		t.Fatalf("merged %d", j.Merged())
	}

	// The file at f is in backing: nothing to cancel, the rename
	// replaces it there.
	init = simFS{"d": {kind: 'd'}, "d/f": {kind: 'f', data: 1}}
	j = checkCompaction(t, init, []*Record{
		data("d/f", 1),
		mknod("d/t2", 6), data("d/t2", 6),
		renameOver("d/t2", "d/f", 6, 1),
	})
	wantOps(t, j, "data d/f", "mknod d/t2", "data d/t2", "rename d/t2 d/f")
}

// "write tmp; mv cur cur.old; mv -n tmp cur" over and over while
// backing is far behind: only the last two versions reach backing,
// with one unlink of the first .old in backing. Also with renames
// without RENAME_NOREPLACE and without the replaced inode (journals of
// older versions), and with old/new versions that existed in backing.
func TestCompactReplaceCycle(t *testing.T) {
	for _, mode := range []string{"noreplace", "plain", "noino"} {
		for _, inBacking := range []bool{false, true} {
			t.Run(fmt.Sprint(mode, " backing=", inBacking), func(t *testing.T) {
				init := simFS{"v": {kind: 'd'}}
				cur := uint64(0) // inode at v/cur
				var recs []*Record
				if inBacking {
					init["v/cur"] = &simObj{kind: 'f', data: 1}
					init["v/cur.old"] = &simObj{kind: 'f', data: 2}
					cur = 1
				}
				old := uint64(2)
				for i := uint64(10); i < 40; i++ {
					tmp := fmt.Sprint("v/cur.", i)
					recs = append(recs, &Record{Op: OpUtimes, P: "v/stamp", Atime: int64(i), Mtime: int64(i), Ino: 3},
						mknod(tmp, i), data(tmp, i))
					if cur != 0 {
						r := &Record{Op: OpRename, P: "v/cur", P2: "v/cur.old", Ino: cur, NW: old == 0}
						if !r.NW && mode != "noino" {
							r.RIno = old
						}
						recs = append(recs, r)
						old = cur
					}
					r := rename(tmp, "v/cur", i)
					if mode == "noreplace" {
						r.Flags = renameNoreplace
					}
					if mode == "noino" {
						r.Ino = 0
					}
					recs = append(recs, r)
					cur = i
				}
				init["v/stamp"] = &simObj{kind: 'f'}
				j := checkCompaction(t, init, recs)
				ops := pendingOps(j)
				// The utimes, the first rename to cur.old (or its
				// unlink), and the last two cycles.
				if n := j.PendingCount(); n > 10 {
					t.Fatalf("%d pending: %s", n, ops)
				}
				for i := 10; i < 38; i++ {
					if strings.Contains(ops, fmt.Sprint("v/cur.", i, " ")) || strings.HasSuffix(ops, fmt.Sprint("v/cur.", i)) {
						t.Fatalf("cur.%d left: %s", i, ops)
					}
				}
				t.Logf("%s", ops)
			})
		}
	}
}

// What is not cancelled.
func TestCompactReplaceKeeps(t *testing.T) {
	init := simFS{"d": {kind: 'd'}, "x": {kind: 'f'}, "zz": {kind: 'f'}}
	for _, tc := range []struct {
		name string
		recs []*Record
		want []string
	}{
		{"hard link to it", []*Record{
			mknod("a", 5), &Record{Op: OpLink, P: "b", P2: "a", Ino: 5},
			mknod("t", 6), renameOver("t", "a", 6, 5),
		}, []string{"mknod a", "link b a", "mknod t", "rename t a"}},
		{"hard link of it after a rename", []*Record{
			mknod("a", 5), data("a", 5), rename("a", "c", 5), &Record{Op: OpLink, P: "b", P2: "c", Ino: 5},
			mknod("t", 6), renameOver("t", "c", 6, 5),
		}, []string{"mknod a", "data a", "rename a c", "link b c", "mknod t", "rename t c"}},
		// rename(2) of two names of one file does nothing.
		{"two names of one file", []*Record{
			mknod("a", 5), &Record{Op: OpLink, P: "b", P2: "a", Ino: 5},
			&Record{Op: OpRename, P: "a", P2: "b", Ino: 5},
		}, []string{"mknod a", "link b a", "rename a b"}},
		{"two names, inode of the link unknown", []*Record{
			&Record{Op: OpLink, P: "b", P2: "x"},
			&Record{Op: OpRename, P: "x", P2: "b"},
		}, []string{"link b x", "rename x b"}},
		{"exchange", []*Record{
			mknod("a", 5), mknod("t", 6),
			&Record{Op: OpRename, P: "t", P2: "a", Ino: 6, Flags: renameExchange},
		}, []string{"mknod a", "mknod t", "rename t a"}},
		{"exchange in its past", []*Record{
			mknod("a", 5), mknod("c", 7),
			&Record{Op: OpRename, P: "a", P2: "c", Ino: 5, Flags: renameExchange},
			mknod("t", 6), renameOver("t", "c", 6, 5),
		}, []string{"mknod a", "mknod c", "rename a c", "mknod t", "rename t c"}},
		{"another inode", []*Record{
			mknod("a", 5), mknod("t", 6), renameOver("t", "a", 6, 9),
		}, []string{"mknod a", "mknod t", "rename t a"}},
		{"the inode under another name", []*Record{
			mknod("a", 5), data("zz", 5), mknod("t", 6), renameOver("t", "a", 6, 5),
		}, []string{"mknod a", "data zz", "mknod t", "rename t a"}},
		{"not created here", []*Record{
			data("x", 5), mknod("t", 6), renameOver("t", "x", 6, 5),
		}, []string{"data x", "mknod t", "rename t x"}},
		{"directory with something pending inside", []*Record{
			&Record{Op: OpMkdir, P: "d/e", Ino: 10}, mknod("d/e/f", 5), &Record{Op: OpUnlink, P: "d/e/f", Ino: 5, Pd: 10},
			mknod("d/e/g", 11), data("d/e/g", 11), rename("d/e/g", "d/g", 11),
			&Record{Op: OpMkdir, P: "d/n", Ino: 12},
			&Record{Op: OpRename, P: "d/n", P2: "d/e", Ino: 12, RIno: 10},
		}, []string{"mkdir d/e", "mknod d/e/g", "data d/e/g", "rename d/e/g d/g", "mkdir d/n", "rename d/n d/e"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := checkCompaction(t, init, tc.recs)
			wantOps(t, j, tc.want...)
		})
	}
}

// A replaced directory that only had its own changes goes too.
func TestCompactReplaceDir(t *testing.T) {
	init := simFS{"d": {kind: 'd'}}
	j := checkCompaction(t, init, []*Record{
		&Record{Op: OpMkdir, P: "d/e", Mode: 0755, Ino: 10},
		&Record{Op: OpChmod, P: "d/e", Mode: 0700, Ino: 10},
		mknod("d/e/f", 5), unlink("d/e/f", 5), // cancelled
		rename("d/e", "d/e2", 10),
		&Record{Op: OpMkdir, P: "d/n", Mode: 0755, Ino: 12},
		&Record{Op: OpRename, P: "d/n", P2: "d/e2", Ino: 12, RIno: 10},
	})
	wantOps(t, j, "mkdir d/n", "rename d/n d/e2")

	// Moved over an empty directory in backing first: that one is
	// removed with rmdir.
	init = simFS{"d": {kind: 'd'}, "d/old": {kind: 'd'}}
	j = checkCompaction(t, init, []*Record{
		&Record{Op: OpMkdir, P: "d/e", Ino: 10},
		&Record{Op: OpRename, P: "d/e", P2: "d/old", Ino: 10, RIno: 3},
		&Record{Op: OpMkdir, P: "d/n", Ino: 12},
		&Record{Op: OpRename, P: "d/n", P2: "d/old", Ino: 12, RIno: 10},
	})
	wantOps(t, j, "rmdir d/old", "mkdir d/n", "rename d/n d/old")
}

// A file that was moved over another one (several times, and with its
// directory) and then removed: each of those renames becomes the
// removal of what it replaced, at the same place in the queue.
func TestCompactRemoveAfterReplacingRenames(t *testing.T) {
	init := simFS{"d": {kind: 'd'}, "d/b": {kind: 'f', data: 1}, "d/c": {kind: 'f', data: 2}, "d/keep": {kind: 'f'}}
	j := checkCompaction(t, init, []*Record{
		mknod("d/a", 5), data("d/a", 5),
		renameOver("d/a", "d/b", 5, 1),
		&Record{Op: OpLink, P: "d/c2", P2: "d/c", Ino: 2}, // c lives on as c2
		data("d/b", 5),
		renameOver("d/b", "d/c", 5, 2),
		rename("d", "e", 20),
		&Record{Op: OpUtimes, P: "e/c", Ino: 5},
		unlink("e/c", 5),
	})
	wantOps(t, j, "unlink d/b", "link d/c2 d/c", "unlink d/c", "rename d e")

	// A rename that replaced a file removed just before: nothing to
	// remove.
	init = simFS{"d": {kind: 'd'}, "d/b": {kind: 'f', data: 1}}
	j = checkCompaction(t, init, []*Record{
		unlink("d/b", 1),
		mknod("d/b", 4), // created here and replaced below: cancelled
		mknod("d/a", 5),
		renameOver("d/a", "d/b", 5, 4),
		unlink("d/b", 5),
	})
	wantOps(t, j, "unlink d/b")
}

// A record about the replaced file is running or done: its create is on
// its way to backing, so nothing is cancelled.
func TestCompactReplaceInFlight(t *testing.T) {
	for i, which := range []string{"create", "data", "rename", "chmod"} {
		for _, state := range []int{recRunning, recApplied} {
			t.Run(fmt.Sprint(which, state), func(t *testing.T) {
				j := openTestJournal(t, t.TempDir())
				appendAll(t, j, mknod("a", 5), data("a", 5), rename("a", "b", 5),
					&Record{Op: OpChmod, P: "b", Mode: 0600, Ino: 5})
				j.mu.Lock()
				j.pending[i].state = state
				j.mu.Unlock()
				appendAll(t, j, mknod("t", 6), renameOver("t", "b", 6, 5))
				wantOps(t, j, "mknod a", "data a", "rename a b", "chmod b", "mknod t", "rename t b")
				checkCounters(t, j)
			})
		}
	}
}

// The line of a cancellation names records younger than its own seq,
// which may be applied already when the journal is loaded.
func TestCompactCancelBeyondApplied(t *testing.T) {
	all := func(*Record) bool { return true }
	dir := t.TempDir()
	j, err := OpenJournal(dir)
	must(t, err)
	appendAll(t, j,
		mknod("t", 5),              // 1
		mknod("x", 6),              // 2
		renameOver("t", "b", 5, 4), // 3, becomes unlink b
		data("b", 5),               // 4
		unlink("b", 5),
	)
	wantOps(t, j, "mknod x", "unlink b")
	for i := 0; i < 2; i++ {
		r := j.Next(100, all)
		must(t, j.Done(r, nil, 0))
	}
	appendAll(t, j, mknod("y", 7))
	must(t, j.Close())
	j = openTestJournal(t, dir)
	wantOps(t, j, "mknod y")
}

// ---- utimes ----

func utimesRec(p string, ino uint64, at, mt int64) *Record {
	return &Record{Op: OpUtimes, P: p, Ino: ino, Atime: at, Mtime: mt}
}

func TestCompactUtimes(t *testing.T) {
	init := simFS{"d": {kind: 'd'}, "d/f": {kind: 'f'}, "d/g": {kind: 'f'}, "D": {kind: 'd'}, "D/f": {kind: 'f'}}
	j := checkCompaction(t, init, []*Record{
		utimesRec("d/f", 5, 1, 1),
		data("d/g", 6),
		utimesRec("d/g", 6, 7, 7), // another file
		utimesRec("D/f", 8, 9, 9), // another directory
		utimesRec("d/f", 5, 2, 2),
		&Record{Op: OpUtimes, P: "d/f", Ino: 5, AOmit: true, Mtime: 3},
	})
	wantOps(t, j, "utimes d/f", "data d/g", "utimes d/g", "utimes D/f")
	if r := j.Head(); r.Seq != 1 || r.Atime != 2 || r.Mtime != 3 || r.AOmit || r.MOmit {
		t.Fatalf("merged record %+v", r)
	}

	for _, tc := range []struct {
		name string
		mid  *Record
	}{
		{"data", data("d/f", 5)},
		{"chmod", &Record{Op: OpChmod, P: "d/f", Mode: 0600, Ino: 5}},
		{"rename of it", rename("d/f", "d/h", 5)},
		{"rename onto it", renameOver("d/g", "d/f", 6, 5)},
		{"rename of the directory", rename("d", "e", 2)},
		{"the inode under another name", data("d/hardlink", 5)},
		{"link to it", &Record{Op: OpLink, P: "d/l", P2: "d/f", Ino: 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := openTestJournal(t, t.TempDir())
			appendAll(t, j, utimesRec("d/f", 5, 1, 1), tc.mid, utimesRec("d/f", 5, 2, 2))
			if n := j.PendingCount(); n != 3 {
				t.Fatalf("merged across %s: %s", tc.name, pendingOps(j))
			}
		})
	}

	// A directory: something made inside it changes its mtime.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j, utimesRec("d", 2, 1, 1), mknod("d/new", 9), utimesRec("d", 2, 2, 2))
	wantOps(t, j, "utimes d", "mknod d/new", "utimes d")

	// Running.
	j = openTestJournal(t, t.TempDir())
	appendAll(t, j, utimesRec("d/f", 5, 1, 1))
	if r := j.Next(100, func(*Record) bool { return true }); r == nil {
		t.Fatal("nothing handed out")
	}
	appendAll(t, j, utimesRec("d/f", 5, 2, 2))
	wantOps(t, j, "utimes d/f", "utimes d/f")
}

// ---- The journal of a real .vidlist updater ----

// vidlistJournal is an excerpt of a journal written by an older
// version: a list is written to .vidlist.PID, the current .vidlist is
// moved to .vidlist.old (over the one before) and the new one moved
// into place (RENAME_NOREPLACE); a stamp file is touched each time.
const vidlistJournal = `{"s":3955,"t":1797846457928359281,"o":"data","p":"video/.vidlist.3870255","i":3661956,"gn":5319767943831152864}
{"s":3956,"t":1797846457992487781,"o":"rename","p":"video/.vidlist","p2":"video/.vidlist.old","i":3660889,"pd":1216977,"p2d":1216977}
{"s":3957,"t":1797846458005205352,"o":"rename","p":"video/.vidlist.3869189","p2":"video/.vidlist","f":1,"i":3661767,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3958,"t":1797846458484483153,"o":"rename","p":"video/.vidlist","p2":"video/.vidlist.old","i":3661767,"pd":1216977,"p2d":1216977}
{"s":3959,"t":1797846458488350134,"o":"rename","p":"video/.vidlist.3870255","p2":"video/.vidlist","f":1,"i":3661956,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3960,"t":1797846793152472354,"o":"utimes","p":"video/.vidlist.update","i":1220117,"at":1797846793152437471,"mt":1797846793152437211}
{"s":3961,"t":1797846793160381140,"o":"mknod","p":"video/.vidlist.3870615","m":33204,"u":1000,"g":1000,"pd":1216977}
{"s":3962,"t":1797846796945696577,"o":"data","p":"video/.vidlist.3870615","i":3661960,"gn":3208776991223634647}
{"s":3963,"t":1797846797434734785,"o":"rename","p":"video/.vidlist","p2":"video/.vidlist.old","i":3661956,"pd":1216977,"p2d":1216977}
{"s":3964,"t":1797846797442148221,"o":"rename","p":"video/.vidlist.3870615","p2":"video/.vidlist","f":1,"i":3661960,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3965,"t":1797847847444695012,"o":"utimes","p":"video/.vidlist.update","i":1220117,"at":1797847847444469574,"mt":1797847847444469372}
{"s":3966,"t":1797847847450306502,"o":"mknod","p":"video/.vidlist.3872238","m":33204,"u":1000,"g":1000,"pd":1216977}
{"s":3967,"t":1797847850496505593,"o":"data","p":"video/.vidlist.3872238","i":3662317,"gn":5035437690168935528}
{"s":3968,"t":1797847850984042923,"o":"rename","p":"video/.vidlist","p2":"video/.vidlist.old","i":3661960,"pd":1216977,"p2d":1216977}
{"s":3969,"t":1797847850995266768,"o":"rename","p":"video/.vidlist.3872238","p2":"video/.vidlist","f":1,"i":3662317,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3970,"t":1797848179311370850,"o":"utimes","p":"video/.vidlist.update","i":1220117,"at":1797848179311343695,"mt":1797848179311343408}
{"s":3971,"t":1797848179319412534,"o":"mknod","p":"video/.vidlist.3872629","m":33204,"u":1000,"g":1000,"pd":1216977}
{"s":3972,"t":1797848181593876101,"o":"data","p":"video/.vidlist.3872629","i":3662394,"gn":12300873642443274474}
{"s":3973,"t":1797848182062739466,"o":"rename","p":"video/.vidlist","p2":"video/.vidlist.old","i":3662317,"pd":1216977,"p2d":1216977}
{"s":3974,"t":1797848182066949684,"o":"rename","p":"video/.vidlist.3872629","p2":"video/.vidlist","f":1,"i":3662394,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3975,"t":1797849117183948918,"o":"utimes","p":"Video/.vidlist.update","i":1393681,"at":1797849117183904529,"mt":1797849117183904112}
`

// vidlistHistory creates the files the excerpt starts with, as the
// same updater would have: .vidlist.old (3660800), .vidlist (3660889),
// and the two lists being written, .vidlist.3869189 (3661767) and
// .vidlist.3870255 (3661956).
const vidlistHistory = `{"s":3945,"o":"mknod","p":"video/.vidlist.3867000","m":33204,"pd":1216977}
{"s":3946,"o":"data","p":"video/.vidlist.3867000","i":3660800}
{"s":3947,"o":"rename","p":"video/.vidlist.3867000","p2":"video/.vidlist","f":1,"i":3660800,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3948,"o":"mknod","p":"video/.vidlist.3868000","m":33204,"pd":1216977}
{"s":3949,"o":"data","p":"video/.vidlist.3868000","i":3660889}
{"s":3950,"o":"rename","p":"video/.vidlist","p2":"video/.vidlist.old","i":3660800,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3951,"o":"rename","p":"video/.vidlist.3868000","p2":"video/.vidlist","f":1,"i":3660889,"pd":1216977,"p2d":1216977,"nw":true}
{"s":3952,"o":"mknod","p":"video/.vidlist.3869189","m":33204,"pd":1216977}
{"s":3953,"o":"data","p":"video/.vidlist.3869189","i":3661767}
{"s":3954,"o":"mknod","p":"video/.vidlist.3870255","m":33204,"pd":1216977}
`

func parseJournal(t *testing.T, s string) []*Record {
	t.Helper()
	var out []*Record
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		var r Record
		must(t, json.Unmarshal(sc.Bytes(), &r))
		out = append(out, &r)
	}
	return out
}

func pendingSeqs(j *Journal) []uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []uint64
	for _, r := range j.pending {
		out = append(out, r.Seq)
	}
	return out
}

func TestCompactVidlist(t *testing.T) {
	excerpt := parseJournal(t, vidlistJournal)
	history := parseJournal(t, vidlistHistory)
	const (
		upd    = "utimes video/.vidlist.update"
		upd2   = "utimes Video/.vidlist.update"
		toOld  = "rename video/.vidlist video/.vidlist.old"
		rmOld  = "unlink video/.vidlist.old"
		e      = "video/.vidlist.3872238"
		f      = "video/.vidlist.3872629"
		toCurE = "rename " + e + " video/.vidlist"
		toCurF = "rename " + f + " video/.vidlist"
	)
	for _, tc := range []struct {
		name string
		recs []*Record
		init simFS
		seqs string // pending after compaction at load
		ops  []string
	}{
		// As it is: the files before 3961 come from backing, so
		// what was done to them stays. .vidlist.3870615 (3961) is
		// made here and replaced at 3973: it never reaches backing,
		// and its move to .vidlist.old (3968) becomes the removal of
		// what was there (.vidlist.3870255, moved there by 3963).
		{"as-is", excerpt, simFS{
			"video":                  {kind: 'd'},
			"video/.vidlist":         {kind: 'f', data: 3660889},
			"video/.vidlist.old":     {kind: 'f', data: 1},
			"video/.vidlist.3869189": {kind: 'f', data: 3661767},
			"video/.vidlist.3870255": {kind: 'f'},
			"video/.vidlist.update":  {kind: 'f'},
			"Video":                  {kind: 'd'},
			"Video/.vidlist.update":  {kind: 'f'},
		}, "[3955 3956 3957 3958 3959 3960 3963 3966 3967 3968 3969 3971 3972 3973 3974 3975]",
			[]string{"data video/.vidlist.3870255", toOld, "rename video/.vidlist.3869189 video/.vidlist", toOld,
				"rename video/.vidlist.3870255 video/.vidlist", upd, toOld,
				"mknod " + e, "data " + e, rmOld, toCurE,
				"mknod " + f, "data " + f, toOld, toCurF, upd2}},
		// With its history: only the last two lists reach backing,
		// after an unlink of the .vidlist.old that might be there.
		{"with history", append(history, excerpt...), simFS{
			"video":                 {kind: 'd'},
			"video/.vidlist.update": {kind: 'f'},
			"Video":                 {kind: 'd'},
			"Video/.vidlist.update": {kind: 'f'},
		}, "[3956 3960 3966 3967 3969 3971 3972 3973 3974 3975]",
			[]string{rmOld, upd, "mknod " + e, "data " + e, toCurE, "mknod " + f, "data " + f, toOld, toCurF, upd2}},
	} {
		for _, at := range []string{"append", "load"} {
			t.Run(tc.name+" "+at, func(t *testing.T) {
				var j *Journal
				if at == "append" {
					j = checkCompaction(t, tc.init, tc.recs)
				} else {
					// Written by an older version, compacted
					// when loaded.
					dir := t.TempDir()
					var b []byte
					for _, r := range tc.recs {
						l, _ := json.Marshal(r)
						b = append(append(b, l...), '\n')
					}
					must(t, os.WriteFile(filepath.Join(dir, "journal"), b, 0600))
					j = openTestJournal(t, dir)
					want, _ := replay(tc.init, tc.recs)
					got, err := replay(tc.init, pendingCopy(j))
					if err != nil || got.String() != want.String() {
						t.Fatalf("%v\n got  %s\n want %s", err, got, want)
					}
					if got := fmt.Sprint(pendingSeqs(j)); got != tc.seqs {
						t.Fatalf("pending %s\n want   %s", got, tc.seqs)
					}
				}
				wantOps(t, j, tc.ops...)
				// One utimes of the stamp, with the last times; the
				// one in Video/ is another file.
				j.mu.Lock()
				for _, r := range j.pending {
					if r.Op == OpUtimes && r.P == "video/.vidlist.update" && (r.Atime != 1797848179311343695 || r.Mtime != 1797848179311343408) {
						t.Errorf("stamp %+v", r)
					}
				}
				j.mu.Unlock()
			})
		}
	}
}

// ---- Random journals ----

// randomJournal makes n records the way the cache writes them, from a
// model of the cache that starts as init: files and directories made,
// written, touched, linked, renamed (also over others, with
// RENAME_NOREPLACE and RENAME_EXCHANGE) and removed, with few names so
// they meet often.
func randomJournal(r *rand.Rand, init simFS, n int) []*Record {
	cache := init.clone()
	ino := uint64(1000)
	names := []string{"a", "b", "c", "d"}
	pick := func(kinds string) string {
		var ps []string
		for p, o := range cache {
			if strings.IndexByte(kinds, o.kind) >= 0 {
				ps = append(ps, p)
			}
		}
		sort.Strings(ps)
		if strings.Contains(kinds, "r") {
			ps = append(ps, "")
		}
		if len(ps) == 0 {
			return ""
		}
		return ps[r.Intn(len(ps))]
	}
	newPath := func() string {
		return joinPath(pick("dr"), names[r.Intn(len(names))])
	}
	regIno := func(o *simObj) uint64 {
		if o == nil || o.kind == 'l' {
			return 0
		}
		return o.ino
	}
	var out []*Record
	emit := func(rec *Record) {
		if err := cache.apply(rec); err != nil {
			panic(fmt.Sprintf("model: %v", err))
		}
		out = append(out, rec)
	}
	for len(out) < n {
		switch k := r.Intn(100); {
		case k < 15: // create and write
			p := newPath()
			if cache[p] != nil {
				continue
			}
			ino++
			emit(&Record{Op: OpMknod, P: p, Mode: 0100644, Ino: ino})
			if r.Intn(3) > 0 {
				emit(&Record{Op: OpData, P: p, Ino: ino})
			}
		case k < 20:
			p := newPath()
			if cache[p] != nil {
				continue
			}
			ino++
			emit(&Record{Op: OpMkdir, P: p, Mode: 0755, Ino: ino})
		case k < 23:
			p := newPath()
			if cache[p] != nil {
				continue
			}
			emit(&Record{Op: OpSymlink, P: p, Name: "t"})
		case k < 33:
			p := pick("f")
			if p == "" {
				continue
			}
			emit(&Record{Op: OpData, P: p, Ino: cache[p].ino})
		case k < 43:
			p := pick("fdl")
			if p == "" {
				continue
			}
			rec := &Record{Op: OpUtimes, P: p, Ino: regIno(cache[p]), Atime: int64(len(out)), Mtime: int64(len(out))}
			rec.AOmit = r.Intn(4) == 0
			emit(rec)
		case k < 46:
			p := pick("fd")
			if p == "" {
				continue
			}
			emit(&Record{Op: OpChmod, P: p, Mode: uint32(r.Intn(8)) << 6, Ino: cache[p].ino})
		case k < 50:
			p, q := pick("f"), newPath()
			if p == "" || cache[q] != nil {
				continue
			}
			emit(&Record{Op: OpLink, P: q, P2: p, Ino: cache[p].ino})
		case k < 80: // rename
			p := pick("fdl")
			q := newPath()
			if r.Intn(2) == 0 {
				q = pick("fdl")
			}
			if p == "" || q == "" || related(p, q) {
				continue
			}
			src, dst := cache[p], cache[q]
			var flags uint32
			switch r.Intn(6) {
			case 0:
				flags = renameNoreplace
			case 1:
				flags = renameExchange
			}
			if flags == renameNoreplace && dst != nil || flags == renameExchange && dst == nil {
				continue
			}
			if flags == 0 && dst != nil && src != dst {
				if (src.kind == 'd') != (dst.kind == 'd') || dst.kind == 'd' && cache.hasChildren(q) {
					continue
				}
			}
			rec := &Record{Op: OpRename, P: p, P2: q, Flags: flags, Ino: regIno(src), NW: dst == nil && flags&renameExchange == 0}
			if dst != nil && dst != src && flags == 0 {
				rec.RIno = regIno(dst)
			}
			emit(rec)
		case k < 92:
			p := pick("fl")
			if p == "" {
				continue
			}
			emit(&Record{Op: OpUnlink, P: p, Ino: regIno(cache[p])})
		default:
			p := pick("d")
			if p == "" || cache.hasChildren(p) {
				continue
			}
			emit(&Record{Op: OpRmdir, P: p, Ino: cache[p].ino})
		}
	}
	return out
}

// Random journals: compacted as they are appended, with a flusher
// taking records out of order and finishing them in any order (into a
// model of backing), and restarts in between (compaction at load),
// backing ends up the same as the cache. Half of them as older versions
// wrote them. A few are also cut at every line, as by a crash.
func TestCompactRandom(t *testing.T) {
	seeds := int64(300)
	if v := os.Getenv("CFS_TEST_SEEDS"); v != "" {
		var n int64
		fmt.Sscan(v, &n)
		seeds = 50 * n
	}
	init := simFS{"x": {kind: 'd', ino: 1}, "y": {kind: 'd', ino: 2}, "x/a": {kind: 'f', ino: 3}, "y/b": {kind: 'f', ino: 4}}
	all := func(*Record) bool { return true }
	var merged int64
	for seed := int64(1); seed <= seeds; seed++ {
		r := rand.New(rand.NewSource(seed))
		recs := randomJournal(r, init, 300)
		if seed%2 == 0 {
			// As older versions wrote them: without the replaced
			// inode and the inode of a create.
			for _, x := range recs {
				x.RIno = 0
				if x.Op == OpMknod || x.Op == OpMkdir {
					x.Ino = 0
				}
			}
		}
		want, err := replay(init, recs)
		if err != nil {
			t.Fatalf("seed %d: uncompacted: %v", seed, err)
		}
		if seed <= 5 {
			t.Run(fmt.Sprint("cut seed ", seed), func(t *testing.T) { checkCompaction(t, init, recs) })
		}
		dir := t.TempDir()
		j, err := OpenJournal(dir)
		must(t, err)
		back := init.clone()
		var running []*Record
		finish := func(i int) {
			x := running[i]
			running = append(running[:i], running[i+1:]...)
			if err := back.apply(x); err != nil {
				t.Fatalf("seed %d: flush seq %d %s %s %s: %v\n%s", seed, x.Seq, x.Op, x.P, x.P2, err, pendingOps(j))
			}
			must(t, j.Done(x, nil, 0))
		}
		for _, rec := range cloneRecords(recs) {
			must(t, j.Append(rec))
			for r.Intn(3) == 0 {
				if len(running) > 0 && r.Intn(2) == 0 {
					finish(r.Intn(len(running)))
				} else if x := j.Next(64, all); x != nil {
					running = append(running, x)
				}
			}
			if r.Intn(100) == 0 {
				for len(running) > 0 {
					finish(0)
				}
				merged += j.Merged()
				must(t, j.Close())
				j, err = OpenJournal(dir)
				must(t, err)
			}
		}
		for {
			for len(running) > 0 {
				finish(r.Intn(len(running)))
			}
			x := j.Next(64, all)
			if x == nil {
				break
			}
			running = append(running, x)
		}
		if n := j.PendingCount(); n != 0 {
			t.Fatalf("seed %d: %d left: %s", seed, n, pendingOps(j))
		}
		merged += j.Merged()
		j.Close()
		if back.String() != want.String() {
			t.Fatalf("seed %d: backing differs:\n got  %s\n want %s", seed, back, want)
		}
	}
	t.Logf("%d seeds, %d records saved", seeds, merged)
}

// Names that are not UTF-8 survive that the journal is written and read.
func TestJournalNamesNotUTF8(t *testing.T) {
	want := Record{Op: "rename", P: "a\xe6", P2: "\xf8/b"}
	want.Name = "user.\xe5"
	b, err := json.Marshal(&want)
	must(t, err)
	var got Record
	must(t, json.Unmarshal(b, &got))
	if got.P != want.P || got.P2 != want.P2 || got.Name != want.Name {
		t.Errorf("got %q %q %q from %s", got.P, got.P2, got.Name, b)
	}
}
