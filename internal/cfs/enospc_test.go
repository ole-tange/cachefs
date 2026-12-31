// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"os"
	"testing"
)

// A meta file that a power failure (or an older version on a full disk) left
// empty is not damage, and the changes of the file get to backing.
func TestEmptyMetaOfChangedFile(t *testing.T) {
	e := newEnv(t, Config{})
	e.unsummed = true
	want := pattern(1, 3*64<<10)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	copy(want[64<<10:], pattern(2, 64<<10))
	e.edit("f", 64<<10, want[64<<10:128<<10])
	must(t, os.WriteFile(e.m("new"), []byte("part of a block"), 0644))
	must(t, os.Truncate(e.m("new"), 300<<10))
	must(t, e.fs.j.Sync())
	e.killed()
	for _, n := range []string{"f", "new"} {
		p, _ := e.metaFile(n)
		must(t, os.Truncate(p, 0))
	}
	e.mount()
	if e.fs.hold.Load() != nil {
		t.Error("the changes are held")
	}
	e.sync()
	e.backingIs("f", want)
	e.backingIs("new", append([]byte("part of a block"), make([]byte, 300<<10-15)...))
}
