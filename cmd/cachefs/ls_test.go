// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestLsCommand(t *testing.T) {
	_, _, cache, _ := changedCache(t)
	ls := func(args ...string) (int, string, string) {
		var out, stderr bytes.Buffer
		code := lsMain(args, &out, &stderr)
		return code, out.String(), stderr.String()
	}
	code, lines, stderr := ls("--full", cache)
	if code != 0 || stderr != "" || !strings.Contains("\n"+lines, "\nedit\n") {
		t.Errorf("%d %q %q", code, lines, stderr)
	}
	if code, nul, _ := ls(cache, "--full", "-0"); code != 0 || nul != strings.ReplaceAll(lines, "\n", "\x00") {
		t.Errorf("-0: %d %q", code, nul)
	}
	for _, args := range [][]string{{cache}, {"--full"}, {"--full", cache, cache}, {"--ful", cache}} {
		if code, out, stderr := ls(args...); code != 2 || out != "" || stderr == "" {
			t.Errorf("%q: %d %q %q", args, code, out, stderr)
		}
	}
	if code, _, stderr := ls("--full", t.TempDir()); code != 1 || !strings.Contains(stderr, "is not the cache directory") {
		t.Errorf("no cache: %d %q", code, stderr)
	}
}
