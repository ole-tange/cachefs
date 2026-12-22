// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// plainJournal returns the journal b as versions before 20261257 wrote it.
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
