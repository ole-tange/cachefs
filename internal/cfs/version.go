// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "runtime/debug"

// Version is set at build time by the Makefile:
//
//	-ldflags "-X ole.tange.dk/software/cachefs/internal/cfs.Version=..."
//
// Without it, the git revision Go records in the binary is used.
var Version = ""

// VersionString returns the version of this binary.
func VersionString() string {
	if Version != "" {
		return Version
	}
	if bi, ok := debug.ReadBuildInfo(); ok {
		rev, dirty, t := "", false, ""
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			case "vcs.time":
				t = s.Value
			}
		}
		if rev != "" {
			if len(rev) > 12 {
				rev = rev[:12]
			}
			if dirty {
				rev += "-dirty"
			}
			if t != "" {
				rev += " (" + t + ")"
			}
			return rev
		}
	}
	return "unknown"
}
