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

// The control file busy is an executable Perl program that lists a
// process with its working directory in the mount, and says nothing
// is found once it is gone.
func TestCtlBusy(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	e := newEnv(t, Config{})
	e.mount()
	must(t, os.Mkdir(e.m("d"), 0o755))
	script := e.m(".cachefs/busy")
	st, err := os.Stat(script)
	must(t, err)
	if st.Mode().Perm() != 0o555 {
		t.Errorf("mode %v", st.Mode())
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
	want := fmt.Sprintf("pid %d (sleep 60) user ", sl.Process.Pid)
	if code != 1 || !strings.Contains(out, want) || !strings.Contains(out, "cwd "+e.m("d")+"\n") {
		t.Errorf("exit %d, output:\n%s", code, out)
	}

	sl.Process.Kill()
	sl.Wait()
	time.Sleep(50 * time.Millisecond)
	if out, code := run(); code != 0 || !strings.Contains(out, "nothing found that keeps "+e.mnt+" busy") {
		t.Errorf("after kill: exit %d, output:\n%s", code, out)
	}
}

// A mount point with quotes and backslashes is put in the script as a
// valid Perl string.
func TestBusyScriptQuoting(t *testing.T) {
	if _, err := exec.LookPath("perl"); err != nil {
		t.Skip("no perl")
	}
	mnt := filepath.Join(t.TempDir(), `it's a \ dir`)
	must(t, os.Mkdir(mnt, 0o755))
	p := filepath.Join(t.TempDir(), "busy")
	must(t, os.WriteFile(p, []byte(busyScriptFor(mnt)), 0o755))
	out, err := exec.Command("perl", p).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "nothing found that keeps "+mnt+" busy") {
		t.Errorf("err %v, output:\n%s", err, out)
	}
}
