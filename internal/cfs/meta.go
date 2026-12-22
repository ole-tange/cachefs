// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// Every entry of cache/data can have a meta file in cache/meta, named
// after its inode number. The header holds everything we know about
// the entry beyond what cache/data itself can hold; regular files with
// cached data also have a block bitmap after the header.
//
// Meta file layout (little endian):
//
//	0   [4]  magic "CFSM"
//	4   u32  version
//	8   u32  block size
//	12  u32  flags (fListed, fBlocks, fOverride, fData)
//	16  i64  backing size: bytes [0, backingSize) of blocks in state 00
//	         can be fetched from the backing file. Bytes beyond it are
//	         zero (the file was extended or created locally).
//	24  i64  last access time (unix ns), for LRU after restart
//	32  u64  generation: random id of the cached data
//	40  i64  birth time (sec) of the cache entry  } together with the
//	48  u32  birth time (nsec)                     } inode number the
//	                                                 identity of the entry
//	56  i64  st_blocks of the backing file (fBlocks)
//	64  u32  mode incl. type  }
//	68  u32  uid              } real attributes when cache/data cannot
//	72  u32  gid              } carry them (fOverride)
//	80  u64  rdev             }
//	88  u16  length of bino
//	90  [96] bino: name in cache/links of a backing hard link
//	192 u32  names of the backing hard link not yet in the cache
//	200 i64  backing mtime (ns)  }
//	208 i64  backing ctime (ns)  } what the backing file looked like when
//	216 i64  backing size        } the cached data was right (fSnap); checked
//	224 u64  backing inode       } at the first open after a mount
//	232 u64  mount the snapshot was taken in
//	240 u64  id of the backing it was taken of (0: unknown, written by an
//	         older version); see identity.go
//	256      bitmap, 2 bits per block, block b in byte b/4 bits (b%4)*2
//
// Regular files with cached data (fData) also have "<ino>.d" next to
// the meta file: a hard link to the data file, so the flusher and the
// evicter can open the file without knowing its current path. It also
// keeps the inode number from being reused while the data is cached.

const (
	metaMagic      = "CFSM"
	metaVersion    = 2
	metaHeaderSize = 256
	maxBino        = 96
)

const (
	fListed   = 1 << 0 // directory: all entries are in the cache
	fBlocks   = 1 << 1 // stBlocks is valid
	fOverride = 1 << 2 // ov* fields are the real attributes
	fData     = 1 << 3 // bitmap and backingSize are valid
	fSnap     = 1 << 4 // snap* describe the backing file
	fAll      = 1<<5 - 1
)

type btime struct {
	sec  int64
	nsec uint32
}

func (b btime) ns() int64 { return b.sec*1e9 + int64(b.nsec) }

type metaHdr struct {
	flags       uint32
	backingSize int64
	atime       int64
	gen         uint64
	bt          btime
	stBlocks    int64
	ovMode      uint32
	ovUid       uint32
	ovGid       uint32
	ovRdev      uint64
	bino        string
	unseen      uint32
	snapMtime   int64
	snapCtime   int64
	snapSize    int64
	snapIno     uint64
	// snapMount: the mount the snapshot was taken in. Within one mount
	// inode numbers can be compared even on backing file systems that
	// number them anew on each mount.
	snapMount uint64
	// snapBack: the id of the backing directory the snapshot was taken
	// of (identity.go), 0 if unknown.
	snapBack uint64
}

// setSnap records in h what the backing file looks like now.
func (fs *FS) setSnap(h *metaHdr, b *unix.Stat_t) {
	h.snapMount = fs.mountID
	h.snapBack = fs.ident.BackingID
	h.flags |= fSnap
	h.snapMtime = unix.TimespecToNsec(b.Mtim)
	h.snapCtime = unix.TimespecToNsec(b.Ctim)
	h.snapSize = b.Size
	h.snapIno = b.Ino
}

// snapMatches tells whether the backing file is unchanged since setSnap.
// The inode number is only worth comparing within one mount of the
// backing: sshfs (without -o use_ino), encfs on top of it and other
// network file systems number inodes anew at each mount. Across mounts
// size, mtime and ctime decide; ctime cannot be set back, so a replaced
// file still shows. In a backing that was restored from a copy every
// ctime is new, so there only size and mtime decide.
func (fs *FS) snapMatches(h *metaHdr, b *unix.Stat_t, cmpIno bool) bool {
	return h.snapMtime == unix.TimespecToNsec(b.Mtim) && h.snapSize == b.Size &&
		(h.snapCtime == unix.TimespecToNsec(b.Ctim) || fs.otherBacking(h)) &&
		(!cmpIno || h.snapIno == b.Ino)
}

// otherBacking reports whether the snapshot in h was taken of another
// backing directory than the one mounted now: this one is a copy.
func (fs *FS) otherBacking(h *metaHdr) bool {
	return h.snapBack != 0 && h.snapBack != fs.ident.BackingID
}

func encodeMeta(bs int64, h *metaHdr, bitmap []byte) []byte {
	if h.flags&fData == 0 {
		bitmap = nil
	}
	buf := make([]byte, metaHeaderSize+len(bitmap))
	le := binary.LittleEndian
	copy(buf[0:4], metaMagic)
	le.PutUint32(buf[4:], metaVersion)
	le.PutUint32(buf[8:], uint32(bs))
	le.PutUint32(buf[12:], h.flags)
	le.PutUint64(buf[16:], uint64(h.backingSize))
	le.PutUint64(buf[24:], uint64(h.atime))
	le.PutUint64(buf[32:], h.gen)
	le.PutUint64(buf[40:], uint64(h.bt.sec))
	le.PutUint32(buf[48:], h.bt.nsec)
	le.PutUint64(buf[56:], uint64(h.stBlocks))
	le.PutUint32(buf[64:], h.ovMode)
	le.PutUint32(buf[68:], h.ovUid)
	le.PutUint32(buf[72:], h.ovGid)
	le.PutUint64(buf[80:], h.ovRdev)
	b := h.bino
	if len(b) > maxBino {
		b = ""
	}
	le.PutUint16(buf[88:], uint16(len(b)))
	copy(buf[90:], b)
	le.PutUint32(buf[192:], h.unseen)
	le.PutUint64(buf[200:], uint64(h.snapMtime))
	le.PutUint64(buf[208:], uint64(h.snapCtime))
	le.PutUint64(buf[216:], uint64(h.snapSize))
	le.PutUint64(buf[224:], h.snapIno)
	le.PutUint64(buf[232:], h.snapMount)
	le.PutUint64(buf[240:], h.snapBack)
	copy(buf[metaHeaderSize:], bitmap)
	return buf
}

func decodeMeta(buf []byte, bs int64) (*metaHdr, []byte, error) {
	le := binary.LittleEndian
	if len(buf) < metaHeaderSize || string(buf[0:4]) != metaMagic {
		return nil, nil, errors.New("bad meta magic")
	}
	if v := le.Uint32(buf[4:]); v != metaVersion {
		return nil, nil, fmt.Errorf("unsupported meta version %d", v)
	}
	if b := le.Uint32(buf[8:]); int64(b) != bs {
		return nil, nil, fmt.Errorf("meta block size %d differs from configured %d", b, bs)
	}
	if f := le.Uint32(buf[12:]); f&^fAll != 0 {
		return nil, nil, fmt.Errorf("unknown meta flags %#x", f)
	}
	if n := int64(le.Uint64(buf[16:])); n < 0 {
		return nil, nil, fmt.Errorf("bad backing size %d in meta", n)
	}
	bl := int(le.Uint16(buf[88:]))
	if bl > maxBino {
		return nil, nil, errors.New("bad bino length")
	}
	h := &metaHdr{
		flags:       le.Uint32(buf[12:]),
		backingSize: int64(le.Uint64(buf[16:])),
		atime:       int64(le.Uint64(buf[24:])),
		gen:         le.Uint64(buf[32:]),
		bt:          btime{int64(le.Uint64(buf[40:])), le.Uint32(buf[48:])},
		stBlocks:    int64(le.Uint64(buf[56:])),
		ovMode:      le.Uint32(buf[64:]),
		ovUid:       le.Uint32(buf[68:]),
		ovGid:       le.Uint32(buf[72:]),
		ovRdev:      le.Uint64(buf[80:]),
		bino:        string(buf[90 : 90+bl]),
		unseen:      le.Uint32(buf[192:]),
		snapMtime:   int64(le.Uint64(buf[200:])),
		snapCtime:   int64(le.Uint64(buf[208:])),
		snapSize:    int64(le.Uint64(buf[216:])),
		snapIno:     le.Uint64(buf[224:]),
		snapMount:   le.Uint64(buf[232:]),
		snapBack:    le.Uint64(buf[240:]),
	}
	var bm []byte
	if h.flags&fData != 0 {
		bm = append([]byte(nil), buf[metaHeaderSize:]...)
	}
	return h, bm, nil
}

func (fs *FS) metaPath(ino uint64) string {
	return filepath.Join(fs.metaDir, fmt.Sprintf("%03x", ino&0xfff), fmt.Sprintf("%x", ino))
}

// migrateMetaDirs moves meta files from the old layout with 256
// directories (meta/xx) to 4096 directories (meta/xxx).
func (fs *FS) migrateMetaDirs() error {
	dirs, err := os.ReadDir(fs.metaDir)
	if err != nil {
		return err
	}
	moved := 0
	for _, d := range dirs {
		if !d.IsDir() || len(d.Name()) != 2 {
			continue
		}
		old := filepath.Join(fs.metaDir, d.Name())
		ents, err := os.ReadDir(old)
		if err != nil {
			return err
		}
		for _, e := range ents {
			name := e.Name()
			ino, err := strconv.ParseUint(strings.TrimSuffix(name, ".d"), 16, 64)
			if err != nil {
				continue
			}
			dst := fs.metaPath(ino)
			if strings.HasSuffix(name, ".d") {
				dst = fs.linkPath(ino)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0700); err != nil {
				return err
			}
			if err := os.Rename(filepath.Join(old, name), dst); err != nil {
				return err
			}
			moved++
		}
		if err := os.Remove(old); err != nil {
			return err
		}
	}
	if moved > 0 {
		fs.log.Printf("moved %d meta files to the meta/xxx layout", moved)
	}
	return nil
}

func (fs *FS) linkPath(ino uint64) string { return fs.metaPath(ino) + ".d" }

// linkIno returns the inode number the "<ino>.d" link points to, or 0.
func (fs *FS) linkIno(ino uint64) uint64 {
	var s unix.Stat_t
	if err := unix.Lstat(fs.linkPath(ino), &s); err != nil {
		return 0
	}
	return s.Ino
}

func (fs *FS) readMetaFile(ino uint64) (*metaHdr, []byte, error) {
	p := fs.metaPath(ino)
	var st unix.Stat_t
	if unix.Stat(p, &st) == nil && st.Size > 1<<20 {
		// Damage can make it any size: do not read more than the data
		// file has blocks for.
		var d unix.Stat_t
		if unix.Lstat(fs.linkPath(ino), &d) != nil || st.Size > metaHeaderSize+2*(fs.numBlocks(d.Size)/4+1)+1<<20 {
			return nil, nil, fmt.Errorf("meta file of %d bytes for a file of %d bytes", st.Size, d.Size)
		}
	}
	buf, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, err
	}
	return decodeMeta(buf, fs.bs)
}

func (fs *FS) writeMetaFile(ino uint64, buf []byte, sync bool) error {
	defer fs.metaWrites.Add(1)
	p := fs.metaPath(ino)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
	if os.IsNotExist(err) {
		os.MkdirAll(filepath.Dir(p), 0700)
		f, err = os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteAt(buf, 0); err != nil {
		return err
	}
	if err := f.Truncate(int64(len(buf))); err != nil {
		return err
	}
	if sync {
		return f.Sync()
	}
	return nil
}

// readMetaHdr reads only the header of the meta file at path p.
func readMetaHdr(p string, bs int64) (*metaHdr, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, metaHeaderSize)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return nil, err
	}
	h, _, err := decodeMeta(buf, bs)
	return h, err
}

// lstatx stats a cache entry and returns its birth time too.
func lstatx(path string, st *unix.Stat_t) (btime, error) {
	return statxAt(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW, st)
}

func fstatx(fd int, st *unix.Stat_t) (btime, error) {
	return statxAt(fd, "", unix.AT_EMPTY_PATH, st)
}

// testHookNoBtime (tests): the file systems have no birth times.
var testHookNoBtime atomic.Bool

// setInt sets a field of Stat_t whose type depends on the architecture:
// Nlink and Blksize are 64 bits on amd64 and 32 bits on arm64.
func setInt[T uint64 | uint32 | int64 | int32](p *T, v uint32) { *p = T(v) }

func statxAt(dirfd int, path string, flags int, st *unix.Stat_t) (btime, error) {
	var x unix.Statx_t
	if err := unix.Statx(dirfd, path, flags, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &x); err != nil {
		return btime{}, err
	}
	*st = unix.Stat_t{
		Dev:    unix.Mkdev(x.Dev_major, x.Dev_minor),
		Ino:    x.Ino,
		Mode:   uint32(x.Mode),
		Uid:    x.Uid,
		Gid:    x.Gid,
		Rdev:   unix.Mkdev(x.Rdev_major, x.Rdev_minor),
		Size:   int64(x.Size),
		Blocks: int64(x.Blocks),
		Atim:   unix.Timespec{Sec: x.Atime.Sec, Nsec: int64(x.Atime.Nsec)},
		Mtim:   unix.Timespec{Sec: x.Mtime.Sec, Nsec: int64(x.Mtime.Nsec)},
		Ctim:   unix.Timespec{Sec: x.Ctime.Sec, Nsec: int64(x.Ctime.Nsec)},
	}
	setInt(&st.Nlink, x.Nlink)
	setInt(&st.Blksize, x.Blksize)
	if x.Mask&unix.STATX_BTIME == 0 || testHookNoBtime.Load() {
		return btime{}, nil
	}
	return btime{x.Btime.Sec, x.Btime.Nsec}, nil
}

// metaCache keeps recently used meta headers in memory, so stat and
// lookup do not read meta files over and over.
type metaCache struct {
	mu sync.Mutex
	m  map[uint64]metaHdr
	// neg records entries known to have no (valid) meta file.
	neg map[uint64]btime
}

const metaCacheMax = 1 << 20

func (c *metaCache) get(ino uint64, bt btime) (metaHdr, bool, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h, ok := c.m[ino]; ok && h.bt == bt {
		return h, true, true
	}
	if b, ok := c.neg[ino]; ok && b == bt {
		return metaHdr{}, false, true
	}
	return metaHdr{}, false, false
}

func (c *metaCache) put(ino uint64, h *metaHdr) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.m) >= metaCacheMax {
		c.m = map[uint64]metaHdr{}
	}
	if c.m == nil {
		c.m = map[uint64]metaHdr{}
	}
	delete(c.neg, ino)
	c.m[ino] = *h
}

func (c *metaCache) putNeg(ino uint64, bt btime) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.neg) >= metaCacheMax || c.neg == nil {
		c.neg = map[uint64]btime{}
	}
	delete(c.m, ino)
	c.neg[ino] = bt
}

func (c *metaCache) drop(ino uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, ino)
	delete(c.neg, ino)
}

// metaFor returns the meta header of the cache entry (ino, bt), if it
// has a valid one.
func (fs *FS) metaFor(ino uint64, bt btime) (metaHdr, bool) {
	if h, ok, known := fs.mcache.get(ino, bt); known {
		return h, ok
	}
	fs.statesMu.Lock()
	st := fs.states[ino]
	fs.statesMu.Unlock()
	if st != nil {
		st.mu.Lock()
		h := st.metaHdr
		st.mu.Unlock()
		if h.bt == bt {
			return h, true
		}
	}
	h, _, err := fs.readMetaFile(ino)
	if err != nil || h.bt != bt {
		fs.mcache.putNeg(ino, bt)
		return metaHdr{}, false
	}
	fs.mcache.put(ino, h)
	return *h, true
}

// updateMeta changes the meta header of the cache entry (ino, bt).
// If the entry is a loaded file state, the change goes through it.
func (fs *FS) updateMeta(ino uint64, bt btime, fn func(h *metaHdr)) error {
	fs.statesMu.Lock()
	defer fs.statesMu.Unlock()
	if st := fs.states[ino]; st != nil && !st.removed {
		st.mu.Lock()
		defer st.mu.Unlock()
		if st.bt == bt {
			fn(&st.metaHdr)
			st.metaDirty = true
			return st.persistLocked(false)
		}
	}
	h, bm, err := fs.readMetaFile(ino)
	if err != nil || h.bt != bt {
		h = &metaHdr{bt: bt}
		bm = nil
		if err == nil {
			// Stale meta of an older entry with this inode number.
			os.Remove(fs.linkPath(ino))
		}
	}
	fn(h)
	fs.mcache.put(ino, h)
	return fs.writeMetaFile(ino, encodeMeta(fs.bs, h, bm), false)
}

// updateMetaPath is updateMeta for a cache path.
func (fs *FS) updateMetaPath(cp string, fn func(h *metaHdr)) error {
	var st unix.Stat_t
	bt, err := lstatx(cp, &st)
	if err != nil {
		return err
	}
	return fs.updateMeta(st.Ino, bt, fn)
}

// dropMeta removes the meta file (and data link) of an inode.
func (fs *FS) dropMeta(ino uint64) {
	os.Remove(fs.metaPath(ino))
	os.Remove(fs.linkPath(ino))
	fs.metaWrites.Add(1)
	fs.mcache.drop(ino)
}
