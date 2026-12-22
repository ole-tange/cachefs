// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A mode changed in backing while not mounted is seen at the next mount.
func TestBackingModeChanged(t *testing.T) {
	for _, what := range []string{"listed file", "cached file", "directory"} {
		t.Run(what, func(t *testing.T) {
			e := newEnv(t, Config{})
			name, mode := "f", os.FileMode(0600)
			if what == "directory" {
				name, mode = "d", os.ModeDir|0700
				must(t, os.Mkdir(e.b(name), 0755))
			} else {
				must(t, os.WriteFile(e.b(name), []byte("x"), 0644))
			}
			e.mount()
			look := func() {
				if what == "directory" {
					os.ReadDir(e.m(name))
				} else {
					e.readsAs(name, []byte("x")) // files are checked at open
				}
			}
			if what == "listed file" {
				os.ReadDir(e.m("."))
			} else {
				look()
			}
			e.unmount()
			time.Sleep(20 * time.Millisecond) // a new ctime
			must(t, os.Chmod(e.b(name), mode.Perm()))
			e.mount()
			look()
			fi, err := os.Lstat(e.m(name))
			must(t, err)
			if fi.Mode() != mode {
				t.Errorf("mode %v, want %v", fi.Mode(), mode)
			}
		})
	}
}

// A chmod of ours that waits for the upload is not undone by the check.
func TestOwnModeKept(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.Mkdir(e.b("d"), 0755))
	e.mount()
	os.ReadDir(e.m("d"))
	must(t, e.fs.SetPaused(true))
	must(t, os.Chmod(e.m("d"), 0700))
	e.unmount()
	must(t, os.WriteFile(e.b("d/new"), []byte("x"), 0644)) // so it is checked
	e.mount()
	os.ReadDir(e.m("d"))
	fi, err := os.Lstat(e.m("d"))
	must(t, err)
	if fi.Mode().Perm() != 0700 {
		t.Errorf("mode %v", fi.Mode())
	}
}

// A file made in backing, in a directory that has a rename of ours
// pending, is seen before the rename reaches backing.
func TestBackingNameInRenamedDir(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.Mkdir(e.b("d"), 0755))
	must(t, os.WriteFile(e.b("d/a"), []byte("a"), 0644))
	must(t, os.WriteFile(e.b("d/b"), []byte("b"), 0644))
	e.mount()
	os.ReadDir(e.m("d"))
	must(t, e.fs.SetPaused(true))
	must(t, os.Rename(e.m("d"), e.m("e")))
	must(t, os.Rename(e.m("e/b"), e.m("e/c")))
	must(t, os.WriteFile(e.b("d/new"), []byte("new"), 0644))
	e.unmount()
	e.mount() // checks directories anew; still paused
	var got string
	es, err := os.ReadDir(e.m("e"))
	must(t, err)
	for _, x := range es {
		got += x.Name() + " "
	}
	if got != "a c new " {
		t.Errorf("names: %s", got)
	}
	must(t, e.fs.SetPaused(false))
	e.sync()
	e.readsAs("e/new", []byte("new"))
}

// A state whose snapshot is being stored must not be freed meanwhile:
// the snapshot would be lost.
func TestStoreSnapKeepsState(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("f"), []byte("x"), 0644))
	e.mount()
	f, err := os.Open(e.m("f"))
	must(t, err)
	defer f.Close()
	var c, b unix.Stat_t
	must(t, unix.Lstat(e.fs.cpath("f"), &c))
	must(t, unix.Lstat(e.b("f"), &b))
	refs := func() int {
		e.fs.statesMu.Lock()
		defer e.fs.statesMu.Unlock()
		return int(e.fs.states[c.Ino].refs)
	}
	e.fs.statesMu.Lock()
	st := e.fs.states[c.Ino]
	e.fs.statesMu.Unlock()
	if st == nil {
		t.Fatal("no state of an open file")
	}
	st.mu.Lock() // storeSnap has found the state and waits here
	was := refs()
	done := make(chan bool)
	go func() {
		e.fs.storeSnap(c.Ino, &b)
		close(done)
	}()
	held := false
	for i := 0; i < 200 && !held; i++ {
		time.Sleep(5 * time.Millisecond)
		held = refs() > was
	}
	st.mu.Unlock()
	<-done
	if !held {
		t.Error("the state can be freed while its snapshot is stored")
	}
}
