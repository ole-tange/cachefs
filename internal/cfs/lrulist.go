// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// The control file "lru" lists the cached data in LRU order, the next
// to be evicted first:
//
//	Start  Size Name
//	2324M    3M foo/bar/foo.mov
//
// The LRU holds extents (ExtentBlocks blocks of one file). Extents of
// the same file that follow each other in the LRU and in the file (a
// file read from start to end) are one line. Start is the offset in
// the file of the first cached block of the line, Size the cached bytes
// in it; extents with no cached block left (the evicter removes them
// lazily) are left out. Name is the path in the mount; a file whose
// path cannot be found (removed, still open) shows as "ino N".

// keysOldestFirst returns the extents, the next to be evicted first.
func (l *lru) keysOldestFirst() []lruKey {
	l.mu.Lock()
	defer l.mu.Unlock()
	ks := make([]lruKey, 0, l.l.Len())
	for e := l.l.Back(); e != nil; e = e.Prev() {
		if en := e.Value.(*lruEnt); !en.marker {
			ks = append(ks, en.key)
		}
	}
	return ks
}

// lruFile is what the listing needs to know about one cached file.
type lruFile struct {
	bitmap []byte
	size   int64 // size of the data file; -1 if unknown
	name   string
}

func (f *lruFile) present(b int64) bool {
	i := b / 4
	if i >= int64(len(f.bitmap)) {
		return false
	}
	x := int(f.bitmap[i]>>((b%4)*2)) & 3
	return x == bClean || x == bDirty
}

// lruFiles collects bitmap, size and path of the files in inos. Loaded
// files use their in-memory state; the others their meta file, and
// their path is found by walking the data directory.
func (cfs *FS) lruFiles(inos map[uint64]bool) map[uint64]*lruFile {
	files := make(map[uint64]*lruFile, len(inos))
	cfs.statesMu.Lock()
	loaded := map[uint64]*fileState{}
	for ino := range inos {
		if st := cfs.states[ino]; st != nil {
			st.refs++
			loaded[ino] = st
		}
	}
	cfs.statesMu.Unlock()
	for ino, st := range loaded {
		f := &lruFile{size: -1}
		st.mu.Lock()
		if st.hasData() && !st.removed {
			f.bitmap = append([]byte(nil), st.bitmap...)
		}
		st.mu.Unlock()
		if p, ok := st.rel(); ok && p != "" {
			f.name = p
		}
		var s syscall.Stat_t
		if syscall.Fstat(st.fd, &s) == nil {
			f.size = s.Size
		}
		cfs.putStateTry(st, false)
		files[ino] = f
	}
	missing := map[uint64]*lruFile{}
	for ino := range inos {
		if files[ino] != nil {
			continue
		}
		f := &lruFile{size: -1}
		if h, bm, err := cfs.readMetaFile(ino); err == nil && h.flags&fData != 0 {
			f.bitmap = bm
		}
		var s syscall.Stat_t
		if syscall.Lstat(cfs.linkPath(ino), &s) == nil {
			f.size = s.Size
		}
		files[ino] = f
		if len(f.bitmap) > 0 {
			missing[ino] = f
		}
	}
	// Files that are loaded but have no path from their fd (rare) are
	// looked for too.
	for ino, f := range files {
		if f.name == "" && len(f.bitmap) > 0 {
			missing[ino] = f
		}
	}
	if len(missing) > 0 {
		left := len(missing)
		filepath.WalkDir(cfs.dataDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return nil
			}
			fi, err := d.Info()
			if err != nil {
				return nil
			}
			s, ok := fi.Sys().(*syscall.Stat_t)
			if !ok {
				return nil
			}
			if f := missing[s.Ino]; f != nil && f.name == "" {
				f.name = strings.TrimPrefix(p, cfs.dataDir+"/")
				if left--; left == 0 {
					return fs.SkipAll
				}
			}
			return nil
		})
	}
	for ino, f := range files {
		if f.name == "" {
			f.name = fmt.Sprintf("ino %d", ino)
		}
	}
	return files
}

// lruRow is one line of the listing.
type lruRow struct {
	ino          uint64
	start, bytes int64
}

// LRUList returns the content of the control file "lru".
func (cfs *FS) LRUList() string {
	keys := cfs.lru.keysOldestFirst()
	inos := map[uint64]bool{}
	for _, k := range keys {
		inos[k.ino] = true
	}
	files := cfs.lruFiles(inos)
	eb, bs := cfs.lru.extBlocks, cfs.bs

	// extent returns the offset of the first cached block of k and
	// the cached bytes in it.
	extent := func(k lruKey, f *lruFile) (int64, int64) {
		start, n := int64(-1), int64(0)
		for b := k.ext * eb; b < (k.ext+1)*eb; b++ {
			if !f.present(b) {
				continue
			}
			off := b * bs
			sz := bs
			if f.size >= 0 {
				sz = min(sz, f.size-off)
			}
			if sz <= 0 {
				continue
			}
			if start < 0 {
				start = off
			}
			n += sz
		}
		return start, n
	}

	var rows []lruRow
	var lo, hi int64 // extents of the last row
	for _, k := range keys {
		f := files[k.ino]
		start, n := extent(k, f)
		if n == 0 {
			continue
		}
		if r := len(rows) - 1; r >= 0 && rows[r].ino == k.ino {
			switch k.ext {
			case hi + 1:
				hi = k.ext
				rows[r].bytes += n
				continue
			case lo - 1:
				lo = k.ext
				rows[r].start = start
				rows[r].bytes += n
				continue
			}
		}
		rows = append(rows, lruRow{ino: k.ino, start: start, bytes: n})
		lo, hi = k.ext, k.ext
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%8s %8s %s\n", "Start", "Size", "Name")
	for _, r := range rows {
		fmt.Fprintf(&b, "%8s %8s %s\n", fmtMiB(r.start), fmtMiB(r.bytes), files[r.ino].name)
	}
	return b.String()
}

// fmtMiB shows n bytes in MiB: whole if it is, else with one decimal.
func fmtMiB(n int64) string {
	if n%(1<<20) == 0 {
		return fmt.Sprintf("%dM", n>>20)
	}
	return fmt.Sprintf("%.1fM", float64(n)/(1<<20))
}

// lruListSnapshot returns the listing. The one made for stat is reused
// by the open that follows, so the size shown matches the content on
// kernels that do not honour direct I/O.
func (cfs *FS) lruListSnapshot(fresh bool) string {
	cfs.lruListMu.Lock()
	defer cfs.lruListMu.Unlock()
	if fresh || time.Since(cfs.lruListAt) > 2*time.Second {
		cfs.lruList = cfs.LRUList()
		cfs.lruListAt = time.Now()
	}
	return cfs.lruList
}
