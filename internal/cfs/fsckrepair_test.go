// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// repair runs cachefs fsck --repair --read-data.
func (e *env) repair() (*RepairResult, []*Finding, error) {
	return e.repairCtx(context.Background())
}

func (e *env) repairCtx(ctx context.Context) (*RepairResult, []*Finding, error) {
	e.t.Helper()
	var fs []*Finding
	c, err := NewFsck(FsckConfig{CacheDir: e.cache, ReadData: true, Repair: true, Found: func(f *Finding) { fs = append(fs, f) }})
	if err != nil {
		return nil, fs, err
	}
	defer c.Close()
	res, err := c.Repair(ctx)
	return res, fs, err
}

// tree returns what is in a directory: the content of files, and what the
// others are.
func tree(t *testing.T, root string) map[string]string {
	t.Helper()
	m := map[string]string{}
	must(t, filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		switch {
		case rel == ".":
		case rel == ".cachefs":
			return filepath.SkipDir
		case d.IsDir():
			m[rel] = "a directory"
		case d.Type() == os.ModeSymlink:
			to, err := os.Readlink(p)
			m[rel] = "link to " + to
			return err
		default:
			if size := statOf(t, p).Size; size > 1<<26 {
				m[rel] = fmt.Sprintf("file: %d bytes", size)
				return nil
			}
			b, err := os.ReadFile(p)
			m[rel] = "file:" + string(b)
			return err
		}
		return nil
	}))
	return m
}

// oracle knows what may be in backing after a repair: for each file what was
// there, or what it is after all changes.
type oracle struct{ old, new map[string]string }

// fsckOracle is for a cache made by fsckCache.
func (e *env) fsckOracle() *oracle {
	o := &oracle{old: tree(e.t, e.back), new: tree(e.t, e.back)}
	change := func(name string, off int, b []byte) {
		was := []byte(o.new[name])[len("file:"):]
		was = append(was, make([]byte, max(0, off+len(b)-len(was)))...)
		copy(was[off:], b)
		o.new[name] = "file:" + string(was)
	}
	change("edit", 5000, []byte("a change"))
	change("append", 3*4096+1000, pattern(20, 5000))
	o.new["dir/moved"] = o.new["old"]
	delete(o.new, "old")
	delete(o.new, "gone")
	o.new["new"] = "file:" + string(pattern(21, 6000))
	o.new["dir/new"] = "file:new"
	return o
}

// lostText returns the lists of what repairs have set aside, and how much
// of file content is there.
func (e *env) lostText() (list string, files [][]byte) {
	dirs, _ := filepath.Glob(e.file("fsck/*/lost"))
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join(d, "list.txt"))
		must(e.t, err)
		list += string(b)
		filepath.WalkDir(d, func(p string, de os.DirEntry, err error) error {
			if err == nil && de.Type().IsRegular() && statOf(e.t, p).Size < 1<<26 {
				b, _ := os.ReadFile(p)
				files = append(files, b)
			}
			return nil
		})
	}
	return list, files
}

// checkRepaired mounts a repaired cache, lets it write its changes, and
// checks that each file in backing is as before or as after the change. If
// not, or if a change is missing, fs must tell.
func (e *env) checkRepaired(o *oracle, fs []*Finding) {
	t := e.t
	t.Helper()
	was := exact(t, e.back)
	delay := e.cfg.FlushDelay
	e.cfg.FlushDelay = time.Millisecond
	dirty := slices.ContainsFunc(fs, func(f *Finding) bool { return f.Class == FsckDirty })
	e.mount()
	e.cfg.FlushDelay = delay
	n := e.fs.j.PendingCount()
	if dirty && n > 0 {
		if h := e.fs.hold.Load(); h == nil || !h.Final || !strings.Contains(h.Error(), "fsck") {
			t.Errorf("not held: %v", h)
		}
		time.Sleep(20 * time.Millisecond)
		same(t, "backing before resume", exact(t, e.back), was)
	}
	e.ctl("resume")
	for end := time.Now().Add(20 * time.Second); e.fs.j.PendingCount() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not all changes are written:\n%s\n%s\n%s", pendingOps(e.fs.j), e.ctl("status"), show(fs))
		}
	}
	e.sync()
	now := tree(t, e.back)
	list, lost := e.lostText()
	report := show(fs)
	paths := map[string]bool{}
	for _, m := range []map[string]string{o.old, o.new, now} {
		for p := range m {
			paths[p] = true
		}
	}
	told := func(p string) bool {
		return strings.Contains(list, "\t"+p+"\t") || strings.Contains(report, p+":") ||
			strings.Contains(list, "journal") || dirty && strings.Contains(report, "J-")
	}
	for p := range paths {
		got, have := now[p]
		old, hadOld := o.old[p]
		want, hasNew := o.new[p]
		switch {
		case have == hasNew && got == want:
		case have == hadOld && got == old:
			if !dirty || !told(p) {
				t.Errorf("%s: the change did not reach backing, and nothing says so", p)
			}
		default:
			if !dirty || !told(p) {
				t.Errorf("%s: neither old nor new (there %v, %d bytes), and nothing says so", p, have, len(got))
			}
			if e.t.Failed() || !have {
				break
			}
			// Each block is an old one or a new one, or it is in lost/.
			for off := len("file:"); off < len(got); off += 4096 {
				part := func(s string) string {
					if off >= len(s) {
						return ""
					}
					return s[off:min(len(s), off+4096)]
				}
				g := part(got)
				holes := strings.Contains(list, "only holes are there") && strings.TrimRight(g, "\x00") == strings.TrimRight(part(old), "\x00")
				if g != part(old) && g != part(want) && !holes && !slices.ContainsFunc(lost, func(b []byte) bool { return bytes.Contains(b, []byte(g)) }) {
					t.Errorf("%s: block %d is neither old nor new, nor in lost/", p, off/4096)
				}
			}
		}
	}
	if len(errorsIn(fs)) == 0 {
		// A name that is not in the cache any more is not found.
		return
	}
	// What programs see is what is in backing.
	for p, want := range now {
		if b, err := os.ReadFile(e.m(p)); strings.HasPrefix(want, "file:") && (err != nil || string(b) != want[5:]) {
			t.Errorf("%s: read %d bytes (%v), but there are %d in backing", p, len(b), err, len(want)-5)
		}
	}
	seen := tree(t, e.mnt)
	for p := range seen {
		if _, ok := now[p]; !ok {
			t.Errorf("%s is not in backing", p)
		}
	}
	for p := range now {
		if _, ok := seen[p]; !ok {
			t.Errorf("%s is in backing only", p)
		}
	}
	if s := e.ctl("status"); (list != "") != strings.Contains(s, "\nlost_changes ") {
		t.Errorf("list %q, and status:\n%s", list, s)
	}
	e.spoiled, e.unsummed = false, false // all is right now
	e.unmount()
}

// notRepaired are the faults that --repair refuses to touch.
var notRepaired = []string{"meta/ is a symlink", "data/ lost", "rekey damaged"}

// Every fault that the check knows is repaired: then nothing but old and
// new content gets to backing, and a second repair finds nothing.
func TestRepairFaults(t *testing.T) {
	for _, c := range fsckFaults {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			e := fsckCache(t)
			o := e.fsckOracle()
			e.faults(c.name)
			was := everything(t, e.cache)
			res, fs, err := e.repair()
			if slices.Contains(notRepaired, c.name) {
				if err == nil {
					t.Errorf("no error:\n%s", show(fs))
				}
				same(t, "the cache", everything(t, e.cache), was)
				return
			}
			if err != nil {
				t.Fatalf("%v\n%s", err, show(fs))
			}
			list, _ := e.lostText()
			t.Logf("%+v\n%s\n%s", *res, show(fs), list)
			if res.ID == "" || res.Left > 0 || res.Done == 0 {
				t.Errorf("%+v", *res)
			}
			was = everything(t, e.cache)
			if res, fs, err := e.repair(); err != nil || res.ID != "" || res.Done+res.Left > 0 || len(errorsIn(fs)) > 0 {
				t.Errorf("the second repair: %+v %v\n%s", *res, err, show(errorsIn(fs)))
			}
			same(t, "the cache after the second repair", everything(t, e.cache), was)
			e.checkRepaired(o, fs)
		})
	}
}

// content describes all in the cache but fsck/: names, bytes, owners, modes
// and mtimes, and whether names are of one file.
func (e *env) content() string {
	t := e.t
	t.Helper()
	first := map[uint64]string{}
	var s []string
	must(t, filepath.WalkDir(e.cache, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.cache, p)
		if rel == "fsck" {
			return filepath.SkipDir
		}
		st := statOf(t, p)
		if first[st.Ino] == "" {
			first[st.Ino] = rel
		}
		l := fmt.Sprintf("%s: %o %d:%d is %s, size %d mtime %d", rel, st.Mode, st.Uid, st.Gid, first[st.Ino], st.Size, st.Mtim.Nano())
		switch {
		case d.Type() == os.ModeSymlink:
			to, _ := os.Readlink(p)
			l += " to " + to
		case d.Type().IsRegular() && st.Size < 1<<26:
			b, err := os.ReadFile(p)
			must(t, err)
			l += fmt.Sprintf(" data %08x", dataCRC(b))
		}
		s = append(s, l)
		return nil
	}))
	slices.Sort(s)
	return strings.Join(s, "\n")
}

// repaired describes a cache after a repair, without what is another each
// time: the id and the times.
func (e *env) repaired() string {
	t := e.t
	t.Helper()
	var s []string
	must(t, filepath.WalkDir(e.cache, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(e.cache, p)
		st := statOf(t, p)
		l := fmt.Sprintf("%s: %o %d:%d", rel, st.Mode, st.Uid, st.Gid)
		var ino uint64
		n, _ := fmt.Sscanf(filepath.Base(p), "%x", &ino)
		switch {
		case rel == "fsck":
			return filepath.SkipDir
		case !d.Type().IsRegular():
		case st.Size > 1<<26:
			l += fmt.Sprintf(" size %d", st.Size)
		case rel == "hold":
			h := e.readHold()
			l += fmt.Sprintf("%v %v", h.Final, h.Damaged)
		case rel == "journal":
			for _, r := range strings.Split(strings.TrimSpace(e.journal()), "\n") {
				r, _ := parseRecord([]byte(r))
				if r != nil {
					r.Time = 0
					l += fmt.Sprintf(" %+v", *r)
				}
			}
		case strings.HasPrefix(rel, "meta/") && n == 1 && !strings.HasSuffix(rel, ".d"):
			b, err := os.ReadFile(p)
			must(t, err)
			h, words, err := decodeMeta(b, ino, e.cfg.BlockSize)
			if h != nil {
				h.atime = 0
			}
			l += fmt.Sprintf(" %+v %x %v", h, words, err)
		default:
			b, err := os.ReadFile(p)
			must(t, err)
			if l += fmt.Sprintf(" %08x", dataCRC(b)); strings.HasPrefix(rel, "data/") {
				l += fmt.Sprintf(" links %d mtime %d", st.Nlink, st.Mtim.Nano())
			}
		}
		s = append(s, l)
		return nil
	}))
	slices.Sort(s)
	return strings.Join(s, "\n")
}

func (e *env) readHold() *hold {
	return (&FS{cfg: Config{CacheDir: e.cache}}).readHold()
}

func (e *env) undo(id string) error { return UndoRepair(context.Background(), e.cache, id) }

// stopAt makes repairs of this cache fail before their nth step, as if they
// were killed there. It returns the steps.
type stopAt struct {
	n     int
	steps []string
}

var errStopHere = errors.New("stopped by the test")

func (s *stopAt) hook(step string) error {
	s.steps = append(s.steps, step)
	if s.n > 0 && len(s.steps) >= s.n {
		return errStopHere
	}
	return nil
}

// faults applies some of fsckFaults.
func (e *env) faults(names ...string) {
	for _, name := range names {
		if name == "name of a hard link lost" {
			e.mayFind = "E-NLINK" // it is still there, outside
		}
		k := slices.IndexFunc(fsckFaults, func(f struct {
			name, want string
			do         func(t *testing.T, e *env)
		}) bool {
			return f.name == name
		})
		if k < 0 {
			e.t.Fatalf("no fault %q", name)
		}
		fsckFaults[k].do(e.t, e)
	}
}

// manyFaults are faults of one cache, all at once.
var manyFaults = [][]string{
	{"directory lost", "meta file lost", "changed block of zeros", "journal: line lost", "hard link index lost", "blocksize lost"},
	{"names swapped", "removed name is back", "strange name in meta/", "journal.pos older", "changed data cut", "page of a large meta file is old"},
	{"links swapped", "data that is not cached", "impossible word of a changed file", "hold damaged", "identity empty", "name of a hard link lost"},
	{"meta file of a changed file lost", "clean data huge", "journal: huge", "name of a changed file lost", "lru.snap lost"},
	{"clean data longer", "changed data longer", "journal: another record", "meta file is a pipe"},
}

// A repair that is stopped before any of its steps is finished by the next
// one, with the same result. Until then a mount refuses the cache and
// changes nothing. An undo gives exactly what was there before, also if it
// is stopped before any of its steps.
func TestRepairStopped(t *testing.T) {
	for i, names := range manyFaults {
		t.Run(fmt.Sprint(i), func(t *testing.T) {
			e := fsckCache(t)
			o := e.fsckOracle()
			e.faults(names...)
			defer func() { testHookRepair = nil }()
			was := e.content()
			hook := &stopAt{}
			testHookRepair = hook.hook
			res, found, err := e.repair()
			if err != nil || res.ID == "" || res.Left > 0 {
				t.Fatalf("%+v %v\n%s", *res, err, show(found))
			}
			want, steps := e.repaired(), len(hook.steps)
			list, _ := e.lostText()
			t.Logf("%d steps\n%s\n%s", steps, show(found), list)
			undoSteps := 0
			undo := func(id string) {
				t.Helper()
				hook := &stopAt{}
				testHookRepair = hook.hook
				if err := e.undo(id); err != nil {
					t.Fatal(err)
				}
				undoSteps = len(hook.steps)
				same(t, "the cache after the undo", e.content(), was)
			}
			undo(res.ID)
			if err := e.undo(res.ID); err == nil {
				t.Error("undone twice")
			}
			refuses := func(at string) {
				t.Helper()
				cache, back := everything(t, e.cache), exact(t, e.back)
				for _, force := range []bool{false, true} {
					_, err := New(Config{Backing: e.back, CacheDir: e.cache, BlockSize: 4096, Force: force, Logger: testLogger()})
					if err == nil || !strings.Contains(err.Error(), "cachefs fsck --repair") {
						t.Fatalf("%s: a mount gives %v", at, err)
					}
				}
				same(t, "the cache after a refused mount", everything(t, e.cache), cache)
				same(t, "backing after a refused mount", exact(t, e.back), back)
				// A check tells, and changes nothing.
				if _, fs := e.fsck(FsckConfig{}); !strings.Contains(show(errorsIn(fs)), "U-REPAIR") {
					t.Fatalf("%s:\n%s", at, show(fs))
				}
			}
			for n := 1; n <= steps; n++ {
				hook := &stopAt{n: n}
				testHookRepair = hook.hook
				res, _, err := e.repair()
				if !errors.Is(err, errStopHere) {
					t.Fatalf("stopped at %d: %v", n, err)
				}
				at := fmt.Sprintf("before step %d (%s)", n, hook.steps[n-1])
				testHookRepair = nil
				if res.ID == "" { // nothing was done
					same(t, "the cache "+at, e.content(), was)
				} else {
					refuses(at)
				}
				res, fs, err := e.repair()
				if err != nil || len(res.Forgotten) > 0 {
					t.Fatalf("%s: %+v %v\n%s", at, *res, err, show(fs))
				}
				same(t, "the cache after a repair that was stopped "+at, e.repaired(), want)
				id := res.ID
				if id == "" {
					ds, _ := repairs(e.cache)
					id = ds[len(ds)-1].id
				}
				undo(id)
			}
			for n := 1; n <= undoSteps; n++ {
				testHookRepair = nil
				res, _, err := e.repair()
				must(t, err)
				hook := &stopAt{n: n}
				testHookRepair = hook.hook
				if err := e.undo(res.ID); !errors.Is(err, errStopHere) {
					t.Fatalf("undo stopped at %d: %v", n, err)
				}
				testHookRepair = nil
				at := fmt.Sprintf("before step %d of the undo (%s)", n, hook.steps[n-1])
				if n > 1 {
					refuses(at)
				}
				if n%2 == 0 {
					undo(res.ID)
					continue
				}
				// Or --repair finishes it, and begins again.
				again, fs, err := e.repair()
				if n > 1 && (err != nil || again.ID == "" || len(again.Finished) != 1) {
					t.Fatalf("%s: %+v %v\n%s", at, *again, err, show(fs))
				}
				same(t, "the cache after an undo that was stopped "+at, e.repaired(), want)
				if again.ID == "" { // it had not begun
					again.ID = res.ID
				}
				undo(again.ID)
			}
			testHookRepair = nil
			res, found, err = e.repair()
			must(t, err)
			e.checkRepaired(o, found)
			if err := e.undo(res.ID); err == nil || !strings.Contains(err.Error(), "mounted since") {
				t.Errorf("undone after a mount: %v", err)
			}
		})
	}
}

// testSeeds is how many seeds a random test runs: more with CFS_TEST_SEEDS.
func testSeeds(t *testing.T, n int64) int64 {
	if s := os.Getenv("CFS_TEST_SEEDS"); s != "" {
		m, err := strconv.ParseInt(s, 10, 64)
		must(t, err)
		n = max(n, m)
	}
	return n
}

// Random damage of one file: backing gets nothing but the old or the new
// content, or the report tells, and what was wrong is in lost/.
func TestRepairRandomDamage(t *testing.T) {
	for seed := range testSeeds(t, 40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(seed))
			e := fsckCache(t)
			o := e.fsckOracle()
			what := ""
			for what == "" {
				what = e.damage(r)
			}
			was := e.content()
			res, fs, err := e.repair()
			list, _ := e.lostText()
			t.Logf("%s\n%+v %v\n%s\n%s", what, res, err, show(fs), list)
			if err != nil {
				same(t, "the cache after no repair", e.content(), was)
				if e.exists("fsck") {
					t.Error("fsck/ is left")
				}
				return
			}
			if res.Left > 0 {
				t.Errorf("not all is repaired")
			}
			if res.ID != "" {
				must(t, e.undo(res.ID))
				same(t, "the cache after the undo", e.content(), was)
				_, fs, err = e.repair()
				must(t, err)
			}
			was = everything(t, e.cache)
			if res, fs, err := e.repair(); err != nil || res.ID != "" || res.Left > 0 {
				t.Errorf("the second repair: %+v %v\n%s", *res, err, show(errorsIn(fs)))
			}
			same(t, "the cache after the second repair", everything(t, e.cache), was)
			e.checkRepaired(o, fs)
		})
	}
}

// Several of them, also in a cache of an older version, where damage of the
// data cannot be seen: the repair ends, finds nothing the second time, and
// can be undone, and the cache can be mounted after it.
func TestRepairMuchDamage(t *testing.T) {
	for seed := range testSeeds(t, 40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewSource(seed + 1<<32))
			e := fsckCache(t)
			if seed%4 == 0 {
				e.toFormat3()
			}
			var what []string
			for range 2 + r.Intn(10) {
				what = append(what, e.damage(r))
			}
			was, back := e.content(), exact(t, e.back)
			res, fs, err := e.repair()
			list, _ := e.lostText()
			t.Logf("%s\n%+v %v\n%s\n%s", strings.Join(what, "\n"), res, err, show(fs), list)
			if err != nil {
				same(t, "the cache after no repair", e.content(), was)
				if e.exists("fsck") {
					t.Error("fsck/ is left")
				}
				return
			}
			if res.ID != "" {
				must(t, e.undo(res.ID))
				same(t, "the cache after the undo", e.content(), was)
				_, fs, err = e.repair()
				must(t, err)
			}
			was = everything(t, e.cache)
			if res, fs, err := e.repair(); err != nil || res.ID != "" || res.Left > 0 {
				t.Errorf("the second repair: %+v %v\n%s", *res, err, show(errorsIn(fs)))
			}
			same(t, "the cache after the second repair", everything(t, e.cache), was)
			e.mount()
			if h := e.fs.hold.Load(); h != nil {
				time.Sleep(20 * time.Millisecond)
				same(t, "backing before resume", exact(t, e.back), back)
				e.ctl("resume")
			}
			e.ctl("flush")
			for end := time.Now().Add(20 * time.Second); e.fs.j.PendingCount() > 0; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("not all changes are written:\n%s\n%s", pendingOps(e.fs.j), e.ctl("status"))
				}
			}
			tree(t, e.mnt)
			e.unmount()
		})
	}
}
