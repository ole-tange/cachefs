// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// readDirect reads the file at off for a client while there is no space for
// more blocks in the cache. What is cached is read from there, the rest from
// backing, and nothing is stored. It returns how much it has read: less than
// dest only at the end of the file.
func (st *fileState) readDirect(dest []byte, off int64) (int, syscall.Errno) {
	fs := st.fs
	bs := fs.bs
	fs.demandInflight.Add(1)
	defer func() {
		if fs.demandInflight.Add(-1) == 0 {
			// Prefetch that gave way may go on.
			fs.pf.wakeOne()
		}
	}()
	for attempt := 0; ; attempt++ {
		var missing []span
		cached := false
		st.mu.Lock()
		gen := st.evictGen
		end := min(off+int64(len(dest)), st.sizeLocked())
		for b := off / bs; b*bs < end; b++ {
			if st.bits(b) != bNone {
				cached = true
				continue
			}
			from, to := max(off, b*bs), min((b+1)*bs, end, st.backingSize)
			if from >= to {
				continue // not in backing: a hole
			}
			if n := len(missing); n > 0 && missing[n-1].b == from {
				missing[n-1].b = to
			} else {
				missing = append(missing, span{from, to})
			}
		}
		st.mu.Unlock()
		if off >= end {
			return 0, 0
		}
		if cached {
			if e := st.checkRange(off, end); e != 0 {
				return 0, e
			}
		}
		buf := dest[:end-off]
		n, err := unix.Pread(st.fd, buf, off)
		if err != nil {
			return 0, errnoOf(err)
		}
		clear(buf[n:]) // cut meanwhile
		for _, m := range missing {
			rel, _ := st.rel()
			fs.touchBacking("read", rel)
			bfd, e := st.backingFd()
			if e != 0 {
				return 0, e
			}
			if e := st.readBacking(bfd, buf[m.a-off:m.b-off], m.a, false); e != 0 {
				return 0, e
			}
		}
		if afterReadHook != nil {
			afterReadHook(st)
		}
		st.mu.Lock()
		ok := !cached || !st.evictedSinceLocked(gen, off, end)
		st.mu.Unlock()
		if !ok && attempt < 10 {
			fs.readRetries.Add(1)
			continue
		}
		if cached {
			st.touch(off, end)
		}
		if len(missing) > 0 {
			fs.uncachedReads.Add(1)
		}
		return len(buf), 0
	}
}
