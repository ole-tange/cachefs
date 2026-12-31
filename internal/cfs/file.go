// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"fmt"
	"io"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"golang.org/x/sys/unix"
)

// fileHandle is an open regular file.
type fileHandle struct {
	st       *fileState
	writable bool
	// appendMode: opened with O_APPEND. Writes go to our size, not the
	// offset from the kernel, whose idea of the size can be stale when
	// the file changed in backing before the open.
	appendMode bool
}

var _ = (fs.FileReader)((*fileHandle)(nil))
var _ = (fs.FileWriter)((*fileHandle)(nil))
var _ = (fs.FileReleaser)((*fileHandle)(nil))
var _ = (fs.FileFsyncer)((*fileHandle)(nil))
var _ = (fs.FileFlusher)((*fileHandle)(nil))
var _ = (fs.FileGetattrer)((*fileHandle)(nil))

// Read fetches only the blocks it needs; the read-ahead after them is
// fetched in the background (pool.go).
func (h *fileHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	st := h.st
	for attempt := 0; ; attempt++ {
		st.mu.Lock()
		size := st.sizeLocked()
		gen := st.evictGen
		end := min(off+int64(len(dest)), size)
		missing := st.missingLocked(off, end)
		st.mu.Unlock()
		if off >= size {
			return fuse.ReadResultData(nil), 0
		}
		space := &st.fs.space
		room := missing == 0 || space.take(missing, spaceFull)
		var waited time.Duration
		var e syscall.Errno
		if room {
			waited, e = st.ensure(off, end)
			st.fs.demandWaited(waited)
			if missing > 0 {
				space.drop(missing)
			}
		}
		if !room || space.sawFull(e) {
			// No space to store it.
			n, e := st.readDirect(dest, off)
			if e != 0 {
				return nil, e
			}
			return fuse.ReadResultData(dest[:n]), 0
		}
		if e == 0 {
			e = st.checkRange(off, end)
		}
		if e != 0 {
			return nil, e
		}
		n, err := unix.Pread(st.fd, dest[:end-off], off)
		if err != nil {
			return nil, errnoOf(err)
		}
		if afterReadHook != nil {
			afterReadHook(st)
		}
		// Only an eviction of the blocks just read means they may
		// have been holes: evictions elsewhere in the file (the old
		// part of a stream) do not.
		st.mu.Lock()
		ok := !st.evictedSinceLocked(gen, off, off+int64(n))
		st.mu.Unlock()
		if !ok {
			st.fs.readRetries.Add(1)
			if attempt == 10 {
				st.fs.log.Printf("read ino %d [%d,%d): evicted while read 11 times; returning it anyway", st.ino, off, off+int64(n))
			}
		}
		if ok || attempt > 10 {
			st.touch(off, off+int64(n))
			st.fs.pf.observe(st, off, off+int64(n), waited)
			if n > 0 {
				st.checkAhead(off, off+int64(n))
			}
			return fuse.ReadResultData(dest[:n]), 0
		}
	}
}

// afterReadHook, if set (tests), runs between reading the cache file
// and checking that nothing read was evicted meanwhile.
var afterReadHook func(st *fileState)

// evictedSinceLocked reports whether blocks of [off, end) may have
// been evicted since the eviction generation was gen. Caller holds
// st.mu.
func (st *fileState) evictedSinceLocked(gen uint64, off, end int64) bool {
	if st.evictGen == gen {
		return false
	}
	if st.invalGen > gen {
		return true
	}
	ext := st.fs.lru.extBlocks * st.fs.bs
	for x := off / ext; x*ext < end; x++ {
		if st.evictedAt[x] > gen {
			return true
		}
	}
	return false
}

func (h *fileHandle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	st := h.st
	space := &st.fs.space
	var w spaceWait
	for {
		st.mu.Lock()
		if h.appendMode {
			off = st.sizeLocked()
		}
		more := st.growthLocked(off, off+int64(len(data)))
		st.mu.Unlock()
		if more == 0 || space.take(more, spaceFull) {
			n, e := st.write(data, off)
			if more > 0 {
				space.drop(more)
			}
			if n > 0 || !space.sawFull(e) {
				return uint32(n), e
			}
		}
		if e := st.fs.waitSpace(ctx, &w, more, spaceFull, spaceMax); e != 0 {
			return 0, e
		}
	}
}

func (h *fileHandle) Flush(ctx context.Context) syscall.Errno { return 0 }

func (h *fileHandle) Fsync(ctx context.Context, flags uint32) syscall.Errno {
	return h.st.fsync()
}

// newHandle returns a handle of the loaded file st, taking over the
// caller's reference to st.
func newHandle(st *fileState, writable, appendMode bool) *fileHandle {
	st.opens.Add(1)
	return &fileHandle{st: st, writable: writable, appendMode: appendMode}
}

func (h *fileHandle) Release(ctx context.Context) syscall.Errno {
	st := h.st
	if st.opens.Add(-1) == 0 && st.fs.pf.lastClose(st) {
		// Prefetch goes on for a while; the reference is released
		// when it ends.
		return 0
	}
	st.fs.putState(st)
	return 0
}

func (h *fileHandle) Getattr(ctx context.Context, out *fuse.AttrOut) syscall.Errno {
	st := h.st
	var s unix.Stat_t
	bt, err := fstatx(st.fd, &s)
	if err != nil {
		return errnoOf(err)
	}
	st.fs.fixStat(&s, bt)
	out.FromStat(toSyscallStat(&s))
	return 0
}

// demandWaited records that a client read waited d for backing.
func (fs *FS) demandWaited(d time.Duration) {
	if d <= 0 {
		return
	}
	fs.demandStalls.Add(1)
	fs.demandStallNs.Add(int64(d))
}

// touch records that a client read [off, end): its extents go to the
// front of the LRU.
func (st *fileState) touch(off, end int64) {
	fs := st.fs
	if end <= off {
		return
	}
	eb := fs.lru.extBlocks
	used := 0
	for x := off / fs.bs / eb; x <= (end-1)/fs.bs/eb; x++ {
		used += fs.lru.touchRead(st.ino, x*eb)
	}
	if used > 0 {
		fs.prefetchUsedByte.Add(int64(used) * fs.bs)
	}
	st.mu.Lock()
	st.atime = time.Now().UnixNano()
	st.mu.Unlock()
}

// ensure makes sure the bytes [off, end) can be read from the cache
// file: every block that is not cached and lies (partly) below
// backingSize is fetched from the backing file. It returns how long it
// waited for the backing file (its own fetches and fetches by others,
// such as a prefetch of the same blocks).
func (st *fileState) ensure(off, end int64) (waited time.Duration, errno syscall.Errno) {
	bs := st.fs.bs
	if end <= off {
		return 0, 0
	}
	first := off / bs
	last := (end - 1) / bs
	var t0 time.Time
	defer func() {
		if !t0.IsZero() {
			waited = time.Since(t0)
		}
	}()
	for {
		st.mu.Lock()
		if st.removed {
			st.mu.Unlock()
			return 0, 0
		}
		var wait chan struct{}
		runStart, runEnd := int64(-1), int64(-1)
		for b := first; b <= last; b++ {
			if b*bs >= st.backingSize || st.bits(b) != bNone {
				continue
			}
			if c := st.fetching[b]; c != nil {
				if wait == nil {
					wait = c
				}
				continue
			}
			if runStart < 0 {
				runStart = b
				runEnd = b + 1
			} else if b == runEnd {
				runEnd = b + 1
			} else {
				break
			}
		}
		if runStart < 0 {
			st.mu.Unlock()
			if wait == nil {
				return 0, 0
			}
			if t0.IsZero() {
				t0 = time.Now()
			}
			<-wait
			continue
		}
		c := make(chan struct{})
		for b := runStart; b < runEnd; b++ {
			st.fetching[b] = c
		}
		st.mu.Unlock()

		if t0.IsZero() {
			t0 = time.Now()
		}
		st.fs.demandInflight.Add(1)
		e := st.fetch(runStart, runEnd, false)
		if st.fs.demandInflight.Add(-1) == 0 {
			// Prefetch that gave way may go on.
			st.fs.pf.wakeOne()
		}

		st.mu.Lock()
		for b := runStart; b < runEnd; b++ {
			delete(st.fetching, b)
		}
		close(c)
		st.mu.Unlock()
		if e != 0 {
			return 0, e
		}
	}
}

// fetch copies blocks [b0, b1) from the backing file into the cache.
// Blocks that changed state while the data was read are left alone.
// prefetch tells that no client is waiting for the blocks: such a fetch
// is not retried after an error.
func (st *fileState) fetch(b0, b1 int64, prefetch bool) syscall.Errno {
	fs := st.fs
	bs := fs.bs
	st.mu.Lock()
	limit := st.backingSize
	st.mu.Unlock()
	start := b0 * bs
	end := b1 * bs
	if end > limit {
		end = limit
	}
	if end <= start {
		return 0
	}
	if !prefetch {
		rel, _ := st.rel()
		fs.touchBacking("fetch", rel)
	}
	bfd, e := st.backingFd()
	if e != 0 {
		return e
	}
	buf := make([]byte, end-start)
	if e := st.readBacking(bfd, buf, start, prefetch); e != 0 {
		return e
	}

	crcs := make([]uint32, b1-b0)
	for i := range crcs {
		if at := int64(i) * bs; at < int64(len(buf)) {
			crcs[i] = dataCRC(buf[at:min(at+bs, int64(len(buf)))])
		}
	}

	var bst unix.Stat_t
	bstErr := unix.Fstat(bfd, &bst)

	st.mu.Lock()
	defer st.mu.Unlock()
	if st.removed {
		return 0
	}
	if err := st.materializeLocked(); err != nil {
		return errnoOf(err)
	}
	// Not while changes are held: those of a file without a snapshot would
	// seem to fit (hold.go).
	if st.flags&fSnap == 0 && bstErr == nil && fs.hold.Load() == nil {
		fs.setSnap(&st.metaHdr, &bst)
	}
	defer st.keepMtimeLocked()()
	size := st.sizeLocked()
	if err := st.allocLocked(start, min(end, size, st.backingSize)); err != nil {
		return errnoOf(err)
	}
	for b := b0; b < b1; b++ {
		if st.bits(b) != bNone || b*bs >= st.backingSize {
			continue
		}
		bstart := b * bs
		// The file may have been cut meanwhile, and have grown again.
		have := min(bstart+bs, end)
		bend := min(have, size, st.backingSize)
		if bend > bstart {
			if _, err := pwriteFull(st.fd, buf[bstart-start:bend-start], bstart); err != nil {
				st.clearLocked(bstart, bend)
				return errnoOf(err)
			}
		}
		n := fs.blockLen(b, size)
		if bend == have && n == have-bstart {
			st.setWord(b, bClean|blockSum(crcs[b-b0], st.gen, b, n))
		} else {
			// The rest of the block is zeros that are not in backing.
			st.setWord(b, bClean)
			st.unsummed[b] = struct{}{}
		}
		st.checked.add(b)
		st.dataDirty = true
		if prefetch {
			// Not read yet: further back in the LRU (lru.go).
			fs.lru.insertCold(st.ino, b)
		} else {
			fs.lru.touch(st.ino, b)
		}
	}
	fs.kickEvict()
	return 0
}

// readBacking reads buf from the backing file, open as bfd, at start. What is
// behind its end is zeros. prefetch: see fetch.
func (st *fileState) readBacking(bfd int, buf []byte, start int64, prefetch bool) syscall.Errno {
	fs := st.fs
	end := start + int64(len(buf))
	n := 0
	tries := 0
	for n < len(buf) {
		t0 := fs.bstats.begin()
		m, err := backingPread(bfd, buf[n:], start+int64(n))
		fs.bstats.end(t0, int64(max(m, 0)), prefetch)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			tries++
			if prefetch {
				return errnoOf(err)
			}
			rel, _ := st.rel()
			var bst unix.Stat_t
			bsz := "?"
			if unix.Fstat(bfd, &bst) == nil {
				bsz = fmt.Sprint(bst.Size)
			}
			if tries <= len(fetchRetry) {
				fs.log.Printf("fetch ino %d [%d,%d), backing size %s: %v; retrying in %v: %s", st.ino, start+int64(n), end, bsz, err, fetchRetry[tries-1], logName(rel))
				time.Sleep(fetchRetry[tries-1])
				continue
			}
			fs.log.Printf("fetch ino %d [%d,%d), backing size %s: %v; giving up: %s", st.ino, start+int64(n), end, bsz, err, logName(rel))
			return errnoOf(err)
		}
		if m == 0 {
			break // backing file is shorter: rest is zeros
		}
		n += m
	}
	clear(buf[n:])
	fs.fetchedByte.Add(int64(n))
	if prefetch {
		fs.prefetchByte.Add(int64(n))
	} else {
		fs.demandFetchByte.Add(int64(n))
	}
	return 0
}

// keepMtimeLocked remembers the mtime of the cache file; the returned
// function puts it back. Fetching blocks into the cache file and
// punching holes into it are no changes of the file, but the kernel
// counts them as such, and the cache file's mtime is what stat shows and
// what an upload gives the backing file. Caller holds st.mu (writes take
// it too) until the returned function has run.
func (st *fileState) keepMtimeLocked() func() {
	var s unix.Stat_t
	if unix.Fstat(st.fd, &s) != nil {
		return func() {}
	}
	return func() {
		var now unix.Stat_t
		if unix.Fstat(st.fd, &now) == nil && now.Mtim == s.Mtim {
			return
		}
		futimens(st.fd, []unix.Timespec{{Nsec: unix.UTIME_OMIT}, s.Mtim})
	}
}

// fetchRetry are the pauses before reading again after an error from
// the backing file (a network hiccup, a reconnecting sshfs).
var fetchRetry = []time.Duration{200 * time.Millisecond, time.Second, 3 * time.Second}

// backingFd returns an fd of the backing file, opening it if needed.
func (st *fileState) backingFd() (int, syscall.Errno) {
	return st.backingFdLog(true)
}

func (st *fileState) backingFdLog(logErr bool) (int, syscall.Errno) {
	st.mu.Lock()
	if st.bfd >= 0 {
		fd := st.bfd
		st.mu.Unlock()
		return fd, 0
	}
	st.mu.Unlock()
	fs := st.fs
	var rel, brel string
	var ok bool
	for {
		busy := false
		fs.nsMu.Lock()
		rel, ok = st.rel()
		if ok {
			brel, ok, busy = fs.j.TryAcquire(rel)
		}
		fs.nsMu.Unlock()
		if !busy {
			break
		}
		fs.j.WaitApply()
	}
	if !ok {
		if logErr {
			fs.log.Printf("open backing: not in backing yet: %s", logName(rel))
		}
		return -1, syscall.EIO
	}
	t0 := time.Now()
	fd, err := backingOpen(fs.bpath(brel), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err == nil {
		fs.bstats.openDone(time.Since(t0))
	}
	fs.j.Release(brel)
	if err != nil {
		if logErr {
			st.mu.Lock()
			bsize, data := st.backingSize, st.hasData()
			st.mu.Unlock()
			fs.log.Printf("open backing (ino %d, backing size %d, meta %v, %d ops pending): %v: %s (now %s)",
				st.ino, bsize, data, fs.j.PendingCount(), err, logName(brel), logName(rel))
		}
		return -1, fs.backingErrno(err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bfd >= 0 {
		unix.Close(fd)
		return st.bfd, 0
	}
	st.bfd, st.bfdSeq = fd, false
	return fd, 0
}

// adviseSequential tells the kernel, once per backing fd, that the
// backing file is read sequentially (a stream): over NFS or sshfs it
// then reads further ahead on the backing file.
func (st *fileState) adviseSequential() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.bfd >= 0 && !st.bfdSeq {
		st.bfdSeq = true
		backingFadvise(st.bfd, 0, 0, unix.FADV_SEQUENTIAL)
	}
}

// write writes data at off into the cache and marks the blocks dirty.
func (st *fileState) write(data []byte, off int64) (int, syscall.Errno) {
	bs := st.fs.bs
	end := off + int64(len(data))
	if len(data) == 0 {
		return 0, 0
	}
	first := off / bs
	last := (end - 1) / bs
	for {
		// Blocks only partly overwritten must hold their old content.
		if off%bs != 0 {
			if _, e := st.ensure(first*bs, first*bs+1); e != 0 {
				return 0, e
			}
		}
		if end%bs != 0 {
			if _, e := st.ensure(last*bs, last*bs+1); e != 0 {
				return 0, e
			}
		}
		st.mu.Lock()
		if (off%bs != 0 && st.needsFetch(first)) || (end%bs != 0 && st.needsFetch(last)) {
			st.mu.Unlock()
			continue // evicted in between
		}
		size := st.sizeLocked()
		// And that must be right, or the new checksum would hide that it is
		// not. It covers the length too, so the block with the old end of
		// the file gets a new one when the file grows.
		old := size / bs
		if b := st.uncheckedOfLocked(off, end, size, first, last, old); b >= 0 {
			st.mu.Unlock()
			if e := st.checkBlocks(b, b+1, false); e != 0 {
				return 0, e
			}
			continue
		}
		if err := st.materializeLocked(); err != nil {
			st.mu.Unlock()
			return 0, errnoOf(err)
		}
		if !st.queued || st.queueing != nil {
			if e := st.queueUnlock(); e != 0 {
				return 0, e
			}
			continue
		}
		n, e := st.storeLocked(data, off)
		if n == 0 {
			st.mu.Unlock()
			return 0, e
		}
		end = off + int64(n)
		for b := first; b*bs < end; b++ {
			st.changedLocked(b)
		}
		if end > size && size%bs != 0 && old < first {
			st.resetSumLocked(old)
		}
		st.dataDirty = true
		st.atime = time.Now().UnixNano()
		st.mu.Unlock()
		eb := st.fs.lru.extBlocks
		for x := first / eb; x <= (end-1)/bs/eb; x++ {
			st.fs.lru.touch(st.ino, x*eb)
		}
		return n, 0
	}
}

// storeLocked writes data at off to the cache file, and returns how much of it
// is there. If that is nothing, the file is as it was. Caller holds st.mu.
func (st *fileState) storeLocked(data []byte, off int64) (int, syscall.Errno) {
	end := off + int64(len(data))
	mtime := st.keepMtimeLocked()
	if err := st.allocLocked(off, end); err != nil {
		mtime()
		return 0, errnoOf(err)
	}
	n, err := pwriteFull(st.fd, data, off)
	if err == nil {
		return n, 0
	}
	good := st.keptLocked(off, off+int64(n))
	st.clearLocked(good, end)
	if good == off {
		mtime()
	}
	return int(good - off), errnoOf(err)
}

// uncheckedOfLocked returns which of the blocks holds data that stays when
// [off, end) of the file, with the given size, is written, but was not
// compared with its checksum yet. -1: none. Caller holds st.mu.
func (st *fileState) uncheckedOfLocked(off, end, size int64, blocks ...int64) int64 {
	bs := st.fs.bs
	for _, b := range blocks {
		if (off > b*bs || end < min((b+1)*bs, size)) && st.uncheckedLocked(b) {
			return b
		}
	}
	return -1
}

func (st *fileState) needsFetch(b int64) bool {
	if st.fetching[b] != nil {
		return true
	}
	return st.bits(b) == bNone && b*st.fs.bs < st.backingSize
}

// queueUnlock makes sure that a data record of the file is pending in the
// journal, and must be called before each change of its data. So whatever
// happens then, the next mount knows that the file may have changed. If the
// record cannot be written, nothing may change. Caller holds st.mu, which
// is released: look again whether st.queued is still set.
func (st *fileState) queueUnlock() syscall.Errno {
	if c := st.queueing; c != nil {
		st.mu.Unlock()
		<-c
		return 0
	}
	// Before the record is there: its upload clears it.
	st.queued = true
	c := make(chan struct{})
	st.queueing = c
	// The backing block count no longer describes the file.
	if st.flags&fBlocks != 0 {
		st.flags &^= fBlocks
		st.metaDirty = true
	}
	st.mu.Unlock()
	err := st.queueData()
	st.mu.Lock()
	if err != nil {
		st.queued = false
	}
	st.queueing = nil
	close(c)
	st.mu.Unlock()
	return errnoOf(err)
}

// queueData appends a data record for the file at its current path.
func (st *fileState) queueData() error {
	fs := st.fs
	fs.nsMu.Lock()
	defer fs.nsMu.Unlock()
	rel, ok := st.rel()
	if !ok {
		// Unlinked while open; nothing to upload.
		st.mu.Lock()
		linked := st.bino != ""
		st.mu.Unlock()
		if linked {
			fs.log.Printf("written to after its last known name was removed (inode %d): not uploaded; it had hard links in backing, and a name in a directory that was never listed keeps the old content", st.ino)
		}
		return nil
	}
	st.mu.Lock()
	gen := st.gen
	st.mu.Unlock()
	err := fs.j.Append(&Record{Op: OpData, P: rel, Ino: st.ino, Gen: gen})
	if err != nil {
		fs.log.Printf("journal append: %v", err)
	}
	return err
}

// truncate changes the size of the file.
func (st *fileState) truncate(size int64) syscall.Errno {
	bs := st.fs.bs
	var old int64
	for {
		st.mu.Lock()
		if err := st.materializeLocked(); err != nil {
			st.mu.Unlock()
			return errnoOf(err)
		}
		// The block with the old or the new end of the file keeps some
		// data, but gets another length and so a new checksum.
		old = st.sizeLocked()
		if at := min(size, old); size != old && at%bs != 0 && st.uncheckedLocked(at/bs) {
			st.mu.Unlock()
			if e := st.checkBlocks(at/bs, at/bs+1, false); e != 0 {
				return e
			}
			continue
		}
		if st.queued && st.queueing == nil {
			break
		}
		if e := st.queueUnlock(); e != 0 {
			return e
		}
	}
	defer st.mu.Unlock()
	if err := unix.Ftruncate(st.fd, size); err != nil {
		return errnoOf(err)
	}
	st.backingSize = min(st.backingSize, size)
	st.cutTo = min(st.cutTo, size)
	if size < old {
		// Blocks entirely beyond the new end are gone.
		for b := (size + bs - 1) / bs; b*bs < old; b++ {
			st.setWord(b, 0)
			delete(st.blockVer, b)
		}
		// A partial last block now has a zero tail that the backing
		// file does not have yet: it is dirty.
		if size%bs != 0 && st.bits(size/bs) != bNone {
			st.changedLocked(size / bs)
		}
	} else if size > old && old%bs != 0 {
		st.resetSumLocked(old / bs)
	}
	st.metaDirty = true
	// The new backingSize must reach the meta file before anything
	// else, or a crash could make us fetch stale data beyond it.
	return errnoOf(st.persistLocked(true))
}

func (st *fileState) fsync() syscall.Errno {
	st.makeSums(true)
	st.mu.Lock()
	err := st.syncDataLocked()
	if err == nil {
		err = st.persistLocked(true)
	}
	if err == nil {
		err = st.syncErr
	}
	st.mu.Unlock()
	if err != nil {
		return errnoOf(err)
	}
	return errnoOf(st.fs.j.Sync())
}

func toSyscallStat(s *unix.Stat_t) *syscall.Stat_t {
	return &syscall.Stat_t{
		Dev: s.Dev, Ino: s.Ino, Nlink: s.Nlink, Mode: s.Mode, Uid: s.Uid, Gid: s.Gid,
		Rdev: s.Rdev, Size: s.Size, Blksize: s.Blksize, Blocks: s.Blocks,
		Atim: syscall.Timespec{Sec: s.Atim.Sec, Nsec: s.Atim.Nsec},
		Mtim: syscall.Timespec{Sec: s.Mtim.Sec, Nsec: s.Mtim.Nsec},
		Ctim: syscall.Timespec{Sec: s.Ctim.Sec, Nsec: s.Ctim.Nsec},
	}
}

var _ = io.EOF
