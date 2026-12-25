// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// The part of fsck about the names in data/, the meta files, and the data.

// walk calls visit for directory root and all that is in it, from several
// goroutines. rel is relative to root. It does not follow links, and stays
// on the file system of root.
func (c *Fsck) walk(ctx context.Context, root string, visit func(rel string, st *unix.Stat_t, bt btime), unread func(p string, err error)) {
	var top unix.Stat_t
	bt, err := lstatx(root, &top)
	if os.IsNotExist(err) {
		return
	} else if err != nil {
		unread(root, err)
		return
	}
	visit("", &top, bt)
	if top.Mode&unix.S_IFMT != unix.S_IFDIR {
		return
	}
	var mu sync.Mutex
	cond := sync.NewCond(&mu)
	todo, busy := []string{""}, 0 // the last one first, so it stays short
	var wg sync.WaitGroup
	for range c.cfg.Jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			defer mu.Unlock()
			for {
				for len(todo) == 0 && busy > 0 {
					cond.Wait()
				}
				if len(todo) == 0 || ctx.Err() != nil {
					cond.Broadcast()
					return
				}
				dir := todo[len(todo)-1]
				todo = todo[:len(todo)-1]
				busy++
				mu.Unlock()
				var dirs []string
				err := c.eachName(filepath.Join(root, dir), func(name string) bool {
					rel := joinPath(dir, name)
					var st unix.Stat_t
					bt, err := lstatx(filepath.Join(root, rel), &st)
					if err != nil {
						unread(filepath.Join(root, rel), err)
						return ctx.Err() == nil
					}
					visit(rel, &st, bt)
					if st.Mode&unix.S_IFMT == unix.S_IFDIR && st.Dev == top.Dev {
						dirs = append(dirs, rel)
					}
					return ctx.Err() == nil
				})
				if err != nil {
					unread(filepath.Join(root, dir), err)
				}
				mu.Lock()
				todo = append(todo, dirs...)
				busy--
				cond.Broadcast()
			}
		}()
	}
	wg.Wait()
}

// readNames notes all inodes in data/, and how many names they have.
func (c *Fsck) readNames(ctx context.Context) {
	if c.unchecked != "" {
		return
	}
	c.walk(ctx, c.fs.dataDir, func(_ string, st *unix.Stat_t, bt btime) {
		c.names.Add(1)
		e := fsckEnt{ino: st.Ino, born: bt.ns(), nlink: uint32(st.Nlink), names: 1}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			e.flags = entReg
		case unix.S_IFDIR:
			e.flags = entDir
		}
		if st.Size == 0 {
			e.flags |= entEmpty
		}
		s := &c.shards[st.Ino&0xfff]
		s.mu.Lock()
		s.ents = append(s.ents, e)
		s.mu.Unlock()
	}, c.unread)
	for _, dir := range []string{"links", "tmp", "unplaced", "fsck"} {
		c.walk(ctx, filepath.Join(c.cfg.CacheDir, dir), func(_ string, st *unix.Stat_t, _ btime) {
			if st.Mode&unix.S_IFMT == unix.S_IFREG {
				s := &c.shards[st.Ino&0xfff]
				s.mu.Lock()
				s.others = append(s.others, st.Ino)
				s.mu.Unlock()
			}
		}, c.unread)
	}
	for i := range c.shards {
		s := &c.shards[i]
		slices.SortFunc(s.ents, func(a, b fsckEnt) int { return cmp.Compare(a.ino, b.ino) })
		n := 0
		for _, e := range s.ents {
			if n > 0 && s.ents[n-1].ino == e.ino {
				s.ents[n-1].names++
				continue
			}
			s.ents[n] = e
			n++
		}
		s.ents = slices.Clip(s.ents[:n])
		s.others = slices.DeleteFunc(s.others, func(ino uint64) bool {
			e := s.find(ino)
			if e != nil {
				e.other++
			}
			return e != nil
		})
	}
	var fst unix.Statfs_t
	if unix.Statfs(c.fs.dataDir, &fst) == nil {
		switch uint64(uint32(fst.Type)) {
		case 0x2fc12fc1, 0xf2f52010, 0xca451a4e: // ZFS, F2FS, bcachefs
			c.noHoles = true
		}
	}
}

// fsckFile is an inode with files in meta/.
type fsckFile struct {
	ino        uint64
	meta, link string // the paths, "": there is none
}

// checkFiles checks the meta files, and the data by them.
func (c *Fsck) checkFiles(ctx context.Context) {
	if c.unchecked != "" {
		return
	}
	var next atomic.Int64
	var wg sync.WaitGroup
	for range c.cfg.Jobs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w := &fsckWorker{ctx: ctx, c: c, raw: make([]byte, 256<<10), data: make([]byte, sumPiece)}
			for ctx.Err() == nil {
				i := next.Add(1) - 1
				if i >= int64(len(c.shards)) {
					return
				}
				w.checkShard(uint64(i))
			}
		}()
	}
	wg.Wait()
}

// fsckWorker has the buffers of a goroutine that checks files.
type fsckWorker struct {
	ctx  context.Context
	c    *Fsck
	raw  []byte // of the meta file
	data []byte
	// full: note all blocks, and compare all data.
	full bool
	at   int64 // where data[:n] is in the data file
	n    int
}

// checkShard checks the inodes with the lower 12 bits i.
func (w *fsckWorker) checkShard(i uint64) {
	c := w.c
	s := &c.shards[i]
	files := map[uint64]*fsckFile{}
	read := func(dir string, old bool) {
		err := c.eachName(filepath.Join(c.fs.metaDir, dir), func(name string) bool {
			num, link := strings.CutSuffix(name, ".d")
			ino, err := strconv.ParseUint(num, 16, 64)
			if err != nil || strconv.FormatUint(ino, 16) != num || !old && ino&0xfff != i {
				f := Finding{Code: "M-NAME", File: "meta/" + dir + "/" + name}
				if strings.HasSuffix(name, ".tmp") {
					f.Detail = "left by a crash"
				} else {
					f.Class = FsckClean
					f.Detail = "it is not where cachefs looks for it"
				}
				if !old || i>>8 == 0 {
					c.found(f)
					c.noteStrange(f)
				}
				return true
			}
			if ino&0xfff != i {
				return true
			}
			f := files[ino]
			if f == nil {
				f = &fsckFile{ino: ino}
				files[ino] = f
			}
			p := filepath.Join(c.fs.metaDir, dir, name)
			if link {
				f.link = p
			} else {
				f.meta = p
			}
			return true
		})
		if err != nil {
			c.unread(filepath.Join(c.fs.metaDir, dir), err)
		}
	}
	if c.oldDirs {
		read(fmt.Sprintf("%02x", i&0xff), true)
	}
	if _, ok := slices.BinarySearch(c.dirs, int(i)); ok {
		read(fmt.Sprintf("%03x", i), false)
	}
	for _, f := range files {
		if w.ctx.Err() != nil {
			return
		}
		c.files.Add(1)
		w.checkFile(s, f)
	}
	if c.moved != "" {
		return
	}
	for k := range s.ents {
		e := &s.ents[k]
		if e.flags&entReg == 0 {
			continue
		}
		f := files[e.ino]
		if e.flags&(entMeta|entBadMeta) == 0 {
			c.found(Finding{Code: "E-NOMETA", Class: c.noMetaClass(e), Ino: e.ino, Detail: "it has no meta file"})
		}
		names := e.names + e.other
		if f != nil && e.flags&entLink != 0 {
			names++
		}
		if names != e.nlink {
			c.found(Finding{Code: "E-NLINK", Class: c.class(true, false), Ino: e.ino, Detail: fmt.Sprintf("it has %d names, and %d of them are in the cache", e.nlink, names)})
		}
	}
}

func (c *Fsck) noMetaClass(e *fsckEnt) FsckClass {
	switch {
	case c.recs[e.ino] != nil && !c.recs[e.ino].gone:
		return FsckDirty
	case e.flags&entEmpty != 0:
		return FsckInfo
	}
	return FsckClean
}

// checkFile checks the meta file of an inode, and what belongs to it.
func (w *fsckWorker) checkFile(s *fsckShard, f *fsckFile) {
	c := w.c
	here := c.moved == "" // the inode numbers can be compared
	var e *fsckEnt
	if here {
		e = s.find(f.ino)
	}
	rec := c.recs[f.ino]
	gone := rec
	if rec != nil && rec.gone {
		rec = nil
	}
	say := func(code string, class FsckClass, what string) {
		c.found(Finding{Code: code, Class: class, Ino: f.ino, Detail: what})
	}
	orphan := func(class FsckClass, what string) {
		f := Finding{Code: "D-ORPHAN", Class: class, Ino: f.ino, Detail: what}
		if rec != nil {
			f.Path = rec.name
		}
		c.found(f)
	}
	blocks := func(code string, class FsckClass, l *blockList, what string) {
		if l.n == 0 {
			return
		}
		at := fmt.Sprintf("block %d (at %d)", l.runs[0].From, l.runs[0].From*c.fs.bs)
		if l.n > 1 {
			at = fmt.Sprintf("%d blocks (the first: %d)", l.n, l.runs[0].From)
		}
		c.found(Finding{Code: code, Class: class, Ino: f.ino, Blocks: l.runs, NBlocks: l.n, Detail: at + ": " + what})
	}

	// The link to the data.
	var st unix.Stat_t
	linked := false
	if f.link != "" {
		_, err := lstatx(f.link, &st)
		switch {
		case err != nil:
			c.unread(f.link, err)
		case st.Mode&unix.S_IFMT != unix.S_IFREG:
			say("D-INO", c.class(false, rec != nil), "its link in meta/ is no file")
		case here && st.Ino != f.ino:
			say("D-INO", c.class(false, rec != nil), fmt.Sprintf("its link in meta/ is another file (inode %d)", st.Ino))
		default:
			linked = true
			if e != nil {
				e.flags |= entLink
			}
		}
	}
	if f.meta == "" {
		if e == nil && here {
			orphan(c.class(true, rec != nil), "its data has no name in the cache, and no meta file")
		}
		return // E-NOMETA tells the rest
	}

	// The header.
	mf, err := openRead(f.meta, 0)
	if err != nil {
		if e != nil {
			e.flags |= entBadMeta
		}
		c.unreadMeta(f.ino, f.meta, err)
		return
	}
	defer mf.Close()
	var ms unix.Stat_t
	n := 0
	if err = unix.Fstat(int(mf.Fd()), &ms); err == nil {
		if ms.Mode&unix.S_IFMT != unix.S_IFREG {
			err = errors.New("it is no file")
		} else if n, err = mf.ReadAt(w.raw, 0); err == io.EOF {
			err = nil
		}
	}
	if err != nil {
		if e != nil {
			e.flags |= entBadMeta
		}
		c.unreadMeta(f.ino, f.meta, err)
		return
	}
	h, err := decodeHeader(w.raw[:n], f.ino, c.fs.bs)
	if err == nil && h.bt.nsec >= 1e9 {
		err = errors.New("bad birth time")
	}
	if err != nil {
		if e != nil {
			e.flags |= entBadMeta
		} else if here && !linked {
			say("M-ORPHAN", FsckInfo, "a damaged meta file of no file")
			return
		}
		code := "M-DECODE"
		if n >= metaHeaderSize && string(w.raw[:4]) == metaMagic && w.raw[4] == metaVersion && strings.Contains(err.Error(), "checksum") {
			code = "M-SUM"
		}
		// A power failure can leave it empty.
		leftover := allZero(w.raw[:min(n, metaHeaderSize)]) && rec == nil && !linked
		what := fmt.Sprintf("its meta file cannot be used: %v", err)
		if linked && rec == nil {
			what += fmt.Sprintf(": the cached data (%s) is fetched again", humanSize(float64(st.Blocks)*512))
		} else if rec != nil {
			what += ": which blocks were changed is not known"
		}
		say(code, c.class(leftover, rec != nil), what)
		return
	}
	if gone != nil && (gone.gen == h.gen || h.flags&fData == 0 && linked) {
		rec = gone
	}
	if h.version == 2 {
		c.v2.Add(1)
	} else {
		c.v3.Add(1)
	}
	if e != nil && h.bt != (btime{e.born / 1e9, uint32(e.born % 1e9)}) {
		if e.flags&entReg != 0 && linked {
			e.flags |= entBadMeta
			say("M-BTIME", c.class(false, rec != nil), "its meta file is that of another file")
		} else {
			say("M-BTIME", FsckInfo, "its meta file is that of an older file with the same inode number")
		}
		return
	}
	if e != nil {
		e.flags |= entMeta
		if h.flags&fListed != 0 {
			e.flags |= entListed
		}
		if h.flags&fSnap == 0 && (h.flags&fListed != 0 || h.flags&fData != 0 && h.backingSize == 0) {
			e.flags |= entNew // or from an older version
		}
	}
	if e == nil && here && !linked {
		say("M-ORPHAN", FsckInfo, "a meta file of a file that is gone")
		return
	}
	if e != nil && (h.flags&fListed != 0 && e.flags&entDir == 0 || h.flags&fData != 0 && e.flags&entReg == 0) {
		say("M-TYPE", FsckClean, "its meta file is not that of such a file")
		return
	}
	if h.bino != "" && here {
		c.checkBino(f.ino, h.bino, say)
	}

	// The cached data.
	switch {
	case h.flags&fData == 0:
		if ms.Size > 1<<20 {
			// Too large for a mount to read it, see readMetaFile.
			say("M-LEN", c.class(false, rec != nil), fmt.Sprintf("its meta file has %d bytes, but it has no cached data", ms.Size))
		}
		if linked && e != nil {
			say("D-MISSING", FsckInfo, "it has a link in meta/, but no cached data")
		}
		if rec != nil {
			say("R-GEN", c.class(true, true), "the journal says that its data was changed, but its meta file that nothing is cached")
		}
		if e == nil && here {
			orphan(c.class(true, rec != nil), "its data has no name in the cache")
		}
		return
	case !linked:
		if f.link == "" {
			say("D-MISSING", c.class(false, rec != nil), "its link in meta/ to the data is lost")
		}
		return
	}
	if e != nil {
		e.flags |= entData
	}
	if rec != nil && rec.gen != h.gen {
		say("R-GEN", FsckDirty, "the journal says that other data than this was changed")
	}
	df, err := openRead(f.link, 0)
	if err != nil {
		c.unread(f.link, err)
		return
	}
	defer df.Close()
	k, err := w.checkWords(mf, n, ms.Size, h, df, &st)
	if w.ctx.Err() != nil {
		return
	} else if err != nil {
		c.unread(f.meta, err)
		return
	}
	c.clean.Add(k.clean)
	c.dirty.Add(k.dirty)
	dirty := rec != nil || k.dirty > 0
	cached := k.clean+k.dirty > 0
	// The meta file can be older than the data, see recoverFile.
	stale := !c.strict && olderMeta(h, &ms, &st)
	if !here {
		stale = !c.marked
	}
	if rec != nil {
		rec.blocks, rec.bytes, rec.stale = k.dirty, k.dirtyBytes, stale
		if stale && here {
			say("M-STALE", FsckInfo, "its meta file is older than its changed data: the next mount takes all of its cached data for changed")
		}
	}
	if e == nil && here {
		class := c.class(true, dirty)
		if slices.Contains(s.others, f.ino) && !dirty {
			class = FsckInfo // a hard link in backing whose names are not listed
		}
		orphan(class, "its data has no name in the cache")
	}
	if k.want != ms.Size || k.words != k.blocks {
		class := c.class(true, dirty)
		if !cached {
			class = FsckInfo
		}
		say("M-LEN", class, fmt.Sprintf("its meta file has %d bytes and %d words, but the file has %d blocks", ms.Size, k.words, k.blocks))
	}
	if h.version != 2 && k.read == k.words && k.hash != h.wsum {
		say("M-SUM", c.class(ms.Size > metaPage || rec != nil, dirty), "the words of its blocks do not fit their checksum")
	}
	if k.nosum > 0 {
		c.nosum.Add(1)
		c.nosumBlocks.Add(k.nosum)
	}
	blocks("B-RESV", c.class(false, dirty), &k.resv, "in a state that does not exist")
	blocks("B-BEYOND", c.class(true, dirty), &k.beyond, "cached, but the file ends before")
	blocks("B-HOLE", c.class(true, false), &k.hole[0], "cached, but there is a hole in the data")
	blocks("B-HOLE", c.class(true, true), &k.hole[1], "changed, but there is a hole in the data")
	blocks("B-DATA00", c.class(true, rec != nil), &k.data, "not cached, but there is data")
	blocks("C-DATA", c.class(stale, false), &k.wrong[0], "the cached data does not fit its checksum")
	blocks("C-DATA", c.class(stale, true), &k.wrong[1], "the changed data does not fit its checksum")
	blocks("C-READ", FsckClean, &k.failed[0], fmt.Sprintf("the cached data cannot be read: %v", k.err))
	blocks("C-READ", FsckDirty, &k.failed[1], fmt.Sprintf("the changed data cannot be read: %v", k.err))
	if k.dirty > 0 && rec == nil && here {
		say("R-NOREC", c.class(h.version == 2, true), fmt.Sprintf("%d blocks (%s) were changed, but no record in the journal says so: they stay in the cache only", k.dirty, humanSize(float64(k.dirtyBytes))))
	}

	// The sizes.
	snap := h.flags&fSnap != 0
	switch changed := dirty || c.inos[f.ino]; {
	case h.version == 2 && dirty && snap && h.backingSize > h.snapSize:
		say("S-BSIZE", c.class(true, dirty), fmt.Sprintf("%d bytes are said to be in backing, but the file there had %d", h.backingSize, h.snapSize))
	case h.backingSize > st.Size:
		say("S-BSIZE", c.class(true, dirty), fmt.Sprintf("%d bytes are said to be in backing, but the file has %d", h.backingSize, st.Size))
	case !changed && snap && (st.Size != h.snapSize || h.backingSize != h.snapSize):
		class := c.class(true, false)
		if !cached || h.version != 2 && st.Size == h.backingSize {
			// It was changed in backing too: opening it tells (compare).
			class = FsckInfo
		}
		say("S-SIZE", class, fmt.Sprintf("its size is %d (%d in its meta file), but %d in backing", st.Size, h.backingSize, h.snapSize))
	case !changed && !snap && cached:
		say("S-NOSNAP", FsckInfo, "what it looked like in backing is not known")
	}
}

var binoName = regexp.MustCompile(`^[0-9a-f]{1,16}-[0-9a-f]{1,16}$`)

// checkBino checks the entry in links/ of a file with hard links in
// backing.
func (c *Fsck) checkBino(ino uint64, bino string, say func(code string, class FsckClass, what string)) {
	var st unix.Stat_t
	switch {
	case !binoName.MatchString(bino):
		say("L-BINO", FsckClean, fmt.Sprintf("the bad name %.100q of a hard link", bino))
	case unix.Lstat(c.fs.indexPath(bino), &st) != nil:
		say("L-BINO", c.class(true, false), fmt.Sprintf("it has hard links in backing, but links/%s is lost", bino))
	case st.Ino != ino:
		say("L-BINO", c.class(true, false), fmt.Sprintf("it has hard links in backing, but links/%s is another file (inode %d)", bino, st.Ino))
	}
}

// wordCheck is what checkWords finds out about a file.
type wordCheck struct {
	want                int64 // size the meta file should have by its header
	words, read, blocks int64 // words by the header, those read, blocks of the file
	clean, dirty, nosum int64
	dirtyBytes          int64
	hash                uint32
	resv, beyond, data  blockList
	hole, wrong, failed [2]blockList // clean and changed blocks
	err                 error
}

func (c *Fsck) numBlocks(size int64) int64 {
	n := size / c.fs.bs
	if size%c.fs.bs != 0 {
		n++
	}
	return n
}

// testHookFsckRead, if set (tests), runs before the cached data of inode ino
// is read at off. An error is that of the read.
var testHookFsckRead func(ino uint64, off int64) error

// checkWords reads the words in meta file mf (size bytes, of which the first
// n are in w.raw) and compares them with the data in df.
func (w *fsckWorker) checkWords(mf *os.File, n int, size int64, h *metaHdr, df *os.File, st *unix.Stat_t) (*wordCheck, error) {
	c := w.c
	bs := c.fs.bs
	k := &wordCheck{blocks: c.numBlocks(st.Size)}
	for _, l := range []*blockList{&k.data, &k.hole[0], &k.hole[1], &k.wrong[0], &k.wrong[1], &k.failed[0], &k.failed[1]} {
		l.all = w.full
	}
	rest := int64(size - metaHeaderSize)
	old := h.version == 2
	if old {
		k.want = metaHeaderSize + (k.blocks+3)/4
		rest = min(rest, k.want-metaHeaderSize)
		k.words = k.blocks
		if rest < k.want-metaHeaderSize {
			k.words = 4 * rest
		}
	} else {
		k.words = int64(h.nwords)
		k.want = metaHeaderSize + 4*k.words
		rest = min(rest, 4*k.words) &^ 3
	}
	readData := c.cfg.ReadData || w.full
	if readData {
		c.reading <- struct{}{}
		defer func() { <-c.reading }()
		// From the disk, not from memory.
		unix.Fadvise(int(df.Fd()), 0, 0, unix.FADV_DONTNEED)
	}
	w.n = 0
	d := dataMap{fd: int(df.Fd()), bs: int(bs)}
	var cachedBytes int64
	word := func(b int64, v uint32) {
		if !old {
			if v != 0 {
				k.hash ^= wordHash(b, v)
			}
		}
		switch {
		case impossible(v):
			k.resv.add(b, 1)
			return
		case v == 0:
			if b < k.blocks && !d.hole(b) {
				k.data.add(b, 1)
			}
			return
		}
		is := 0
		if wordState(v) == bDirty {
			is = 1
			k.dirty++
		} else {
			k.clean++
		}
		if !hasSum(v) {
			k.nosum++
		}
		if b >= k.blocks {
			k.beyond.add(b, 1)
			return
		}
		size := min(bs, st.Size-b*bs)
		cachedBytes += size
		if is == 1 {
			k.dirtyBytes += size
		}
		if d.hole(b) {
			// Some file systems make a hole of zeros.
			if hasSum(v) && blockSum(c.zeroCRC(size), h.gen, b, size) != v&sumMask || !hasSum(v) && !c.noHoles {
				k.hole[is].add(b, 1)
			}
			return
		}
		if !readData {
			return
		}
		crc, err := w.blockCRC(int(df.Fd()), st.Ino, b*bs, size, st.Size)
		c.bytes.Add(size)
		if err != nil {
			k.err = err
			k.failed[is].add(b, 1)
		} else if hasSum(v) && blockSum(crc, h.gen, b, size) != v&sumMask {
			k.wrong[is].add(b, 1)
		}
	}
	buf := w.raw[:n][metaHeaderSize:]
	for at := int64(0); at < rest && w.ctx.Err() == nil; {
		if len(buf) == 0 {
			n, err := mf.ReadAt(w.raw[:min(int64(len(w.raw)), rest-at)], metaHeaderSize+at)
			if err != nil && err != io.EOF {
				return nil, err
			}
			if n&^3 == 0 && !old || n == 0 {
				break
			}
			buf = w.raw[:n]
		}
		if old {
			for i, x := range buf[:min(int64(len(buf)), rest-at)] {
				for j := range int64(4) {
					// As in decodeMeta.
					b := 4*(at+int64(i)) + j
					word(b, [4]uint32{bNone, bClean, bInvalid, bDirty}[x>>(j*2)&3])
				}
			}
			at += int64(len(buf))
			k.read = 4 * at
		} else {
			part := buf[:min(int64(len(buf)), rest-at)&^3]
			for i := 0; i < len(part); i += 4 {
				word((at+int64(i))/4, binary.LittleEndian.Uint32(part[i:]))
			}
			at += int64(len(part))
			k.read = at / 4
			if len(part) == 0 {
				break
			}
		}
		buf = nil
	}
	// Data after the last word. The file can be of any size, but not the
	// data in it.
	for off := k.read * bs; off < st.Size; {
		from, err := unix.Seek(int(df.Fd()), off, unix.SEEK_DATA)
		if err != nil {
			break
		}
		to, err := unix.Seek(int(df.Fd()), from, unix.SEEK_HOLE)
		if err != nil || to <= from {
			break
		}
		first := max(from/bs, k.read)
		if n := len(k.data.runs); n > 0 {
			first = max(first, k.data.runs[n-1].From+k.data.runs[n-1].N)
		}
		if end := c.numBlocks(to); end > first {
			k.data.add(first, end-first)
		}
		off = to
	}
	// Zeros do no harm: not all file systems can make a hole.
	if k.data.n > 0 && st.Blocks*512 > (cachedBytes+4095)&^4095 {
		data := blockList{all: w.full}
		for _, r := range k.data.runs {
			for b := r.From; b < r.From+r.N && w.ctx.Err() == nil; b++ {
				if !w.empty(int(df.Fd()), b*bs, min(bs, st.Size-b*bs)) {
					data.add(b, 1)
				}
			}
		}
		k.data = data
	} else {
		k.data = blockList{}
	}
	return k, nil
}

// blockCRC returns the dataCRC of n bytes at off, in a file of the given
// size.
func (w *fsckWorker) blockCRC(fd int, ino uint64, off, n, size int64) (crc uint32, err error) {
	for n > 0 {
		if off < w.at || off >= w.at+int64(w.n) {
			w.at, w.n = off, 0
			if err := w.ctx.Err(); err != nil {
				return 0, err
			}
			if testHookFsckRead != nil {
				if err := testHookFsckRead(ino, off); err != nil {
					return 0, err
				}
			}
			got, err := unix.Pread(fd, w.data[:min(int64(len(w.data)), size-off)], off)
			if err != nil {
				return 0, err
			}
			if got <= 0 {
				return 0, io.ErrUnexpectedEOF
			}
			w.n = got
		}
		part := w.data[off-w.at : w.n]
		part = part[:min(int64(len(part)), n)]
		crc = crc32.Update(crc, castagnoli, part)
		off += int64(len(part))
		n -= int64(len(part))
	}
	return crc, nil
}

// empty reports whether n bytes at off are all zero. It uses w.data.
func (w *fsckWorker) empty(fd int, off, n int64) bool {
	w.n = 0
	for n > 0 {
		// Mostly the first page tells.
		part := w.data[:min(int64(len(w.data)), n)]
		if off%w.c.fs.bs == 0 {
			part = part[:min(len(part), 4096)]
		}
		got, err := unix.Pread(fd, part, off)
		if err != nil || got <= 0 {
			return true // not data that anybody can use
		}
		if !allZero(part[:got]) {
			return false
		}
		off += int64(got)
		n -= int64(got)
	}
	return true
}

// zeroCRC is the dataCRC of n zeros.
type zeroCRC struct {
	n   int64
	crc uint32
}

func (c *Fsck) zeroCRC(n int64) uint32 {
	c.zeroMu.Lock()
	defer c.zeroMu.Unlock()
	z := &c.zeros[0]
	if n != c.fs.bs {
		z = &c.zeros[1]
	}
	if z.n != n {
		z.n, z.crc = n, 0
		for left := n; left > 0; left -= min(left, int64(len(zeroPage))) {
			z.crc = crc32.Update(z.crc, castagnoli, zeroPage[:min(left, int64(len(zeroPage)))])
		}
	}
	return z.crc
}

// checkLRU checks lru.snap, and compares the numbers of blocks in it with
// what was counted. Only a clean unmount leaves one that is used.
func (c *Fsck) checkLRU(ctx context.Context) {
	if !c.strict || !c.cleanOK || c.unchecked != "" {
		return
	}
	bad := func(code string, class FsckClass, what string) {
		c.found(Finding{Code: code, Class: class, File: "lru.snap", Detail: what})
	}
	c.fs.cacheID = c.fs.readCacheID()
	f, err := openRead(c.fs.lruSnapPath(), 0)
	if os.IsNotExist(err) {
		bad("U-LRU", FsckClean, "it is lost: the next mount reads all meta files")
		return
	} else if err != nil {
		c.unread(c.fs.lruSnapPath(), err)
		return
	}
	defer f.Close()
	gone := int64(0)
	// The number of blocks in an extent is no option of the command. It is
	// in the checksum.
	want := c.fs.lruSnapWant()
	want.extBlocks = 0
	h, err := readLRUSnap(bufio.NewReaderSize(f, 1<<20), want, func(ino uint64) error {
		if e := c.shards[ino&0xfff].find(ino); e == nil || e.flags&entData == 0 {
			gone++
		}
		return ctx.Err()
	})
	if ctx.Err() != nil {
		return
	}
	if err != nil {
		bad("U-LRU", FsckClean, fmt.Sprintf("it is damaged (%v): the next mount reads all meta files", err))
		return
	}
	if gone > 0 {
		c.found(Finding{Code: "U-LRU", File: "lru.snap", Count: gone, Detail: fmt.Sprintf("%d parts of files in it are not cached", gone)})
	}
	clean, dirty := uint64(c.clean.Load()), uint64(c.dirty.Load())
	if h.clean == clean && h.dirty == dirty {
		return
	}
	class := FsckClean
	if dirty < h.dirty {
		class = FsckDirty
		c.missing = int64(h.dirty - dirty)
	}
	bad("B-COUNT", class, fmt.Sprintf("%d clean and %d changed blocks were cached at the last unmount, and now %d and %d", h.clean, h.dirty, clean, dirty))
}

// readLRUSnap is decodeLRUSnap, but it only calls fn for each record.
func readLRUSnap(r io.Reader, want lruSnapHdr, fn func(ino uint64) error) (h lruSnapHdr, err error) {
	hb := make([]byte, lruSnapHdrSize)
	if _, err := io.ReadFull(r, hb); err != nil {
		return h, fmt.Errorf("header: %w", err)
	}
	if want.extBlocks == 0 {
		want.extBlocks = binary.LittleEndian.Uint64(hb[16:])
	}
	if h, err = decodeLRUSnapHdr(hb, want); err != nil {
		return h, err
	}
	zr, err := gzip.NewReader(r)
	if err != nil {
		return h, err
	}
	crc := crc32.NewIEEE()
	br := bufio.NewReaderSize(io.TeeReader(zr, crc), 256<<10)
	var ino uint64
	for range h.records {
		d, err := binary.ReadVarint(br)
		for i := 0; err == nil && i < 2; i++ {
			_, err = binary.ReadUvarint(br)
		}
		if err != nil {
			return h, err
		}
		ino += uint64(d)
		if err := fn(ino); err != nil {
			return h, err
		}
	}
	if _, err := br.ReadByte(); err == nil {
		return h, errors.New("data after the last record")
	} else if err != io.EOF {
		return h, err
	}
	if crc32.Update(crc.Sum32(), crc32.IEEETable, hb[:64]) != h.crc {
		return h, errors.New("checksum mismatch")
	}
	return h, nil
}
