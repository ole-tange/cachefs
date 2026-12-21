// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"os"
	"strings"
	"syscall"
	"testing"
)

// .cachefs/lru lists the cached data, next to be evicted first, one
// line per run of extents of a file that follow each other in the LRU
// and in the file; also after a remount, when no file is loaded.
func TestLRUList(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ExtentBlocks: 16}) // 1 MiB extents
	e.mount()
	must(t, os.MkdirAll(e.m("d/e"), 0755))
	data := make([]byte, 3<<20+100<<10) // 3.1 MiB: 4 extents, the last partial
	must(t, os.WriteFile(e.m("d/e/a.mov"), data, 0644))
	must(t, os.WriteFile(e.m("b"), data[:1<<20], 0644))
	// A client uses the start of a.mov again.
	ino := e.fs.lruInoOf(t, "d/e/a.mov")
	e.fs.lru.touch(ino, 0)

	want := strings.Join([]string{
		"   Start     Size Name",
		"      1M     2.1M d/e/a.mov",
		"      0M       1M b",
		"      0M       1M d/e/a.mov",
		"",
	}, "\n")
	check := func(when string) {
		t.Helper()
		got, err := os.ReadFile(e.m(".cachefs/lru"))
		must(t, err)
		if string(got) != want {
			t.Errorf("%s: lru:\n%s\nwant:\n%s", when, got, want)
		}
		fi, err := os.Stat(e.m(".cachefs/lru"))
		must(t, err)
		if fi.Size() != int64(len(want)) {
			t.Errorf("%s: size %d, want %d", when, fi.Size(), len(want))
		}
	}
	check("mounted")
	e.sync()
	e.unmount()
	e.mount()
	check("remounted")
}

// lruInoOf returns the inode number of the cache data file of rel.
func (fs *FS) lruInoOf(t *testing.T, rel string) uint64 {
	t.Helper()
	fi, err := os.Stat(fs.cpath(rel))
	must(t, err)
	return fi.Sys().(*syscall.Stat_t).Ino
}
