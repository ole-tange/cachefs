// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// Every entry of cache/data can have a meta file in cache/meta, named
// after its inode number. The header holds everything we know about
// the entry beyond what cache/data itself can hold; regular files with
// cached data also have a word for each block after the header (sum.go).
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
//	52  u32  checksum of all words (hashWords)
//	56  i64  st_blocks of the backing file (fBlocks)
//	64  u32  mode incl. type  }
//	68  u32  uid              } real attributes when cache/data cannot
//	72  u32  gid              } carry them (fOverride)
//	76  u32  checksum of the inode number and the header
//	80  u64  rdev             } (fOverride)
//	88  u16  length of bino
//	90  [96] bino: name in cache/links of a backing hard link
//	192 u32  names of the backing hard link not yet in the cache
//	196 u32  number of words
//	200 i64  backing mtime (ns)  }
//	208 i64  backing ctime (ns)  } what the backing file looked like when
//	216 i64  backing size        } the cached data was right (fSnap); checked
//	224 u64  backing inode       } at the first open after a mount
//	232 u64  mount the snapshot was taken in
//	240 u64  id of the backing it was taken of (0: unknown, written by an
//	         older version); see identity.go
//	248 i64  ctime of the data file (ns) when the words were written; 0:
//	         unknown; -1: blocks are being removed (ctimePunching)
//	256      a u32 for each block: state | checksum
//
// Version 2 had 2 bits for each block after the header (block b in byte
// b/4, bits (b%4)*2; 11 was "modified"), no checksums, and zeros at 52, 76,
// 196 and 248. Such files are read, and written anew when they change.
//
// The words can fill more than one page of the file. The first page, with
// the header, is written last and in one go. So if cachefs is killed in
// between, the checksum of the words does not fit, and the words count as
// older than the data.
//
// Regular files with cached data (fData) also have "<ino>.d" next to
// the meta file: a hard link to the data file, so the flusher and the
// evicter can open the file without knowing its current path. It also
// keeps the inode number from being reused while the data is cached.

const (
	metaMagic      = "CFSM"
	metaVersion    = 3
	metaHeaderSize = 256
	metaPage       = 4096
	maxBino        = 96
)

const (
	fListed   = 1 << 0 // directory: all entries are in the cache
	fBlocks   = 1 << 1 // stBlocks is valid
	fOverride = 1 << 2 // ov* fields are the real attributes
	fData     = 1 << 3 // the words and backingSize are valid
	fSnap     = 1 << 4 // snap* describe the backing file
	fAll      = 1<<5 - 1
)

// ctimePunching is the dataCtime while blocks are removed from the data of a
// file with pending changes: the words know of all changes, although the
// data has another ctime. Data in other blocks is to be removed.
const ctimePunching = -1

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

	wsum   uint32 // hashWords of the words
	nwords uint32
	// dataCtime: the ctime of the data file when the words were written.
	// If it has another one, they can be older than the data. 0: unknown.
	dataCtime int64

	// Not written. version: of the file it was read from. whole: not all of
	// the file is as this version writes it, so it must be written anew.
	// torn: the words do not fit the header.
	version     uint32
	whole, torn bool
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

// headerSum returns the checksum of the header buf of inode ino.
func headerSum(buf []byte, ino uint64) uint32 {
	var n [8]byte
	binary.LittleEndian.PutUint64(n[:], ino)
	c := crc32.Checksum(n[:], castagnoli)
	c = crc32.Update(c, castagnoli, buf[:76])
	c = crc32.Update(c, castagnoli, buf[80:metaHeaderSize])
	return max(c, 1) // 0 is what version 2 has there
}

func encodeHeader(bs int64, ino uint64, h *metaHdr) []byte {
	buf := make([]byte, metaHeaderSize, metaPage)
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
	le.PutUint32(buf[52:], h.wsum)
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
	le.PutUint32(buf[196:], h.nwords)
	le.PutUint64(buf[200:], uint64(h.snapMtime))
	le.PutUint64(buf[208:], uint64(h.snapCtime))
	le.PutUint64(buf[216:], uint64(h.snapSize))
	le.PutUint64(buf[224:], h.snapIno)
	le.PutUint64(buf[232:], h.snapMount)
	le.PutUint64(buf[240:], h.snapBack)
	le.PutUint64(buf[248:], uint64(h.dataCtime))
	le.PutUint32(buf[76:], headerSum(buf, ino))
	return buf
}

// changeListed sets or clears fListed in the header buf of inode ino. It
// reports whether that changed it.
func changeListed(buf []byte, ino uint64, listed bool) bool {
	le := binary.LittleEndian
	flags := le.Uint32(buf[12:]) &^ fListed
	if listed {
		flags |= fListed
	}
	if flags == le.Uint32(buf[12:]) {
		return false
	}
	le.PutUint32(buf[12:], flags)
	if le.Uint32(buf[4:]) == metaVersion {
		le.PutUint32(buf[76:], headerSum(buf, ino))
	}
	return true
}

func appendWords(buf []byte, words []uint32) []byte {
	for _, w := range words {
		buf = binary.LittleEndian.AppendUint32(buf, w)
	}
	return buf
}

// encodeMeta returns the whole meta file of inode ino.
func encodeMeta(bs int64, ino uint64, h *metaHdr, words []uint32) []byte {
	c := *h
	if c.flags&fData == 0 {
		words = nil
	}
	c.wsum, c.nwords = hashWords(words), uint32(len(words))
	return appendWords(encodeHeader(bs, ino, &c), words)
}

// decodeHeader reads the header of the meta file of inode ino from buf.
func decodeHeader(buf []byte, ino uint64, bs int64) (*metaHdr, error) {
	le := binary.LittleEndian
	if len(buf) < metaHeaderSize || string(buf[0:4]) != metaMagic {
		return nil, errors.New("bad meta magic")
	}
	v := le.Uint32(buf[4:])
	switch v {
	case 2:
		for _, f := range [][2]int{{52, 56}, {76, 80}, {186, 192}, {196, 200}, {248, 256}} {
			if !allZero(buf[f[0]:f[1]]) {
				return nil, errors.New("bad header")
			}
		}
	case metaVersion:
		if le.Uint32(buf[76:]) != headerSum(buf, ino) {
			return nil, errors.New("the header does not fit its checksum")
		}
	default:
		return nil, fmt.Errorf("unsupported meta version %d", v)
	}
	if b := le.Uint32(buf[8:]); int64(b) != bs {
		return nil, fmt.Errorf("meta block size %d differs from configured %d", b, bs)
	}
	if f := le.Uint32(buf[12:]); f&^fAll != 0 {
		return nil, fmt.Errorf("unknown meta flags %#x", f)
	}
	if n := int64(le.Uint64(buf[16:])); n < 0 {
		return nil, fmt.Errorf("bad backing size %d in meta", n)
	}
	bl := int(le.Uint16(buf[88:]))
	if bl > maxBino {
		return nil, errors.New("bad bino length")
	}
	return &metaHdr{
		flags:       le.Uint32(buf[12:]),
		backingSize: int64(le.Uint64(buf[16:])),
		atime:       int64(le.Uint64(buf[24:])),
		gen:         le.Uint64(buf[32:]),
		bt:          btime{int64(le.Uint64(buf[40:])), le.Uint32(buf[48:])},
		wsum:        le.Uint32(buf[52:]),
		stBlocks:    int64(le.Uint64(buf[56:])),
		ovMode:      le.Uint32(buf[64:]),
		ovUid:       le.Uint32(buf[68:]),
		ovGid:       le.Uint32(buf[72:]),
		ovRdev:      le.Uint64(buf[80:]),
		bino:        string(buf[90 : 90+bl]),
		unseen:      le.Uint32(buf[192:]),
		nwords:      le.Uint32(buf[196:]),
		snapMtime:   int64(le.Uint64(buf[200:])),
		snapCtime:   int64(le.Uint64(buf[208:])),
		snapSize:    int64(le.Uint64(buf[216:])),
		snapIno:     le.Uint64(buf[224:]),
		snapMount:   le.Uint64(buf[232:]),
		snapBack:    le.Uint64(buf[240:]),
		dataCtime:   int64(le.Uint64(buf[248:])),
		version:     v,
		whole:       v != metaVersion,
	}, nil
}

// decodeMeta reads the whole meta file of inode ino from buf. If the words
// do not fit the header, it returns them as they are, and h.torn.
func decodeMeta(buf []byte, ino uint64, bs int64) (*metaHdr, []uint32, error) {
	h, err := decodeHeader(buf, ino, bs)
	if err != nil || h.flags&fData == 0 {
		return h, nil, err
	}
	rest := buf[metaHeaderSize:]
	if h.version == 2 {
		words := make([]uint32, 4*len(rest))
		for b := range words {
			// 11 was "modified"; 10 was never written.
			words[b] = [4]uint32{bNone, bClean, bInvalid, bDirty}[rest[b/4]>>(b%4*2)&3]
		}
		h.nwords, h.wsum = uint32(len(words)), hashWords(words)
		return h, words, nil
	}
	n := int(h.nwords)
	h.whole = len(rest) != 4*n
	words := make([]uint32, min(n, len(rest)/4))
	for b := range words {
		words[b] = binary.LittleEndian.Uint32(rest[4*b:])
	}
	if len(words) != n || hashWords(words) != h.wsum {
		h.torn, h.whole = true, true
	}
	return h, words, nil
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

// readMetaFile returns the header and the words of the meta file of ino.
func (fs *FS) readMetaFile(ino uint64) (*metaHdr, []uint32, error) {
	p := fs.metaPath(ino)
	var st unix.Stat_t
	if unix.Stat(p, &st) == nil && st.Size > 1<<20 {
		// Damage can make it any size: do not read more than the data
		// file has blocks for.
		var d unix.Stat_t
		if unix.Lstat(fs.linkPath(ino), &d) != nil || st.Size > metaHeaderSize+4*(fs.numBlocks(d.Size)+1)+1<<20 {
			return nil, nil, fmt.Errorf("meta file of %d bytes for a file of %d bytes", st.Size, d.Size)
		}
	}
	buf, err := os.ReadFile(p)
	if err != nil {
		return nil, nil, err
	}
	if len(buf) == 0 {
		return nil, nil, errEmptyMeta
	}
	return decodeMeta(buf, ino, fs.bs)
}

// errEmptyMeta: a meta file was made, but nothing was written to it. A power
// failure can do that, and so did older versions when the disk was full.
var errEmptyMeta = errors.New("the meta file is empty")

// readHeader is readMetaFile without the words.
func (fs *FS) readHeader(ino uint64) (*metaHdr, error) {
	return readHeaderAt(fs.metaPath(ino), ino, fs.bs)
}

func readHeaderAt(p string, ino uint64, bs int64) (*metaHdr, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, metaHeaderSize)
	if _, err := f.ReadAt(buf, 0); err != nil {
		return nil, err
	}
	return decodeHeader(buf, ino, bs)
}

// testHookMetaWrite, if set (tests), runs before each write to a meta file
// that takes more than one. An error stops it there.
var testHookMetaWrite func(p string) error

// writeMeta writes the meta file of ino. pages are the pages of it with
// words that changed since it was written, nil: write all of it. The
// caller keeps h.wsum right if pages is not nil.
func (fs *FS) writeMeta(ino uint64, h *metaHdr, words []uint32, pages bitset, sync bool) (err error) {
	defer fs.metaWrites.Add(1)
	if h.flags&fData == 0 {
		words = nil
	}
	size := metaHeaderSize + 4*int64(len(words))
	p := fs.metaPath(ino)
	var f *os.File
	if pages != nil {
		if f, err = os.OpenFile(p, os.O_WRONLY, 0600); os.IsNotExist(err) {
			pages = nil
		} else if err != nil {
			return err
		}
	}
	if pages == nil {
		h.wsum = hashWords(words)
	}
	h.nwords, h.version = uint32(len(words)), metaVersion
	first := encodeHeader(fs.bs, ino, h)
	first = appendWords(first, words[:min(len(words), (metaPage-metaHeaderSize)/4)])
	if pages == nil {
		if size > metaPage {
			// Not in place: until it is complete, the file must be what
			// it was.
			buf := appendWords(slices.Grow(first, int(size)), words[(metaPage-metaHeaderSize)/4:])
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				return err
			}
			return writeFileSync(p, buf)
		}
		if f, err = os.OpenFile(p, os.O_WRONLY, 0600); os.IsNotExist(err) {
			if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
				return err
			}
			f, err = os.OpenFile(p, os.O_CREATE|os.O_WRONLY, 0600)
			defer func() {
				if err != nil {
					os.Remove(p) // a new file with nothing in it
				}
			}()
		}
		if err != nil {
			return err
		}
	}
	defer f.Close()
	hook := func() error {
		if testHookMetaWrite != nil {
			return testHookMetaWrite(p)
		}
		return nil
	}
	word := func(page int64) int64 { return min((page*metaPage-metaHeaderSize)/4, int64(len(words))) }
	last := (size - 1) / metaPage
	for n := int64(1); n <= last; n++ {
		if !pages.has(n) {
			continue
		}
		end := n + 1
		for end <= last && pages.has(end) && end-n < 256 {
			end++
		}
		if err := hook(); err != nil {
			return err
		}
		if _, err := f.WriteAt(appendWords(nil, words[word(n):word(end)]), n*metaPage); err != nil {
			return err
		}
		n = end - 1
	}
	if size > metaPage {
		if err := hook(); err != nil {
			return err
		}
		if err := f.Truncate(size); err != nil {
			return err
		}
		if err := hook(); err != nil {
			return err
		}
	}
	if _, err := f.WriteAt(first, 0); err != nil {
		return err
	}
	if size <= metaPage {
		if err := f.Truncate(size); err != nil {
			return err
		}
	}
	if sync {
		return f.Sync()
	}
	return nil
}

// writeHeader writes h to the meta file of ino, whose words stay as they
// are. Caller holds statesMu, and the file is not loaded.
func (fs *FS) writeHeader(ino uint64, h *metaHdr) error {
	if h.version == 2 {
		_, words, err := fs.readMetaFile(ino)
		if err != nil {
			return err
		}
		return fs.writeMeta(ino, h, words, nil, false)
	}
	defer fs.metaWrites.Add(1)
	f, err := os.OpenFile(fs.metaPath(ino), os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteAt(encodeHeader(fs.bs, ino, h), 0)
	return err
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
	h, err := fs.readHeader(ino)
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
	h, err := fs.readHeader(ino)
	if err != nil || h.bt != bt {
		if err == nil {
			// Stale meta of an older entry with this inode number.
			os.Remove(fs.linkPath(ino))
		}
		h = &metaHdr{bt: bt}
		fn(h)
		fs.mcache.put(ino, h)
		return fs.writeMeta(ino, h, nil, nil, false)
	}
	fn(h)
	fs.mcache.put(ino, h)
	return fs.writeHeader(ino, h)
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
