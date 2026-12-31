// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "golang.org/x/sys/unix"

// Writing data to the files in cache/data, whose disk can get full. A block
// that is not cached may not keep a part of what was written, nor zeros of the
// kernel: it would be uploaded, over what is in backing.

// cachePwrite writes data to a cache file. Tests let it fail.
var cachePwrite = unix.Pwrite

// noAlloc makes allocLocked do nothing (tests), as on a file system that cannot
// allocate.
var noAlloc bool

// pwriteFull writes all of data at off. A full disk can make the kernel write
// only a part, without an error. n is how much was written before an error.
func pwriteFull(fd int, data []byte, off int64) (n int, err error) {
	for n < len(data) {
		m, err := cachePwrite(fd, data[n:], off+int64(n))
		switch {
		case err == unix.EINTR:
		case err != nil:
			return n, err
		case m <= 0:
			return n, unix.EIO
		default:
			n += m
		}
	}
	return n, nil
}

// allocLocked allocates the space for [off, end) in the blocks that are not
// cached. So the write after it does not stop halfway, and if cachefs is killed
// between them, the space counts as a hole. After an error there is nothing in
// these blocks. A file system that cannot allocate is no error. Caller holds
// st.mu, and has remembered the mtime.
func (st *fileState) allocLocked(off, end int64) error {
	if noAlloc {
		return nil
	}
	bs := st.fs.bs
	for b := off / bs; b*bs < end; b++ {
		if st.bits(b) != bNone {
			continue
		}
		from := max(off, b*bs)
		for b*bs < end && st.bits(b) == bNone {
			b++
		}
		switch err := fallocate(st.fd, unix.FALLOC_FL_KEEP_SIZE, from, min(b*bs, end)-from); err {
		case nil:
		case unix.ENOSPC, unix.EDQUOT, unix.EIO:
			st.clearLocked(off, end)
			return err
		default:
			return nil
		}
	}
	return nil
}

// clearLocked removes what a write that failed left in [off, end) in blocks
// that are not cached. What is cached, also changes, stays. Caller holds
// st.mu, and has remembered the mtime.
func (st *fileState) clearLocked(off, end int64) {
	bs := st.fs.bs
	size := st.sizeLocked()
	for b := off / bs; b*bs < end; b++ {
		if st.bits(b) != bNone {
			continue
		}
		from, to := max(off, b*bs), (b+1)*bs
		if fallocate(st.fd, unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, from, to-from) == nil {
			continue
		}
		if to = min(to, size); from < to {
			if _, err := pwriteFull(st.fd, make([]byte, to-from), from); err != nil {
				st.fs.log.Printf("clear ino %d block %d: %v", st.ino, b, err)
			}
		}
	}
	if end > size {
		// Space beyond the end of the file. ext4 only gives it back so.
		unix.Ftruncate(st.fd, size)
	}
}

// keptLocked returns how much of [off, end), of which only [off, good) was
// written, may stay: the rest of a block that was to be replaced as a whole is
// neither in the cache nor known. Caller holds st.mu.
func (st *fileState) keptLocked(off, good int64) int64 {
	bs := st.fs.bs
	b := good / bs
	if good > b*bs && st.bits(b) == bNone && good < min((b+1)*bs, st.backingSize) {
		return max(b*bs, off)
	}
	return good
}
