// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// The flusher replays the journal against the backing directory, in
// order, each record once it is older than FlushDelay (or at once while
// a sync is requested).

// flushLoop hands pending records to up to FlushJobs workers. Records
// that touch related paths are applied in journal order; independent
// ones in parallel, which over a network with high latency is what
// makes flushing fast.
func (fs *FS) flushLoop() {
	defer fs.wg.Done()
	var workers sync.WaitGroup
	// Runs after the workers are done: their snapshots must be in.
	defer fs.flushSnaps()
	defer workers.Wait()
	jobs := fs.cfg.FlushJobs
	if jobs < 1 {
		jobs = 1
	}
	sem := make(chan struct{}, jobs)
	lastSnaps := time.Now()
	var backoffMu sync.Mutex
	backoff := time.Second
	eligible := func(r *Record) bool {
		if fs.hold.Load() != nil {
			return false
		}
		if fs.forceFlush.Load() > 0 || r.Seq <= fs.flushUntil.Load() {
			return true
		}
		if fs.paused.Load() || !fs.backingAwake() {
			return false
		}
		return time.Since(time.Unix(0, r.Time)) >= fs.cfg.FlushDelay
	}
	for {
		select {
		case <-fs.stop:
			return
		case sem <- struct{}{}:
		}
		var r *Record
		for {
			select {
			case <-fs.stop:
				return
			default:
			}
			r = nil
			if fs.j.PendingCount() == 0 || fs.backingHere() {
				fs.checkHeld()
				r = fs.j.Next(jobs*64, eligible)
			}
			if r != nil {
				break
			}
			if fs.j.PendingCount() == 0 {
				fs.flushSnaps()
			}
			// Woken by appends, finished records and released
			// readers; the timeout covers delays and retries.
			fs.j.WaitChange(500 * time.Millisecond)
		}
		if time.Since(lastSnaps) > 30*time.Second {
			fs.flushSnaps()
			lastSnaps = time.Now()
		}
		workers.Add(1)
		go func(r *Record) {
			defer workers.Done()
			defer func() { <-sem }()
			fs.setCurrentOp(r)
			err := fs.apply(r)
			fs.clearCurrentOp(r)
			if err == errStopping {
				fs.j.Done(r, err, 0)
				return
			}
			backoffMu.Lock()
			b := backoff
			if errors.Is(err, errHeld) {
				// Its own backoff: nothing is wrong with backing.
				b = min(time.Second<<min(r.retries, 10), heldRetryMax)
				r.retries++
			} else if err != nil {
				if backoff < time.Minute {
					backoff *= 2
				}
			} else {
				backoff = time.Second
			}
			backoffMu.Unlock()
			if derr := fs.j.Done(r, err, b); derr != nil {
				fs.log.Printf("journal: %v; it is tried again, until then some operations wait", derr)
			}
			if err != nil {
				msg := fmt.Sprintf("%s %q: %v", r.Op, r.P, err)
				fs.log.Printf("flush: %s: %v (retrying in %v): %s", r.Op, err, b, recNames(r))
				fs.setFlushErr(r.Seq, msg)
				return
			}
			fs.flushedOps.Add(1)
			if fs.cfg.Nearline {
				// Backing spins while we write to it.
				fs.extendAwake()
			}
		}(r)
	}
}

type curOp struct {
	op    string
	desc  string // op "path" [-> "path2"], for the status file
	names string // file names, for the end of a log line
	since time.Time
}

// recNames names the files of r for the end of a log line.
func recNames(r *Record) string {
	n := logName(r.P)
	if r.P2 != "" {
		n += " -> " + logName(r.P2)
	}
	return n
}

func (fs *FS) setCurrentOp(r *Record) {
	d := fmt.Sprintf("%s %q", r.Op, r.P)
	if r.P2 != "" {
		d += fmt.Sprintf(" -> %q", r.P2)
	}
	fs.curMu.Lock()
	if fs.curOps == nil {
		fs.curOps = map[uint64]curOp{}
	}
	fs.curOps[r.Seq] = curOp{r.Op, d, recNames(r), time.Now()}
	fs.curMu.Unlock()
}

func (fs *FS) clearCurrentOp(r *Record) {
	fs.curMu.Lock()
	delete(fs.curOps, r.Seq)
	fs.curMu.Unlock()
}

// currentOp returns the longest-running operation the flush workers
// are applying right now; its op is "" when none is running.
func (fs *FS) currentOp() curOp {
	fs.curMu.Lock()
	defer fs.curMu.Unlock()
	var c curOp
	for _, o := range fs.curOps {
		if c.op == "" || o.since.Before(c.since) {
			c = o
		}
	}
	return c
}

// flushRate is flushed operations per second over the last progress
// interval.
func (fs *FS) flushRate() float64 {
	fs.rateMu.Lock()
	defer fs.rateMu.Unlock()
	return fs.rate
}

// progressLoop logs flush progress while there is work, and warns when
// one backing operation takes very long.
func (fs *FS) progressLoop() {
	defer fs.wg.Done()
	const every = 30 * time.Second
	t := time.NewTicker(every)
	defer t.Stop()
	last := fs.flushedOps.Load()
	lastUp := fs.uploaded.Load()
	for {
		select {
		case <-fs.stop:
			return
		case <-t.C:
		}
		done := fs.flushedOps.Load()
		up := fs.uploaded.Load()
		fs.rateMu.Lock()
		fs.rate = float64(done-last) / every.Seconds()
		fs.rateMu.Unlock()
		n := fs.j.PendingCount()
		cur := fs.currentOp()
		op, since := cur.op, cur.since
		if done != last || up != lastUp {
			fs.log.Printf("flush: %d operations done in %v (%s uploaded), %d left", done-last, every, humanBytes(float64(up-lastUp)), n)
		} else if op != "" && time.Since(since) > every {
			fs.log.Printf("flush: %s has run for %.0fs; backing directory slow or hung? (cat .cachefs/stacks for details): %s", op, time.Since(since).Seconds(), cur.names)
		} else if op == "" && n > 0 {
			if rd := fs.j.Readers(); len(rd) > 0 {
				fs.log.Printf("flush: %d operations waiting while files are read from backing: %s", n, strings.Join(rd, ", "))
			}
		}
		last, lastUp = done, up
	}
}

const uploadChunk = 64 << 10

// errStopping aborts an upload at shutdown; the record stays queued.
var errStopping = errors.New("stopping")

// errHeld: the file of a data record cannot be found although it still
// exists. The record is kept, so the change is not lost, and tried again
// now and then.
var errHeld = errors.New("the change is kept in the journal")

// heldRetryMax is the longest pause between the tries of such a record.
const heldRetryMax = time.Minute

// ignore returns nil for errors that mean the record was already
// applied (we may replay records after a crash).
func ignore(err error, errs ...unix.Errno) error {
	if err == nil {
		return nil
	}
	e := errnoOf(err)
	for _, x := range errs {
		if e == x {
			return nil
		}
	}
	return err
}

func (fs *FS) apply(r *Record) error {
	if fs.cfg.SlowFlush {
		time.Sleep(time.Second / 30)
	}
	if r.Op == OpData {
		return fs.upload(r)
	}
	done := func() {}
	switch r.Op {
	case OpUnlink:
		done = fs.losesName(r.Ino, r.P)
	case OpRename:
		done = fs.losesName(r.RIno, r.P2)
	}
	err := fs.applyNS(r)
	done()
	if err != nil {
		return err
	}
	// The op changed ctime/mtime of the object and of the directories
	// it lives in: remember their new state, so it is not mistaken for
	// a change by someone else after the next mount.
	// Deferred and deduplicated: a busy directory is stat'ed once per
	// batch, not once per operation (a round trip each over a network).
	snap := func(ino uint64, p string) {
		if ino != 0 {
			fs.snapMu.Lock()
			fs.snapPend[ino] = p
			fs.snapMu.Unlock()
		}
	}
	if r.Op == OpRename {
		// Deferred snapshots name paths as they were; follow the move.
		fs.snapMu.Lock()
		for ino, q := range fs.snapPend {
			if n, ok := replacePrefix(q, r.P, r.P2); ok {
				fs.snapPend[ino] = n
			} else if r.Flags&renameExchange != 0 {
				if n, ok := replacePrefix(q, r.P2, r.P); ok {
					fs.snapPend[ino] = n
				}
			}
		}
		big := len(fs.snapPend) > 2000
		fs.snapMu.Unlock()
		if big {
			fs.flushSnaps()
		}
	}
	p := r.P
	if r.Op == OpRename {
		p = r.P2 // also if it swapped names with another one
	}
	// The inode of a create or removal is there for compaction; a new
	// file gets its snapshot at its upload, a removed object has none.
	if r.Op != OpMknod && r.Op != OpUnlink && r.Op != OpRmdir {
		snap(r.Ino, p)
	}
	snap(r.Pd, parentPath(r.P))
	if r.Op == OpRename {
		snap(r.P2d, parentPath(r.P2))
	}
	return nil
}

// losesName is called before name p of cache inode ino is removed from
// backing. If the file lives on under other names, it gets a new ctime by
// that: the function returned, to be called afterwards, puts it in the
// snapshot. It does not when the file was changed by someone else.
func (fs *FS) losesName(ino uint64, p string) func() {
	none := func() {}
	h, ok := fs.snapOf(ino)
	if !ok {
		return none
	}
	fd, err := unix.Open(fs.bpath(p), unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return none
	}
	var b unix.Stat_t
	if unix.Fstat(fd, &b) != nil || h.snapSize != b.Size || h.snapMtime != unix.TimespecToNsec(b.Mtim) {
		unix.Close(fd)
		return none
	}
	fs.snapMu.Lock()
	delete(fs.snapPend, ino)
	fs.snapMu.Unlock()
	fs.refreshSnap(ino, &b, p)
	return func() {
		// Some network file systems cannot stat it any more. They have
		// no real ctime either, so what we have will do.
		unix.Fstat(fd, &b)
		unix.Close(fd)
		fs.storeSnap(ino, &b)
	}
}

// snapOf returns the meta header of cache inode ino, if the file is still
// there and has a snapshot.
func (fs *FS) snapOf(ino uint64) (metaHdr, bool) {
	if ino == 0 {
		return metaHdr{}, false
	}
	fs.statesMu.Lock()
	st := fs.states[ino]
	fs.statesMu.Unlock()
	if st != nil {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.metaHdr, st.flags&fSnap != 0 && !st.removed
	}
	h, err := fs.readHeader(ino)
	if err != nil {
		return metaHdr{}, false
	}
	return *h, h.flags&fSnap != 0
}

// flushSnaps refreshes the deferred snapshots. Paths are the latest
// ones recorded; an object gone since is skipped.
func (fs *FS) flushSnaps() {
	if !fs.backingAwake() && fs.forceFlush.Load() == 0 {
		// Near-line: they wait until backing is awake.
		return
	}
	fs.snapMu.Lock()
	pend := fs.snapPend
	fs.snapPend = map[uint64]string{}
	for ino := range pend {
		fs.snapBusy[ino]++
	}
	fs.snapMu.Unlock()
	defer func() {
		fs.snapMu.Lock()
		for ino := range pend {
			if fs.snapBusy[ino]--; fs.snapBusy[ino] <= 0 {
				delete(fs.snapBusy, ino)
			}
		}
		fs.snapMu.Unlock()
	}()
	for ino, p := range pend {
		var b unix.Stat_t
		if unix.Lstat(fs.bpath(p), &b) != nil {
			continue
		}
		switch b.Mode & unix.S_IFMT {
		case unix.S_IFREG:
			h, ok := fs.snapOf(ino)
			if ok && h.snapMount == fs.mountID && h.snapIno != b.Ino && (h.snapSize != b.Size || h.snapMtime != unix.TimespecToNsec(b.Mtim)) {
				// Not that file: the one in the record is gone from
				// the cache, and a new file has its inode number.
				continue
			}
			fs.refreshSnap(ino, &b, p)
		case unix.S_IFDIR:
			fs.refreshSnap(ino, &b, p)
		}
	}
}

func parentPath(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[:i]
	}
	return ""
}

// refreshSnap updates the backing snapshot of cache inode ino from b,
// the stat of backing path p.
func (fs *FS) refreshSnap(ino uint64, b *unix.Stat_t, p string) {
	if bino := fs.storeSnap(ino, b); bino != "" && bino != fs.binoKey(b) {
		// The backing file has another inode number than the one its
		// names are looked up by.
		fs.reindex(ino, fs.indexPath(bino), b, fs.bpath(p))
	}
}

// storeSnap does that, and returns the file's hard link index entry.
func (fs *FS) storeSnap(ino uint64, b *unix.Stat_t) (bino string) {
	fs.statesMu.Lock()
	if st := fs.states[ino]; st != nil {
		st.refs++ // or it could be written and freed before we change it
		fs.statesMu.Unlock()
		defer fs.putState(st)
		st.mu.Lock()
		defer st.mu.Unlock()
		fs.adopt(ino, &st.metaHdr)
		fs.setSnap(&st.metaHdr, b)
		st.metaDirty = true
		return st.bino
	}
	// Nobody may load the file and write its meta file meanwhile.
	defer fs.statesMu.Unlock()
	h, err := fs.readHeader(ino)
	if err != nil {
		return ""
	}
	fs.adopt(ino, h)
	fs.setSnap(h, b)
	fs.mcache.put(ino, h)
	if err := fs.writeHeader(ino, h); err != nil {
		fs.log.Printf("write meta of ino %d: %v", ino, err)
	}
	return h.bino
}

// checkBackingIno logs when the backing file we upload to is not the
// one we saw before: something else replaced it in between. Only
// uploads check this; the snapshots refreshed after our own namespace
// changes do not, since a directory changes under our own hands and a
// replaced directory loses no data.
//
// Some backings (sshfs without -o use_ino, encfs on top of it) number
// an inode anew when the kernel has forgotten it, also within one
// mount. A new inode number with the same size, mtime and ctime as the
// snapshot is therefore taken as renumbering, not replacement (ctime
// cannot be set back, so a replacing file shows).
func (fs *FS) checkBackingIno(h *metaHdr, b *unix.Stat_t, p string) {
	if h.snapMount != fs.mountID {
		// From an earlier mount: many backings (sshfs, encfs on it)
		// number inodes anew at each mount.
		return
	}
	if h.flags&fSnap == 0 || h.snapIno == 0 || h.snapIno == b.Ino {
		return
	}
	if fs.snapMatches(h, b, false) {
		if fs.inoRenumberLogged.CompareAndSwap(false, true) {
			fs.log.Printf("flush: backing is inode %d, was %d, with the same size and times: the backing renumbers inodes (sshfs?), so only a changed file counts as replaced: %s", b.Ino, h.snapIno, logName(p))
		}
		return
	}
	fs.inoChanges.Add(1)
	fs.log.Printf("flush: backing is inode %d, expected %d, and changed: replaced behind our back?: %s", b.Ino, h.snapIno, logName(p))
}

func (fs *FS) applyNS(r *Record) error {
	p := fs.bpath(r.P)
	switch r.Op {
	case OpMkdir:
		err := unix.Mkdir(p, r.Mode&07777)
		if err := ignore(err, unix.EEXIST); err != nil {
			return err
		}
		// Each call is a round trip on a network file system: only
		// chmod when the umask took bits away (or the dir existed).
		if err != nil || r.Mode&07777&fs.umask != 0 {
			unix.Chmod(p, r.Mode&07777)
		}
		fs.applyOwner(p, r)
	case OpMknod:
		if r.Mode&unix.S_IFMT == unix.S_IFREG || r.Mode&unix.S_IFMT == 0 {
			fd, err := unix.Open(p, unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, r.Mode&07777)
			if err != nil {
				return err
			}
			unix.Close(fd)
		} else {
			err := unix.Mknod(p, r.Mode, int(r.Rdev))
			if errnoOf(err) == unix.EPERM {
				fs.log.Printf("flush: mknod not permitted, skipped: %s", logName(r.P))
				return nil
			}
			if err := ignore(err, unix.EEXIST); err != nil {
				return err
			}
		}
		fs.applyOwner(p, r)
	case OpSymlink:
		if err := ignore(unix.Symlink(r.Name, p), unix.EEXIST); err != nil {
			return err
		}
		if fs.isRoot {
			unix.Lchown(p, r.Uid, r.Gid)
		}
	case OpLink:
		return ignore(unix.Link(fs.bpath(r.P2), p), unix.EEXIST)
	case OpUnlink:
		return ignore(unix.Unlink(p), unix.ENOENT)
	case OpRmdir:
		return ignore(unix.Rmdir(p), unix.ENOENT)
	case OpRename:
		dst := fs.bpath(r.P2)
		err := fs.renameBacking(p, dst, r.Flags, r.Seq)
		if errnoOf(err) == unix.ENOENT && r.Flags&renameExchange == 0 {
			// Already renamed before a crash.
			if _, err2 := os.Lstat(dst); err2 == nil {
				return nil
			}
		}
		if err != nil {
			return fmt.Errorf("to %q: %w", r.P2, err)
		}
		return nil
	case OpChmod:
		return ignore(unix.Fchmodat(unix.AT_FDCWD, p, r.Mode&07777, 0), unix.ENOENT)
	case OpChown:
		err := unix.Fchownat(unix.AT_FDCWD, p, r.Uid, r.Gid, unix.AT_SYMLINK_NOFOLLOW)
		if errnoOf(err) == unix.EPERM {
			fs.log.Printf("flush: chown not permitted, skipped: %s", logName(r.P))
			return nil
		}
		return ignore(err, unix.ENOENT)
	case OpUtimes:
		return ignore(utimes(p, r), unix.ENOENT)
	case OpSetxattr:
		err := unix.Lsetxattr(p, r.Name, r.Val, 0)
		if e := errnoOf(err); e == unix.ENOTSUP || e == unix.EPERM {
			fs.log.Printf("flush: setxattr %s: %v, skipped: %s", r.Name, err, logName(r.P))
			return nil
		}
		return ignore(err, unix.ENOENT)
	case OpRmxattr:
		return ignore(unix.Lremovexattr(p, r.Name), unix.ENOENT, unix.ENODATA, unix.ENOTSUP)
	default:
		fs.log.Printf("flush: unknown op %q skipped", r.Op)
	}
	return nil
}

// renameBacking renames in the backing directory. Many file systems
// (NFS, sshfs, other FUSE file systems) reject renameat2 flags with
// EINVAL; the cache has already checked the conditions, so
// RENAME_NOREPLACE becomes a plain rename and RENAME_EXCHANGE three
// renames through a temporary name.
func (fs *FS) renameBacking(src, dst string, flags uint32, seq uint64) error {
	if flags == 0 {
		return unix.Rename(src, dst)
	}
	if !fs.noRename2.Load() {
		err := unix.Renameat2(unix.AT_FDCWD, src, unix.AT_FDCWD, dst, uint(flags))
		switch errnoOf(err) {
		case unix.EINVAL, unix.ENOSYS, unix.ENOTSUP:
			// Remembered: asking again costs a round trip.
			fs.noRename2.Store(true)
		default:
			return err
		}
	}
	if flags&renameExchange == 0 {
		return unix.Rename(src, dst)
	}
	tmp := fmt.Sprintf("%s.cachefs-exchange-%d", dst, seq)
	if err := unix.Rename(dst, tmp); err != nil {
		return err
	}
	if err := unix.Rename(src, dst); err != nil {
		unix.Rename(tmp, dst)
		return err
	}
	return unix.Rename(tmp, src)
}

func (fs *FS) applyOwner(p string, r *Record) {
	if r.Uid == 0 && r.Gid == 0 && !fs.isRoot {
		return
	}
	// A new entry already belongs to us.
	if int(r.Uid) == fs.euid && int(r.Gid) == fs.egid {
		return
	}
	if err := unix.Lchown(p, r.Uid, r.Gid); err != nil && fs.isRoot {
		fs.log.Printf("flush: chown: %v: %s", err, logName(r.P))
	}
}

func utimes(p string, r *Record) error {
	ts := []unix.Timespec{unix.NsecToTimespec(r.Atime), unix.NsecToTimespec(r.Mtime)}
	if r.AOmit {
		ts[0] = unix.Timespec{Nsec: unix.UTIME_OMIT}
	}
	if r.MOmit {
		ts[1] = unix.Timespec{Nsec: unix.UTIME_OMIT}
	}
	return unix.UtimesNanoAt(unix.AT_FDCWD, p, ts, unix.AT_SYMLINK_NOFOLLOW)
}

// uploadLost is called when the cached data of data record r cannot be
// found by its inode and generation. Mostly the file was deleted or
// replaced since, and there is nothing to upload: nil. But if the file is
// still in the cache (the inode numbers of the cache changed as it was
// copied to another file system, or the "<ino>.d" link was lost or cannot
// be opened), dropping the record would lose the change without a trace:
// then it returns an error, so the record is kept.
func (fs *FS) uploadLost(r *Record) error {
	// The journal and the names in the cache agree under nsMu.
	fs.nsMu.Lock()
	defer fs.nsMu.Unlock()
	for _, p := range fs.j.NamesNow(r) {
		var s unix.Stat_t
		bt, err := lstatx(fs.cpath(p), &s)
		if e := errnoOf(err); e == unix.ENOENT || e == unix.ENOTDIR {
			continue
		} else if err != nil {
			return fmt.Errorf("%q: %v; %w", p, err, errHeld)
		}
		if s.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		if s.Ino != r.Ino {
			// A file with a meta file of its own is another one,
			// put there by a change whose record was lost in a
			// crash - unless the meta file of the one we look for
			// is still there: deleting it removes that.
			_, other := fs.headerNow(s.Ino, bt)
			h, err := fs.readHeader(r.Ino)
			if other && (err != nil || h.gen != r.Gen) {
				fs.log.Printf("flush: data: another file is there now, skipped: %s", logName(p))
				continue
			}
		}
		return fmt.Errorf("%q is in the cache (inode %d), but not the data of inode %d, generation %x; %w", p, s.Ino, r.Ino, r.Gen, errHeld)
	}
	fs.skippedUploads.Add(1)
	return nil
}

// testHookUpload, if set (tests), runs when an upload has written the
// blocks but not finished.
var testHookUpload func(st *fileState)

// upload writes the dirty blocks and the size of a file to the backing
// file at r.P, where the file is at this point of the journal.
func (fs *FS) upload(r *Record) error {
	st := fs.stateByIno(r.Ino, r.Gen)
	if st == nil {
		return fs.uploadLost(r)
	}
	defer fs.putState(st)
	st.mu.Lock()
	gone := st.gonePend
	st.mu.Unlock()
	if gone {
		// Last name removed while still open: the unlink follows in
		// the journal, so the data would only be thrown away there.
		fs.skippedUploads.Add(1)
		return nil
	}
	bs := fs.bs

	st.mu.Lock()
	st.queued = false
	// Until the upload is done, the backing file is neither the old
	// nor the new version: validate must not compare against it.
	st.uploading++
	defer func() {
		st.mu.Lock()
		st.uploading--
		st.mu.Unlock()
	}()
	size := st.sizeLocked()
	bsize := st.backingSize
	st.cutTo = size
	type dblock struct {
		b   int64
		ver uint64
	}
	var dirty []dblock
	for b := int64(0); b*bs < size; b++ {
		if st.bits(b) == bDirty {
			dirty = append(dirty, dblock{b, st.blockVer[b]})
		}
	}
	st.mu.Unlock()

	bfd, err := unix.Open(fs.bpath(r.P), unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		if errnoOf(err) == unix.ENOENT {
			if !fs.backingHere() {
				// It went away just now.
				return fmt.Errorf("backing is gone; %w", errHeld)
			}
			fs.log.Printf("flush: data: backing file missing, skipped: %s", logName(r.P))
			return nil
		}
		return err
	}
	defer unix.Close(bfd)
	// Make sure we write into the file we cached. On network file
	// systems the fstat after open is normally answered from cache.
	var ost unix.Stat_t
	if unix.Fstat(bfd, &ost) == nil {
		st.mu.Lock()
		h := st.metaHdr
		st.mu.Unlock()
		fs.checkBackingIno(&h, &ost, r.P)
	}
	// Given up halfway (unmount, or an error), the backing file is as we
	// left it. The snapshot must say so: a moved cache holds changes of
	// files that someone else has changed (hold.go).
	halfway := false
	defer func() {
		var b unix.Stat_t
		if halfway && unix.Fstat(bfd, &b) == nil {
			st.mu.Lock()
			fs.adopt(st.ino, &st.metaHdr)
			fs.setSnap(&st.metaHdr, &b)
			st.metaDirty = true
			st.mu.Unlock()
		}
	}()
	// Bytes beyond bsize were cut off locally at some point, so the
	// backing file must lose them before it grows again. The backing
	// size is not asked for: network file systems may report it stale.
	if bsize < size {
		halfway = true
		if err := unix.Ftruncate(bfd, bsize); err != nil {
			return err
		}
	}
	// The file is not grown to its full size before the blocks are
	// written: growing first turns appends into overwrites, which
	// encrypting file systems with block MACs (encfs) serve with a
	// read-modify-write per block, very slow over a network. Blocks
	// are written in ascending order and the size is set afterwards.
	buf := make([]byte, bs)
	fs.upTotal.Store(int64(len(dirty)) * bs)
	fs.upDone.Store(0)
	defer fs.upTotal.Store(0)
	for _, d := range dirty {
		if fs.stopping() {
			return errStopping
		}
		off := d.b * bs
		n := bs
		if off+n > size {
			n = size - off
		}
		m, err := unix.Pread(st.fd, buf[:n], off)
		if err == nil && int64(m) == n {
			err = st.checkUpload(d.b, d.ver, buf[:n])
		}
		if err != nil {
			return err
		}
		// Written in small pieces so status shows progress (and stop
		// is noticed) even when the backing directory is very slow.
		for w := 0; w < m; {
			e := w + uploadChunk
			if e > m {
				e = m
			}
			halfway = true
			k, err := unix.Pwrite(bfd, buf[w:e], off+int64(w))
			if err != nil {
				return err
			}
			w += k
			fs.uploaded.Add(int64(k))
			fs.upDone.Add(int64(k))
			if w < m && fs.stopping() {
				return errStopping
			}
		}
	}
	if testHookUpload != nil {
		testHookUpload(st)
	}
	halfway = true
	if err := unix.Ftruncate(bfd, size); err != nil {
		return err
	}
	if fs.forceFlush.Load() > 0 {
		if err := unix.Fsync(bfd); err != nil {
			return err
		}
	}
	var cst unix.Stat_t
	unix.Fstat(st.fd, &cst)
	ts := []unix.Timespec{cst.Atim, cst.Mtim}
	futimens(bfd, ts)
	var bst unix.Stat_t
	bstErr := unix.Fstat(bfd, &bst)
	halfway = false

	st.mu.Lock()
	for _, d := range dirty {
		if st.bits(d.b) == bDirty && st.blockVer[d.b] == d.ver {
			st.setBits(d.b, bClean)
			delete(st.blockVer, d.b)
		}
	}
	// What was cut off meanwhile must not be fetched again.
	st.backingSize = min(size, st.cutTo)
	if bstErr == nil {
		fs.adopt(st.ino, &st.metaHdr)
		fs.setSnap(&st.metaHdr, &bst)
	}
	bino := st.bino
	st.metaDirty = true
	// Reopen the backing file for the next fetch: some network file
	// systems (sshfs with hard links) only revalidate their caches on
	// open.
	if st.bfd >= 0 && len(st.fetching) == 0 {
		unix.Close(st.bfd)
		st.bfd = -1
	}
	// Before the record leaves the journal: without it, nothing tells
	// after a crash that the meta file is out of date.
	err = st.persistLocked(false)
	st.mu.Unlock()
	if err != nil {
		return err
	}
	if bstErr == nil && bino != "" && bino != fs.binoKey(&bst) {
		// The backing file is not the one its names were indexed by.
		fs.reindex(st.ino, fmt.Sprintf("/proc/self/fd/%d", st.fd), &bst, fs.bpath(r.P))
	}
	return nil
}

// checkUpload compares the data of changed block b, just read, with its
// checksum. ver is what blockVer was before.
func (st *fileState) checkUpload(b int64, ver uint64, data []byte) error {
	crc := dataCRC(data)
	st.mu.Lock()
	w, n := st.word(b), int64(len(data))
	if wordState(w) != bDirty || st.blockVer[b] != ver || st.fs.blockLen(b, st.sizeLocked()) != n {
		st.mu.Unlock()
		return nil // changed since: another upload follows
	}
	sum := blockSum(crc, st.gen, b, n)
	if !hasSum(w) {
		st.setWord(b, w|sum)
		w = st.word(b)
	}
	if w&sumMask == sum {
		st.checked.add(b)
		delete(st.unsummed, b)
		st.mu.Unlock()
		return nil
	}
	known := st.bad[b]
	st.bad[b] = true
	st.mu.Unlock()
	st.badChange(b, known)
	return fmt.Errorf("the changed data at %d does not fit its checksum; %w", b*st.fs.bs, errHeld)
}

// SyncAll writes everything to the backing directory and waits until
// it is done (the "magic button"). A hold is an error.
func (fs *FS) SyncAll(timeout time.Duration) error {
	fs.forceFlush.Add(1)
	defer fs.forceFlush.Add(-1)
	if fs.cfg.Nearline {
		fs.extendAwake()
	}
	fs.checkpoint(false)
	fs.retryCheck()
	fs.wakeFlusher()
	deadline := time.Now().Add(timeout)
	for fs.j.PendingCount() > 0 {
		if h := fs.hold.Load(); h.decided() {
			return fmt.Errorf("%v; %s", h, howToRelease)
		}
		if a := fs.away.Load(); a != nil {
			return fmt.Errorf("nothing is written to backing: %s", a.why)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout, %d operations pending", fs.j.PendingCount())
		}
		if err := fs.j.PosError(posWait); err != nil {
			return fmt.Errorf("it cannot be written down which operations are done: %w", err)
		}
		fs.j.WaitChange(200 * time.Millisecond)
	}
	fd, err := unix.Open(fs.bpath(""), unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Syncfs(fd); err != nil {
		return err
	}
	fs.flushSnaps()
	fs.checkpoint(true)
	return fs.j.SyncDone()
}

// posWait is how long a sync waits for a journal.pos that cannot be written.
var posWait = 5 * time.Second
