// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// The cache finds everything by the inode numbers of cache/data, so it
// only works in the place where it was made. CACHE/identity tells that
// place (DESIGN.md, "Moved cache"): it holds its own inode number and
// birth time and those of data/ and meta/. In a copy of the cache, or a
// backup restored over it, they do not fit.
//
// Taking a cache for moved when it is not costs time, nothing else.
// Taking a moved cache for one that is not would show and upload the
// wrong data.
//
// The file also tells which backing directory was mounted last.

const identityVersion = 1

// fileID is the inode number and the birth time (unix ns, 0: unknown) of
// a file.
type fileID struct {
	Ino  uint64 `json:"ino"`
	Born int64  `json:"born"`
}

func (f fileID) String() string {
	if f.Born == 0 {
		return fmt.Sprintf("inode %d", f.Ino)
	}
	return fmt.Sprintf("inode %d born %s", f.Ino, fmtNs(f.Born))
}

type identity struct {
	Version int `json:"version"`
	// Session is random, and new at every mount. CACHE/clean repeats
	// it: a marker left by another session says nothing.
	Session string `json:"session"`
	// The place.
	Self fileID `json:"self"`
	Data fileID `json:"data"`
	Meta fileID `json:"meta"`
	// BackingID is random, and new when the backing directory is
	// another one than before. Snapshots carry it (metaHdr.snapBack).
	Backing   fileID `json:"backing"`
	BackingID uint64 `json:"backing_id"`
	// IndexDev is the device number of backing in the names in links/.
	IndexDev uint64 `json:"index_dev"`
}

// place is what a mount finds out before it changes the cache.
type place struct {
	id    *identity // CACHE/identity as it was, nil: none
	moved string    // why the cache must have been moved, "": it was not
	// clean: the last unmount was clean. Without an identity file it
	// only says that there is a marker of an older version.
	clean bool
	// whole: the last unmount was clean, and as far as we can tell the
	// cache was not mounted while it was copied: clean blocks can be
	// believed after a move.
	whole bool
	// otherBacking: backing is surely another directory than at the
	// last mount.
	otherBacking bool
}

// findPlace reads CACHE/identity and compares it with where the cache
// and backing are now. It fills in what the new identity file will say
// about backing, and changes nothing on disk.
func (fs *FS) findPlace() (p place, err error) {
	p.id = fs.readIdentity()
	if p.moved, err = fs.movedReason(p.id); err != nil {
		return p, err
	}
	if b, err := readSmall(fs.cleanPath()); err == nil {
		// Versions without an identity file left an empty marker.
		want := ""
		if p.id != nil {
			want = p.id.Session
		}
		if p.clean = strings.TrimSpace(string(b)) == want; !p.clean {
			fs.log.Printf("the clean marker is not from the last mount of this cache: not used")
		}
		late, _ := readSmall(fs.lateCleanPath())
		p.whole = p.clean && strings.TrimSpace(string(late)) == want
	}
	p.otherBacking, err = fs.identifyBacking(p.id)
	return p, err
}

func (fs *FS) identityPath() string { return filepath.Join(fs.cfg.CacheDir, "identity") }

// idOf returns the fileID of the file at path.
func idOf(path string) (fileID, error) {
	var st unix.Stat_t
	bt, err := lstatx(path, &st)
	return fileID{st.Ino, bt.ns()}, err
}

// readIdentity reads CACHE/identity. Without a file that we understand
// it returns nil.
func (fs *FS) readIdentity() *identity {
	b, err := readSmall(fs.identityPath())
	if os.IsNotExist(err) {
		return nil
	}
	var id *identity
	if err == nil {
		id, err = parseIdentity(b)
	}
	if err != nil {
		fs.log.Printf("the identity file of the cache is not used: %v", err)
		return nil
	}
	return id
}

func parseIdentity(b []byte) (*identity, error) {
	var id identity
	err := json.Unmarshal(b, &id)
	if err == nil && (id.Version != identityVersion || id.Session == "") {
		err = fmt.Errorf("version %d, session %q", id.Version, id.Session)
	}
	return &id, err
}

// writeIdentity writes CACHE/identity with a new session.
func (fs *FS) writeIdentity() error {
	id := &fs.ident
	id.Version = identityVersion
	id.Session = fmt.Sprintf("%016x", newGen())
	p := fs.identityPath()
	// Later than that of the file it replaces, see touchIdentity.
	if fi, err := os.Stat(p); err == nil {
		fs.idStamp = max(fs.idStamp, fi.ModTime().UnixNano())
	}
	tmp := p + ".tmp"
	os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		defer f.Close()
		err = fs.putIdentity(f)
	}
	switch {
	case err == nil:
		if err := os.Rename(tmp, p); err != nil {
			return err
		}
	case isFull(err):
		// The old file has its block. If the power fails here, the next mount
		// finds no good identity file, and looks at the links instead.
		os.Remove(tmp)
		var e error
		if f, e = os.OpenFile(p, os.O_WRONLY, 0600); e != nil {
			return err
		}
		defer f.Close()
		if err := fs.putIdentity(f); err != nil {
			return err
		}
	default:
		return err
	}
	if err := fs.stampIdentity(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return syncDir(fs.cfg.CacheDir)
}

// putIdentity makes fs.ident the content of f, which is or gets to be
// CACHE/identity.
func (fs *FS) putIdentity(f *os.File) (err error) {
	id := &fs.ident
	if id.Self, err = idOf(f.Name()); err != nil {
		return err
	}
	if id.Data, err = idOf(fs.dataDir); err != nil {
		return err
	}
	if id.Meta, err = idOf(fs.metaDir); err != nil {
		return err
	}
	b, err := json.MarshalIndent(id, "", " ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if _, err := f.WriteAt(b, 0); err != nil {
		return err
	}
	if err := f.Truncate(int64(len(b))); err != nil {
		return err
	}
	return f.Sync()
}

// stampIdentity gives the identity file the time now as mtime, or the
// next second if it has one of this second: rsync compares whole
// seconds.
func (fs *FS) stampIdentity() error {
	fs.idStamp = max(time.Now().UnixNano(), (fs.idStamp/1e9+1)*1e9)
	ts := unix.NsecToTimespec(fs.idStamp)
	return unix.UtimesNano(fs.identityPath(), []unix.Timespec{ts, ts})
}

// touchIdentity gives the identity file a new mtime if the cache has
// changed since the last call. rsync skips files of the same size and
// mtime: when a backup made earlier in this mount is restored over the
// cache, it must replace the identity file too, or the next mount would
// not notice. Only called by the checkpointer, and when that is done.
func (fs *FS) touchIdentity() {
	n := fs.metaWrites.Load() + fs.j.writes.Load()
	if n == fs.idWrites {
		return
	}
	if err := fs.stampIdentity(); err != nil {
		fs.log.Printf("identity: %v", err)
		return
	}
	fs.idWrites = n
}

// movedReason compares id with the place the cache is in now. It returns
// why the cache must have been moved, "" if it was not.
func (fs *FS) movedReason(id *identity) (string, error) {
	if id == nil {
		if why := fs.linksMoved(0); why != "" {
			return why, nil
		}
		return fs.journalMoved()
	}
	for _, x := range []struct {
		path string
		was  fileID
	}{{fs.identityPath(), id.Self}, {fs.dataDir, id.Data}, {fs.metaDir, id.Meta}} {
		now, err := idOf(x.path)
		if err != nil {
			return "", err
		}
		if now != x.was {
			return fmt.Sprintf("%s was %v and is %v", filepath.Base(x.path), x.was, now), nil
		}
	}
	// We always set the mtime of the file to the time now, or later. A
	// program that restores files in place (cp -a) sets the old mtime,
	// and cannot set the ctime.
	var st unix.Stat_t
	if err := unix.Lstat(fs.identityPath(), &st); err != nil {
		return "", err
	}
	if unix.TimespecToNsec(st.Ctim)-unix.TimespecToNsec(st.Mtim) > int64(2*time.Second) {
		return "another program has written or changed the identity file", nil
	}
	if id.Self.Born == 0 {
		// Inode numbers alone can be the same by chance.
		return fs.linksMoved(linksChecked), nil
	}
	return "", nil
}

// linksChecked is how many "<ino>.d" links are enough to see that the
// inode numbers are the same by chance.
const linksChecked = 100

// linksMoved is movedReason by the meta files, for a cache without a
// (good) identity file: the inode of an "<ino>.d" link must be the one
// in its name. It looks at limit links (0: all; an older version may
// have used a copy, so that some fit) and compares the birth time in the
// meta file for the first of them.
func (fs *FS) linksMoved(limit int64) string {
	var links, metas atomic.Int64
	var why atomic.Value
	fs.scanMetaDir(func(path string) bool {
		name, link := strings.CutSuffix(filepath.Base(path), ".d")
		ino, err := strconv.ParseUint(name, 16, 64)
		if err != nil {
			return true
		}
		if !link {
			metas.Add(1)
			return true
		}
		now, err := idOf(path)
		if err != nil {
			return true
		}
		n := links.Add(1)
		if now.Ino != ino {
			why.Store(fmt.Sprintf("the file that was inode %d is inode %d", ino, now.Ino))
			return false
		}
		if n <= linksChecked {
			h, err := readHeaderAt(strings.TrimSuffix(path, ".d"), ino, fs.bs)
			if err == nil && h.bt.ns() != now.Born {
				why.Store(fmt.Sprintf("inode %d is another file than before", ino))
				return false
			}
		}
		return limit == 0 || n < limit
	})
	if w := why.Load(); w != nil {
		return w.(string)
	}
	if links.Load() > 0 || metas.Load() == 0 {
		return ""
	}
	// No file has cached data. Then data/ must have its meta file, if
	// it was ever listed.
	var st unix.Stat_t
	bt, err := lstatx(fs.dataDir, &st)
	if err == nil {
		if h, err := fs.readHeader(st.Ino); err == nil && h.bt == bt {
			return ""
		}
	}
	return "the meta files do not know the data directory"
}

// journalMoved tells by the pending changes whether the cache was moved.
// In a copy made without hard links every ".d" file has lost its other
// name. An older version takes them for deleted files, and removes them
// and their meta files at its first mount: linksMoved has nothing to go
// by then. But the files with the changes are still in data/, with other
// inode numbers than in the journal.
func (fs *FS) journalMoved() (string, error) {
	j, err := loadJournal(fs.cfg.CacheDir)
	if err != nil {
		return "", err
	}
	for _, r := range j.dataRecords() {
		if h, err := fs.readHeader(r.Ino); err == nil && h.gen == r.Gen {
			continue
		}
		for _, p := range j.NamesNow(r) {
			var st unix.Stat_t
			if unix.Lstat(fs.cpath(p), &st) == nil && st.Mode&unix.S_IFMT == unix.S_IFREG && st.Ino != r.Ino {
				return fmt.Sprintf("%s was inode %d when it was changed, and is inode %d", logName(p), r.Ino, st.Ino), nil
			}
		}
	}
	return "", nil
}

// scanMetaDir calls fn for each file in the directories in meta/, in the
// old or the new layout, from several goroutines. When fn returns false,
// the scan ends soon.
func (fs *FS) scanMetaDir(fn func(path string) bool) {
	dirs, err := os.ReadDir(fs.metaDir)
	if err != nil {
		fs.log.Printf("%v", err)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	next := make(chan string)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for dir := range next {
				files, err := os.ReadDir(dir)
				if err != nil {
					fs.log.Printf("%v", err)
				}
				for _, f := range files {
					if stop.Load() {
						break
					}
					if !fn(filepath.Join(dir, f.Name())) {
						stop.Store(true)
					}
				}
			}
		}()
	}
	for _, d := range dirs {
		if d.IsDir() && !stop.Load() {
			next <- filepath.Join(fs.metaDir, d.Name())
		}
	}
	close(next)
	wg.Wait()
}

// identifyBacking compares the backing directory with the one in id (the
// identity file before this mount, or nil), and fills in what the new
// identity file says about it. It reports whether it is surely another
// directory than at the last mount: a restored copy, or another disk.
func (fs *FS) identifyBacking(id *identity) (other bool, err error) {
	var st unix.Stat_t
	bt, err := statxAt(unix.AT_FDCWD, fs.backing, 0, &st)
	if err != nil {
		return false, err
	}
	now := fileID{st.Ino, bt.ns()}
	fs.backingDev = st.Dev
	fs.ident.Backing = now
	fs.ident.BackingID = newGen()
	fs.ident.IndexDev = st.Dev
	switch {
	case id == nil:
	case now.Born == 0 || id.Backing.Born == 0:
		// The inode number does not tell: sshfs and others number
		// anew at each mount. Snapshots stay as strict as ever.
		fs.ident.BackingID = id.BackingID
	case now.Born == id.Backing.Born:
		fs.ident.BackingID = id.BackingID
		fs.ident.IndexDev = id.IndexDev
	default:
		fs.log.Printf("backing is another directory than at the last mount (%v, was %v): cached files with the same size and mtime there count as unchanged", now, id.Backing)
		return true, nil
	}
	return false, nil
}
