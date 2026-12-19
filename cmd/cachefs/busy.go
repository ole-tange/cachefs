// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"ole.tange.dk/software/cachefs/internal/cfs"
)

// isBusy says if an unmount failed because the mount is in use: EBUSY
// from umount(2), or fusermount's "Device or resource busy".
func isBusy(err error) bool {
	return errors.Is(err, syscall.EBUSY) || strings.Contains(strings.ToLower(err.Error()), "resource busy")
}

// busyHint is the command that runs the control file list-open-files
// as root. Without allow_other root cannot open files in the mount, but
// the user's shell can feed the program to a root perl.
func busyHint(mnt, ctlName string, allowOther bool) string {
	p := shellQuote(mnt + "/" + ctlName + "/list-open-files")
	if allowOther {
		return "sudo " + p
	}
	return "sudo perl < " + p
}

// shellQuote quotes s for sh if it needs it.
func shellQuote(s string) string {
	if strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+,:@%=") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// logBusy logs what keeps mnt busy: the output of list-open-files, run
// as this user (it reads only /proc and /sys; mnt itself is served by
// this process, which still runs). Unless cachefs runs as root, it also
// logs hint: the command that lists the processes of all users.
func logBusy(logf func(string, ...any), mnt, hint string) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "perl", "-", mnt)
	cmd.Stdin = strings.NewReader(cfs.ListOpenFilesFor(""))
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	for _, l := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if l != "" {
			logf("unmount: busy: %s", l)
		}
	}
	var ee *exec.ExitError
	if err != nil && !(errors.As(err, &ee) && ee.ExitCode() <= 1) {
		logf("unmount: list-open-files: %v", err)
	}
	if os.Geteuid() != 0 {
		logf("unmount: to see the processes of all users run: %s", hint)
	}
}

// absMount is mnt as an absolute path without symlinks, as /proc shows it.
func absMount(mnt string) string {
	if a, err := filepath.Abs(mnt); err == nil {
		mnt = a
	}
	if r, err := filepath.EvalSymlinks(mnt); err == nil {
		mnt = r
	}
	return filepath.Clean(mnt)
}
