// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// A process with its working directory or an open file under the
// directory is found, with what it holds; one outside is not.
func TestBusyReport(t *testing.T) {
	dir := absMount(t.TempDir())
	sub := filepath.Join(dir, "a b")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(sub, "f")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	start := func(cwd, script string) *exec.Cmd {
		c := exec.Command("sh", "-c", script)
		c.Dir = cwd
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { c.Process.Kill(); c.Wait() })
		return c
	}
	inCwd := start(sub, "exec sleep 60")
	withFd := start("/", "exec sleep 61 7<'"+f+"'")
	outside := start("/", "exec sleep 62")
	time.Sleep(200 * time.Millisecond) // let the shells exec

	users, subs, _ := busyReport(dir)
	got := map[int]string{}
	for _, u := range users {
		got[u.pid] = u.cmd + ": " + strings.Join(u.holds, ", ")
	}
	if g := got[inCwd.Process.Pid]; !strings.Contains(g, "sleep 60") || !strings.Contains(g, "cwd "+sub) {
		t.Errorf("cwd holder: %q", g)
	}
	if g := got[withFd.Process.Pid]; !strings.Contains(g, "fd 7 "+f) {
		t.Errorf("fd holder: %q", g)
	}
	if g, ok := got[outside.Process.Pid]; ok {
		t.Errorf("outside process reported: %q", g)
	}
	if len(subs) != 0 {
		t.Errorf("submounts: %v", subs)
	}
	// A sibling with the same prefix is not under dir.
	if u, _, _ := busyReport(dir[:len(dir)-1]); len(u) != 0 {
		t.Errorf("prefix of dir matched: %+v", u)
	}
}

func TestIsBusy(t *testing.T) {
	for _, c := range []struct {
		err  error
		want bool
	}{
		{syscall.EBUSY, true},
		{fmt.Errorf("unmount: %w", syscall.EBUSY), true},
		{errors.New("/usr/bin/fusermount3: failed to unmount /m: Device or resource busy"), true},
		{syscall.EINVAL, false},
	} {
		if got := isBusy(c.err); got != c.want {
			t.Errorf("isBusy(%v) = %v", c.err, got)
		}
	}
}

func TestUnescapeMount(t *testing.T) {
	if g := unescapeMount(`/m\040nt\134x\0`); g != `/m nt\x\0` {
		t.Errorf("got %q", g)
	}
}
