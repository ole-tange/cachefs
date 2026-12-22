// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// fsck checks the unmounted cache, and returns what it finds. It also
// checks that nothing in the cache changes by that.
func (e *env) fsck(cfg FsckConfig) (*Fsck, []*Finding) {
	e.t.Helper()
	was := everything(e.t, e.cache)
	c, fs, err := e.tryFsck(cfg)
	if err != nil {
		e.t.Fatal(err)
	}
	same(e.t, "the cache after fsck", everything(e.t, e.cache), was)
	return c, fs
}

func (e *env) tryFsck(cfg FsckConfig) (*Fsck, []*Finding, error) {
	var fs []*Finding
	cfg.CacheDir = e.cache
	cfg.Found = func(f *Finding) { fs = append(fs, f) }
	c, err := NewFsck(cfg)
	if err != nil {
		return nil, fs, err
	}
	defer c.Close()
	return c, fs, c.Run(context.Background())
}

// everything describes all files below root, with all that fsck must not
// change.
func everything(t *testing.T, root string) string {
	t.Helper()
	var s []string
	must(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		st := statOf(t, p)
		sum, atime := uint32(0), int64(0)
		if st.Mode&unix.S_IFMT == unix.S_IFREG && st.Size < 1<<26 {
			atime = st.Atim.Nano()
			f, err := openRead(p, 0) // no new atime
			if err != nil {
				return err
			}
			defer f.Close()
			b, err := io.ReadAll(f)
			if err != nil {
				return err
			}
			sum = dataCRC(b)
		}
		s = append(s, fmt.Sprintf("%s: %o %d:%d inode %d links %d size %d atime %d mtime %d ctime %d data %08x", p, st.Mode, st.Uid, st.Gid,
			st.Ino, st.Nlink, st.Size, atime, st.Mtim.Nano(), st.Ctim.Nano(), sum))
		return nil
	}))
	sort.Strings(s)
	return strings.Join(s, "\n")
}

// noErrors checks that fsck finds no error in the cache.
func (e *env) noErrors() {
	e.t.Helper()
	_, fs := e.fsck(FsckConfig{ReadData: true})
	for _, f := range errorsIn(fs) {
		if !strings.Contains(e.mayFind, f.Code) {
			e.t.Errorf("fsck: %v", f)
		}
	}
}

func errorsIn(fs []*Finding) (out []*Finding) {
	for _, f := range fs {
		if f.Class != FsckInfo {
			out = append(out, f)
		}
	}
	return out
}

func show(fs []*Finding) string {
	var s []string
	for _, f := range fs {
		s = append(s, f.String())
	}
	return strings.Join(s, "\n")
}

// fsckCache leaves a cache with a bit of everything, after a clean unmount.
//
//	clean, clean2, big  cached; big has a meta file of two pages
//	edit, append        changed
//	new, dir/new        made here
//	gone, old           removed, renamed to dir/moved
//	h1, h2              hard links in backing, cached
//	listed              not cached
func fsckCache(t *testing.T) *env {
	t.Helper()
	e := newEnv(t, Config{BlockSize: 4096, NoStream: true, ReadAhead: -1})
	for i, n := range []string{"clean", "clean2", "edit", "append", "gone", "old", "h1", "listed"} {
		must(t, os.WriteFile(e.b(n), pattern(int64(i), 3*4096+1000), 0644))
	}
	must(t, os.WriteFile(e.b("big"), pattern(9, 1200*4096), 0644))
	must(t, os.Mkdir(e.b("dir"), 0755))
	must(t, os.Link(e.b("h1"), e.b("h2")))
	must(t, os.Symlink("clean", e.b("sym")))
	e.mount()
	for _, n := range []string{"clean", "clean2", "edit", "append", "gone", "old", "h1", "h2", "big"} {
		_, err := os.ReadFile(e.m(n))
		must(t, err)
	}
	readdirNames(t, e.m("dir"))
	must(t, os.Chmod(e.m("listed"), 0600))
	e.sync() // there is a journal.pos
	e.edit("edit", 5000, []byte("a change"))
	e.edit("append", 3*4096+1000, pattern(20, 5000))
	must(t, os.Remove(e.m("gone")))
	must(t, os.Rename(e.m("old"), e.m("dir/moved")))
	must(t, os.WriteFile(e.m("new"), pattern(21, 6000), 0600))
	must(t, os.WriteFile(e.m("dir/new"), []byte("new"), 0600))
	must(t, os.Chmod(e.m("clean2"), 0600))
	must(t, os.Chtimes(e.m("clean2"), time.Time{}, time.Unix(1e9, 0)))
	e.unmount()
	e.spoiled = true // from now on
	return e
}

// ino returns the inode number of a file in data/.
func (e *env) ino(rel string) uint64 { return statOf(e.t, filepath.Join(e.cache, "data", rel)).Ino }

// lines changes the lines of the journal, with their checksums.
func (e *env) journalLines(fn func(l []string) []string) {
	e.t.Helper()
	b, err := os.ReadFile(e.file("journal"))
	must(e.t, err)
	l := strings.SplitAfter(string(b), "\n")
	must(e.t, os.WriteFile(e.file("journal"), []byte(strings.Join(fn(l[:len(l)-1]), "")), 0600))
}

// Faults in the structure of the cache. Each is found by the code named, in
// the class named. The file it is about is named too.
var fsckFaults = []struct {
	name, want string // code, class and file; more than one: ", "
	do         func(t *testing.T, e *env)
}{
	{"block swapped within a clean file", "C-DATA CLEAN clean", func(t *testing.T, e *env) {
		e.changeData("clean", func(f *os.File) {
			b := make([]byte, 2*4096)
			f.ReadAt(b, 0)
			f.WriteAt(b[4096:], 0)
			f.WriteAt(b[:4096], 4096)
		})
	}},
	{"block of another file", "C-DATA DIRTY new", func(t *testing.T, e *env) {
		e.changeData("clean", func(g *os.File) {
			b := make([]byte, 4096)
			g.ReadAt(b, 0)
			e.changeData("new", func(f *os.File) { f.WriteAt(b, 0) })
		})
	}},
	{"clean block lost", "B-HOLE CLEAN clean", func(t *testing.T, e *env) {
		e.changeData("clean", func(f *os.File) { must(t, unix.Fallocate(int(f.Fd()), 3, 4096, 4096)) })
	}},
	{"changed block lost", "B-HOLE DIRTY edit", func(t *testing.T, e *env) {
		e.changeData("edit", func(f *os.File) { must(t, unix.Fallocate(int(f.Fd()), 3, 4096, 4096)) })
	}},
	{"changed block of zeros", "C-DATA DIRTY edit", func(t *testing.T, e *env) {
		e.changeData("edit", func(f *os.File) { f.WriteAt(make([]byte, 4096), 4096) })
	}},
	{"data that is not cached", "B-DATA00 CLEAN clean", func(t *testing.T, e *env) {
		e.patchWords("clean", true, func(w []byte) { clear(w[4:8]) })
	}},
	{"impossible word", "B-RESV CLEAN clean", func(t *testing.T, e *env) {
		e.patchWords("clean", true, func(w []byte) { w[4] |= 3 })
	}},
	{"impossible word of a changed file", "B-RESV DIRTY edit", func(t *testing.T, e *env) {
		e.patchWords("edit", true, func(w []byte) { w[8] |= 3 })
	}},
	{"changed block marked clean", "B-COUNT DIRTY", func(t *testing.T, e *env) {
		e.patchWords("edit", true, func(w []byte) { w[4] = w[4]&^3 | bClean })
	}},
	{"clean block marked changed", "R-NOREC DIRTY clean", func(t *testing.T, e *env) {
		e.patchWords("clean", true, func(w []byte) { w[4] = w[4]&^3 | bDirty })
	}},
	{"clean data cut", "S-BSIZE CLEAN clean, M-LEN CLEAN clean", func(t *testing.T, e *env) {
		must(t, os.Truncate(e.file("data/clean"), 5000))
	}},
	{"changed data cut", "M-LEN DIRTY new, C-DATA DIRTY new", func(t *testing.T, e *env) {
		must(t, os.Truncate(e.file("data/new"), 100))
	}},
	{"clean data longer", "S-SIZE CLEAN clean", func(t *testing.T, e *env) {
		must(t, os.Truncate(e.file("data/clean"), 1<<20))
	}},
	{"clean data huge", "M-LEN CLEAN clean", func(t *testing.T, e *env) {
		must(t, os.Truncate(e.file("data/clean"), 1<<43))
	}},
	{"changed data longer", "C-DATA CLEAN edit", func(t *testing.T, e *env) {
		must(t, os.Truncate(e.file("data/edit"), 3*4096+1001))
	}},
	{"name lost", "D-ORPHAN CLEAN", func(t *testing.T, e *env) { must(t, os.Remove(e.file("data/clean"))) }},
	{"name of a changed file lost", "D-ORPHAN DIRTY edit", func(t *testing.T, e *env) { must(t, os.Remove(e.file("data/edit"))) }},
	{"directory lost", "J-REPLAY DIRTY dir/moved, D-ORPHAN DIRTY dir/new", func(t *testing.T, e *env) { must(t, os.RemoveAll(e.file("data/dir"))) }},
	{"names swapped", "J-REPLAY DIRTY edit", func(t *testing.T, e *env) {
		must(t, unix.Renameat2(unix.AT_FDCWD, e.file("data/edit"), unix.AT_FDCWD, e.file("data/clean"), unix.RENAME_EXCHANGE))
	}},
	{"removed name is back", "J-REPLAY DIRTY gone", func(t *testing.T, e *env) {
		must(t, os.WriteFile(e.file("data/gone"), []byte("x"), 0600))
	}},
	{"link lost", "D-MISSING CLEAN clean", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		must(t, os.Remove(p+".d"))
	}},
	{"link of a changed file lost", "D-MISSING DIRTY edit", func(t *testing.T, e *env) {
		p, _ := e.metaFile("edit")
		must(t, os.Remove(p+".d"))
	}},
	{"links swapped", "D-INO CLEAN clean, D-INO DIRTY edit", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		q, _ := e.metaFile("edit")
		must(t, unix.Renameat2(unix.AT_FDCWD, p+".d", unix.AT_FDCWD, q+".d", unix.RENAME_EXCHANGE))
	}},
	{"link is a symlink", "D-INO CLEAN clean", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		must(t, os.Remove(p+".d"))
		must(t, os.Symlink(e.file("data/clean"), p+".d"))
	}},
	{"meta file lost", "E-NOMETA CLEAN clean", func(t *testing.T, e *env) { p, _ := e.metaFile("clean"); must(t, os.Remove(p)) }},
	{"meta file of a changed file lost", "E-NOMETA DIRTY edit", func(t *testing.T, e *env) { p, _ := e.metaFile("edit"); must(t, os.Remove(p)) }},
	{"meta file empty", "M-DECODE CLEAN clean", func(t *testing.T, e *env) { p, _ := e.metaFile("clean"); must(t, os.Truncate(p, 0)) }},
	{"meta file of a changed file empty", "M-DECODE DIRTY edit", func(t *testing.T, e *env) { p, _ := e.metaFile("edit"); must(t, os.Truncate(p, 0)) }},
	{"meta file cut", "M-LEN DIRTY edit", func(t *testing.T, e *env) { p, _ := e.metaFile("edit"); must(t, os.Truncate(p, 262)) }},
	{"meta file longer", "M-LEN CLEAN clean", func(t *testing.T, e *env) { p, _ := e.metaFile("clean"); must(t, os.Truncate(p, 300)) }},
	{"meta file huge", "M-LEN CLEAN clean", func(t *testing.T, e *env) { p, _ := e.metaFile("clean"); must(t, os.Truncate(p, 1<<43)) }},
	{"meta file of a directory huge", "M-LEN CLEAN dir", func(t *testing.T, e *env) { p, _ := e.metaFile("dir"); must(t, os.Truncate(p, 1<<41)) }},
	{"meta files swapped", "M-SUM CLEAN clean, M-SUM DIRTY edit", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		q, _ := e.metaFile("edit")
		must(t, unix.Renameat2(unix.AT_FDCWD, p, unix.AT_FDCWD, q, unix.RENAME_EXCHANGE))
	}},
	{"meta file is a pipe", "U-READ FATAL", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		must(t, os.Remove(p))
		must(t, unix.Mkfifo(p, 0600))
	}},
	{"meta file is a symlink", "U-READ FATAL", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		must(t, os.Rename(p, e.cache+".meta"))
		must(t, os.Symlink(e.cache+".meta", p))
	}},
	{"page of a large meta file is old", "M-SUM CLEAN big", func(t *testing.T, e *env) {
		p, _ := e.metaFile("big")
		f, err := os.OpenFile(p, os.O_RDWR, 0)
		must(t, err)
		defer f.Close()
		f.WriteAt(make([]byte, 100), 4096)
	}},
	{"directory of meta files lost", "E-NOMETA CLEAN clean", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		must(t, os.RemoveAll(filepath.Dir(p)))
	}},
	{"hard link index lost", "L-BINO CLEAN h1", func(t *testing.T, e *env) {
		must(t, os.RemoveAll(e.file("links")))
		must(t, os.Mkdir(e.file("links"), 0700))
	}},
	{"name of a hard link lost", "E-NLINK CLEAN h1", func(t *testing.T, e *env) {
		must(t, os.Rename(e.file("data/h2"), e.cache+".h2"))
	}},
	{"meta/ is a symlink", "U-READ FATAL", func(t *testing.T, e *env) {
		must(t, os.Rename(e.file("meta"), e.cache+".meta"))
		must(t, os.Symlink(e.cache+".meta", e.file("meta")))
	}},
	{"data/ lost", "U-READ FATAL", func(t *testing.T, e *env) { must(t, os.Rename(e.file("data"), e.cache+".data")) }},

	{"journal: line lost", "J-CHAIN DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { return slices.Delete(l, 1, 2) })
	}},
	{"journal: first line lost", "J-CHAIN DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { return l[1:] })
	}},
	{"journal: last line lost", "J-MANIFEST DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { return l[:len(l)-1] })
	}},
	{"journal: lines swapped", "J-CHAIN DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { l[1], l[2] = l[2], l[1]; return l })
	}},
	{"journal: line twice", "J-CHAIN DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { return slices.Insert(l, 2, l[1]) })
	}},
	{"journal: cut", "J-MANIFEST DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { l[len(l)-1] = l[len(l)-1][:20]; return l })
	}},
	{"journal: empty", "J-MANIFEST DIRTY, R-NOREC DIRTY edit", func(t *testing.T, e *env) { must(t, os.Truncate(e.file("journal"), 0)) }},
	{"journal: lost", "J-MANIFEST DIRTY, R-NOREC DIRTY edit", func(t *testing.T, e *env) { must(t, os.Remove(e.file("journal"))) }},
	{"journal: huge", "J-MANIFEST DIRTY", func(t *testing.T, e *env) { must(t, os.Truncate(e.file("journal"), 1<<43)) }},
	{"journal: zeros in the middle", "J-SUM DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { l[1] = strings.Repeat("\x00", len(l[1])); return l })
	}},
	{"journal: another record", "J-SUM DIRTY", func(t *testing.T, e *env) {
		e.journalLines(func(l []string) []string { l[0] = strings.Replace(l[0], `"p":"`, `"p":"x`, 1); return l })
	}},
	{"journal: bad path", "J-PATH DIRTY", func(t *testing.T, e *env) {
		e.setJournal(e.journal() + `{"s":1000,"t":5,"o":"unlink","p":"../../x"}` + "\n")
	}},
	{"journal: renamed into itself", "J-PATH DIRTY", func(t *testing.T, e *env) {
		e.setJournal(e.journal() + `{"s":1000,"t":5,"o":"rename","p":"dir","p2":"dir/x"}` + "\n")
	}},
	{"journal: number used twice", "J-SEQ DIRTY", func(t *testing.T, e *env) {
		e.setJournal(e.journal() + `{"s":1000,"t":5,"o":"chmod","p":"clean"}` + "\n" + `{"s":1000,"t":6,"o":"chmod","p":"clean"}` + "\n")
	}},
	{"journal: other generation", "R-GEN DIRTY edit", func(t *testing.T, e *env) {
		gen := strconv.FormatUint(e.genOf("edit"), 10)
		e.setJournal(strings.Replace(e.journal(), `"gn":`+gen, `"gn":77`, 1))
	}},
	{"journal: create without its directory", "J-REPLAY DIRTY", func(t *testing.T, e *env) {
		e.setJournal(e.journal() + `{"s":1000,"t":5,"o":"mknod","p":"nodir/x","i":77}` + "\n")
	}},
	{"journal.pos too high", "J-POS DIRTY", func(t *testing.T, e *env) {
		must(t, os.WriteFile(e.file("journal.pos"), []byte(sealNum(1e6, " ")+"\n"), 0600))
	}},
	{"journal.pos older", "J-MANIFEST DIRTY", func(t *testing.T, e *env) {
		must(t, os.WriteFile(e.file("journal.pos"), []byte(sealNum(0, " ")+"\n"), 0600))
	}},
	{"journal.done: unknown number", "J-DONE CLEAN", func(t *testing.T, e *env) {
		must(t, os.WriteFile(e.file("journal.done"), []byte(sealNum(1e6, ":")+"\n"), 0600))
	}},
	{"journal.done: a record that is not done", "R-NOREC DIRTY edit", func(t *testing.T, e *env) {
		must(t, os.Remove(e.file("manifest")))
		s := ""
		for _, l := range strings.Split(strings.TrimSpace(e.journal()), "\n") {
			r, _ := parseRecord([]byte(l))
			s += sealNum(r.Seq, ":") + "\n"
		}
		must(t, os.WriteFile(e.file("journal.done"), []byte(s), 0600))
	}},
	{"manifest lost", "J-MANIFEST CLEAN", func(t *testing.T, e *env) { must(t, os.Remove(e.file("manifest"))) }},

	{"lru.snap lost", "U-LRU CLEAN", func(t *testing.T, e *env) { must(t, os.Remove(e.file("lru.snap"))) }},
	{"cacheid lost", "U-LRU CLEAN", func(t *testing.T, e *env) { must(t, os.Remove(e.file("cacheid"))) }},
	{"identity lost", "U-IDENT CLEAN", func(t *testing.T, e *env) { must(t, os.Remove(e.file("identity"))) }},
	{"identity empty", "U-IDENT CLEAN", func(t *testing.T, e *env) { must(t, os.Truncate(e.file("identity"), 0)) }},
	{"clean of another session", "U-CLEAN CLEAN", func(t *testing.T, e *env) {
		must(t, os.WriteFile(e.file("clean"), []byte("0123456789abcdef\n"), 0600))
	}},
	{"blocksize lost", "U-SIZE CLEAN", func(t *testing.T, e *env) { must(t, os.Remove(e.file("blocksize"))) }},
	{"blocksize wrong", "U-SIZE CLEAN", func(t *testing.T, e *env) {
		must(t, os.WriteFile(e.file("blocksize"), []byte("65536\n"), 0600))
	}},
	{"hold damaged", "U-HOLD DIRTY", func(t *testing.T, e *env) { must(t, os.WriteFile(e.file("hold"), []byte("{"), 0600)) }},
	{"rekey damaged", "U-REKEY DIRTY", func(t *testing.T, e *env) {
		must(t, os.Mkdir(e.file("rekey"), 0700))
		must(t, os.WriteFile(e.file("rekey/commit"), []byte(`{"self":`), 0600))
	}},
	{"strange name in meta/", "M-NAME CLEAN", func(t *testing.T, e *env) {
		p, _ := e.metaFile("clean")
		must(t, os.WriteFile(filepath.Join(filepath.Dir(p), "zz"), nil, 0600))
	}},
}

func (e *env) genOf(rel string) uint64 {
	p, _ := e.metaFile(rel)
	b, err := os.ReadFile(p)
	must(e.t, err)
	return binary.LittleEndian.Uint64(b[32:])
}

func TestFsckFaults(t *testing.T) {
	for _, c := range fsckFaults {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := fsckCache(t)
			if _, fs := e.fsck(FsckConfig{ReadData: true}); len(errorsIn(fs)) > 0 {
				t.Fatalf("before:\n%s", show(fs))
			}
			c.do(t, e)
			_, fs := e.fsck(FsckConfig{ReadData: true})
			for _, want := range strings.Split(c.want, ", ") {
				w := strings.Fields(want + " ")
				if !slices.ContainsFunc(fs, func(f *Finding) bool {
					return f.Code == w[0] && f.Class.String() == w[1] && (len(w) < 3 || f.Path == w[2])
				}) {
					t.Errorf("no %s:\n%s", want, show(fs))
				}
			}
			for _, f := range fs {
				// Clean files are not called changed, and the other way.
				if f.Class == FsckDirty && f.Path == "clean" && !strings.Contains(c.want, "DIRTY") {
					t.Errorf("%v", f)
				}
			}
		})
	}
}

// fsckFlips flips a bit in each byte of file p, one at a time, and returns
// the bytes where fsck finds no error.
func (e *env) fsckFlips(p string, data bool) (missed []int) {
	e.t.Helper()
	b, err := os.ReadFile(p)
	must(e.t, err)
	put := func(i int, x byte) {
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		must(e.t, err)
		defer f.Close()
		f.WriteAt([]byte{x}, int64(i))
	}
	for i := range b {
		put(i, b[i]^1<<(i*5%8))
		_, fs, err := e.tryFsck(FsckConfig{ReadData: data})
		if err == nil && len(errorsIn(fs)) == 0 {
			missed = append(missed, i)
		}
		put(i, b[i])
	}
	if _, fs, err := e.tryFsck(FsckConfig{ReadData: data}); err != nil || len(errorsIn(fs)) > 0 {
		e.t.Fatalf("%s: not as before: %v\n%s", p, err, show(fs))
	}
	return missed
}

// A flipped bit in any byte of the meta files, the journal and the small
// files is found.
func TestFsckFlippedBits(t *testing.T) {
	meta := func(rel string) func(e *env) string {
		return func(e *env) string { p, _ := e.metaFile(rel); return p }
	}
	file := func(name string) func(e *env) string {
		return func(e *env) string { return e.file(name) }
	}
	last := func(b []byte) []int { return []int{len(b) - 1} }
	for name, c := range map[string]struct {
		file func(e *env) string
		// harmless: what cannot be seen, and does no harm.
		harmless func(b []byte) []int
	}{
		"meta of a clean file":      {file: meta("clean")},
		"meta of a changed file":    {file: meta("edit")},
		"meta of a new file":        {file: meta("new")},
		"meta of a file not read":   {file: meta("listed")},
		"meta of the root":          {file: meta("")},
		"meta of a file with links": {file: meta("h1")},
		"data of a changed file":    {file: file("data/dir/new")},
		"journal":                   {file: file("journal")},
		"journal.pos":               {file: file("journal.pos")},
		"manifest":                  {file: file("manifest")},
		// Any space can be at the end of these.
		"clean":     {file: file("clean"), harmless: last},
		"tmp/clean": {file: file("tmp/clean"), harmless: last},
		"blocksize": {file: file("blocksize")},
		"cacheid": {file: file("cacheid"), harmless: func(b []byte) []int {
			at := last(b)
			for i, x := range b {
				if x >= 'a' { // or an upper case letter
					at = append(at, i)
				}
			}
			return at
		}},
		// Some bits of gzip say nothing. What it holds has a checksum.
		"lru.snap": {file: file("lru.snap"), harmless: func(b []byte) (at []int) {
			for i := lruSnapHdrSize; i < len(b); i++ {
				at = append(at, i)
			}
			return at
		}},
		// Which backing directory it was: another number costs a comparison
		// with backing.
		"identity": {file: file("identity"), harmless: func(b []byte) (at []int) {
			for i := bytes.Index(b, []byte(`"backing"`)); i < len(b); i++ {
				if b[i] >= '0' && b[i] <= '9' {
					at = append(at, i)
				}
			}
			return at
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := fsckCache(t)
			p := c.file(e)
			b, err := os.ReadFile(p)
			must(t, err)
			var harmless []int
			if c.harmless != nil {
				harmless = c.harmless(b)
			}
			for _, i := range e.fsckFlips(p, strings.HasPrefix(name, "data")) {
				if !slices.Contains(harmless, i) {
					t.Errorf("byte %d (%q) is not found", i, b[i])
				}
			}
		})
	}
}

// The same in a cache of an older version, which has no checksums. Not all
// can be found.
func TestFsckFlippedBitsFormat3(t *testing.T) {
	t.Parallel()
	e := fsckCache(t)
	e.toFormat3()
	if _, fs := e.fsck(FsckConfig{ReadData: true}); len(errorsIn(fs)) > 0 {
		t.Fatalf("before:\n%s", show(fs))
	}
	header := func(fields ...int) (at []int) { // offset and length
		for i := 0; i < len(fields); i += 2 {
			for b := range fields[i+1] {
				at = append(at, fields[i]+b)
			}
		}
		return at
	}
	// In all files: atime, st_blocks, the attributes that only count with
	// fOverride, what is after the name of the hard link, unseen, and what
	// the file looked like in backing (it is fetched again if that is
	// wrong, or if fSnap is lost), but for the size.
	any := header(12, 1, 24, 8, 56, 8, 64, 12, 80, 8, 90, 106, 200, 16, 224, 24)
	for _, c := range []struct {
		name  string
		blind []int
	}{
		{"clean", append(header(32, 8), any...)}, // and the generation
		// Sizes that are too low, and that in backing if it is too high.
		{"edit", append(header(16, 2, 216, 8), any...)},
	} {
		p, _ := e.metaFile(c.name)
		b, err := os.ReadFile(p)
		must(t, err)
		for _, i := range e.fsckFlips(p, false) {
			if !slices.Contains(c.blind, i) {
				t.Errorf("%s: byte %d (%02x) is not found", c.name, i, b[i])
			}
		}
	}
	// In the journal: numbers and times that only the flusher needs. And the
	// name that a file no longer has.
	b, err := os.ReadFile(e.file("journal"))
	must(t, err)
	keys := regexp.MustCompile(`"([a-z0-9]+)":("[a-z]*")?`)
	blind := map[string]bool{}
	for _, i := range e.fsckFlips(e.file("journal"), false) {
		k, op := "", ""
		for _, m := range keys.FindAllSubmatchIndex(b, -1) {
			if m[0] > i {
				break
			}
			if k = string(b[m[2]:m[3]]); k == "o" {
				op = string(b[m[4]+1 : m[5]-1])
			}
		}
		if k == "p" {
			k += " of " + op
		}
		blind[k] = true
	}
	for k := range blind {
		if !slices.Contains([]string{"s", "t", "m", "i", "ri", "pd", "p2d", "mt", "at", "rs", "rm", "p of unlink", "p of rename"}, k) {
			t.Errorf("journal: a flipped bit in %q is not found", k)
		}
	}
	t.Logf("not found in the journal: %v", blind)
}

// An older copy of a file that fits in itself.
func TestFsckOldCopies(t *testing.T) {
	for _, c := range []struct{ name, want string }{
		{"meta", "B-COUNT DIRTY"},
		{"data/edit", "C-DATA DIRTY"},
		{"journal", "J-MANIFEST DIRTY"},
		{"journal.pos", "J-MANIFEST DIRTY"},
		{"lru.snap", "B-COUNT DIRTY"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := fsckCache(t)
			p := e.file(c.name)
			if c.name == "meta" {
				p, _ = e.metaFile("edit")
			}
			old, err := os.ReadFile(p)
			must(t, err)
			e.mount()
			e.sync()
			e.edit("edit", 100, []byte("another change"))
			e.edit("edit", 9000, []byte("another change"))
			e.unmount()
			f, err := os.OpenFile(p, os.O_WRONLY|os.O_TRUNC, 0)
			must(t, err)
			_, err = f.Write(old)
			must(t, err)
			f.Close()
			_, fs := e.fsck(FsckConfig{ReadData: true})
			if !slices.ContainsFunc(fs, func(f *Finding) bool { return f.Code+" "+f.Class.String() == c.want }) {
				t.Errorf("no %s:\n%s", c.want, show(fs))
			}
		})
	}
}

// A disk that cannot read a block.
func TestFsckReadError(t *testing.T) {
	e := fsckCache(t)
	clean, edit := e.ino("clean"), e.ino("edit")
	defer func() { testHookFsckRead = nil }()
	testHookFsckRead = func(ino uint64, _ int64) error {
		if ino == clean || ino == edit {
			return unix.EIO
		}
		return nil
	}
	_, fs := e.fsck(FsckConfig{ReadData: true})
	for _, want := range []string{"C-READ      CLEAN clean: 4 blocks", "C-READ      DIRTY edit: block 1"} {
		if !strings.Contains(show(fs), want) || !strings.Contains(show(fs), "input/output error") {
			t.Errorf("no %q:\n%s", want, show(fs))
		}
	}
}

// The findings hold what a repair needs to know.
func TestFsckFinding(t *testing.T) {
	e := fsckCache(t)
	e.flipData("clean", 4096+17)
	e.flipData("clean", 2*4096+17)
	c, fs := e.fsck(FsckConfig{ReadData: true})
	want := Finding{Code: "C-DATA", Class: FsckClean, Ino: e.ino("clean"), Path: "clean", Blocks: []BlockRun{{1, 2}}, NBlocks: 2,
		Detail: "2 blocks (the first: 1): the cached data does not fit its checksum"}
	if len(errorsIn(fs)) != 1 || fmt.Sprintf("%+v", *errorsIn(fs)[0]) != fmt.Sprintf("%+v", want) {
		t.Errorf("%s", show(fs))
	}
	if c.Count(FsckClean) != 1 || c.Count(FsckDirty) != 0 || c.Count(FsckFatal) != 0 {
		t.Error("wrong counts")
	}
	var s []string
	c.Pending(func(p *PendingChange) { s = append(s, p.Op+" "+p.Path+" "+p.Path2+" "+strconv.FormatInt(p.Bytes, 10)) })
	got := strings.Join(s, "\n")
	for _, want := range []string{"data edit  4096", "unlink gone", "rename old dir/moved", "mknod new", "data new  6000", "chmod clean2", "data append  6000"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is not pending:\n%s", want, got)
		}
	}
}

// A moved cache: only what does not need the inode numbers is checked.
func TestFsckMoved(t *testing.T) {
	e := fsckCache(t)
	e.move(goCopy)
	_, fs := e.fsck(FsckConfig{ReadData: true})
	if len(errorsIn(fs)) > 0 || !strings.Contains(show(fs), "U-MOVED") {
		t.Errorf("moved:\n%s", show(fs))
	}
	// data/ and meta/ have the same inode, by a link in meta/.
	var links []string
	filepath.WalkDir(e.file("meta"), func(p string, d os.DirEntry, err error) error {
		if strings.HasSuffix(p, ".d") {
			links = append(links, p)
		}
		return nil
	})
	f, err := os.OpenFile(links[0], os.O_RDWR, 0)
	must(t, err)
	defer f.Close()
	b := make([]byte, 1)
	f.ReadAt(b, 1)
	f.WriteAt([]byte{b[0] ^ 4}, 1)
	if _, fs = e.fsck(FsckConfig{ReadData: true}); len(errorsIn(fs)) != 1 || errorsIn(fs)[0].Code != "C-DATA" {
		t.Errorf("moved and damaged:\n%s", show(fs))
	}
}

// A cache that is mounted is not checked. One without a lock file, too: an
// older version takes none.
func TestFsckMounted(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("f"), []byte("f"), 0644))
	e.mount()
	if _, _, err := e.tryFsck(FsckConfig{}); err == nil || !strings.Contains(err.Error(), "in use") || !strings.Contains(err.Error(), strconv.Itoa(os.Getpid())) {
		t.Errorf("without a lock: %v", err)
	}
	e.unmount()
	release, err := LockCache(e.cache)
	must(t, err)
	if _, _, err := e.tryFsck(FsckConfig{}); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Errorf("with a lock: %v", err)
	}
	release()
	// It lets go of the lock, and holds it while it runs.
	_, fs := e.fsck(FsckConfig{})
	if len(fs) != 0 {
		t.Errorf("%s", show(fs))
	}
	c, err := NewFsck(FsckConfig{CacheDir: e.cache})
	must(t, err)
	if _, err := LockCache(e.cache); err == nil {
		t.Error("mounted while it is checked")
	}
	c.Close()
	for _, dir := range []string{e.back, e.cache + "/data/f", e.cache + "/nothing"} {
		if _, err := NewFsck(FsckConfig{CacheDir: dir}); err == nil {
			t.Errorf("%s is taken for a cache", dir)
		}
	}
	must(t, os.WriteFile(e.file("blocksize"), []byte("65536 (cache format 5: needs cachefs 20991231 or newer)\n"), 0600))
	if _, err := NewFsck(FsckConfig{CacheDir: e.cache}); err == nil || !strings.Contains(err.Error(), "newer cachefs") {
		t.Errorf("format 5: %v", err)
	}
}

// It ends soon when it is interrupted.
func TestFsckInterrupted(t *testing.T) {
	e := fsckCache(t)
	ctx, cancel := context.WithCancel(context.Background())
	var n atomic.Int64
	defer func() { testHookFsckRead = nil }()
	testHookFsckRead = func(uint64, int64) error {
		n.Add(1)
		cancel()
		return nil
	}
	var fs []*Finding
	c, err := NewFsck(FsckConfig{CacheDir: e.cache, ReadData: true, Found: func(f *Finding) { fs = append(fs, f) }})
	must(t, err)
	defer c.Close()
	if err := c.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	if n.Load() > 2 || len(errorsIn(fs)) > 0 {
		t.Errorf("%d reads\n%s", n.Load(), show(fs))
	}
}

// damage does something to one file of the cache, and says what: "" if it did
// nothing.
func (e *env) damage(r *rand.Rand) string {
	t := e.t
	t.Helper()
	var files []string
	filepath.WalkDir(e.cache, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	p := files[r.Intn(len(files))]
	if r.Intn(2) == 0 {
		// Half of them in the small files.
		small := []string{"journal", "journal.pos", "journal.done", "manifest", "identity", "clean", "tmp/clean", "lru.snap", "hold", "blocksize"}
		if p = e.file(small[r.Intn(len(small))]); !pathExists(p) {
			return ""
		}
	}
	size := statOf(t, p).Size
	what := ""
	switch k := r.Intn(10); {
	case k < 6 && size > 0:
		what = "bytes"
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		must(t, err)
		f.WriteAt(randBytes(r, 1+r.Intn(16)), r.Int63n(size))
		f.Close()
	case k == 6:
		what = "cut"
		must(t, os.Truncate(p, r.Int63n(size+1)))
	case k == 7:
		what = "longer"
		must(t, os.Truncate(p, size+r.Int63n(1<<uint(3+r.Intn(38)))))
	case k == 8:
		with := files[r.Intn(len(files))]
		what = "swapped with " + with
		must(t, unix.Renameat2(unix.AT_FDCWD, p, unix.AT_FDCWD, with, unix.RENAME_EXCHANGE))
	default:
		what = "lost"
		must(t, os.Remove(p))
	}
	return p + ": " + what
}

// Random damage of any file does not stop it, and it writes nothing.
func TestFsckRandomDamage(t *testing.T) {
	for seed := range int64(6) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(seed))
			e := fsckCache(t)
			if seed%2 == 1 {
				e.toFormat3()
			}
			for step := range 40 {
				what := e.damage(r)
				if what == "" {
					continue
				}
				was := everything(t, e.cache)
				t0 := time.Now()
				c, _, err := e.tryFsck(FsckConfig{ReadData: true})
				if err == nil {
					c.Pending(func(p *PendingChange) { _ = p.String() })
					c.Held()
				}
				if d := time.Since(t0); d > 10*time.Second {
					t.Fatalf("step %d: %s: %v", step, what, d)
				}
				same(t, "the cache after fsck", everything(t, e.cache), was)
			}
		})
	}
}

// Caches as older versions leave them after a clean unmount, never mounted
// by this one.
func TestFsckOlderVersions(t *testing.T) {
	for _, format := range []int{3, 2, 1} {
		t.Run(fmt.Sprint(format), func(t *testing.T) {
			t.Parallel()
			e := fsckCache(t)
			e.toFormat3()
			must(t, os.WriteFile(e.file("blocksize"), []byte("4096 (cache format 3: needs cachefs 20261252 or newer)\n"), 0600))
			if format < 3 {
				must(t, os.WriteFile(e.file("blocksize"), []byte("4096\n"), 0600))
				e.olderVersion()
				must(t, os.WriteFile(e.file("clean"), nil, 0600))
				must(t, os.Remove(e.file("tmp/clean")))
			}
			if format == 1 {
				// Its meta files are in meta/xx.
				metas := map[string]uint64{}
				e.eachMeta(func(p string, ino uint64) { metas[p] = ino })
				for p, ino := range metas {
					dir := e.file(fmt.Sprintf("meta/%02x", ino&0xff))
					os.Mkdir(dir, 0700)
					os.Rename(p+".d", filepath.Join(dir, filepath.Base(p)+".d"))
					must(t, os.Rename(p, filepath.Join(dir, filepath.Base(p))))
					os.Remove(filepath.Dir(p))
				}
			}
			c, fs := e.fsck(FsckConfig{ReadData: true})
			if len(errorsIn(fs)) > 0 || !strings.Contains(show(fs), "M-OLD") || !c.strict || c.moved != "" {
				t.Errorf("strict %v, moved %q:\n%s", c.strict, c.moved, show(fs))
			}
			// And damage in it is found.
			p, _ := e.metaFile("clean")
			if format == 1 {
				p = e.file(fmt.Sprintf("meta/%02x/%x", e.ino("clean")&0xff, e.ino("clean")))
			}
			must(t, os.Truncate(p, metaHeaderSize))
			if _, fs := e.fsck(FsckConfig{}); len(errorsIn(fs)) == 0 {
				t.Errorf("damage is not found:\n%s", show(fs))
			}
		})
	}
}
