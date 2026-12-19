// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The control file list-open-files is an executable Perl program that
// lists a process with its working directory in the mount, and finds
// nothing once it is gone.
func TestCtlListOpenFiles(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	e := newEnv(t, Config{})
	e.cfg.MountPoint = e.mnt
	e.mount()
	must(t, os.Mkdir(e.m("d"), 0o755))
	script := e.m(".cachefs/list-open-files")
	st, err := os.Stat(script)
	must(t, err)
	if st.Mode().Perm() != 0o555 {
		t.Errorf("mode %v", st.Mode())
	}
	// Whole, though longer than the size of the action files.
	want := ListOpenFilesFor(e.mnt)
	if st.Size() != int64(len(want)) || len(want) <= ctlActionSize {
		t.Errorf("size %d, want %d (> %d)", st.Size(), len(want), ctlActionSize)
	}
	if b, err := os.ReadFile(script); err != nil || string(b) != want {
		t.Errorf("content: %d bytes, err %v; want %d bytes", len(b), err, len(want))
	}
	run := func() (string, int) {
		out, err := exec.Command("perl", script).CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		return string(out), 0
	}

	sl := exec.Command("sleep", "60")
	sl.Dir = e.m("d")
	must(t, sl.Start())
	defer func() { sl.Process.Kill(); sl.Wait() }()
	out, code := run()
	want = fmt.Sprintf("\ncwd\t%d\td\n", sl.Process.Pid)
	if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "# Mount point: "+e.mnt+" ") {
		t.Errorf("exit %d, output:\n%s", code, out)
	}

	sl.Process.Kill()
	sl.Wait()
	time.Sleep(50 * time.Millisecond)
	if out, code := run(); code != 0 || !strings.Contains(out, "nothing found") {
		t.Errorf("after kill: exit %d, output:\n%s", code, out)
	}
}

// A mount point with quotes and backslashes is put in the program as a
// valid Perl string, and is its default path when it is read from stdin.
func TestListOpenFilesQuoting(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	mnt := filepath.Join(t.TempDir(), `it's a \ dir`)
	must(t, os.Mkdir(mnt, 0o755))
	p := filepath.Join(t.TempDir(), "list-open-files")
	must(t, os.WriteFile(p, []byte(ListOpenFilesFor(mnt)), 0o755))
	sl := exec.Command("sleep", "60")
	sl.Dir = mnt
	must(t, sl.Start())
	defer func() { sl.Process.Kill(); sl.Wait() }()
	// Read from stdin, as with sudo perl < .cachefs/list-open-files.
	f, err := os.Open(p)
	must(t, err)
	defer f.Close()
	c := exec.Command("perl")
	c.Stdin = f
	out, err := c.CombinedOutput()
	want := fmt.Sprintf("\ncwd\t%d\t", sl.Process.Pid)
	if !strings.Contains(string(out), want) {
		t.Errorf("err %v, output:\n%s", err, out)
	}
}
