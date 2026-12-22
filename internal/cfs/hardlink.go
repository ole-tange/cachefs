// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"hash/fnv"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"golang.org/x/sys/unix"
)

// The hard link index: cache/links/<dev>-<ino> is a hard link to the
// cache file of a backing file with several names, so that all names
// share one cache file. The names are found one at a time, over many
// mounts. Meanwhile backing can be restored or made anew, and its inode
// numbers given to other files. So an entry is only used after a check
// that it still stands for the backing file (isBackingOf).
//
// Nor need the names a cache file has got in earlier mounts still be one
// file in backing. The first one that is opened, listed in a changed
// directory or added in a mount decides which backing file the cache
// file stands for from then on; it is "adopted". The other names are
// compared with that when they are looked up, or listed in a changed
// directory, and get a cache file of their own if they are another file.

// binoKey is the name in cache/links of backing file b. A file system
// can have another device number at each mount. That of the backing
// directory is written as it was when the index was begun (IndexDev);
// another file system below it that now has this number swaps with it.
func (fs *FS) binoKey(b *unix.Stat_t) string {
	dev := b.Dev
	switch dev {
	case fs.backingDev:
		dev = fs.ident.IndexDev
	case fs.ident.IndexDev:
		dev = fs.backingDev
	}
	return fmt.Sprintf("%x-%x", dev, b.Ino)
}

func (fs *FS) indexPath(key string) string { return filepath.Join(fs.linksDir, key) }

// indexIno returns the cache inode that index entry key points to, or 0.
func (fs *FS) indexIno(key string) uint64 {
	var s unix.Stat_t
	if key == "" || unix.Lstat(fs.indexPath(key), &s) != nil {
		return 0
	}
	return s.Ino
}

// linkLock serializes the use of index entry key, from the check until
// the name that uses it, or the file that replaces it, is in place. It
// is taken after a directory lock or nsMu, before statesMu.
func (fs *FS) linkLock(key string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(key))
	return &fs.linkLocks[h.Sum32()%uint32(len(fs.linkLocks))]
}

// headerNow is metaFor that asks a loaded state first: a snapshot that
// was just taken may not be written to the meta file yet.
func (fs *FS) headerNow(ino uint64, bt btime) (metaHdr, bool) {
	fs.statesMu.Lock()
	st := fs.states[ino]
	fs.statesMu.Unlock()
	if st != nil {
		st.mu.Lock()
		h, ok := st.metaHdr, st.bt == bt && !st.removed
		st.mu.Unlock()
		if ok {
			return h, true
		}
	}
	return fs.metaFor(ino, bt)
}

// ownChanges reports whether we may have changed the backing file of
// cache file ino since its snapshot was taken: changes that are pending
// or being written, or a snapshot that is still to be taken.
func (fs *FS) ownChanges(ino uint64) bool {
	// In this order: a record leaves the journal after its snapshot was
	// noted in snapPend.
	if fs.j.HasIno(ino) {
		return true
	}
	fs.snapMu.Lock()
	_, own := fs.snapPend[ino]
	own = own || fs.snapBusy[ino] > 0
	fs.snapMu.Unlock()
	return own || fs.inoDirty(ino)
}

// isBackingOf reports whether the cache file with stat cst and birth
// time bt, found under index entry key, is the cache of the backing file
// with stat b at path bp.
//
// A wrong yes shows one file's data under another's name, and writes it
// there. A wrong no gives the names of one file a cache file each, which
// no longer see each other's changes. A snapshot from this mount decides
// by its inode number. One from an earlier mount that differs may still
// be of the same file: we changed it (that must never split it), or
// somebody made another link to it or changed its mode. Its birth time
// tells: an inode number given to a new file is born after the snapshot.
func (fs *FS) isBackingOf(cst *unix.Stat_t, bt btime, key string, b *unix.Stat_t, bp string) bool {
	bmtime := unix.TimespecToNsec(b.Mtim)
	// Size and mtime are also those of the cache file after our own
	// upload or utimes.
	likeCopy := b.Size == cst.Size && bmtime == unix.TimespecToNsec(cst.Mtim)
	var h metaHdr
	check := func() (same, sure bool) {
		var ok bool
		h, ok = fs.headerNow(cst.Ino, bt)
		switch {
		case ok && h.bino != key:
			return false, true // the entry was not removed (crash)
		case !ok || h.flags&fSnap == 0:
			return likeCopy, likeCopy
		case fs.otherBacking(&h):
			// The inode number was that of a file in another backing.
			return false, true
		case h.snapMount == fs.mountID:
			return h.snapIno == b.Ino, true
		}
		same = fs.snapMatches(&h, b, false)
		return same, same
	}
	if same, sure := check(); sure {
		return same
	}
	if h.flags&fSnap != 0 {
		var now unix.Stat_t
		born, err := lstatx(bp, &now)
		if err == nil && now.Ino == b.Ino && born != (btime{}) {
			if born.ns() > h.snapCtime {
				return false
			}
			likeSnap := b.Size == h.snapSize && bmtime == h.snapMtime
			// The ctime of a file never goes back: an older one is
			// from another file system with the same device number.
			if unix.TimespecToNsec(b.Ctim) >= h.snapCtime && (likeSnap || likeCopy) {
				return true
			}
		}
	}
	if fs.ownChanges(cst.Ino) {
		return true
	}
	// Our change may have been finished since the first look.
	same, _ := check()
	return same
}

// linkIndexed gives the cache file of backing file b the further name
// final, if there is one (indexed). An index entry that is for another
// file is dropped. Caller holds linkLock(key).
func (fs *FS) linkIndexed(key, final string, b *unix.Stat_t, bp string) (indexed bool, err error) {
	idx := fs.indexPath(key)
	var cst unix.Stat_t
	bt, err := lstatx(idx, &cst)
	if err != nil {
		return false, nil
	}
	if !fs.isBackingOf(&cst, bt, key, b, bp) {
		fs.dropIndex(key, &cst, bt)
		return false, nil
	}
	fs.pin(cst.Ino, bt, idx, b)
	if err := unix.Link(idx, final); err != nil {
		if err == unix.EEXIST {
			return true, err
		}
		return false, nil
	}
	// One name less to come.
	fs.updateMeta(cst.Ino, bt, func(h *metaHdr) {
		if h.unseen > 0 {
			h.unseen--
		}
	})
	return true, nil
}

// pin makes backing file b the one that cache file ino, found through
// index path idx, stands for in this mount.
func (fs *FS) pin(ino uint64, bt btime, idx string, b *unix.Stat_t) {
	h, ok := fs.headerNow(ino, bt)
	if !ok || h.flags&fSnap != 0 && h.snapMount == fs.mountID || fs.ownChanges(ino) {
		return
	}
	fs.adopt(ino, &h)
	if h.flags&fSnap == 0 || fs.snapMatches(&h, b, false) {
		fs.updateMeta(ino, bt, func(h *metaHdr) { fs.setSnap(h, b) })
	} else {
		st, err := fs.getState(ino, func() (int, error) {
			return unix.Open(idx, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		})
		if err != nil {
			return
		}
		st.invalidate(b)
		fs.putState(st)
	}
	fs.validMu.Lock()
	fs.validated[ino] = true
	fs.validMu.Unlock()
}

// adopt is called when cache file ino, with meta header h, is about to
// get a snapshot of the backing file it stands for in this mount. If it
// is from an earlier mount, its other names are not known to be the same
// file.
func (fs *FS) adopt(ino uint64, h *metaHdr) {
	if h.flags&fSnap != 0 && h.snapMount == fs.mountID {
		return
	}
	var st unix.Stat_t
	if h.bino == "" && (unix.Lstat(fs.linkPath(ino), &st) != nil || st.Nlink <= 2) {
		return // one name only
	}
	fs.validMu.Lock()
	fs.adopted[ino] = true
	fs.validMu.Unlock()
}

func (fs *FS) isAdopted(ino uint64) bool {
	fs.validMu.Lock()
	defer fs.validMu.Unlock()
	return fs.adopted[ino]
}

// manyNames reports whether the cache file with stat cst and meta header
// h has, or may get, several names.
func (fs *FS) manyNames(cst *unix.Stat_t, h *metaHdr) bool {
	names := cst.Nlink
	if fs.linkIno(cst.Ino) == cst.Ino {
		names--
	}
	return h.bino != "" || names > 1
}

// checkNames compares the files in directory rel that have several names
// with backing directory brel, which has changed and now holds bnames:
// a name may be another file there. It returns the names that got a new
// cache file. Caller holds the directory lock and has acquired brel.
func (fs *FS) checkNames(rel, brel string, bnames []string) (swapped []string) {
	var names []string
	var hdrs []metaHdr
	for _, name := range bnames {
		crel := joinPath(rel, name)
		var cst unix.Stat_t
		h, ok, err := fs.statMeta(fs.cpath(crel), &cst)
		if err != nil || !ok || cst.Mode&unix.S_IFMT != unix.S_IFREG || !fs.manyNames(&cst, &h) {
			continue
		}
		if p, ok := fs.j.ToBacking(crel); ok && p == joinPath(brel, name) {
			names = append(names, name)
			hdrs = append(hdrs, h)
		}
	}
	sts, errs := fs.lstatMany(brel, names)
	// Names that are unchanged go first, so that they keep the cache
	// file and its data.
	for _, unchanged := range []bool{true, false} {
		for i, name := range names {
			if errs[i] != nil || fs.snapMatches(&hdrs[i], &sts[i], false) != unchanged {
				continue
			}
			if fs.checkName(joinPath(rel, name), joinPath(brel, name), &sts[i]) {
				swapped = append(swapped, name)
			}
		}
	}
	return swapped
}

// recheckName compares name crel (in directory dirIno) of an adopted
// cache file with backing, and gives it another cache file if needed.
func (fs *FS) recheckName(dirIno uint64, crel string) {
	if fs.cfg.Offline || !fs.backingAwake() {
		return
	}
	l := fs.dirLock(dirIno)
	l.Lock()
	defer l.Unlock()
	brel, ok := fs.j.Acquire(crel)
	if !ok {
		return // made here
	}
	defer fs.j.Release(brel)
	var b unix.Stat_t
	if unix.Lstat(fs.bpath(brel), &b) == nil {
		fs.checkName(crel, brel, &b)
	}
}

// checkName compares the cache file at crel with b, the stat of its
// backing file brel. If nothing is known about the cache file in this
// mount, it stands for b from now on. If it stands for another backing
// file, crel gets a new cache file, and checkName returns true. Caller
// holds the directory lock and has acquired brel.
func (fs *FS) checkName(crel, brel string, b *unix.Stat_t) bool {
	cp := fs.cpath(crel)
	var cst unix.Stat_t
	bt, err := lstatx(cp, &cst)
	if err != nil || cst.Mode&unix.S_IFMT != unix.S_IFREG || b.Mode&unix.S_IFMT != unix.S_IFREG {
		return false
	}
	known := func(h *metaHdr) bool { return h.flags&fSnap != 0 && h.snapMount == fs.mountID }
	h, ok := fs.headerNow(cst.Ino, bt)
	if !ok || known(&h) && h.snapIno == b.Ino || fs.ownChanges(cst.Ino) {
		return false
	}
	// Our last change may have been finished since the first look.
	h, ok = fs.headerNow(cst.Ino, bt)
	if !ok {
		return false
	}
	if !known(&h) {
		st, err := fs.getState(cst.Ino, func() (int, error) {
			return unix.Open(cp, unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		})
		if err != nil {
			return false
		}
		defer fs.putState(st)
		fs.validMu.Lock()
		fs.validated[st.ino] = true
		fs.validMu.Unlock()
		fs.compare(st, b, crel, brel)
		return false
	}
	if h.snapIno == b.Ino || fs.snapMatches(&h, b, false) {
		return false // the same, or numbered anew (checkBackingIno)
	}

	fs.nsMu.Lock()
	defer fs.nsMu.Unlock()
	if p, ok := fs.j.ToBacking(crel); !ok || p != brel || fs.ownChanges(cst.Ino) {
		return false
	}
	var old unix.Stat_t
	h, ok, err = fs.statMeta(cp, &old)
	if err != nil || old.Ino != cst.Ino {
		return false
	}
	// Made aside and renamed over the old name: it is never missing.
	dir := filepath.Dir(cp)
	times, terr := saveTimes(dir)
	tmp := filepath.Join(fs.tmpDir, strconv.FormatUint(fs.tmpSeq.Add(1), 36))
	if e := fs.makePlaceholder(fs.bpath(brel), tmp, b); e != 0 {
		fs.log.Printf("new cache file: %v: %s", e, logName(crel))
		return false
	}
	if err := unix.Rename(tmp, cp); err != nil {
		fs.log.Printf("new cache file: %v: %s", err, logName(crel))
		return false
	}
	if terr == nil {
		restoreTimes(dir, times)
	}
	fs.removed(&old, h, ok)
	fs.log.Printf("no longer the same file as its other names in backing: %s", logName(crel))
	return true
}

// dropIndex removes index entry key, which points to the cache file with
// stat cst and birth time bt but is no longer about it. The backing file
// it was about is gone, so no more names are to come. Caller holds
// linkLock(key).
func (fs *FS) dropIndex(key string, cst *unix.Stat_t, bt btime) {
	fs.log.Printf("hard link index %s: the inode is now another file in backing", key)
	os.Remove(fs.indexPath(key))
	h, ok := fs.headerNow(cst.Ino, bt)
	names := int(cst.Nlink) - 1
	if fs.linkIno(cst.Ino) == cst.Ino {
		names--
	}
	if ok && h.bino != key && fs.indexIno(h.bino) == cst.Ino {
		names--
	}
	if names <= 0 {
		// Only the index kept it (a crash while it was removed).
		fs.entryGone(cst.Ino)
		return
	}
	if ok && h.bino == key {
		fs.updateMeta(cst.Ino, bt, func(h *metaHdr) {
			h.bino = ""
			h.unseen = 0
		})
	}
}

// reindex is called when cache file ino has turned out to stand for
// backing file b (at path bp): it moves the index entry there, so names
// of b found later share the cache file and those of the old file do
// not, and counts the names to come anew. src is a path of the cache
// file (or a link to it in /proc/self/fd).
func (fs *FS) reindex(ino uint64, src string, b *unix.Stat_t, bp string) {
	// No name comes or goes meanwhile.
	fs.nsMu.Lock()
	defer fs.nsMu.Unlock()
	var cst unix.Stat_t
	bt, err := statxAt(unix.AT_FDCWD, src, 0, &cst)
	if err != nil || cst.Ino != ino {
		return
	}
	h, ok := fs.headerNow(ino, bt)
	if !ok {
		return
	}
	names := int(cst.Nlink)
	if fs.linkIno(ino) == ino {
		names--
	}
	if fs.indexIno(h.bino) == ino {
		names--
	}
	if names < 1 {
		return
	}
	key := ""
	if b.Nlink > 1 {
		key = fs.binoKey(b)
	}
	if key != h.bino && key != "" && !fs.addIndex(key, src, ino, b, bp) {
		key = "" // the names have a cache file already
	}
	unseen := h.unseen
	if !fs.j.HasIno(ino) {
		unseen = uint32(max(0, int(b.Nlink)-names))
	} else if key != h.bino {
		// With links and removals pending, the names in backing and
		// here cannot be compared.
		unseen = 0
	}
	if key == h.bino && unseen == h.unseen {
		return
	}
	old := h.bino
	fs.updateMeta(ino, bt, func(h *metaHdr) {
		h.bino = key
		h.unseen = unseen
	})
	if old != "" && old != key {
		l := fs.linkLock(old)
		l.Lock()
		if fs.indexIno(old) == ino {
			os.Remove(fs.indexPath(old))
		}
		l.Unlock()
	}
}

// addIndex makes index entry key for cache file ino at src. It returns
// false if another cache file is the right one for it.
func (fs *FS) addIndex(key, src string, ino uint64, b *unix.Stat_t, bp string) bool {
	l := fs.linkLock(key)
	l.Lock()
	defer l.Unlock()
	idx := fs.indexPath(key)
	var cst unix.Stat_t
	if bt, err := lstatx(idx, &cst); err == nil {
		if cst.Ino == ino {
			return true
		}
		if fs.isBackingOf(&cst, bt, key, b, bp) {
			return false
		}
		fs.dropIndex(key, &cst, bt)
	}
	return unix.Linkat(unix.AT_FDCWD, src, unix.AT_FDCWD, idx, unix.AT_SYMLINK_FOLLOW) == nil
}
