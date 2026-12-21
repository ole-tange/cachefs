// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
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

// tail .cachefs/lru ended with half a line: tail takes the size from
// fstat or lseek(SEEK_END) after open and reads up to it, and the kernel
// kept the size of an older listing (go-fuse made the attribute timeout
// of 0 the mount's --ttl). The size seen through an open file must be
// that of its content, also when the content changed since the last
// stat; status too.
func TestCtlSizeFollowsContent(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10, ExtentBlocks: 16})
	e.mount()
	data := make([]byte, 1<<20)
	must(t, os.WriteFile(e.m("a_file_with_a_long_name"), data, 0644))
	ino := e.fs.lruInoOf(t, "a_file_with_a_long_name")
	n := 0
	change := func() {
		// A new file with a short name, and the old one used again:
		// the listing gets longer and its last line moves.
		n++
		must(t, os.WriteFile(e.m(strings.Repeat("b", n)), data, 0644))
		e.fs.lru.touch(ino, 0)
		// Do not let open reuse the listing made for the last stat.
		e.fs.lruListMu.Lock()
		e.fs.lruListAt = time.Time{}
		e.fs.lruListMu.Unlock()
	}
	// warm gives the kernel the attributes as a read and stat before
	// would.
	warm := func(name string) {
		e.ctl(name)
		_, err := os.Stat(e.m(".cachefs/" + name))
		must(t, err)
	}
	for _, name := range []string{"lru", "status"} {
		for i := 0; i < 3; i++ {
			warm(name)
			change()
			// What tail does: open, fstat, lseek(SEEK_END), read.
			f, err := os.Open(e.m(".cachefs/" + name))
			must(t, err)
			fi, err := f.Stat()
			must(t, err)
			end, err := f.Seek(0, io.SeekEnd)
			must(t, err)
			_, err = f.Seek(0, io.SeekStart)
			must(t, err)
			b, err := io.ReadAll(f)
			f.Close()
			must(t, err)
			if fi.Size() != int64(len(b)) || end != int64(len(b)) {
				t.Errorf("%s: fstat size %d, SEEK_END %d, content %d bytes", name, fi.Size(), end, len(b))
			}
			if !strings.HasSuffix(string(b), "\n") {
				t.Errorf("%s: no newline at the end: %q", name, b)
			}
		}
	}
	if _, err := exec.LookPath("tail"); err != nil {
		return
	}
	for i := 0; i < 3; i++ {
		warm("lru")
		change()
		out, err := exec.Command("tail", "-n", "2", e.m(".cachefs/lru")).Output()
		must(t, err)
		lines := strings.SplitAfter(e.ctl("lru"), "\n")
		want := strings.Join(lines[len(lines)-3:], "")
		if string(out) != want {
			t.Errorf("tail -n 2 lru: %q, want %q", out, want)
		}
	}
}

// lruInoOf returns the inode number of the cache data file of rel.
func (fs *FS) lruInoOf(t *testing.T, rel string) uint64 {
	t.Helper()
	fi, err := os.Stat(fs.cpath(rel))
	must(t, err)
	return fi.Sys().(*syscall.Stat_t).Ino
}
