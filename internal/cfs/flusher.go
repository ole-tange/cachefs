package cfs

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// The flusher replays the journal against the backing directory, in
// order, each record once it is older than FlushDelay (or at once while
// a sync is requested).

func (fs *FS) flushLoop() {
	defer fs.wg.Done()
	backoff := time.Second
	for {
		select {
		case <-fs.stop:
			return
		default:
		}
		r := fs.j.Head()
		if r == nil {
			fs.j.WaitChange(time.Second)
			continue
		}
		urgent := fs.forceFlush.Load() > 0 || r.Seq <= fs.flushUntil.Load()
		if !urgent && fs.paused.Load() {
			fs.j.WaitChange(time.Minute)
			continue
		}
		if !urgent {
			age := time.Since(time.Unix(0, r.Time))
			if age < fs.cfg.FlushDelay {
				fs.j.WaitChange(fs.cfg.FlushDelay - age)
				continue
			}
		}
		if err := fs.apply(r); err != nil {
			msg := fmt.Sprintf("%s %q: %v", r.Op, r.P, err)
			fs.log.Printf("flush: %s (retrying in %v)", msg, backoff)
			fs.setFlushErr(msg)
			select {
			case <-fs.stop:
				return
			case <-time.After(backoff):
			}
			if backoff < time.Minute {
				backoff *= 2
			}
			continue
		}
		backoff = time.Second
		fs.setFlushErr("")
		if err := fs.j.Pop(r); err != nil {
			fs.log.Printf("journal pop: %v", err)
		}
	}
}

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
	if r.Op == OpData {
		return fs.upload(r)
	}
	fs.bLock.Lock()
	defer fs.bLock.Unlock()
	p := fs.bpath(r.P)
	switch r.Op {
	case OpMkdir:
		if err := ignore(unix.Mkdir(p, r.Mode&07777), unix.EEXIST); err != nil {
			return err
		}
		unix.Chmod(p, r.Mode&07777)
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
				fs.log.Printf("flush: mknod %q not permitted, skipped", r.P)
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
		err := unix.Renameat2(unix.AT_FDCWD, p, unix.AT_FDCWD, fs.bpath(r.P2), uint(r.Flags))
		if errnoOf(err) == unix.ENOENT {
			// Already renamed before a crash.
			if _, err2 := os.Lstat(fs.bpath(r.P2)); err2 == nil {
				return nil
			}
		}
		return err
	case OpChmod:
		return ignore(unix.Fchmodat(unix.AT_FDCWD, p, r.Mode&07777, 0), unix.ENOENT)
	case OpChown:
		err := unix.Fchownat(unix.AT_FDCWD, p, r.Uid, r.Gid, unix.AT_SYMLINK_NOFOLLOW)
		if errnoOf(err) == unix.EPERM {
			fs.log.Printf("flush: chown %q not permitted, skipped", r.P)
			return nil
		}
		return ignore(err, unix.ENOENT)
	case OpUtimes:
		return ignore(utimes(p, r), unix.ENOENT)
	case OpSetxattr:
		err := unix.Lsetxattr(p, r.Name, r.Val, 0)
		if e := errnoOf(err); e == unix.ENOTSUP || e == unix.EPERM {
			fs.log.Printf("flush: setxattr %s on %q: %v, skipped", r.Name, r.P, err)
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

func (fs *FS) applyOwner(p string, r *Record) {
	if r.Uid == 0 && r.Gid == 0 && !fs.isRoot {
		return
	}
	if err := unix.Lchown(p, r.Uid, r.Gid); err != nil && fs.isRoot {
		fs.log.Printf("flush: chown %q: %v", r.P, err)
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

// upload writes the dirty blocks and the size of a file to the backing
// file at r.P, where the file is at this point of the journal.
func (fs *FS) upload(r *Record) error {
	st := fs.stateByIno(r.Ino, r.Gen)
	if st == nil {
		return nil // deleted since
	}
	defer fs.putState(st)
	bs := fs.bs

	st.mu.Lock()
	st.queued = false
	size := st.sizeLocked()
	bsize := st.backingSize
	tgen := st.truncGen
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
			fs.log.Printf("flush: data for %q: backing file missing, skipped", r.P)
			return nil
		}
		return err
	}
	defer unix.Close(bfd)
	// Bytes beyond bsize were cut off locally at some point, so the
	// backing file must lose them before it grows again. The backing
	// size is not asked for: network file systems may report it stale.
	if bsize < size {
		if err := unix.Ftruncate(bfd, bsize); err != nil {
			return err
		}
	}
	if err := unix.Ftruncate(bfd, size); err != nil {
		return err
	}
	buf := make([]byte, bs)
	for _, d := range dirty {
		off := d.b * bs
		n := bs
		if off+n > size {
			n = size - off
		}
		m, err := unix.Pread(st.fd, buf[:n], off)
		if err != nil {
			return err
		}
		if _, err := unix.Pwrite(bfd, buf[:m], off); err != nil {
			return err
		}
		fs.uploaded.Add(int64(m))
	}
	if fs.forceFlush.Load() > 0 {
		if err := unix.Fsync(bfd); err != nil {
			return err
		}
	}
	var cst unix.Stat_t
	unix.Fstat(st.fd, &cst)
	ts := []unix.Timespec{cst.Atim, cst.Mtim}
	unix.UtimesNanoAt(unix.AT_FDCWD, fs.bpath(r.P), ts, unix.AT_SYMLINK_NOFOLLOW)

	st.mu.Lock()
	for _, d := range dirty {
		if st.bits(d.b) == bDirty && st.blockVer[d.b] == d.ver {
			st.setBits(d.b, bClean)
			delete(st.blockVer, d.b)
		}
	}
	if st.truncGen == tgen {
		st.backingSize = size
	}
	st.metaDirty = true
	// Reopen the backing file for the next fetch: some network file
	// systems (sshfs with hard links) only revalidate their caches on
	// open.
	if st.bfd >= 0 && len(st.fetching) == 0 {
		unix.Close(st.bfd)
		st.bfd = -1
	}
	st.mu.Unlock()
	return nil
}

// SyncAll writes everything to the backing directory and waits until
// it is done (the "magic button").
func (fs *FS) SyncAll(timeout time.Duration) error {
	fs.forceFlush.Add(1)
	defer fs.forceFlush.Add(-1)
	fs.checkpoint(false)
	fs.wakeFlusher()
	deadline := time.Now().Add(timeout)
	for fs.j.PendingCount() > 0 {
		if time.Now().After(deadline) {
			return fmt.Errorf("timeout, %d operations pending", fs.j.PendingCount())
		}
		fs.j.WaitChange(200 * time.Millisecond)
	}
	fd, err := unix.Open(fs.backing, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := unix.Syncfs(fd); err != nil {
		return err
	}
	fs.checkpoint(true)
	return nil
}
