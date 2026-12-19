// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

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

func TestBusyHint(t *testing.T) {
	if g := busyHint("/m nt", ".cachefs", false); g != `sudo perl < '/m nt/.cachefs/list-open-files'` {
		t.Errorf("got %s", g)
	}
	if g := busyHint("/mnt", ".cachefs", true); g != `sudo /mnt/.cachefs/list-open-files` {
		t.Errorf("got %s", g)
	}
}
