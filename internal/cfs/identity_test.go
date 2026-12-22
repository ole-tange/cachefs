// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func (e *env) identity() (id identity) {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.cache, "identity"))
	must(e.t, err)
	must(e.t, json.Unmarshal(b, &id))
	return id
}

// setIdentity changes the identity file (unmounted) in place, as if the
// last mount had written it so.
func (e *env) setIdentity(fn func(id *identity)) {
	e.t.Helper()
	id := e.identity()
	fn(&id)
	b, err := json.Marshal(&id)
	must(e.t, err)
	must(e.t, os.WriteFile(filepath.Join(e.cache, "identity"), b, 0600))
}

// olderVersion makes the unmounted cache look as an older version, which
// has no identity file, leaves it.
func (e *env) olderVersion() {
	e.t.Helper()
	must(e.t, os.Remove(filepath.Join(e.cache, "identity")))
	if e.exists("clean") {
		must(e.t, os.Truncate(filepath.Join(e.cache, "clean"), 0))
	}
	must(e.t, filepath.Walk(filepath.Join(e.cache, "meta"), func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() || strings.HasSuffix(p, ".d") {
			return err
		}
		f, err := os.OpenFile(p, os.O_WRONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = f.WriteAt(make([]byte, 8), 240)
		return err
	}))
}

// mountedAs checks whether the cache was taken for moved, and where the
// LRU is from. Either way the identity file must fit now.
func (e *env) mountedAs(moved bool, lruFrom string) {
	e.t.Helper()
	if (e.fs.moved != "") != moved {
		e.t.Fatalf("moved: %q, want %v", e.fs.moved, moved)
	}
	if e.fs.lruFrom != lruFrom {
		e.t.Fatalf("LRU from %q, want %q", e.fs.lruFrom, lruFrom)
	}
	id := e.identity()
	if why, err := e.fs.movedReason(&id); err != nil || why != "" {
		e.t.Fatalf("moved %v, and now: %s %v", moved, why, err)
	}
	if e.exists("rekey") {
		e.t.Fatal("rekey/ is left")
	}
}

// aFile puts file f in backing, mounts and reads it.
func (e *env) aFile() []byte {
	e.t.Helper()
	data := bytes.Repeat([]byte("data"), 50000)
	must(e.t, os.WriteFile(e.b("f"), data, 0644))
	e.mount()
	e.readsAs("f", data)
	return data
}

func (e *env) readsAs(name string, want []byte) {
	e.t.Helper()
	got, err := os.ReadFile(e.m(name))
	must(e.t, err)
	if !bytes.Equal(got, want) {
		e.t.Fatalf("%s: %d bytes differ from the %d expected", name, len(got), len(want))
	}
}

func noBirthTimes(t *testing.T) {
	testHookNoBtime.Store(true)
	t.Cleanup(func() { testHookNoBtime.Store(false) })
}

func needRsync(t *testing.T) {
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Skip("no rsync")
	}
}

func run(t *testing.T, name string, args ...string) {
	t.Helper()
	if out, err := exec.Command(name, args...).CombinedOutput(); err != nil {
		t.Fatalf("%s %v: %v\n%s", name, args, err, out)
	}
}

func TestIdentityUnmoved(t *testing.T) {
	for _, birth := range []bool{true, false} {
		t.Run(fmt.Sprintf("birth times %v", birth), func(t *testing.T) {
			e := newEnv(t, Config{})
			if !birth {
				noBirthTimes(t)
			}
			data := e.aFile()
			e.mountedAs(false, "scan")
			was := e.identity()
			e.unmount()
			for range 2 {
				e.mount()
				e.mountedAs(false, "snapshot")
				id := e.identity()
				if id.Session == was.Session || id.BackingID != was.BackingID || id.Backing != was.Backing || id.Data != was.Data {
					t.Fatalf("identity %+v, was %+v", id, was)
				}
				was = id
				n := e.fetched()
				e.readsAs("f", data)
				if e.fetched() != n {
					t.Fatal("cached data was not used")
				}
				e.unmount()
				b, err := os.ReadFile(filepath.Join(e.cache, "clean"))
				must(t, err)
				if strings.TrimSpace(string(b)) != id.Session {
					t.Fatalf("clean marker %q, session %q", b, id.Session)
				}
			}
		})
	}
}

// The first mount after an upgrade: nothing is lost.
func TestIdentityUpgrade(t *testing.T) {
	e := newEnv(t, Config{})
	data := e.aFile()
	e.unmount()
	e.olderVersion()
	e.mount()
	e.mountedAs(false, "snapshot")
	n := e.fetched()
	e.readsAs("f", data)
	if e.fetched() != n {
		t.Fatal("cached data was not used")
	}
	e.unmount()

	// Only directories and placeholders.
	e2 := newEnv(t, Config{})
	must(t, os.MkdirAll(e2.b("d/e"), 0755))
	must(t, os.WriteFile(e2.b("d/f"), []byte("x"), 0644))
	e2.mount()
	readdirNames(t, e2.m(""))
	readdirNames(t, e2.m("d"))
	e2.unmount()
	e2.olderVersion()
	e2.mount()
	e2.mountedAs(false, "snapshot")
}

func TestIdentityMoved(t *testing.T) {
	copyWith := func(args ...string) func(t *testing.T, from, to string) {
		return func(t *testing.T, from, to string) {
			if args[0] == "rsync" {
				needRsync(t)
			}
			run(t, args[0], append(args[1:], from+"/.", to)...)
		}
	}
	for _, how := range []struct {
		name  string
		copy  func(t *testing.T, from, to string)
		birth bool
	}{
		{"go", copyCache, true},
		{"go, no birth times", copyCache, false},
		{"rsync -aH", copyWith("rsync", "-aH"), true},
		{"rsync -a", copyWith("rsync", "-a"), true},
		{"cp -a", copyWith("cp", "-a"), true},
	} {
		for _, older := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, identity %v", how.name, !older), func(t *testing.T) {
				e := newEnv(t, Config{})
				if !how.birth {
					noBirthTimes(t)
				}
				data := e.aFile()
				e.unmount()
				if older {
					e.olderVersion()
				}
				old := e.cache
				e.cache = old + "2"
				must(t, os.Mkdir(e.cache, 0755))
				how.copy(t, old, e.cache)
				for i, from := range []string{"scan", "snapshot"} {
					e.mount()
					e.mountedAs(i == 0, from)
					e.readsAs("f", data)
					e.unmount()
				}
				// The cache it was copied from is fine.
				e.cache = old
				e.mount()
				e.mountedAs(false, "snapshot")
			})
		}
	}
}

// An older version has used the copy: some inode numbers fit.
func TestIdentityMovedAndUsed(t *testing.T) {
	e := newEnv(t, Config{})
	for i := range 200 {
		must(t, os.WriteFile(e.b(fmt.Sprint(i)), []byte("x"), 0644))
	}
	e.mount()
	e.readsAs("0", []byte("x"))
	e.unmount()
	old := e.cache
	e.cache = old + "2"
	copyCache(t, old, e.cache)
	testHookNoRekey = true
	defer func() { testHookNoRekey = false }()
	e.mount()
	for i := range 200 {
		e.readsAs(fmt.Sprint(i), []byte("x"))
	}
	e.unmount()
	testHookNoRekey = false
	e.olderVersion()
	e.mount()
	e.mountedAs(true, "scan")
}

// The same inode numbers by chance: the birth times tell.
func TestIdentitySameInodes(t *testing.T) {
	for _, older := range []bool{false, true} {
		e := newEnv(t, Config{})
		e.aFile()
		e.unmount()
		if older {
			e.olderVersion()
			e.patchMeta("f", func(buf []byte) { buf[40] ^= 1 })
		} else {
			e.setIdentity(func(id *identity) { id.Data.Born++ })
		}
		e.mount()
		e.mountedAs(true, "scan")
		e.unmount()
	}
}

// Without birth times, a copy whose identity file, data/ and meta/ have
// the old inode numbers by chance is known by the files in it.
func TestIdentitySameInodesNoBirthTimes(t *testing.T) {
	noBirthTimes(t) // until after the unmount
	e := newEnv(t, Config{})
	e.aFile()
	e.unmount()
	old := e.cache
	e.cache = old + "2"
	copyCache(t, old, e.cache)
	e.setIdentity(func(id *identity) {
		id.Self.Ino = statOf(t, filepath.Join(e.cache, "identity")).Ino
		id.Data.Ino = statOf(t, filepath.Join(e.cache, "data")).Ino
		id.Meta.Ino = statOf(t, filepath.Join(e.cache, "meta")).Ino
	})
	e.mount()
	e.mountedAs(true, "scan")
}

// A backup is restored over the cache it was made of. The directories
// keep their inode numbers.
func TestIdentityRestoredInPlace(t *testing.T) {
	for _, how := range []struct {
		name string
		args []string
	}{
		{"rsync", []string{"rsync", "-aH", "--delete"}},
		{"rsync --inplace", []string{"rsync", "-aH", "--delete", "--inplace"}},
		{"cp -a", []string{"cp", "-a"}},
	} {
		for _, when := range []string{"unmounted", "mounted", "mounted before"} {
			t.Run(how.name+", backup while "+when, func(t *testing.T) {
				t.Parallel()
				if how.args[0] == "rsync" {
					needRsync(t)
				}
				e := newEnv(t, Config{CheckpointInterval: time.Second})
				data := e.aFile()
				if when == "unmounted" {
					e.unmount()
				}
				time.Sleep(1500 * time.Millisecond) // the checkpointer
				backup := e.cache + ".backup"
				run(t, "cp", "-a", e.cache, backup)
				if how.name != "rsync" {
					// Written in place: only a backup of some age
					// shows.
					time.Sleep(4 * time.Second)
				}
				if when == "unmounted" {
					e.mount()
				}
				// The file gets another inode number.
				must(t, os.WriteFile(e.m("new"), []byte("new"), 0644))
				must(t, os.Rename(e.m("new"), e.m("f")))
				e.unmount()
				if when == "mounted before" {
					e.mount()
					e.unmount()
				}
				run(t, how.args[0], append(how.args[1:], backup+"/.", e.cache)...)
				e.mount()
				e.mountedAs(true, "scan")
				e.readsAs("f", data)
			})
		}
	}
}

// Only the marker of the last unmount counts.
func TestCleanOfAnotherSession(t *testing.T) {
	e := newEnv(t, Config{})
	e.aFile()
	e.unmount()
	clean, snap := filepath.Join(e.cache, "clean"), filepath.Join(e.cache, "lru.snap")
	oldClean, err := os.ReadFile(clean)
	must(t, err)
	oldSnap, err := os.ReadFile(snap)
	must(t, err)
	for _, marker := range [][]byte{oldClean, nil} {
		e.mount()
		e.crash()
		must(t, os.WriteFile(clean, marker, 0600))
		must(t, os.WriteFile(snap, oldSnap, 0600))
		e.mount()
		e.mountedAs(false, "scan")
		e.unmount()
	}
}

// A crash of the mount between the removal of the clean marker and the
// new identity file, and one of the unmount between lru.snap and clean.
func TestIdentityCrash(t *testing.T) {
	e := newEnv(t, Config{})
	data := e.aFile()
	e.unmount()
	idPath := filepath.Join(e.cache, "identity")
	must(t, os.Remove(filepath.Join(e.cache, "clean")))
	must(t, os.WriteFile(idPath+".tmp", []byte("{"), 0600))
	e.mount()
	e.mountedAs(false, "scan")
	e.readsAs("f", data)
	e.unmount()
	// The other order: a new identity file and the old marker.
	e.setIdentity(func(id *identity) { id.Session = "0123456789abcdef" })
	e.mount()
	e.mountedAs(false, "scan")
	e.unmount()
	// Half an identity file: the cache is still known by its links, but
	// the marker is not.
	must(t, os.Truncate(idPath, 20))
	e.mount()
	e.mountedAs(false, "scan")
	e.readsAs("f", data)
}

// restoreBacking makes backing a copy of itself with new inode numbers
// and ctimes, but the same mtimes.
func (e *env) restoreBacking() {
	e.t.Helper()
	run(e.t, "cp", "-a", e.back, e.back+".new")
	must(e.t, os.RemoveAll(e.back))
	must(e.t, os.Rename(e.back+".new", e.back))
}

func TestRestoredBackingKeepsData(t *testing.T) {
	e := newEnv(t, Config{})
	names := []string{"same", "mtime", "size", "later"}
	want := map[string]string{}
	for _, n := range names {
		want[n] = "old " + n
		must(t, os.WriteFile(e.b(n), []byte(want[n]), 0644))
	}
	e.mount()
	// read reads the files and returns the names of those that were
	// fetched from backing.
	read := func() string {
		t.Helper()
		var fetched []string
		for _, n := range names {
			f := e.fetched()
			e.readsAs(n, []byte(want[n]))
			if e.fetched() != f {
				fetched = append(fetched, n)
			}
		}
		return strings.Join(fetched, " ")
	}
	readdirNames(t, e.m(""))
	read()
	id := e.identity()
	e.unmount()

	e.restoreBacking()
	mtime := statOf(t, e.b("mtime")).Mtim
	want["mtime"], want["size"] = "new mtime", "new size, longer"
	must(t, os.WriteFile(e.b("mtime"), []byte(want["mtime"]), 0644))
	must(t, os.Chtimes(e.b("mtime"), time.Time{}, time.Unix(mtime.Unix()).Add(time.Second)))
	must(t, os.WriteFile(e.b("size"), []byte(want["size"]), 0644))
	must(t, os.Chtimes(e.b("size"), time.Time{}, time.Unix(mtime.Unix())))
	e.mount()
	if now := e.identity(); now.BackingID == id.BackingID {
		t.Fatal("not seen as another backing")
	}
	names = names[:3]
	if f := read(); f != "mtime size" {
		t.Fatalf("fetched again: %q", f)
	}
	e.unmount()

	// From now on it is the same backing again, and a new ctime counts.
	// But not for what was not looked at since it was restored.
	e.mount()
	if f := read(); f != "" {
		t.Fatalf("fetched again: %q", f)
	}
	e.unmount()
	for _, n := range []string{"same", "later"} {
		must(t, os.Chmod(e.b(n), 0644))
	}
	names = []string{"same", "later"}
	e.mount()
	if f := read(); f != "same" {
		t.Fatalf("fetched again after a new ctime: %q", f)
	}
}

// What cannot be told apart from a backing that numbers its root anew at
// each mount (sshfs) is the same backing, and stays checked by ctime.
func TestRenumberedBackingRootIsSame(t *testing.T) {
	for _, c := range []struct {
		name string
		mod  func(id *identity)
	}{
		{"no birth time before", func(id *identity) { id.Backing = fileID{Ino: id.Backing.Ino + 1} }},
		{"no birth times", nil},
		{"same birth time", func(id *identity) { id.Backing.Ino++ }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, Config{})
			if c.mod == nil {
				noBirthTimes(t)
				c.mod = func(id *identity) { id.Backing.Ino++ }
			}
			data := e.aFile()
			id := e.identity()
			e.unmount()
			e.setIdentity(c.mod)
			must(t, os.Chmod(e.b("f"), 0644))
			e.mount()
			e.mountedAs(false, "snapshot")
			if e.identity().BackingID != id.BackingID {
				t.Fatal("taken for another backing")
			}
			n := e.fetched()
			e.readsAs("f", data)
			if e.fetched() == n {
				t.Fatal("the new ctime was ignored")
			}
		})
	}
}

// A snapshot of an older version does not say which backing it is of.
func TestRestoredBackingAtUpgradeIsStrict(t *testing.T) {
	e := newEnv(t, Config{})
	data := e.aFile()
	e.unmount()
	e.patchMeta("f", func(buf []byte) { clear(buf[240:248]) })
	e.restoreBacking()
	e.mount()
	n := e.fetched()
	e.readsAs("f", data)
	if e.fetched() == n {
		t.Fatal("the new ctime was ignored")
	}
}

// Backing had another device number at the last mount: a name found now
// still gets the cache file of the names found then.
func TestHardLinksNewDeviceNumber(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("x"), []byte("one"), 0644))
	must(t, os.Link(e.b("x"), e.b("y")))
	must(t, os.Link(e.b("x"), e.b("z")))
	e.mount()
	statOf(t, e.m("x"))
	e.unmount()
	b := statOf(t, e.b("x"))
	old := fmt.Sprintf("%x-%x", b.Dev, b.Ino)
	key := fmt.Sprintf("%x-%x", b.Dev^1, b.Ino)
	links := filepath.Join(e.cache, "links")
	must(t, os.Rename(filepath.Join(links, old), filepath.Join(links, key)))
	e.patchMeta("x", func(buf []byte) { setBino(buf, key) })
	e.setIdentity(func(id *identity) { id.IndexDev = b.Dev ^ 1 })
	e.mount()
	e.mountedAs(false, "snapshot")
	statOf(t, e.m("y"))
	e.unmount()
	e.mount()
	e.sameAsBacking("z", "x", "y")
	if names := readdirNames(t, links); names != key {
		t.Fatalf("index: %s, want %s", names, key)
	}
}

// In a restored backing the inode number of one file can be that of
// another one now, even with the same size and mtime: only the path
// tells that a file is the same.
func TestHardLinksInRestoredBacking(t *testing.T) {
	e := newEnv(t, Config{})
	e.twoPairs("")
	for _, n := range []string{"a/x", "b/x"} {
		must(t, os.Chtimes(e.b(n), time.Time{}, time.Unix(1e9, 0)))
	}
	noBirthTimes(t) // that of the backing file would tell too
	e.mount()
	e.readsAs("a/x", []byte("aaaa"))
	was := e.fs.binoKey(statOf(t, e.b("a/x")))
	e.unmount()
	e.restoreBacking()
	e.setIdentity(func(id *identity) { id.BackingID++ })
	// A name that the first mount did not see.
	must(t, os.Link(e.b("a/x"), e.b("a/z")))
	// Pretend that b/x has got the inode number of a/x.
	b := statOf(t, e.b("b/x"))
	key := fmt.Sprintf("%x-%x", b.Dev, b.Ino)
	links := filepath.Join(e.cache, "links")
	must(t, os.Rename(filepath.Join(links, was), filepath.Join(links, key)))
	e.patchMeta("a/x", func(buf []byte) { setBino(buf, key) })
	e.mount()
	// Listed before a name is looked up that the listing makes too.
	readdirNames(t, e.m("b"))
	e.sameAsBacking("b/x", "b/y")
	e.readsAs("a/x", []byte("aaaa"))
	waitFor(t, func() bool { return e.exists("data/a/z") })
	e.sameAsBacking("a/x", "a/y", "a/z")
	must(t, os.WriteFile(e.m("b/y"), []byte("changed"), 0644))
	e.sync()
	e.sameAsBacking("a/x", "a/y", "a/z", "b/x", "b/y")
}

// setBino changes the name in links/ in a meta file.
func setBino(buf []byte, key string) {
	binary.LittleEndian.PutUint16(buf[88:], uint16(len(key)))
	clear(buf[90 : 90+maxBino])
	copy(buf[90:], key)
}

// The identity file gets a new mtime, by whole seconds, when the cache
// has changed, and only then.
func TestTouchIdentity(t *testing.T) {
	e := newEnv(t, Config{CheckpointInterval: time.Hour})
	e.mount()
	mtime := func() int64 {
		m := statOf(t, filepath.Join(e.cache, "identity")).Mtim
		return unix.TimespecToNsec(m) / 1e9
	}
	e.fs.touchIdentity()
	was := mtime()
	e.fs.touchIdentity()
	if mtime() != was {
		t.Fatal("touched without a change")
	}
	for _, change := range []func(){
		func() { must(t, os.Symlink("x", e.m("l"))) },
		func() { must(t, os.WriteFile(e.m("f"), []byte("x"), 0644)) },
		func() { e.sync() },
	} {
		change()
		e.fs.touchIdentity()
		if m := mtime(); m <= was {
			t.Fatalf("mtime %d after a change, was %d", m, was)
		} else {
			was = m
		}
	}
}
