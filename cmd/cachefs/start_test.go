// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// setup builds cachefs and makes the directories for a mount of it.
func setup(t *testing.T) (d, bin, back, cache, mnt string) {
	t.Helper()
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse")
	}
	if os.Geteuid() != 0 {
		if _, err := exec.LookPath("fusermount3"); err != nil {
			t.Skip("not root and no fusermount3")
		}
	}
	d = t.TempDir()
	bin = filepath.Join(d, "cachefs")
	if out, err := exec.Command("go", "build", "-ldflags",
		"-X ole.tange.dk/software/cachefs/internal/cfs.Version=42", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	back, cache, mnt = filepath.Join(d, "back"), filepath.Join(d, "cache"), filepath.Join(d, "mnt")
	for _, p := range []string{back, cache, mnt} {
		if err := os.Mkdir(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(back, "f"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	return
}

// The log shows when cachefs started and when it serves requests; a
// failing start never says ready.
func TestStartLog(t *testing.T) {
	d, bin, back, cache, mnt := setup(t)
	first := func(b string) string {
		return " CacheFS version 42: mounting " + b + " with cache " + cache + " on " + mnt
	}
	const ready = " CacheFS version 42: ready"

	missing := filepath.Join(d, "missing")
	out, err := exec.Command(bin, missing, cache, mnt).CombinedOutput()
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if err == nil || len(lines) < 2 || !strings.HasSuffix(lines[0], first(missing)) || strings.Contains(string(out), ready) {
		t.Errorf("missing backing: %v\n%s", err, out)
	}

	cmd := exec.Command(bin, back, cache, mnt)
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	// Never hang: a start or stop that takes too long is killed.
	kill := time.AfterFunc(time.Minute, func() { cmd.Process.Kill() })
	defer func() {
		cmd.Process.Signal(syscall.SIGTERM)
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
		}
		if err := cmd.Wait(); err != nil {
			t.Errorf("stop: %v", err)
			syscall.Unmount(mnt, syscall.MNT_DETACH)
			exec.Command("fusermount3", "-uz", mnt).Run()
		}
		kill.Stop()
	}()
	lines = nil
	sc := bufio.NewScanner(stderr)
	for sc.Scan() {
		lines = append(lines, sc.Text())
		if strings.HasSuffix(sc.Text(), ready) {
			break
		}
	}
	if len(lines) < 2 || !strings.HasSuffix(lines[0], first(back)) || !strings.HasSuffix(lines[len(lines)-1], ready) {
		t.Fatalf("start log:\n%s", strings.Join(lines, "\n"))
	}
	if fi, err := os.Stat(filepath.Join(mnt, "f")); err != nil || fi.Size() != 5 {
		t.Errorf("stat after ready: %v %v", fi, err)
	}
}

// Once the log says ready, SIGTERM unmounts cleanly.
func TestStopAtReady(t *testing.T) {
	_, bin, back, cache, mnt := setup(t)
	for i := range 30 {
		cmd := exec.Command(bin, back, cache, mnt)
		stderr, err := cmd.StderrPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		kill := time.AfterFunc(time.Minute, func() { cmd.Process.Kill() })
		for sc := bufio.NewScanner(stderr); sc.Scan(); {
			if strings.HasSuffix(sc.Text(), ": ready") {
				cmd.Process.Signal(syscall.SIGTERM)
			}
		}
		err = cmd.Wait()
		kill.Stop()
		if err != nil {
			syscall.Unmount(mnt, syscall.MNT_DETACH)
			exec.Command("fusermount3", "-uz", mnt).Run()
			t.Fatalf("start %d: %v", i, err)
		}
	}
}
