// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

// The LRU snapshot (DESIGN.md, "LRU snapshot"): at a clean unmount the
// LRU and the block counters are written to CACHE/lru.snap, and CACHE/
// clean marks that nothing has changed since. The next mount reads them
// in one sequential read instead of reading every meta file. The mount
// removes both before it changes anything, so after a crash the full
// scan runs.

import (
	"bufio"
	"compress/gzip"
	"container/list"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	lruSnapMagic   = "CFSL"
	lruSnapVersion = 1
	lruSnapHdrSize = 72
)

// lruSnapHdr is the header of lru.snap (little endian):
//
//	0  magic "CFSL"       4  version
//	8  block size        16  blocks per extent
//	24 cache id          32  number of records
//	40 clean blocks      48  dirty blocks
//	56 marker position   64  CRC32 (IEEE) of the uncompressed body
//	                         followed by header bytes 0–63
//	68 reserved (0)
type lruSnapHdr struct {
	bs, extBlocks, cacheID uint64
	records                uint64
	clean, dirty           uint64
	marker                 uint64 // records in front of the marker
	crc                    uint32
}

func (h *lruSnapHdr) encode() []byte {
	b := make([]byte, lruSnapHdrSize)
	copy(b, lruSnapMagic)
	le := binary.LittleEndian
	le.PutUint32(b[4:], lruSnapVersion)
	le.PutUint64(b[8:], h.bs)
	le.PutUint64(b[16:], h.extBlocks)
	le.PutUint64(b[24:], h.cacheID)
	le.PutUint64(b[32:], h.records)
	le.PutUint64(b[40:], h.clean)
	le.PutUint64(b[48:], h.dirty)
	le.PutUint64(b[56:], h.marker)
	le.PutUint32(b[64:], h.crc)
	return b
}

// decodeLRUSnapHdr parses a header and checks it against want (block
// size, extent size, cache id).
func decodeLRUSnapHdr(b []byte, want lruSnapHdr) (lruSnapHdr, error) {
	var h lruSnapHdr
	if len(b) < lruSnapHdrSize || string(b[:4]) != lruSnapMagic {
		return h, errors.New("bad magic")
	}
	le := binary.LittleEndian
	if v := le.Uint32(b[4:]); v != lruSnapVersion {
		return h, fmt.Errorf("version %d, want %d", v, lruSnapVersion)
	}
	if le.Uint32(b[68:]) != 0 {
		return h, errors.New("bad header")
	}
	h = lruSnapHdr{
		bs:        le.Uint64(b[8:]),
		extBlocks: le.Uint64(b[16:]),
		cacheID:   le.Uint64(b[24:]),
		records:   le.Uint64(b[32:]),
		clean:     le.Uint64(b[40:]),
		dirty:     le.Uint64(b[48:]),
		marker:    le.Uint64(b[56:]),
		crc:       le.Uint32(b[64:]),
	}
	switch {
	case h.bs != want.bs:
		return h, fmt.Errorf("block size %d, mounted with %d", h.bs, want.bs)
	case h.extBlocks != want.extBlocks:
		return h, fmt.Errorf("%d blocks per extent, mounted with %d", h.extBlocks, want.extBlocks)
	case h.cacheID != want.cacheID:
		return h, fmt.Errorf("cache id %016x, this cache is %016x", h.cacheID, want.cacheID)
	case h.marker > h.records:
		return h, fmt.Errorf("marker at %d of %d records", h.marker, h.records)
	case h.clean > math.MaxInt64/2 || h.dirty > math.MaxInt64/2:
		return h, errors.New("bad block counters")
	}
	return h, nil
}

// encodeLRUBody writes the gzipped records of l, front to back, to w.
// It returns the number of records, the marker position and the CRC32
// of the uncompressed records.
func encodeLRUBody(w io.Writer, l *lru) (n, marker uint64, crc uint32, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	zw := gzip.NewWriter(w)
	h := crc32.NewIEEE()
	bw := bufio.NewWriterSize(io.MultiWriter(zw, h), 64<<10)
	var prev uint64
	buf := make([]byte, 0, 3*binary.MaxVarintLen64)
	for e := l.l.Front(); e != nil; e = e.Next() {
		en := e.Value.(*lruEnt)
		if en.marker {
			marker = n
			continue
		}
		if en.key.ext < 0 || en.pf < 0 {
			return 0, 0, 0, fmt.Errorf("bad LRU entry %v pf %d", en.key, en.pf)
		}
		v := uint64(en.pf) << 1
		if en.cold {
			v |= 1
		}
		b := binary.AppendVarint(buf[:0], int64(en.key.ino-prev))
		b = binary.AppendUvarint(b, uint64(en.key.ext))
		b = binary.AppendUvarint(b, v)
		if _, err := bw.Write(b); err != nil {
			return 0, 0, 0, err
		}
		prev = en.key.ino
		n++
	}
	if err := bw.Flush(); err != nil {
		return 0, 0, 0, err
	}
	if err := zw.Close(); err != nil {
		return 0, 0, 0, err
	}
	return n, marker, h.Sum32(), nil
}

// decodeLRUSnap reads a snapshot (header and body) from r and builds
// the LRU it describes. want gives the block size, extent size and
// cache id it must have.
func decodeLRUSnap(r io.Reader, want lruSnapHdr) (*lru, lruSnapHdr, error) {
	hb := make([]byte, lruSnapHdrSize)
	if _, err := io.ReadFull(r, hb); err != nil {
		return nil, lruSnapHdr{}, fmt.Errorf("header: %w", err)
	}
	h, err := decodeLRUSnapHdr(hb, want)
	if err != nil {
		return nil, h, err
	}
	zr, err := gzip.NewReader(r)
	if err != nil {
		return nil, h, err
	}
	crc := crc32.NewIEEE()
	br := bufio.NewReaderSize(io.TeeReader(zr, crc), 256<<10)
	eof := func(err error) error {
		if err == io.EOF {
			return io.ErrUnexpectedEOF
		}
		return err
	}
	l := newLRU(int64(want.extBlocks))
	// The header is only checked at the end: a size hint, not more.
	l.m = make(map[lruKey]*list.Element, min(h.records, 1<<22))
	var prev uint64
	for i := uint64(0); i < h.records; i++ {
		d, err := binary.ReadVarint(br)
		if err != nil {
			return nil, h, fmt.Errorf("record %d: %w", i, eof(err))
		}
		ext, err := binary.ReadUvarint(br)
		if err != nil {
			return nil, h, fmt.Errorf("record %d: %w", i, eof(err))
		}
		v, err := binary.ReadUvarint(br)
		if err != nil {
			return nil, h, fmt.Errorf("record %d: %w", i, eof(err))
		}
		ino := prev + uint64(d)
		prev = ino
		if ext > math.MaxInt64 || v>>1 > math.MaxInt32 {
			return nil, h, fmt.Errorf("record %d: bad values", i)
		}
		k := lruKey{ino, int64(ext)}
		cold := v&1 != 0
		front := i < h.marker
		if cold && front {
			return nil, h, fmt.Errorf("record %d: cold extent in front of the marker", i)
		}
		en := &lruEnt{key: k, pf: int(v >> 1), cold: cold, behind: !cold && !front}
		var e *list.Element
		if front {
			e = l.l.InsertBefore(en, l.marker)
		} else {
			e = l.l.PushBack(en)
		}
		if !cold {
			l.hot++
			if en.behind {
				l.behind++
			}
		}
		n := len(l.m)
		if l.m[k] = e; len(l.m) == n {
			return nil, h, fmt.Errorf("record %d: extent %v twice", i, k)
		}
		bi := l.byIno[ino]
		if bi == nil {
			bi = map[int64]*list.Element{}
			l.byIno[ino] = bi
		}
		bi[k.ext] = e
	}
	// The body must end here; reading to the end also makes gzip check
	// its own CRC and length.
	if _, err := br.ReadByte(); err != io.EOF {
		if err == nil {
			err = errors.New("data after the last record")
		}
		return nil, h, err
	}
	if crc32.Update(crc.Sum32(), crc32.IEEETable, hb[:64]) != h.crc {
		return nil, h, errors.New("checksum mismatch")
	}
	return l, h, nil
}

// writeLRUSnapFile writes the snapshot of l to path: to path.tmp first,
// fsynced, then renamed. The caller fsyncs the directory.
func writeLRUSnapFile(path string, l *lru, h lruSnapHdr) (lruSnapHdr, int64, error) {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return h, 0, err
	}
	fail := func(err error) (lruSnapHdr, int64, error) {
		f.Close()
		os.Remove(tmp)
		return h, 0, err
	}
	// The header is written last, when the body is known.
	if _, err := f.Write(make([]byte, lruSnapHdrSize)); err != nil {
		return fail(err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	var bodyCRC uint32
	if h.records, h.marker, bodyCRC, err = encodeLRUBody(bw, l); err != nil {
		return fail(err)
	}
	h.crc = crc32.Update(bodyCRC, crc32.IEEETable, h.encode()[:64])
	if err := bw.Flush(); err != nil {
		return fail(err)
	}
	if _, err := f.WriteAt(h.encode(), 0); err != nil {
		return fail(err)
	}
	fi, err := f.Stat()
	if err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return h, 0, err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return h, 0, err
	}
	return h, fi.Size(), nil
}

// readLRUSnapFile reads and checks the snapshot in path.
func readLRUSnapFile(path string, want lruSnapHdr) (*lru, lruSnapHdr, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, lruSnapHdr{}, err
	}
	defer f.Close()
	return decodeLRUSnap(bufio.NewReaderSize(f, 1<<20), want)
}

// syncDir fsyncs a directory, so renames, creations and removals in it
// are durable.
func syncDir(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Fsync(fd)
}

func (fs *FS) lruSnapPath() string { return filepath.Join(fs.cfg.CacheDir, "lru.snap") }
func (fs *FS) cleanPath() string   { return filepath.Join(fs.cfg.CacheDir, "clean") }

// lateCleanPath is a second clean marker, only for copies of the cache:
// rsync copies the directories in the order of their names, so this file
// comes last and "clean" first. When both are from the same session, the
// cache was not mounted while it was copied.
func (fs *FS) lateCleanPath() string { return filepath.Join(fs.tmpDir, "clean") }

func (fs *FS) cacheIDPath() string { return filepath.Join(fs.cfg.CacheDir, "cacheid") }

// readCacheID returns the id in CACHE/cacheid, 0 if there is none.
func (fs *FS) readCacheID() uint64 {
	b, err := os.ReadFile(fs.cacheIDPath())
	if err != nil {
		return 0
	}
	id, err := strconv.ParseUint(strings.TrimSpace(string(b)), 16, 64)
	if err != nil {
		return 0
	}
	return id
}

// ensureCacheID gives the cache an id if it has none (first mount, or
// an unreadable file).
func (fs *FS) ensureCacheID() error {
	if fs.cacheID != 0 {
		return nil
	}
	id := newGen()
	p := fs.cacheIDPath()
	f, err := os.OpenFile(p+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "%016x\n", id)
	if err == nil {
		err = f.Sync()
	}
	if err2 := f.Close(); err == nil {
		err = err2
	}
	if err == nil {
		err = os.Rename(p+".tmp", p)
	}
	if err == nil {
		err = syncDir(fs.cfg.CacheDir)
	}
	if err != nil {
		os.Remove(p + ".tmp")
		return err
	}
	fs.cacheID = id
	return nil
}

func (fs *FS) lruSnapWant() lruSnapHdr {
	return lruSnapHdr{bs: uint64(fs.bs), extBlocks: uint64(fs.cfg.ExtentBlocks), cacheID: fs.cacheID}
}

// lruSnap is a snapshot read at mount.
type lruSnap struct {
	l   *lru
	hdr lruSnapHdr
	dur time.Duration
}

// takeLRUSnap is called at mount before anything in the cache is
// changed. If use is set (the last unmount was clean, and the cache was
// not moved since), it reads lru.snap. Either way it removes clean and
// lru.snap and makes that durable, so a crash from now on leads to the
// full scan. It returns nil if there is no valid snapshot, and an error
// only if the marker cannot be removed.
func (fs *FS) takeLRUSnap(use bool) (*lruSnap, error) {
	var snap *lruSnap
	if use {
		t0 := time.Now()
		l, h, err := readLRUSnapFile(fs.lruSnapPath(), fs.lruSnapWant())
		if err != nil {
			fs.log.Printf("lru.snap not used (%v): reading all meta files", err)
		} else {
			snap = &lruSnap{l: l, hdr: h, dur: time.Since(t0)}
		}
	} else if _, err := os.Lstat(fs.lruSnapPath()); err == nil {
		fs.log.Printf("lru.snap not used (no clean unmount, or the cache was moved): reading all meta files")
	}
	removed := false
	for _, p := range []string{fs.cleanPath(), fs.manifestPath(), fs.lruSnapPath(), fs.lruSnapPath() + ".tmp"} {
		err := os.Remove(p)
		if err == nil {
			removed = true
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	}
	if removed {
		if err := syncDir(fs.cfg.CacheDir); err != nil {
			return nil, err
		}
	}
	return snap, nil
}

// useLRUSnap takes the LRU and the block counters from a snapshot,
// instead of scanMeta.
func (fs *FS) useLRUSnap(s *lruSnap) {
	fs.lru = s.l
	fs.lru.setColdInsert(fs.pf.coldInsert())
	fs.cachedBlocks.Add(int64(s.hdr.clean + s.hdr.dirty))
	fs.dirtyBlocks.Add(int64(s.hdr.dirty))
	fs.lruFrom = "snapshot"
	fs.log.Printf("LRU read from lru.snap: %d extents in %v", s.hdr.records, s.dur.Round(time.Millisecond))
}

// writeLRUSnap is the last step of a clean unmount: it writes lru.snap
// and then the clean marker. Everything else must be stopped and
// persisted.
func (fs *FS) writeLRUSnap() error {
	if fs.cacheID == 0 {
		return errors.New("the cache has no id")
	}
	cached, dirty := fs.cachedBlocks.Load(), fs.dirtyBlocks.Load()
	if dirty < 0 || cached < dirty {
		return fmt.Errorf("block counters are off: %d cached, %d dirty", cached, dirty)
	}
	t0 := time.Now()
	h := fs.lruSnapWant()
	h.clean, h.dirty = uint64(cached-dirty), uint64(dirty)
	h, size, err := writeLRUSnapFile(fs.lruSnapPath(), fs.lru, h)
	if err != nil {
		return err
	}
	if err := fs.writeManifest(); err != nil {
		return fmt.Errorf("manifest: %w", err)
	}
	for _, p := range []string{fs.lateCleanPath(), fs.cleanPath()} {
		f, err := os.OpenFile(p, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(f, fs.ident.Session)
		if err == nil {
			err = f.Sync()
		}
		if err2 := f.Close(); err == nil {
			err = err2
		}
		if err != nil {
			return err
		}
	}
	if err := syncDir(fs.cfg.CacheDir); err != nil {
		return err
	}
	fs.log.Printf("wrote lru.snap: %d extents, %d KiB in %v", h.records, size>>10, time.Since(t0).Round(time.Millisecond))
	return nil
}
