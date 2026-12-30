// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A directory in cache/data is "listed" when all its entries exist in
// the cache. Then the cache is authoritative for it: a missing name
// means ENOENT. An unlisted directory only holds the entries that have
// been looked up; other names are looked up in the backing directory.
//
// Changing a directory needs it listed. But after a move of the cache
// (rekey.go) no directory is listed any more, also those with pending
// changes: there the names that the journal has changed are left to the
// cache (Journal.ChangedNames).
//
// Every entry in cache/data that came from the backing directory is a
// "placeholder" with the right type, size, mode, owner and times.
// Regular files are sparse; their data is fetched block by block.

func (fs *FS) isListed(rel string) bool {
	var st unix.Stat_t
	h, ok, _ := fs.statMeta(fs.cpath(rel), &st)
	return ok && h.flags&fListed != 0
}

func (fs *FS) hasMeta(rel string) bool {
	var st unix.Stat_t
	_, ok, _ := fs.statMeta(fs.cpath(rel), &st)
	return ok
}

func (fs *FS) setListed(rel string) error {
	return fs.updateMetaPath(fs.cpath(rel), func(h *metaHdr) { h.flags |= fListed })
}

// defaultBlocks is st_blocks for a file of this size without holes.
func defaultBlocks(size int64) int64 {
	return (size + 4095) / 4096 * 8
}

// ensureListed makes sure all entries of directory rel (inode ino) are
// in the cache. Namespace changes inside a directory require this, so
// the backing directory never needs to be consulted for a directory
// that has pending changes.
func (fs *FS) ensureListed(ino uint64, rel string) syscall.Errno {
	return fs.ensureListedCtx(context.Background(), ino, rel)
}

// listJob is a listing of one backing directory. It runs on its own:
// a caller that is interrupted (Ctrl-C) returns EINTR, and the listing
// goes on for the next one.
type listJob struct {
	rel         string
	since       time.Time
	done        chan struct{}
	err         syscall.Errno
	seen, total atomic.Int64
}

// ensureListedCtx is ensureListed that gives up with EINTR when ctx
// is canceled (the kernel sends an interrupt when the caller gets a
// signal).
func (fs *FS) ensureListedCtx(ctx context.Context, ino uint64, rel string) syscall.Errno {
	if fs.isListed(rel) {
		return 0
	}
	fs.listMu.Lock()
	j := fs.listJobs[ino]
	if j == nil {
		j = &listJob{rel: rel, since: time.Now(), done: make(chan struct{})}
		fs.listJobs[ino] = j
		go func() {
			j.err = fs.listDir(j, ino, rel)
			fs.listMu.Lock()
			delete(fs.listJobs, ino)
			fs.listMu.Unlock()
			close(j.done)
		}()
	}
	fs.listMu.Unlock()
	select {
	case <-j.done:
		return j.err
	case <-ctx.Done():
		return syscall.EINTR
	}
}

// waitListing waits for a listing of directory ino that is running.
func (fs *FS) waitListing(ctx context.Context, ino uint64) syscall.Errno {
	fs.listMu.Lock()
	j := fs.listJobs[ino]
	fs.listMu.Unlock()
	if j == nil {
		return 0
	}
	select {
	case <-j.done:
		return 0
	case <-ctx.Done():
		return syscall.EINTR
	}
}

// listings describes the listings running now, for the status file.
func (fs *FS) listings() []string {
	fs.listMu.Lock()
	defer fs.listMu.Unlock()
	var out []string
	for _, j := range fs.listJobs {
		out = append(out, fmt.Sprintf("%q %d/%d %.0fs", j.rel, j.seen.Load(), j.total.Load(), time.Since(j.since).Seconds()))
	}
	sort.Strings(out)
	return out
}

// listBatch is how many backing entries are stat'ed before their
// placeholders are made. The directory lock is only held for the
// latter, so lookups in the directory are not held up by a listing.
const listBatch = 64

func (fs *FS) listDir(j *listJob, ino uint64, rel string) syscall.Errno {
	if fs.isListed(rel) {
		return 0
	}
	brel, ok := fs.j.Acquire(rel)
	if ok {
		defer fs.j.Release(brel)
	}
	l := fs.dirLock(ino)
	if !ok {
		// Created locally; nothing to fetch.
		l.Lock()
		defer l.Unlock()
		return errnoOf(fs.setListed(rel))
	}
	fs.touchBacking("list directory", rel)
	times, terr := saveTimes(fs.cpath(rel))
	d, err := os.Open(fs.bpath(brel))
	if err != nil {
		if os.IsNotExist(err) {
			// Gone from backing (should not happen as we are the
			// only user): treat as empty.
			l.Lock()
			defer l.Unlock()
			return errnoOf(fs.setListed(rel))
		}
		return fs.backingErrno(err)
	}
	defer d.Close()
	missing := func(name string) bool {
		var st unix.Stat_t
		return unix.Lstat(fs.cpath(joinPath(rel, name)), &st) != nil
	}
	changed := fs.j.ChangedNames(rel)
	// Names here already: from lookups, maybe in an earlier mount, or
	// what a move of the cache left. Those that backing does not have are
	// for mergeDir.
	had := map[string]bool{}
	if ents, err := os.ReadDir(fs.cpath(rel)); err == nil {
		for _, e := range ents {
			if !changed[e.Name()] {
				had[e.Name()] = true
			}
		}
	}
	for {
		names, err := d.Readdirnames(4096)
		j.total.Add(int64(len(names)))
		var todo []string
		for _, name := range names {
			delete(had, name)
			if rel == "" && name == fs.cfg.CtlName || changed[name] {
				j.seen.Add(1)
				continue
			}
			if !missing(name) {
				j.seen.Add(1)
				continue
			}
			todo = append(todo, name)
		}
		for len(todo) > 0 {
			if fs.stopping() {
				return syscall.EINTR
			}
			batch := todo[:min(listBatch, len(todo))]
			todo = todo[len(batch):]
			// The backing stats are the slow part over a network:
			// ask for many at once, without holding the lock.
			sts, errs := fs.lstatMany(brel, batch)
			l.Lock()
			for i, name := range batch {
				j.seen.Add(1)
				if errs[i] != nil {
					if e := fs.backingErrno(errs[i]); e != syscall.ENOENT {
						l.Unlock()
						return e
					}
					continue
				}
				if !missing(name) {
					continue // looked up in the meantime
				}
				if e := fs.placeholderStat(rel, brel, name, &sts[i]); e != 0 && e != syscall.ENOENT && e != syscall.EEXIST {
					l.Unlock()
					return e
				}
			}
			l.Unlock()
		}
		if err == io.EOF || len(names) == 0 {
			break
		}
		if err != nil {
			return errnoOf(err)
		}
	}
	l.Lock()
	defer l.Unlock()
	if terr == nil {
		restoreTimes(fs.cpath(rel), times)
	}
	var bst unix.Stat_t
	berr := unix.Lstat(fs.bpath(brel), &bst)
	err = fs.updateMetaPath(fs.cpath(rel), func(h *metaHdr) {
		h.flags |= fListed
		if len(had) > 0 {
			// Without a snapshot the next readdir merges.
			h.flags &^= fSnap
		} else if berr == nil {
			fs.setSnap(h, &bst)
		}
	})
	if err == nil && len(had) == 0 {
		fs.validMu.Lock()
		fs.validated[ino] = true
		fs.validMu.Unlock()
	}
	return errnoOf(err)
}

// lookupEntry makes sure the entry name in directory rel exists in the
// cache if it exists at all. Returns ENOENT if it does not.
func (fs *FS) lookupEntry(dirIno uint64, rel, name string) syscall.Errno {
	cp := fs.cpath(joinPath(rel, name))
	var st unix.Stat_t
	if err := unix.Lstat(cp, &st); err == nil {
		return 0
	} else if err != unix.ENOENT {
		return errnoOf(err)
	}
	if fs.isListed(rel) {
		// Look again: a listing may have made it and ended since.
		return errnoOf(unix.Lstat(cp, &st))
	}
	l := fs.dirLock(dirIno)
	l.Lock()
	defer l.Unlock()
	if err := unix.Lstat(cp, &st); err == nil {
		return 0
	}
	if fs.isListed(rel) {
		return syscall.ENOENT
	}
	brel, ok := fs.j.Acquire(rel)
	if ok {
		defer fs.j.Release(brel)
	}
	if !ok || fs.j.ChangedNames(rel)[name] {
		return syscall.ENOENT
	}
	fs.touchBacking("look up", joinPath(rel, name))
	times, terr := saveTimes(fs.cpath(rel))
	e := fs.placeholder(rel, brel, name)
	if terr == nil {
		restoreTimes(fs.cpath(rel), times)
	}
	return e
}

// placeholder creates cache entry rel/name from backing entry
// brel/name. Caller holds the directory lock and has acquired brel (Journal.Acquire).
func (fs *FS) placeholder(rel, brel, name string) syscall.Errno {
	var st unix.Stat_t
	if err := unix.Lstat(fs.bpath(joinPath(brel, name)), &st); err != nil {
		return fs.backingErrno(err)
	}
	return fs.placeholderStat(rel, brel, name, &st)
}

// placeholderStat is placeholder with the backing entry's stat known.
//
// The entry is made in cache/tmp and renamed into place only when it
// is complete (size, owner, mode, xattrs, meta file, times): lookups
// do not take the directory lock when the entry already exists, so an
// entry made in place could be seen, opened and read half made – empty
// before its size is set, or "changed in backing" before its meta file
// and times are written, which dropped its cached data.
func (fs *FS) placeholderStat(rel, brel, name string, bst *unix.Stat_t) syscall.Errno {
	return fs.makePlaceholder(fs.bpath(joinPath(brel, name)), fs.cpath(joinPath(rel, name)), bst)
}

// makePlaceholder makes the placeholder of backing file bp with stat
// bst at final, where nothing is yet.
func (fs *FS) makePlaceholder(bp, final string, bst *unix.Stat_t) syscall.Errno {
	if typ := bst.Mode & unix.S_IFMT; typ == unix.S_IFREG && bst.Nlink > 1 {
		// Another name of an already cached file: a hard link is made
		// in one step. Otherwise the lock is kept until the new file
		// is complete, as other names link to it.
		key := fs.binoKey(bst)
		l := fs.linkLock(key)
		l.Lock()
		defer l.Unlock()
		if indexed, err := fs.linkIndexed(key, final, bst, bp); indexed {
			return errnoOf(err)
		}
	}
	cp := filepath.Join(fs.tmpDir, strconv.FormatUint(fs.tmpSeq.Add(1), 36))
	made := false
	defer func() {
		if !made {
			var st unix.Stat_t
			if unix.Lstat(cp, &st) == nil {
				fs.dropMeta(st.Ino)
				os.RemoveAll(cp)
			}
		}
	}()
	st := *bst
	mode := st.Mode & 07777
	typ := st.Mode & unix.S_IFMT
	override := false
	var bino string
	var blocks int64 = -1
	switch typ {
	case unix.S_IFDIR:
		if err := unix.Mkdir(cp, 0700); err != nil {
			return errnoOf(err)
		}
	case unix.S_IFREG:
		var e syscall.Errno
		if bino, e = fs.placeholderFile(cp, &st); e != 0 {
			return e
		}
		if st.Blocks != defaultBlocks(st.Size) {
			blocks = st.Blocks
		}
	case unix.S_IFLNK:
		target, err := os.Readlink(bp)
		if err != nil {
			return errnoOf(err)
		}
		if err := unix.Symlink(target, cp); err != nil {
			return errnoOf(err)
		}
	default: // fifo, socket, char/block device
		err := unix.Mknod(cp, typ|0600, int(st.Rdev))
		if err == unix.EPERM {
			// Not root: an empty regular file stands in, the real
			// type and rdev live in the stat override xattr.
			f, err2 := os.OpenFile(cp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err2 != nil {
				return errnoOf(err2)
			}
			f.Close()
			override = true
		} else if err != nil {
			return errnoOf(err)
		}
	}
	if !fs.cfg.NoCopyXattrs && typ != unix.S_IFLNK {
		fs.copyXattrs(bp, cp)
	}
	if typ != unix.S_IFLNK {
		if fs.isRoot {
			if err := unix.Lchown(cp, int(st.Uid), int(st.Gid)); err != nil {
				override = true
			}
			unix.Chmod(cp, mode)
		} else {
			// Not root: we must always be able to read and write the
			// cache copy ourselves. The real mode and owner are kept
			// in the override xattr.
			need := uint32(0600)
			if typ == unix.S_IFDIR {
				need = 0700
			}
			if int(st.Uid) != os.Geteuid() || int(st.Gid) != os.Getegid() || mode&need != need {
				override = true
			}
			if typ == unix.S_IFDIR {
				unix.Chmod(cp, mode|0700)
			} else {
				unix.Chmod(cp, mode|0600)
			}
		}
	} else if fs.isRoot {
		unix.Lchown(cp, int(st.Uid), int(st.Gid))
	}
	// Regular files always get a meta file: it records what the backing
	// file looked like, to detect changes after a remount.
	if override || bino != "" || blocks >= 0 || typ == unix.S_IFREG {
		err := fs.updateMetaPath(cp, func(h *metaHdr) {
			if typ == unix.S_IFREG {
				fs.setSnap(h, &st)
			}
			if override {
				h.flags |= fOverride
				h.ovMode, h.ovUid, h.ovGid, h.ovRdev = st.Mode, st.Uid, st.Gid, st.Rdev
			}
			if blocks >= 0 {
				h.flags |= fBlocks
				h.stBlocks = blocks
			}
			h.bino = bino
			if bino != "" {
				h.unseen = uint32(st.Nlink - 1)
			}
		})
		if err != nil {
			fs.dropBino(bino, cp)
			return errnoOf(err)
		}
	}
	ts := []unix.Timespec{st.Atim, st.Mtim}
	unix.UtimesNanoAt(unix.AT_FDCWD, cp, ts, unix.AT_SYMLINK_NOFOLLOW)
	if err := unix.Renameat2(unix.AT_FDCWD, cp, unix.AT_FDCWD, final, unix.RENAME_NOREPLACE); err != nil {
		fs.dropBino(bino, cp)
		return errnoOf(err)
	}
	made = true
	if typ == unix.S_IFDIR {
		// Moving a directory to another parent may touch its times.
		unix.UtimesNanoAt(unix.AT_FDCWD, final, ts, unix.AT_SYMLINK_NOFOLLOW)
	}
	return 0
}

// dropBino removes the hard link index entry bino if it is the file
// at cp (a placeholder that is given up).
func (fs *FS) dropBino(bino, cp string) {
	if bino == "" {
		return
	}
	var a, b unix.Stat_t
	lp := fs.indexPath(bino)
	if unix.Lstat(cp, &a) == nil && unix.Lstat(lp, &b) == nil && a.Ino == b.Ino {
		unix.Unlink(lp)
	}
}

// placeholderFile creates a sparse file of the right size. For files
// with several names in backing, all names share one cache file via
// the index in cache/links (placeholderStat links further names).
func (fs *FS) placeholderFile(cp string, st *unix.Stat_t) (bino string, errno syscall.Errno) {
	if st.Nlink > 1 {
		bino = fs.binoKey(st)
	}
	f, err := os.OpenFile(cp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", errnoOf(err)
	}
	defer f.Close()
	if err := f.Truncate(st.Size); err != nil {
		os.Remove(cp)
		return "", errnoOf(err)
	}
	if bino != "" {
		if err := unix.Link(cp, fs.indexPath(bino)); err != nil {
			bino = ""
		}
	}
	return bino, 0
}

func (fs *FS) copyXattrs(from, to string) {
	sz, err := unix.Llistxattr(from, nil)
	if err != nil || sz == 0 {
		return
	}
	buf := make([]byte, sz)
	sz, err = unix.Llistxattr(from, buf)
	if err != nil {
		return
	}
	for _, name := range strings.Split(string(buf[:sz]), "\x00") {
		if name == "" || isInternalXattr(name) {
			continue
		}
		vs, err := unix.Lgetxattr(from, name, nil)
		if err != nil {
			continue
		}
		v := make([]byte, vs)
		vs, err = unix.Lgetxattr(from, name, v)
		if err != nil {
			continue
		}
		unix.Lsetxattr(to, name, v[:vs], 0)
	}
}

// fixStat adjusts a stat of a cache entry so it describes the real
// file: override xattr, hidden links, and the backing block count.
func (fs *FS) fixStat(st *unix.Stat_t, bt btime) {
	typ := st.Mode & unix.S_IFMT
	if typ == unix.S_IFLNK {
		return
	}
	h, ok := fs.metaFor(st.Ino, bt)
	if ok && h.flags&fOverride != 0 {
		st.Mode = h.ovMode
		st.Uid = h.ovUid
		st.Gid = h.ovGid
		st.Rdev = h.ovRdev
	}
	if typ != unix.S_IFREG {
		return
	}
	if ok {
		setInt(&st.Nlink, uint32(st.Nlink)+h.unseen)
	}
	if st.Nlink > 1 {
		if fs.linkIno(st.Ino) == st.Ino {
			st.Nlink--
		}
		if ok && fs.indexIno(h.bino) == st.Ino {
			st.Nlink--
		}
	}
	if ok && h.flags&fBlocks != 0 {
		st.Blocks = h.stBlocks
	} else {
		st.Blocks = defaultBlocks(st.Size)
	}
}

type savedTimes [2]unix.Timespec

func saveTimes(p string) (savedTimes, error) {
	var st unix.Stat_t
	if err := unix.Lstat(p, &st); err != nil {
		return savedTimes{}, err
	}
	return savedTimes{st.Atim, st.Mtim}, nil
}

func restoreTimes(p string, t savedTimes) {
	unix.UtimesNanoAt(unix.AT_FDCWD, p, t[:], unix.AT_SYMLINK_NOFOLLOW)
}

// lstatMany stats brel/name for all names in the backing directory,
// with up to 32 calls in flight.
func (fs *FS) lstatMany(brel string, names []string) ([]unix.Stat_t, []error) {
	sts := make([]unix.Stat_t, len(names))
	errs := make([]error, len(names))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 32)
	for i, name := range names {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, name string) {
			defer wg.Done()
			defer func() { <-sem }()
			errs[i] = unix.Lstat(fs.bpath(joinPath(brel, name)), &sts[i])
		}(i, name)
	}
	wg.Wait()
	return sts, errs
}
