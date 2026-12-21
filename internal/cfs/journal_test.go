// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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

// Renames that replaced or swapped something must stay, so the create
// must too.
func TestCompactUnlinkAfterReplacingRename(t *testing.T) {
	j := openTestJournal(t, t.TempDir())
	appendAll(t, j,
		mknod("a", 5),
		&Record{Op: OpRename, P: "a", P2: "b", Ino: 5}, // b existed
		unlink("b", 5),
	)
	wantOps(t, j, "mknod a", "rename a b", "unlink b")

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

// The noops are written so that the journal stays replayable whatever
// part of them survives a crash, and a reload gives the same pending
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

			f, err := os.Open(filepath.Join(dir, "journal"))
			must(t, err)
			defer f.Close()
			var noops []uint64
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				var r Record
				must(t, json.Unmarshal(sc.Bytes(), &r))
				if r.Op == OpNoop {
					noops = append(noops, r.Seq)
				}
				if r.Op == OpUnlink {
					t.Fatal("unlink written")
				}
			}
			const create = 2
			if withRename {
				// Newest first, the create last: a rename of a file
				// that does not exist would block the journal.
				if fmt.Sprint(noops) != fmt.Sprint([]uint64{5, 4, 3, create}) {
					t.Fatalf("noops %v", noops)
				}
			} else if fmt.Sprint(noops) != fmt.Sprint([]uint64{create, 3}) {
				t.Fatalf("noops %v", noops)
			}

			j = openTestJournal(t, dir)
			wantOps(t, j, "mknod keep")
			checkCounters(t, j)
		})
	}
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
