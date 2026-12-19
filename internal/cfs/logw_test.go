// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "testing"

func TestLogName(t *testing.T) {
	for in, want := range map[string]string{
		"video/.vidlist": "video/.vidlist",
		"a b/c æøå.mkv":  "a b/c æøå.mkv",
		"":               `""`,
		" lead":          `" lead"`,
		"trail ":         `"trail "`,
		"two\nlines":     `"two\nlines"`,
		"bad\xffutf8":    `"bad\xffutf8"`,
	} {
		if got := logName(in); got != want {
			t.Errorf("logName(%q) = %s, want %s", in, got, want)
		}
	}
}
