// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// RaiseNofile raises the limit of open files as far as it goes: the
// hard limit up to fs.nr_open when allowed (root), and the soft limit
// to the hard limit. cachefs holds an fd for every open file (and for
// files whose meta is not written yet), so 150,000 files open at once
// need more than 150,000 fds. It returns the soft limit in effect.
func RaiseNofile() uint64 {
	var r unix.Rlimit
	if unix.Getrlimit(unix.RLIMIT_NOFILE, &r) != nil {
		return 0
	}
	max := r.Max
	if b, err := os.ReadFile("/proc/sys/fs/nr_open"); err == nil {
		if n, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64); err == nil && n > max {
			max = n
		}
	}
	if max > r.Max {
		// Raising the hard limit needs CAP_SYS_RESOURCE; try.
		if unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: max, Max: max}) == nil {
			r.Cur, r.Max = max, max
		}
	}
	if r.Cur < r.Max {
		if unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Cur: r.Max, Max: r.Max}) == nil {
			r.Cur = r.Max
		}
	}
	unix.Getrlimit(unix.RLIMIT_NOFILE, &r)
	return r.Cur
}
