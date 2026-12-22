// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// newErr mounts nothing, and returns the error of New.
func (e *env) newErr(force bool) error {
	_, err := New(Config{Backing: e.back, CacheDir: e.cache, BlockSize: 64 << 10, Force: force, Logger: testLogger()})
	return err
}

// Every kind of damage to the journal: mounting is refused and changes
// neither the journal nor backing. With --force it mounts, keeps the
// damaged journal, and writes nothing before resume.
func TestDamagedJournal(t *testing.T) {
	replace := func(old, new string) func(e *env) {
		return func(e *env) {
			j := e.journal()
			if !strings.Contains(j, old) {
				t.Fatalf("no %q in %s", old, j)
			}
			e.setJournal(strings.Replace(j, old, new, 1))
		}
	}
	for name, damage := range map[string]func(e *env){
		"line":       replace(`"o":"unlink","p":"b"`, `"o":"unlink""p":"b"`),
		"zeros":      replace(`"o":"unlink","p":"b"`, strings.Repeat("\x00", 20)),
		"path out":   replace(`"p":".n/x"`, `"p":"../x"`),
		"field":      replace(`"p2":"d2"`, `"p3":"d2"`),
		"operation":  replace(`"o":"unlink"`, `"o":"unlinj"`),
		"not UTF-8":  replace(`"p":"b"`, "\"p\":\"\xe2\""),
		"same seq":   replace(`{"s":2,`, `{"s":3,`),
		"lower seq":  replace(`{"s":4,`, `{"s":1,`),
		"last line":  func(e *env) { j := e.journal(); e.setJournal(j[:len(j)-3] + "\n") },
		"pos high":   func(e *env) { os.WriteFile(filepath.Join(e.cache, "journal.pos"), []byte("99\n"), 0600) },
		"pos letter": func(e *env) { os.WriteFile(filepath.Join(e.cache, "journal.pos"), []byte("q\n"), 0600) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, Config{})
			outside := filepath.Join(filepath.Dir(e.back), "x")
			must(t, os.WriteFile(outside, []byte("outside"), 0644))
			must(t, os.Mkdir(e.b(".n"), 0755))
			must(t, os.Mkdir(e.b("d"), 0755))
			for _, f := range []string{"a", "b", ".n/x", "c"} {
				must(t, os.WriteFile(e.b(f), []byte("old "+f), 0644))
			}
			e.mount()
			must(t, os.Remove(e.m("a")))
			must(t, os.Remove(e.m("b")))
			must(t, os.Remove(e.m(".n/x")))
			must(t, os.Rename(e.m("d"), e.m("d2")))
			must(t, os.WriteFile(e.m("c"), []byte("new c"), 0644))
			e.unmount()
			before := exact(t, e.back)
			damage(e)
			bad := e.journal()

			err := e.newErr(false)
			var d *DamagedError
			if !errors.As(err, &d) || !strings.Contains(err.Error(), "run fsck, or use --force") {
				t.Fatalf("not refused: %v", err)
			}
			if e.journal() != bad {
				t.Fatal("a refused mount changed the journal")
			}
			e.cfg.Force = true
			e.mount()
			e.isHeld("damaged")
			if got := exact(t, e.back); got != before {
				t.Fatalf("backing changed:\n%s\nwas\n%s", got, before)
			}
			kept, _ := filepath.Glob(filepath.Join(e.cache, "journal.damaged-*", "journal"))
			if len(kept) != 1 {
				t.Fatalf("kept: %q", kept)
			}
			if b, _ := os.ReadFile(kept[0]); plainJournal(b) != bad {
				t.Error("the kept journal is another one")
			}
			// Sound and still held at the next mount.
			e.unmount()
			e.cfg.Force = false
			e.mount()
			e.isHeld("damaged")
			e.ctl("resume")
			e.sync()
			e.unmount()
			if b, _ := os.ReadFile(outside); string(b) != "outside" {
				t.Error("a file outside backing was changed")
			}
			if strings.HasPrefix(name, "pos") {
				if b, _ := os.ReadFile(e.b("c")); string(b) != "new c" {
					t.Errorf("c is %q", b)
				}
			}
		})
	}
}

// What a crash leaves at the end of the journal is no damage.
func TestTornJournal(t *testing.T) {
	for name, tail := range map[string]string{
		"half a line": `{"s":9,"t":1,"o":"unl`,
		"zeros":       strings.Repeat("\x00", 5000),
		"half, zeros": `{"s":9,"t":1,"o"` + strings.Repeat("\x00", 100),
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, Config{})
			must(t, os.WriteFile(e.b("a"), []byte("a"), 0644))
			e.mount()
			must(t, os.Remove(e.m("a")))
			e.unmount()
			e.setJournal(e.journal() + tail)
			e.mount()
			e.sync()
			if _, err := os.Lstat(e.b("a")); err == nil {
				t.Error("not removed")
			}
		})
	}
}

// Versions before 20261255 could write a data record without a path.
func TestDataRecordWithoutPath(t *testing.T) {
	if r, why := parseRecord([]byte(`{"s":1,"t":2,"o":"data","p":"","i":3,"gn":4}`)); why != "" || r.Ino != 3 {
		t.Error(why)
	}
	if _, why := parseRecord([]byte(`{"s":1,"t":2,"o":"unlink","p":"","i":3}`)); why == "" {
		t.Error("unlink of the root is accepted")
	}
}

// changedFile leaves a file of three blocks with one pending change, in
// the second one, and returns its inode number, and what it should be.
func (e *env) changedFile() (ino uint64, want []byte) {
	e.t.Helper()
	bs := 64 << 10
	want = bytes.Repeat([]byte("old!"), 3*bs/4)
	must(e.t, os.WriteFile(e.b("f"), want, 0644))
	must(e.t, os.WriteFile(e.b("g"), []byte("other"), 0644))
	e.mount()
	os.ReadFile(e.m("g"))
	f, err := os.OpenFile(e.m("f"), os.O_RDWR, 0)
	must(e.t, err)
	copy(want[bs:], bytes.Repeat([]byte("new!"), bs/4))
	_, err = f.WriteAt(want[bs:2*bs], int64(bs))
	must(e.t, err)
	f.Close()
	e.unmount()
	var st unix.Stat_t
	must(e.t, unix.Stat(filepath.Join(e.cache, "data/f"), &st))
	return st.Ino, want
}

// Damage to what tells which blocks of a file are changed: the change is
// kept and held, and reaches backing after resume.
func TestDamagedMetaOfChangedFile(t *testing.T) {
	flip := func(off int, bit byte) func(t *testing.T, e *env, meta string) {
		return func(t *testing.T, e *env, _ string) {
			// The checksum is right, so that is not what tells.
			e.patchMeta("f", func(b []byte) { b[off] ^= bit })
		}
	}
	for name, damage := range map[string]func(t *testing.T, e *env, meta string){
		"magic":      flip(0, 1),
		"version":    flip(4, 4),
		"block size": flip(9, 1),
		"fData":      flip(12, fData),
		"bad flag":   flip(13, 1),
		"generation": flip(32, 1),
		"btime":      flip(40, 1),
		"negative":   flip(23, 0x80),
		"meta gone":  func(t *testing.T, e *env, meta string) { must(t, os.Remove(meta)) },
		"meta empty": func(t *testing.T, e *env, meta string) { must(t, os.Truncate(meta, 0)) },
		"meta huge":  func(t *testing.T, e *env, meta string) { must(t, os.Truncate(meta, 1<<42)) },
		"link gone":  func(t *testing.T, e *env, meta string) { must(t, os.Remove(meta+".d")) },
		"name gone":  func(t *testing.T, e *env, meta string) { must(t, os.Remove(filepath.Join(e.cache, "data/f"))) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, Config{})
			ino, want := e.changedFile()
			e.unsummed = true // the changed blocks are not read to make them
			old, err := os.ReadFile(e.b("f"))
			must(t, err)
			damage(t, e, filepath.Join(e.cache, "meta", fmt.Sprintf("%03x/%x", ino&0xfff, ino)))
			e.mount()
			e.isHeld("damaged")
			if b, _ := os.ReadFile(e.m("f")); !bytes.Equal(b, want) {
				t.Error("the change does not show in the mount")
			}
			if b, _ := os.ReadFile(e.b("f")); !bytes.Equal(b, old) {
				t.Error("backing was written")
			}
			e.unmount()
			e.mount()
			e.isHeld("damaged")
			e.ctl("resume")
			e.sync()
			if b, _ := os.ReadFile(e.b("f")); !bytes.Equal(b, want) {
				t.Error("backing is not what was written")
			}
		})
	}
}

// A record that is about another file than before.
func TestDamagedPathInJournal(t *testing.T) {
	e := newEnv(t, Config{})
	e.mayFind = "J-REPLAY"
	e.changedFile()
	e.setJournal(strings.Replace(e.journal(), `"p":"f"`, `"p":"g"`, 1))
	e.mount()
	e.isHeld("damaged")
	e.unmount()

	e = newEnv(t, Config{})
	e.mayFind = "J-REPLAY"
	for _, f := range []string{"a", "c"} {
		must(t, os.WriteFile(e.b(f), []byte(f), 0644))
	}
	e.mount()
	os.ReadDir(e.mnt)
	must(t, os.Remove(e.m("a")))
	e.unmount()
	e.setJournal(strings.Replace(e.journal(), `"p":"a"`, `"p":"c"`, 1))
	e.mount()
	e.isHeld("damaged")
	if _, err := os.Lstat(e.b("c")); err != nil {
		t.Error(err)
	}
}

// Damaged sizes of a file without changes: it is fetched again, and an
// append does not write zeros to backing.
func TestDamagedSizeOfCleanFile(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, e *env){
		"backing size": func(t *testing.T, e *env) {
			e.patchMeta("f", func(b []byte) { binary.LittleEndian.PutUint64(b[16:], 4096) })
		},
		"data cut": func(t *testing.T, e *env) { must(t, os.Truncate(filepath.Join(e.cache, "data/f"), 4096)) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, Config{ReadAhead: 0})
			want := bytes.Repeat([]byte("data"), 100<<10)
			must(t, os.WriteFile(e.b("f"), want, 0644))
			e.mount()
			f, err := os.Open(e.m("f"))
			must(t, err)
			f.Read(make([]byte, 100))
			f.Close()
			e.unmount()
			damage(t, e)
			e.mount()
			f, err = os.OpenFile(e.m("f"), os.O_WRONLY|os.O_APPEND, 0)
			must(t, err)
			_, err = f.Write([]byte("x"))
			must(t, err)
			f.Close()
			e.sync()
			if b, _ := os.ReadFile(e.b("f")); !bytes.Equal(b, append(want, 'x')) {
				t.Errorf("backing is wrong, size %d", len(b))
			}
		})
	}
}

func TestLockCache(t *testing.T) {
	d := t.TempDir()
	release, err := LockCache(d)
	must(t, err)
	if _, err := LockCache(d); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("second lock: %v", err)
	}
	release()
	release, err = LockCache(d)
	must(t, err)
	release()
}

// Damaged records can make a directory part of itself, or give it no end of
// names.
func TestNSTreeEnds(t *testing.T) {
	tree := newNSTree()
	for i := range 60 {
		tree.step(&Record{Op: OpLink, P: fmt.Sprintf("a/%d", i+1), P2: "a"})
	}
	n := tree.at("a")
	if len(tree.paths(n)) == 0 {
		t.Error("no paths")
	}
	tree = newNSTree()
	tree.step(&Record{Op: OpMkdir, P: "a"})
	tree.step(&Record{Op: OpLink, P: "b", P2: "a"})
	tree.step(&Record{Op: OpRename, P: "b", P2: "a/x"})
	if p := tree.paths(tree.at("a")); len(p) != 1 {
		t.Errorf("%q", p)
	}
}
