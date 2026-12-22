// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// plainJournal returns the journal b as versions before 20261258 wrote it.
func plainJournal(b []byte) string {
	var out strings.Builder
	for _, l := range bytes.SplitAfter(b, []byte("\n")) {
		body, ck := openLine(bytes.TrimSuffix(l, []byte("\n")))
		if !ck.good {
			out.Write(l)
			continue
		}
		out.Write(append(body, '\n'))
	}
	return out.String()
}

// journal returns the journal of the unmounted cache without checksums.
// Tests that change it write it back like that (setJournal): then only
// what they change is wrong.
func (e *env) journal() string {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.cache, "journal"))
	must(e.t, err)
	return plainJournal(b)
}

func (e *env) setJournal(s string) {
	e.t.Helper()
	must(e.t, os.WriteFile(filepath.Join(e.cache, "journal"), []byte(s), 0600))
	os.Remove(filepath.Join(e.cache, "manifest"))
}

// dropRecords removes the records of these operations from the journal.
func (e *env) dropRecords(ops ...string) {
	e.t.Helper()
	keep := ""
	for _, l := range strings.SplitAfter(e.journal(), "\n") {
		drop := false
		for _, op := range ops {
			drop = drop || strings.Contains(l, `"o":"`+op+`"`)
		}
		if !drop {
			keep += l
		}
	}
	e.setJournal(keep)
}

// metaFile returns the path of the meta file of the cache file at rel.
func (e *env) metaFile(rel string) (string, uint64) {
	e.t.Helper()
	ino := statOf(e.t, filepath.Join(e.cache, "data", rel)).Ino
	return e.mustNew().metaPath(ino), ino
}

// resealMeta makes the checksums in meta file buf right again.
func resealMeta(buf []byte, ino uint64) {
	le := binary.LittleEndian
	var words []uint32
	if rest := buf[metaHeaderSize:]; len(rest) > 0 {
		words = make([]uint32, len(rest)/4)
		for b := range words {
			words[b] = le.Uint32(rest[4*b:])
		}
	}
	le.PutUint32(buf[52:], hashWords(words))
	le.PutUint32(buf[76:], headerSum(buf, ino))
}

// eachMeta calls fn for all meta files of the unmounted cache.
func (e *env) eachMeta(fn func(p string, ino uint64)) {
	e.t.Helper()
	must(e.t, filepath.Walk(filepath.Join(e.cache, "meta"), func(p string, fi os.FileInfo, err error) error {
		if err != nil || fi.IsDir() {
			return err
		}
		if ino, err := strconv.ParseUint(fi.Name(), 16, 64); err == nil {
			fn(p, ino)
		}
		return nil
	}))
}

// encodeV2 returns meta file buf of inode ino as version 2 wrote it.
func encodeV2(t *testing.T, buf []byte, ino uint64) []byte {
	t.Helper()
	if binary.LittleEndian.Uint32(buf[4:]) == 2 {
		return buf
	}
	bs := int64(binary.LittleEndian.Uint32(buf[8:]))
	h, words, err := decodeMeta(buf, ino, bs)
	must(t, err)
	if h.torn || h.version != metaVersion {
		t.Fatalf("inode %d: torn %v, version %d", ino, h.torn, h.version)
	}
	out := bytes.Clone(buf[:metaHeaderSize])
	binary.LittleEndian.PutUint32(out[4:], 2)
	for _, f := range [][2]int{{52, 4}, {76, 4}, {196, 4}, {248, 8}} {
		clear(out[f[0] : f[0]+f[1]])
	}
	if h.flags&fData != 0 {
		bm := make([]byte, (len(words)+3)/4)
		for b, w := range words {
			bm[b/4] |= [3]byte{0, 1, 3}[w&3] << (b % 4 * 2)
		}
		out = append(out, bm...)
	}
	return out
}

// checkSums checks that the meta files of the cleanly unmounted cache fit
// the data, and that all blocks have a checksum.
func (e *env) checkSums() {
	e.t.Helper()
	e.eachMeta(func(p string, ino uint64) {
		b, err := os.ReadFile(p)
		must(e.t, err)
		bs := int64(binary.LittleEndian.Uint32(b[8:]))
		h, words, err := decodeMeta(b, ino, bs)
		if err != nil {
			e.t.Errorf("meta file of inode %d: %v", ino, err)
			return
		}
		data, err := os.ReadFile(p + ".d")
		if h.flags&fData == 0 || err != nil || h.version == 2 {
			return
		}
		if size := int64(len(data)); h.torn || int64(len(words)) != (size+bs-1)/bs {
			e.t.Errorf("meta file of inode %d: torn %v, %d words for %d bytes", ino, h.torn, len(words), size)
			return
		}
		for i, w := range words {
			at := int64(i) * bs
			block := data[at:min(at+bs, int64(len(data)))]
			switch {
			case impossible(w):
				e.t.Errorf("inode %d block %d is %08x", ino, i, w)
			case w == 0:
			case !hasSum(w):
				if !e.unsummed {
					e.t.Errorf("inode %d block %d has no checksum", ino, i)
				}
			case w&sumMask != blockSum(dataCRC(block), h.gen, int64(i), int64(len(block))):
				e.t.Errorf("inode %d block %d of %d does not fit its checksum", ino, i, len(words))
			}
		}
	})
}

// toFormat3 makes the unmounted cache look as version 20261256 leaves it.
func (e *env) toFormat3() {
	e.t.Helper()
	e.unsummed = true
	e.eachMeta(func(p string, ino uint64) {
		b, err := os.ReadFile(p)
		must(e.t, err)
		st := statOf(e.t, p)
		must(e.t, os.WriteFile(p, encodeV2(e.t, b, ino), 0600))
		must(e.t, unix.UtimesNano(p, []unix.Timespec{st.Atim, st.Mtim}))
	})
	e.setJournal(e.journal())
	for name, sep := range map[string]string{"journal.pos": " ", "journal.done": ":"} {
		p := filepath.Join(e.cache, name)
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		out := ""
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if n, _, err := openNum(l, sep); err == nil {
				out += strconv.FormatUint(n, 10) + "\n"
			}
		}
		must(e.t, os.WriteFile(p, []byte(out), 0600))
	}
}

// liveSums checks the checksums of all loaded files against their data.
func (e *env) liveSums() {
	e.t.Helper()
	e.fs.statesMu.Lock()
	defer e.fs.statesMu.Unlock()
	for _, st := range e.fs.states {
		st.mu.Lock()
		size := st.sizeLocked()
		if st.wsum != hashWords(st.words) {
			e.t.Errorf("inode %d: the checksum of the words is wrong", st.ino)
		}
		buf := make([]byte, e.fs.bs)
		dirty := 0
		for i, w := range st.words {
			b := int64(i)
			if wordState(w) == bDirty {
				dirty++
			}
			if !hasSum(w) {
				continue
			}
			n, err := unix.Pread(st.fd, buf[:e.fs.blockLen(b, size)], b*e.fs.bs)
			if err != nil || w&sumMask != blockSum(dataCRC(buf[:n]), st.gen, b, int64(n)) {
				e.t.Errorf("inode %d block %d of %d (%v) does not fit its checksum", st.ino, b, len(st.words), w&3)
			}
		}
		if dirty != st.nDirty {
			e.t.Errorf("inode %d: %d dirty blocks, counted %d", st.ino, dirty, st.nDirty)
		}
		st.mu.Unlock()
	}
}

// Every sum differs if anything it covers does, and is never "unknown".
func TestBlockSum(t *testing.T) {
	data := bytes.Repeat([]byte("abc"), 1000)
	crc := dataCRC(data)
	seen := map[uint32]string{}
	for name, s := range map[string]uint32{
		"":           blockSum(crc, 7, 1, 3000),
		"generation": blockSum(crc, 8, 1, 3000),
		"block":      blockSum(crc, 7, 2, 3000),
		"length":     blockSum(crc, 7, 1, 3001),
		"data":       blockSum(crc^1, 7, 1, 3000),
	} {
		if !hasSum(s) || s&3 != 0 {
			t.Errorf("%s: %08x", name, s)
		}
		if o, twice := seen[s]; twice {
			t.Errorf("%q and %q have the same sum", name, o)
		}
		seen[s] = name
	}
	// A block whose sum would be 0.
	const g = 970731624
	tail := binary.LittleEndian.AppendUint64(nil, g)
	if crc32.Checksum(append(tail, make([]byte, 16)...), castagnoli)&sumMask != 0 || blockSum(0, g, 0, 0) != 4 {
		t.Errorf("%08x, want 4", blockSum(0, g, 0, 0))
	}
	// One flipped bit in a word shows in the sum of the words.
	for b := range int64(100) {
		for _, w := range []uint32{0, bClean, bDirty, crc&sumMask | bClean} {
			for i := range 32 {
				if wordHash(b, w) == wordHash(b, w^1<<i) {
					t.Fatalf("block %d word %08x bit %d", b, w, i)
				}
			}
		}
		if wordHash(b, 0) != 0 {
			t.Fatal("0 must count for nothing")
		}
	}
}

func TestMetaRoundTrip(t *testing.T) {
	h := &metaHdr{flags: fData | fSnap, backingSize: 12345, gen: 99, bt: btime{5, 6}, bino: "a-1", dataCtime: 77}
	words := []uint32{0, 4 | bClean, 0xdeadbeec | bDirty}
	buf := encodeMeta(4096, 42, h, words)
	got, gw, err := decodeMeta(buf, 42, 4096)
	must(t, err)
	if fmt.Sprint(gw) != fmt.Sprint(words) || got.torn || got.whole || got.dataCtime != 77 || got.gen != 99 || got.bino != "a-1" {
		t.Errorf("%+v %v", got, gw)
	}
	if _, _, err := decodeMeta(buf, 43, 4096); err == nil {
		t.Error("a meta file with the name of another inode is accepted")
	}
	// No bit of the header can flip unnoticed.
	for i := range metaHeaderSize * 8 {
		b := bytes.Clone(buf)
		b[i/8] ^= 1 << (i % 8)
		if h, _, err := decodeMeta(b, 42, 4096); err == nil {
			t.Errorf("byte %d bit %d: %+v", i/8, i%8, h)
		}
	}
	for i := metaHeaderSize * 8; i < len(buf)*8; i++ {
		b := bytes.Clone(buf)
		b[i/8] ^= 1 << (i % 8)
		if h, _, err := decodeMeta(b, 42, 4096); err != nil || !h.torn {
			t.Errorf("byte %d bit %d is not noticed: %v", i/8, i%8, err)
		}
	}
	for _, b := range [][]byte{buf[:len(buf)-1], buf[:len(buf)-4], append(bytes.Clone(buf), 0)} {
		if h, _, err := decodeMeta(b, 42, 4096); err != nil || !h.whole {
			t.Errorf("%d bytes: %+v %v", len(b), h, err)
		}
	}
	// Version 2.
	got, gw, err = decodeMeta(encodeV2(t, buf, 42), 42, 4096)
	must(t, err)
	if fmt.Sprint(gw) != fmt.Sprint([]uint32{0, bClean, bDirty, 0}) || !got.whole || got.gen != 99 || got.backingSize != 12345 {
		t.Errorf("%+v %v", got, gw)
	}
}

const testBS = 64 << 10

// edit writes data at off to a file in the mount.
func (e *env) edit(name string, off int64, data []byte) {
	e.t.Helper()
	f, err := os.OpenFile(e.m(name), os.O_WRONLY, 0)
	must(e.t, err)
	_, err = f.WriteAt(data, off)
	must(e.t, err)
	must(e.t, f.Close())
}

// flipData flips a bit in the cached data of a file, and keeps its times.
func (e *env) flipData(name string, off int64) {
	e.t.Helper()
	e.changeData(name, func(f *os.File) {
		var b [1]byte
		_, err := f.ReadAt(b[:], off)
		must(e.t, err)
		b[0] ^= 0x10
		_, err = f.WriteAt(b[:], off)
		must(e.t, err)
	})
}

func (e *env) changeData(name string, fn func(f *os.File)) {
	e.t.Helper()
	e.spoiled = true
	p := filepath.Join(e.cache, "data", name)
	st := statOf(e.t, p)
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	must(e.t, err)
	defer f.Close()
	fn(f)
	must(e.t, unix.UtimesNano(p, []unix.Timespec{st.Atim, st.Mtim}))
}

// patchWords changes the words of a file; the checksum of the header and
// of the words is made right with reseal.
func (e *env) patchWords(name string, reseal bool, fn func(words []byte)) {
	e.t.Helper()
	e.spoiled = true
	p, ino := e.metaFile(name)
	buf, err := os.ReadFile(p)
	must(e.t, err)
	fn(buf[metaHeaderSize:])
	if reseal {
		resealMeta(buf, ino)
	}
	must(e.t, os.WriteFile(p, buf, 0600))
}

// healed says that the damage was found: from now on all must fit again.
func (e *env) healed() {
	e.spoiled = false
	e.mayFind += " B-COUNT" // lru.snap has the count from before
	if e.fs != nil {
		e.fs.sumErrors.Store(0)
	}
}

func (e *env) backingIs(name string, want []byte) {
	e.t.Helper()
	if got, err := os.ReadFile(e.b(name)); err != nil || !bytes.Equal(got, want) {
		e.t.Fatalf("%s in backing is wrong (%d bytes, want %d): %v", name, len(got), len(want), err)
	}
}

// pattern returns n bytes that differ everywhere.
func pattern(seed int64, n int) []byte { return randBytes(rand.New(rand.NewSource(seed)), n) }

// Damaged data, words, or both of a file without changes: what is wrong is
// fetched again, and the right data is read. Backing stays as it is, also
// when a part of a wrong block is written.
func TestSumCleanDamage(t *testing.T) {
	swap := func(a, b []byte) {
		for i := range a {
			a[i], b[i] = b[i], a[i]
		}
	}
	block := func(t *testing.T, f *os.File, b int64) []byte {
		buf := make([]byte, testBS)
		_, err := f.ReadAt(buf, b*testBS)
		must(t, err)
		return buf
	}
	put := func(t *testing.T, f *os.File, b int64, data []byte) {
		_, err := f.WriteAt(data, b*testBS)
		must(t, err)
	}
	for name, damage := range map[string]func(t *testing.T, e *env){
		"flipped bit": func(t *testing.T, e *env) { e.flipData("f", testBS+4711) },
		"last byte":   func(t *testing.T, e *env) { e.flipData("f", 3*testBS+999) },
		"lost block":  func(t *testing.T, e *env) { e.changeData("f", func(f *os.File) { put(t, f, 1, make([]byte, testBS)) }) },
		"data swapped": func(t *testing.T, e *env) {
			e.changeData("f", func(f *os.File) { a, b := block(t, f, 0), block(t, f, 1); put(t, f, 0, b); put(t, f, 1, a) })
		},
		"of another file": func(t *testing.T, e *env) {
			e.changeData("g", func(g *os.File) { e.changeData("f", func(f *os.File) { put(t, f, 1, block(t, g, 1)) }) })
		},
		"swapped with words": func(t *testing.T, e *env) {
			e.changeData("f", func(f *os.File) { a, b := block(t, f, 0), block(t, f, 1); put(t, f, 0, b); put(t, f, 1, a) })
			e.patchWords("f", true, func(w []byte) { swap(w[0:4], w[4:8]) })
		},
		"of another file with words": func(t *testing.T, e *env) {
			e.changeData("g", func(g *os.File) { e.changeData("f", func(f *os.File) { put(t, f, 1, block(t, g, 1)) }) })
			var w1 [4]byte
			e.patchWords("g", true, func(w []byte) { copy(w1[:], w[4:8]) })
			e.patchWords("f", true, func(w []byte) { copy(w[4:8], w1[:]) })
		},
		"words lost": func(t *testing.T, e *env) { e.patchWords("f", false, func(w []byte) { clear(w[4:8]) }) },
		"words halved": func(t *testing.T, e *env) {
			p, _ := e.metaFile("f")
			e.spoiled = true
			must(t, os.Truncate(p, metaHeaderSize+6))
		},
		"meta empty": func(t *testing.T, e *env) { p, _ := e.metaFile("f"); e.spoiled = true; must(t, os.Truncate(p, 0)) },
	} {
		for _, use := range []string{"read", "part write", "append"} {
			t.Run(name+", "+use, func(t *testing.T) {
				t.Parallel()
				e := newEnv(t, Config{})
				f, g := pattern(1, 3*testBS+1000), pattern(2, 3*testBS+1000)
				must(t, os.WriteFile(e.b("f"), f, 0644))
				must(t, os.WriteFile(e.b("g"), g, 0644))
				e.mount()
				e.readsAs("f", f)
				e.readsAs("g", g)
				e.unmount()
				damage(t, e)
				e.mount()
				switch use {
				case "part write":
					copy(f[testBS+100:], "changed")
					copy(f[3*testBS+100:], "changed")
					e.edit("f", testBS+100, []byte("changed"))
					e.edit("f", 3*testBS+100, []byte("changed"))
				case "append":
					f = append(f, "more"...)
					e.edit("f", int64(len(f)-4), []byte("more"))
				}
				e.readsAs("f", f)
				e.sync()
				e.backingIs("f", f)
				e.backingIs("g", g)
				if h := e.fs.hold.Load(); h != nil {
					t.Error(h)
				}
				if e.fs.sumErrors.Load() == 0 && !strings.HasPrefix(name, "words") && name != "meta empty" {
					t.Error("not counted")
				}
				// All is well now.
				e.healed()
				e.unmount()
				e.mount()
				e.readsAs("f", f)
			})
		}
	}
}

// Damaged data of a changed block: reading it is an error, no byte of it
// gets to backing, and all changes are held. After resume it is used as it
// is.
func TestSumDirtyDamage(t *testing.T) {
	for _, use := range []string{"read", "sync", "part write", "cut"} {
		t.Run(use, func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			old := pattern(1, 3*testBS+1000)
			must(t, os.WriteFile(e.b("f"), old, 0644))
			e.mount()
			want := bytes.Clone(old)
			copy(want[testBS:], pattern(3, testBS))
			e.edit("f", testBS, want[testBS:2*testBS])
			must(t, os.WriteFile(e.m("other"), []byte("other"), 0644))
			e.unmount()
			e.flipData("f", testBS+4711)
			e.mount()
			switch use {
			case "read":
				if _, err := os.ReadFile(e.m("f")); errnoOf(err) != unix.EIO {
					t.Fatalf("read: %v", err)
				}
				// The other blocks can be read.
				f, err := os.Open(e.m("f"))
				must(t, err)
				defer f.Close()
				b := make([]byte, 100)
				_, err = f.ReadAt(b, 10)
				must(t, err)
				if !bytes.Equal(b, old[10:110]) {
					t.Error("block 0 is wrong")
				}
				f.Close()
			case "sync":
				if s := e.ctl("sync"); !strings.Contains(s, "damaged") {
					t.Fatal(s)
				}
			case "part write":
				f, err := os.OpenFile(e.m("f"), os.O_WRONLY, 0)
				must(t, err)
				if _, err := f.WriteAt([]byte("x"), testBS+7); errnoOf(err) != unix.EIO {
					t.Fatalf("write: %v", err)
				}
				f.Close()
			case "cut":
				if err := os.Truncate(e.m("f"), testBS+7); errnoOf(err) != unix.EIO {
					t.Fatalf("truncate: %v", err)
				}
			}
			if st := e.ctl("status"); !strings.Contains(grepLine(st, "checksum_errors"), "1") {
				t.Error(st)
			}
			if use != "sync" {
				e.isHeld("damaged", "checksum")
			}
			e.backingIs("f", old)
			if _, err := os.Lstat(e.b("other")); err == nil && use != "sync" {
				t.Error("another change was written")
			}
			e.ctl("resume")
			e.sync()
			want[testBS+4711] ^= 0x10
			e.readsAs("f", want)
			e.backingIs("f", want)
			e.backingIs("other", []byte("other"))
			e.healed()
			e.unmount()
		})
	}
}

// A changed block that is wrong but overwritten in full is no problem.
func TestSumOverwriteDamage(t *testing.T) {
	e := newEnv(t, Config{})
	e.mount()
	must(t, os.WriteFile(e.m("f"), pattern(1, testBS+1000), 0644))
	e.unmount()
	e.flipData("f", 7)
	e.flipData("f", testBS+7)
	e.mount()
	want := pattern(2, testBS+1000)
	e.edit("f", 0, want)
	e.readsAs("f", want)
	e.sync()
	e.backingIs("f", want)
	e.healed()
}

// Each bit of the words of a changed file: whatever the word says then, no
// change is lost, nothing wrong gets to backing, and only damage holds.
func TestSumWordBitsChanged(t *testing.T) {
	for part := range 4 {
		t.Run(fmt.Sprint(part), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{ReadAhead: 0})
			want := pattern(1, 4*testBS+1000)
			must(t, os.WriteFile(e.b("f"), want, 0644))
			r := rand.New(rand.NewSource(int64(part)))
			for bit := part; bit < 3*32; bit += 4 {
				// Block 0 is not cached, 1 is clean, 2 is changed.
				e.mount()
				f, err := os.OpenFile(e.m("f"), os.O_RDWR, 0)
				must(t, err)
				_, err = f.ReadAt(make([]byte, 10), testBS)
				must(t, err)
				copy(want[2*testBS:], randBytes(r, testBS))
				_, err = f.WriteAt(want[2*testBS:3*testBS], 2*testBS)
				must(t, err)
				f.Close()
				e.evictBlock("f", 0)
				e.unmount()
				old, err := os.ReadFile(e.b("f"))
				must(t, err)
				e.patchWords("f", false, func(w []byte) { w[bit/8] ^= 1 << (bit % 8) })
				e.mount()
				if h := e.fs.hold.Load(); !h.decided() || !strings.Contains(h.Error(), "damaged") {
					t.Fatalf("bit %d: hold %v", bit, h)
				}
				e.ctl("sync")
				e.backingIs("f", old)
				e.ctl("resume")
				e.sync()
				e.readsAs("f", want)
				e.backingIs("f", want)
				e.unmount()
			}
		})
	}
}

// The same for a file without changes: it is read right, without a hold.
func TestSumWordBitsClean(t *testing.T) {
	e := newEnv(t, Config{ReadAhead: 0})
	want := pattern(1, 3*testBS+1000)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	for bit := range 2 * 32 {
		e.mount()
		e.readsAs("f", want)
		e.evictBlock("f", 0)
		e.unmount()
		e.patchWords("f", false, func(w []byte) { w[bit/8] ^= 1 << (bit % 8) })
		e.mount()
		e.readsAs("f", want)
		if h := e.fs.hold.Load(); h != nil {
			t.Fatalf("bit %d: %v", bit, h)
		}
		e.healed()
		e.unmount()
	}
	e.backingIs("f", want)
}

// evictBlock drops a clean block of a file.
func (e *env) evictBlock(name string, b int64) {
	e.t.Helper()
	ino := statOf(e.t, filepath.Join(e.cache, "data", name)).Ino
	st := e.fs.stateByIno(ino, 0)
	if st == nil {
		e.t.Fatal("no state")
	}
	defer e.fs.putState(st)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bits(b) == bClean {
		st.dropLocked([]int64{b})
	}
}

// Every byte of the header, in a file with and one without changes.
func TestSumHeaderBytes(t *testing.T) {
	for part := range 4 {
		t.Run(fmt.Sprint(part), func(t *testing.T) {
			t.Parallel()
			e := newEnv(t, Config{})
			r := rand.New(rand.NewSource(int64(part)))
			clean, want := pattern(1, 2*testBS+1000), pattern(2, 2*testBS+1000)
			must(t, os.WriteFile(e.b("clean"), clean, 0644))
			must(t, os.WriteFile(e.b("f"), want, 0644))
			for at := part; at < metaHeaderSize; at += 4 {
				e.mount()
				e.readsAs("clean", clean)
				copy(want[testBS:], randBytes(r, 1000))
				e.edit("f", testBS, want[testBS:testBS+1000])
				e.unmount()
				old, err := os.ReadFile(e.b("f"))
				must(t, err)
				e.spoiled = true
				for _, name := range []string{"clean", "f"} {
					p, _ := e.metaFile(name)
					b, err := os.ReadFile(p)
					must(t, err)
					b[at] ^= 1 << r.Intn(8)
					must(t, os.WriteFile(p, b, 0600))
				}
				e.mount()
				e.readsAs("clean", clean)
				e.ctl("sync")
				if h := e.fs.hold.Load(); !h.decided() || !strings.Contains(h.Error(), "damaged") {
					t.Fatalf("byte %d: hold %v", at, h)
				}
				e.backingIs("f", old)
				e.ctl("resume")
				e.sync()
				e.readsAs("f", want)
				e.backingIs("f", want)
				e.backingIs("clean", clean)
				e.unmount()
			}
		})
	}
}

// Many readers of a wrong block all get the right data.
func TestSumDamageManyReaders(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 4096})
	want := pattern(1, 200*4096)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	e.readsAs("f", want)
	e.unmount()
	for b := range int64(200) {
		if b%3 != 0 {
			e.flipData("f", b*4096+b)
		}
	}
	e.mount()
	st := e.state("f")
	defer e.fs.putState(st)
	h := &fileHandle{st: st}
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(i)))
			for range 100 {
				off, buf := r.Intn(len(want)), make([]byte, 20000)
				res, errno := h.Read(t.Context(), buf, int64(off))
				if errno != 0 {
					t.Error(errno)
					return
				}
				got, _ := res.Bytes(nil)
				if !bytes.Equal(got, want[off:min(off+20000, len(want))]) {
					t.Errorf("wrong data at %d", off)
				}
			}
		}()
	}
	wg.Wait()
	e.liveSums()
}

// The blocks after a sequential read are compared before they are read, and
// Stop waits for that. Reads here and there do not start it.
func TestSumAhead(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 64 << 10})
	want := pattern(1, 16<<20)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	e.readsAs("f", want)
	e.unmount()
	e.flipData("f", 4<<20)
	e.mount()
	st := e.state("f")
	h := &fileHandle{st: st}
	read := func(off, end int64) {
		t.Helper()
		for ; off < end; off += 128 << 10 {
			res, errno := h.Read(t.Context(), make([]byte, 128<<10), off)
			if errno != 0 {
				t.Fatal(errno)
			}
			if got, _ := res.Bytes(nil); !bytes.Equal(got, want[off:off+128<<10]) {
				t.Fatalf("wrong data at %d", off)
			}
		}
	}
	busy := func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.ahead
	}
	for off := int64(0); off < 16<<20; off += 3 << 20 {
		read(off, off+128<<10)
		if busy() {
			t.Fatal("a read at random started the check ahead")
		}
	}
	read(0, 2<<20)
	waitFor(t, func() bool { return !busy() })
	if n := e.fs.sumErrors.Load(); n != 1 {
		t.Fatalf("%d wrong blocks found, want 1", n)
	}
	read(0, 16<<20)
	e.fs.putState(st)
	e.healed()
	e.unmount()

	for range 20 {
		e.mount()
		f, err := os.Open(e.m("f"))
		must(t, err)
		_, err = io.CopyN(io.Discard, f, 2<<20)
		must(t, err)
		must(t, f.Close())
		e.unmount()
	}
}

// state loads the cache file at rel; release it with putState.
func (e *env) state(rel string) *fileState {
	e.t.Helper()
	p := filepath.Join(e.cache, "data", rel)
	st, err := e.fs.getState(statOf(e.t, p).Ino, func() (int, error) { return unix.Open(p, unix.O_RDWR|unix.O_CLOEXEC, 0) })
	must(e.t, err)
	return st
}

// A block gets its checksum when nobody writes to it any more, and all have
// one after an fsync and a clean unmount.
func TestSumWhenQuiet(t *testing.T) {
	e := newEnv(t, Config{CheckpointInterval: time.Hour})
	e.mount()
	f, err := os.Create(e.m("f"))
	must(t, err)
	_, err = f.Write(pattern(1, 2*testBS+100))
	must(t, err)
	st := e.state("f")
	defer e.fs.putState(st)
	known := func() (n int) {
		st.mu.Lock()
		defer st.mu.Unlock()
		for _, w := range st.words {
			if hasSum(w) {
				n++
			}
		}
		return n
	}
	for i, want := range []int{0, 3, 2, 3} {
		if i == 2 {
			_, err = f.WriteAt([]byte("x"), testBS)
			must(t, err)
		}
		if e.fs.checkpoint(false); known() != want {
			t.Fatalf("checkpoint %d: %d sums, want %d", i, known(), want)
		}
		e.liveSums()
	}
	_, err = f.WriteAt([]byte("y"), testBS)
	must(t, err)
	must(t, f.Sync())
	if known() != 3 {
		t.Fatalf("%d sums after fsync", known())
	}
	must(t, f.Close())
}

// A file that grows and shrinks: the last block has another length then.
func TestSumLength(t *testing.T) {
	e := newEnv(t, Config{BlockSize: 4096, CheckpointInterval: time.Hour})
	want := pattern(1, 3*4096+100)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	e.readsAs("f", want)
	step := func(what string, fn func() error) {
		t.Helper()
		must(t, fn())
		e.liveSums()
		e.readsAs("f", want)
		e.fs.checkpoint(true)
		e.liveSums()
		if e.fs.sumErrors.Load() != 0 {
			t.Fatal(what)
		}
	}
	cut := func(n int) func() error { return func() error { return os.Truncate(e.m("f"), int64(n)) } }
	for range 2 {
		want = append(want, make([]byte, 50)...)
		step("a bit longer", cut(len(want)))
		want = append(want, make([]byte, 3*4096)...)
		step("three blocks longer", cut(len(want)))
		want = want[:2*4096+5]
		step("cut", cut(len(want)))
		want = append(want, make([]byte, 5000)...)
		copy(want[len(want)-10:], "0123456789")
		step("written beyond the end", func() error { e.edit("f", int64(len(want)-10), []byte("0123456789")); return nil })
		want = want[:4096]
		step("cut at a block", cut(len(want)))
		want = append(want, "abc"...)
		step("append", func() error { e.edit("f", 4096, []byte("abc")); return nil })
		e.sync()
		e.backingIs("f", want)
		e.unmount()
		e.mount()
	}
}

// A new file is cut while it is uploaded, and gets longer again: zeros, not
// what the upload wrote.
func TestCutDuringUpload(t *testing.T) {
	e := newEnv(t, Config{})
	e.mount()
	defer func() { testHookUpload = nil }()
	must(t, os.WriteFile(e.m("f"), pattern(1, 4*testBS), 0644))
	first := true
	testHookUpload = func(*fileState) {
		if first {
			first = false
			must(t, os.Truncate(e.m("f"), testBS))
		}
	}
	e.fs.hold.Store(nil)
	st := e.state("f")
	defer e.fs.putState(st)
	e.ctl("flush")
	waitFor(t, func() bool { st.mu.Lock(); defer st.mu.Unlock(); return !first && st.uploading == 0 })
	must(t, os.Truncate(e.m("f"), 4*testBS))
	want := append(pattern(1, 4*testBS)[:testBS], make([]byte, 3*testBS)...)
	e.readsAs("f", want)
	e.sync()
	e.backingIs("f", want)
}

// No data changes if the journal cannot take the record of it.
func TestJournalBeforeData(t *testing.T) {
	e := newEnv(t, Config{})
	want := pattern(1, 2*testBS)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	e.readsAs("f", want)
	st := e.state("f")
	defer e.fs.putState(st)
	good := e.fs.j.f
	var err error
	e.fs.j.f, err = os.Open(filepath.Join(e.cache, "journal")) // read only
	must(t, err)
	if _, errno := st.write([]byte("x"), 10); errno == 0 {
		t.Error("written without a record")
	}
	if errno := st.truncate(10); errno == 0 {
		t.Error("cut without a record")
	}
	e.fs.j.f.Close()
	e.fs.j.f = good
	e.readsAs("f", want)
	if _, errno := st.write([]byte("x"), 10); errno != 0 {
		t.Error(errno)
	}
	want[10] = 'x'
	e.sync()
	e.backingIs("f", want)
}

// Meta files of version 2, with clean and changed blocks, and a journal
// without checksums.
func TestFormat3Cache(t *testing.T) {
	for _, crash := range []bool{false, true} {
		t.Run(fmt.Sprint("crash=", crash), func(t *testing.T) {
			e := newEnv(t, Config{})
			clean, want := pattern(1, 5*testBS+1000), pattern(2, 5*testBS+1000)
			must(t, os.WriteFile(e.b("clean"), clean, 0644))
			must(t, os.WriteFile(e.b("f"), want, 0644))
			must(t, os.WriteFile(e.b("gone"), want, 0644))
			e.mount()
			e.readsAs("clean", clean)
			e.readsAs("f", want)
			copy(want[testBS:], pattern(3, 1000))
			e.edit("f", testBS, want[testBS:testBS+1000])
			must(t, os.WriteFile(e.m("new"), pattern(4, testBS+5), 0644))
			must(t, os.Remove(e.m("gone")))
			e.unmount()
			e.toFormat3()
			if crash {
				os.Remove(filepath.Join(e.cache, "clean"))
				e.setJournal(e.journal() + `{"s":99,"t":`)
			}
			e.mount()
			n := e.fetched()
			e.readsAs("clean", clean)
			e.readsAs("f", want)
			if e.fetched() != n {
				t.Error("fetched again")
			}
			if h := e.fs.hold.Load(); h != nil {
				t.Fatal(h)
			}
			if j, err := os.ReadFile(filepath.Join(e.cache, "journal")); err != nil || !strings.Contains(string(j), `"ck":"00000000`) {
				t.Errorf("journal: %s %v", j, err)
			}
			e.unmount()
			e.mount()
			copy(clean[2*testBS+10:], "changed")
			e.edit("clean", 2*testBS+10, []byte("changed"))
			e.readsAs("clean", clean)
			e.sync()
			e.backingIs("clean", clean)
			e.backingIs("f", want)
			e.backingIs("new", pattern(4, testBS+5))
			if _, err := os.Lstat(e.b("gone")); err == nil {
				t.Error("not removed")
			}
			e.unmount()
			// A changed file is written anew.
			p, ino := e.metaFile("clean")
			b, err := os.ReadFile(p)
			must(t, err)
			h, _, err := decodeMeta(b, ino, testBS)
			if err != nil || h.version != metaVersion {
				t.Errorf("version %d, %v", h.version, err)
			}
		})
	}
}

// killMeta makes writes to large meta files end at the nth step, as if
// cachefs was killed there: nothing more is written.
func killMeta(t *testing.T, e *env, n int) (killed func() bool) {
	var mu sync.Mutex
	testHookMetaWrite = func(p string) error {
		mu.Lock()
		defer mu.Unlock()
		if n--; n < 0 {
			return errors.New("killed")
		}
		return nil
	}
	t.Cleanup(func() { testHookMetaWrite = nil })
	return func() bool { mu.Lock(); defer mu.Unlock(); return n < 0 }
}

// A meta file of several pages, and cachefs is killed between two writes to
// it: that is no damage, and no change is lost.
func TestLargeMetaKilled(t *testing.T) {
	const bs, blocks = 4096, 3000 // three pages
	for _, format3 := range []bool{false, true} {
		for n, killed := 0, true; killed; n++ {
			t.Run(fmt.Sprintf("format3=%v, write %d", format3, n), func(t *testing.T) {
				e := newEnv(t, Config{BlockSize: bs, CheckpointInterval: time.Hour, ReadAhead: 1})
				want := pattern(1, blocks*bs+5)
				must(t, os.WriteFile(e.b("f"), want, 0644))
				e.mount()
				e.readsAs("f", want)
				copy(want[7*bs:], pattern(2, bs))
				e.edit("f", 7*bs, want[7*bs:8*bs])
				e.unmount()
				if format3 {
					e.toFormat3()
				}
				e.mount()
				isKilled := killMeta(t, e, n)
				for i, b := range []int{5, 1000, 1001, 1500, 2990} {
					copy(want[b*bs:], pattern(int64(10+i), bs))
					e.edit("f", int64(b*bs), want[b*bs:(b+1)*bs])
				}
				want = append(want, pattern(3, 100*bs)...)
				e.edit("f", blocks*bs+5, want[blocks*bs+5:])
				e.fs.checkpoint(false)
				if killed = isKilled(); !killed {
					testHookMetaWrite = nil
				}
				// The rest of the unmount cannot write it either.
				e.spoiled = true // not to be looked at
				e.unmount()
				testHookMetaWrite = nil
				os.Remove(filepath.Join(e.cache, "clean"))
				e.mount()
				if h := e.fs.hold.Load(); h != nil {
					t.Fatal(h)
				}
				e.readsAs("f", want)
				e.sync()
				e.backingIs("f", want)
				if n := e.fs.sumErrors.Load(); n != 0 {
					t.Errorf("%d checksum errors", n)
				}
				e.unsummed = true
				e.healed()
			})
			if t.Failed() {
				return
			}
			if n > 50 {
				t.Fatal("no end")
			}
		}
	}
}

// The same when blocks of a file without changes are evicted.
func TestLargeMetaKilledEvict(t *testing.T) {
	const bs, blocks = 4096, 3000
	for n, killed := 0, true; killed; n++ {
		e := newEnv(t, Config{BlockSize: bs, CheckpointInterval: time.Hour, ReadAhead: 1})
		want := pattern(1, blocks*bs+5)
		must(t, os.WriteFile(e.b("f"), want, 0644))
		e.mount()
		e.readsAs("f", want)
		e.fs.checkpoint(true)
		isKilled := killMeta(t, e, n)
		st := e.state("f")
		st.mu.Lock()
		st.dropLocked([]int64{3, 1500, 2999}) // logs that it cannot
		st.mu.Unlock()
		e.fs.putState(st)
		killed = isKilled()
		e.spoiled = true
		e.unmount()
		testHookMetaWrite = nil
		os.Remove(filepath.Join(e.cache, "clean"))
		e.mount()
		e.readsAs("f", want)
		e.healed()
		e.unmount()
		if t.Failed() || n > 50 {
			t.Fatalf("write %d", n)
		}
	}
}

// Data that is left in blocks that are not cached (cachefs was killed
// between the two steps of an eviction) does not count as changed later.
func TestLeftoverDataNotUploaded(t *testing.T) {
	e := newEnv(t, Config{ReadAhead: 0})
	want := pattern(1, 4*testBS)
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	e.readsAs("f", want)
	e.unmount()
	e.patchWords("f", true, func(w []byte) { clear(w[8:12]) })
	os.Remove(filepath.Join(e.cache, "clean"))
	e.healed()
	e.mount()
	// Someone changes that block, and we another one.
	e.unmount()
	copy(want[2*testBS:], "theirs")
	must(t, os.WriteFile(e.b("f"), want, 0644))
	e.mount()
	f, err := os.OpenFile(e.m("f"), os.O_RDWR, 0)
	must(t, err)
	copy(want, "ours")
	_, err = f.WriteAt([]byte("ours"), 0)
	must(t, err)
	must(t, f.Close())
	e.crash()
	e.mount()
	e.sync()
	e.backingIs("f", want)
}

// More changed pages in a row than are written at a time.
func TestMetaManyPages(t *testing.T) {
	fs := &FS{metaDir: t.TempDir(), bs: 4096}
	const ino = 77
	words := make([]uint32, 700*metaPage/4)
	h := &metaHdr{flags: fData, gen: 5}
	if err := fs.writeMeta(ino, h, words, nil, false); err != nil {
		t.Fatal(err)
	}
	pages := bitset{}
	for b := range words {
		words[b] = bDirty | uint32(b+1)<<2
		pages.add((metaHeaderSize + 4*int64(b)) / metaPage)
	}
	h.wsum = hashWords(words)
	if err := fs.writeMeta(ino, h, words, pages, false); err != nil {
		t.Fatal(err)
	}
	buf, err := os.ReadFile(fs.metaPath(ino))
	if err != nil {
		t.Fatal(err)
	}
	got, now, err := decodeMeta(buf, ino, fs.bs)
	if err != nil || got.torn || !slices.Equal(now, words) {
		t.Fatalf("the meta file is not what was written: %v, torn %v", err, got != nil && got.torn)
	}
}
