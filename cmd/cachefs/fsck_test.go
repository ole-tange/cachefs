// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func runFsck(args ...string) (code int, out, stderr string) {
	var o, e bytes.Buffer
	code = fsckMain(args, &o, &e)
	return code, o.String(), e.String()
}

// changedCache leaves a cache with changes that are not in backing, after a
// clean unmount.
func changedCache(t *testing.T) (bin, back, cache, mnt string) {
	t.Helper()
	_, bin, back, cache, mnt = setup(t)
	for _, n := range []string{"clean", "edit", "gone", "-old\nname"} {
		if err := os.WriteFile(filepath.Join(back, n), []byte("in backing"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := start(t, bin, back, cache, mnt, "--block-size=4K", "--flush-delay=1h")
	for _, n := range []string{"clean", "edit"} {
		os.ReadFile(filepath.Join(mnt, n))
	}
	writeAt(t, filepath.Join(mnt, "edit"), 3, []byte("CHANGED"))
	writeAt(t, filepath.Join(mnt, "caf\xe9"), 0, []byte("Latin-1"))
	if err := os.Remove(filepath.Join(mnt, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(mnt, "-old\nname"), filepath.Join(mnt, "new name")); err != nil {
		t.Fatal(err)
	}
	d.stop()
	return bin, back, cache, mnt
}

// flip changes a bit of a file in the cache.
func flip(t *testing.T, name string, off int64) {
	t.Helper()
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b := make([]byte, 1)
	f.ReadAt(b, off)
	f.WriteAt([]byte{b[0] ^ 1}, off)
}

func TestFsckCommand(t *testing.T) {
	bin, back, cache, mnt := changedCache(t)

	code, out, stderr := runFsck(cache)
	if code != 0 || strings.Count(out, "\n") != 1 || !strings.Contains(out, " 0 findings") || !strings.HasSuffix(out, "Nothing was changed.\n") || stderr != "" {
		t.Errorf("healthy: %d\n%s%s", code, out, stderr)
	}

	// The changes that the next mount writes, one on each line.
	code, out, _ = runFsck(cache, "--show-pending")
	for _, want := range []string{
		"data (1 blocks, 10 bytes): edit\n",
		"mknod (mode 100644, ",
		`: "caf\xe9"` + "\n",
		"unlink: gone\n",
		`rename: "-old\nname" -> new name` + "\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	if n := strings.Count(out, "pending: "); code != 0 || n != 5 || strings.Count(out, "\n") != n+1 || !strings.Contains(out, " 5 changes pending") {
		t.Errorf("%d, %d changes\n%s", code, n, out)
	}
	os.WriteFile(filepath.Join(cache, "paused"), nil, 0o600)
	if _, out, _ = runFsck(cache, "--show-pending"); !strings.Contains(out, "writing to backing is paused") {
		t.Errorf("paused:\n%s", out)
	}
	os.Remove(filepath.Join(cache, "paused"))

	// Damage, seen with --read-data only.
	flip(t, filepath.Join(cache, "data/edit"), 1)
	if code, out, _ = runFsck(cache); code != 0 {
		t.Errorf("without --read-data: %d\n%s", code, out)
	}
	code, out, _ = runFsck("--read-data", "-j", "3", cache)
	if code != 4 || !strings.HasPrefix(out, "C-DATA      DIRTY edit: block 0 (at 0): ") || !strings.Contains(out, " 1 findings (0 INFO, 0 CLEAN, 1 DIRTY, 0 FATAL)") {
		t.Errorf("damaged: %d\n%s", code, out)
	}

	// One JSON object on each line.
	code, out, _ = runFsck("--read-data", "--json", "--show-pending", cache)
	types := map[string]int{}
	for _, l := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		var x struct {
			Type, Code, Class, Path, Op string
			Path_bytes                  []byte
			Ino                         uint64
			Blocks                      any
			Exit, Dirty                 int
		}
		if err := json.Unmarshal([]byte(l), &x); err != nil {
			t.Errorf("%v: %s", err, l)
		}
		switch types[x.Type]++; {
		case x.Type == "finding" && (x.Code != "C-DATA" || x.Class != "DIRTY" || x.Path != "edit" || x.Ino == 0 || x.Blocks == nil),
			x.Type == "pending" && x.Op == "mknod" && string(x.Path_bytes) != "caf\xe9",
			x.Type == "summary" && (x.Exit != code || x.Dirty != 1):
			t.Errorf("wrong: %s", l)
		}
	}
	if code != 4 || types["finding"] != 1 || types["pending"] != 5 || types["summary"] != 1 || len(types) != 3 {
		t.Errorf("%d %v\n%s", code, types, out)
	}
	flip(t, filepath.Join(cache, "data/edit"), 1)

	// Something that cannot be checked.
	os.Rename(filepath.Join(cache, "meta"), filepath.Join(cache, "x"))
	if code, out, _ = runFsck(cache); code != 4|8 || !strings.Contains(out, "FATAL") {
		t.Errorf("without meta/: %d\n%s", code, out)
	}
	os.Rename(filepath.Join(cache, "x"), filepath.Join(cache, "meta"))

	// Not while it is mounted.
	d := start(t, bin, back, cache, mnt, "--block-size=4K", "--flush-delay=1h")
	b, err := exec.Command(bin, "fsck", cache).CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 8 || !strings.Contains(string(b), "is in use by another cachefs") {
		t.Errorf("mounted: %v\n%s", err, b)
	}
	// Nor by an older version, which has no lock.
	if err := os.Rename(filepath.Join(cache, "lock"), filepath.Join(cache, "nolock")); err != nil {
		t.Fatal(err)
	}
	b, err = exec.Command(bin, "fsck", cache).CombinedOutput()
	if ee, ok := err.(*exec.ExitError); !ok || ee.ExitCode() != 8 || !strings.Contains(string(b), "has its journal open") {
		t.Errorf("mounted without a lock: %v\n%s", err, b)
	}
	os.Rename(filepath.Join(cache, "nolock"), filepath.Join(cache, "lock"))
	d.stop()
	if s := d.log.String(); healthy(s) != "" {
		t.Error(s)
	}
	checkCache(t, cache)
}

func TestFsckUsage(t *testing.T) {
	dir := t.TempDir()
	for _, c := range []struct {
		args string
		code int
	}{
		{"", 16},
		{dir + " " + dir, 16},
		{"--repair " + dir, 8},
		{"--repair --show-pending " + dir, 16},
		{"--undo " + dir, 16},
		{"--undo x " + dir, 8},
		{"--undo x --json " + dir, 16},
		{"--compare-backing=stat " + dir, 16},
		{"-j x " + dir, 16},
		{"-j -1 " + dir, 16},
		{dir, 8}, // not a cache
		{dir + "/nothing", 8},
		{"--help", 0},
	} {
		code, out, stderr := runFsck(strings.Fields(c.args)...)
		if code != c.code || code != 0 && (stderr == "" || out != "") || code == 0 && !strings.Contains(out, "--read-data") {
			t.Errorf("%q: %d, want %d\n%s%s", c.args, code, c.code, out, stderr)
		}
	}
}

// Ctrl-C ends it, and it says so.
func TestFsckInterrupt(t *testing.T) {
	bin, _, cache, _ := changedCache(t)
	for i := range 20000 { // it takes some time
		if err := os.WriteFile(filepath.Join(cache, "data", fmt.Sprint("x", i)), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for wait := time.Millisecond; wait < 200*time.Millisecond; wait *= 2 {
		cmd := exec.Command(bin, "fsck", cache)
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(wait)
		cmd.Process.Signal(syscall.SIGINT)
		cmd.Wait()
		if code := cmd.ProcessState.ExitCode(); code > 0 && code&32 != 0 { // -1: before it was ready
			if !strings.Contains(out.String(), "Interrupted: not all was checked.") {
				t.Errorf("%s", out.String())
			}
			return
		}
	}
	t.Error("not interrupted")
}

// A damaged change is set aside, the others are held until the user says
// so, and the repair can be undone before the next mount.
func TestFsckRepair(t *testing.T) {
	bin, back, cache, mnt := changedCache(t)
	if code, out, stderr := runFsck("--repair", "--read-data", cache); code != 0 || out != "Nothing to repair.\n" || stderr != "" {
		t.Errorf("healthy: %d\n%s%s", code, out, stderr)
	}
	if _, err := os.Lstat(filepath.Join(cache, "fsck")); err == nil {
		t.Error("a healthy cache has fsck/")
	}
	edit := filepath.Join(cache, "data/edit")
	flip(t, edit, 4)
	damaged, _ := os.ReadFile(edit)

	// repair returns the id and where the lost data is.
	repair := func() (id, lost string) {
		t.Helper()
		code, out, stderr := runFsck("--repair", "--read-data", cache)
		for _, l := range strings.Split(out, "\n") {
			if _, s, ok := strings.Cut(l, "--undo "); ok {
				id, _, _ = strings.Cut(s, " ")
			}
			if _, s, ok := strings.Cut(l, "see list.txt in "); ok {
				lost = s
			}
		}
		if code != 1 || id == "" || lost == "" || stderr != "" || !strings.Contains(out, "1 errors repaired, 0 left.") || !strings.Contains(out, "does not write the pending changes") {
			t.Fatalf("%d\n%s%s", code, out, stderr)
		}
		return id, lost
	}
	id, _ := repair()
	if code, out, stderr := runFsck("--undo", id, cache); code != 0 || !strings.Contains(out, "is undone") {
		t.Fatalf("undo: %d\n%s%s", code, out, stderr)
	}
	if b, _ := os.ReadFile(edit); !bytes.Equal(b, damaged) {
		t.Errorf("after the undo: %q", b)
	}
	id, lost := repair()
	if b, err := os.ReadFile(filepath.Join(lost, "list.txt")); err != nil || !strings.Contains(string(b), "\tedit\t") {
		t.Errorf("list.txt: %v\n%s", err, b)
	}
	if code, out, _ := runFsck("--repair", "--read-data", cache); code != 0 || !strings.HasSuffix(out, "Nothing to repair.\n") {
		t.Errorf("again: %d\n%s", code, out)
	}

	d := start(t, bin, back, cache, mnt, "--block-size=4K", "--flush-delay=1ms")
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(back, "gone")); err != nil {
		t.Errorf("not held: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(mnt, ".cachefs/status")); !strings.Contains(string(b), "lost_changes") {
		t.Errorf("status:\n%s", b)
	}
	if err := os.Chtimes(filepath.Join(mnt, ".cachefs/resume"), time.Now(), time.Now()); err != nil {
		t.Errorf("resume: %v", err)
	}
	d.sync()
	d.stop()
	if _, err := os.Stat(filepath.Join(back, "gone")); err == nil {
		t.Error("the removal did not reach backing")
	}
	if b, _ := os.ReadFile(filepath.Join(back, "edit")); string(b) != "in backing" {
		t.Errorf("edit in backing: %q", b)
	}
	if code, _, stderr := runFsck("--undo", id, cache); code != 8 || !strings.Contains(stderr, "mounted since") {
		t.Errorf("undo after a mount: %d %s", code, stderr)
	}

	// JSON.
	flip(t, filepath.Join(cache, "data/clean"), 1)
	code, out, _ := runFsck("--repair", "--read-data", "--json", cache)
	var x struct {
		Type           string
		Repaired, Exit int
	}
	ls := strings.Split(strings.TrimSpace(out), "\n")
	if err := json.Unmarshal([]byte(ls[len(ls)-1]), &x); err != nil || code != 1 || x.Type != "repair" || x.Repaired != 1 || x.Exit != 1 {
		t.Errorf("%d %v\n%s", code, err, out)
	}
}
