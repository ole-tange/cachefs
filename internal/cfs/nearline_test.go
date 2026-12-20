// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"os"
	"strings"
	"testing"
	"time"
)

const nlAwake = 300 * time.Millisecond

func waitAsleep(t *testing.T, e *env) {
	t.Helper()
	waitFor(t, func() bool { return !e.fs.backingAwake() })
}

// In near-line mode changes stay in the cache while backing sleeps,
// and are all written when backing has to be touched anyway.
func TestNearlineHoldsChangesUntilTouched(t *testing.T) {
	e := newEnv(t, Config{Nearline: true, NearlineAwake: nlAwake, FlushDelay: 10 * time.Millisecond})
	must(t, os.WriteFile(e.b("cached"), []byte("cached data"), 0644))
	must(t, os.WriteFile(e.b("cold"), []byte("not cached"), 0644))
	e.mount()
	if b, _ := os.ReadFile(e.m("cached")); string(b) != "cached data" {
		t.Fatalf("got %q", b)
	}
	if e.fs.nearlineWakes.Load() == 0 {
		t.Fatal("a fetch did not wake backing")
	}
	waitAsleep(t, e)
	wakes := e.fs.nearlineWakes.Load()

	must(t, os.WriteFile(e.m("new"), []byte("new file"), 0644))
	must(t, os.WriteFile(e.m("cached"), []byte("changed"), 0644))
	must(t, os.Mkdir(e.m("dir"), 0755))
	// Reading cached data does not touch backing.
	if b, _ := os.ReadFile(e.m("cached")); string(b) != "changed" {
		t.Fatalf("got %q", b)
	}
	time.Sleep(4 * nlAwake)
	if _, err := os.Stat(e.b("new")); err == nil {
		t.Fatal("written to backing while it was asleep")
	}
	if _, err := os.Stat(e.b("dir")); err == nil {
		t.Fatal("mkdir in backing while it was asleep")
	}
	if b, _ := os.ReadFile(e.b("cached")); string(b) != "cached data" {
		t.Fatalf("backing changed while asleep: %q", b)
	}
	if e.fs.nearlineWakes.Load() != wakes {
		t.Fatal("backing woken without need")
	}
	if s := e.fs.Status(); !strings.Contains(s, "asleep") || e.fs.j.PendingCount() == 0 {
		t.Fatalf("status:\n%s", s)
	}

	// A block that is not cached: backing is touched, so everything
	// pending is written.
	if b, _ := os.ReadFile(e.m("cold")); string(b) != "not cached" {
		t.Fatalf("got %q", b)
	}
	if e.fs.nearlineWakes.Load() != wakes+1 {
		t.Fatal("fetch did not wake backing")
	}
	waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
	if b, _ := os.ReadFile(e.b("new")); string(b) != "new file" {
		t.Fatalf("backing new: %q", b)
	}
	if b, _ := os.ReadFile(e.b("cached")); string(b) != "changed" {
		t.Fatalf("backing cached: %q", b)
	}
	if _, err := os.Stat(e.b("dir")); err != nil {
		t.Fatal(err)
	}
}

// A lookup of a name that is not cached also wakes backing.
func TestNearlineLookupWakes(t *testing.T) {
	// Longer than the flusher's 500 ms wait for a record to be old
	// enough.
	e := newEnv(t, Config{Nearline: true, NearlineAwake: 1500 * time.Millisecond, FlushDelay: 10 * time.Millisecond})
	must(t, os.Mkdir(e.b("sub"), 0755))
	must(t, os.WriteFile(e.b("sub/x"), []byte("x"), 0644))
	e.mount()
	must(t, os.WriteFile(e.m("new"), []byte("new"), 0644)) // lookup of "new" wakes
	waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
	waitAsleep(t, e)
	must(t, os.WriteFile(e.m("new"), []byte("newer"), 0644))
	time.Sleep(time.Second)
	if e.fs.j.PendingCount() == 0 {
		t.Fatal("flushed while asleep")
	}
	// The root is listed by the create, but sub is not.
	if _, err := os.Stat(e.m("sub/x")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return e.fs.j.PendingCount() == 0 })
	if b, _ := os.ReadFile(e.b("new")); string(b) != "newer" {
		t.Fatalf("backing: %q", b)
	}
}

// While asleep, cached files are not checked against backing; the
// check comes at an open while backing is awake.
func TestNearlineCheckWaitsForAwake(t *testing.T) {
	e := newEnv(t, Config{Nearline: true, NearlineAwake: nlAwake})
	must(t, os.WriteFile(e.b("f"), []byte("version 1"), 0644))
	must(t, os.WriteFile(e.b("cold"), []byte("cold"), 0644))
	e.mount()
	if b, _ := os.ReadFile(e.m("f")); string(b) != "version 1" {
		t.Fatalf("got %q", b)
	}
	e.unmount()
	time.Sleep(10 * time.Millisecond)
	must(t, os.WriteFile(e.b("f"), []byte("version 2, longer"), 0644))
	e.mount()
	if e.fs.backingAwake() {
		t.Fatal("awake at mount")
	}
	if b, _ := os.ReadFile(e.m("f")); string(b) != "version 1" {
		t.Fatalf("asleep: got %q, want the cached version", b)
	}
	if b, _ := os.ReadFile(e.m("cold")); string(b) != "cold" {
		t.Fatalf("got %q", b)
	}
	if b, _ := os.ReadFile(e.m("f")); string(b) != "version 2, longer" {
		t.Fatalf("awake: got %q", b)
	}
}
