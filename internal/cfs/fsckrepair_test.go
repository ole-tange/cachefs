// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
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
				if g != part(old) && g != part(want) && !slices.ContainsFunc(lost, func(b []byte) bool { return bytes.Contains(b, []byte(g)) }) {
					t.Errorf("%s: block %d is neither old nor new, nor in lost/", p, off/4096)
				}
			}
		}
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
			c.do(t, e)
			if c.name == "name of a hard link lost" {
				e.mayFind = "E-NLINK" // it is still there, outside
			}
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

var _ = fmt.Sprint
var _ = unix.Stat
