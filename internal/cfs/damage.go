// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Checks at mount that keep a damaged cache from harming backing: bits
// that flipped, blocks that were lost or moved, names that disappeared.
// What a crash leaves is no damage, and is put right without a word to the
// user: a torn last line of the journal, and meta files that are older
// than the data (recoverChanged).

// DamagedError says that the journal of the cache is damaged, so it does
// not tell what is to be written to backing.
type DamagedError struct{ What string }

func (e *DamagedError) Error() string {
	return "the cache is damaged: " + e.What + ": run fsck, or use --force to mount it anyway"
}

// LockCache makes sure that only one cachefs uses the cache directory dir.
// The lock lasts until release is called or the process ends.
func LockCache(dir string) (release func(), err error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	fd, err := unix.Open(filepath.Join(dir, "lock"), unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, fmt.Errorf("lock: %w", err)
	}
	release = func() { unix.Close(fd) }
	switch err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err {
	case nil:
		return release, nil
	case unix.EWOULDBLOCK:
		release()
		return nil, fmt.Errorf("the cache %q is in use by another cachefs", dir)
	default:
		// This file system has no locks.
		release()
		return func() {}, nil
	}
}

// journalScan is what checkJournal finds.
type journalScan struct {
	good [][]byte // the lines that can be used
	last uint64   // highest seq in them
	min  uint64   // lowest
	bad  []string // what is wrong
}

// scanJournal reads the journal at p.
func scanJournal(p string) (*journalScan, error) {
	s := &journalScan{}
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return s, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	times := map[uint64]int64{}
	// A bad line that may be the tail torn by a crash: only if no good
	// one follows.
	torn := ""
	rd := bufio.NewReaderSize(f, 1<<20)
	for n := 1; ; n++ {
		line, err := rd.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return nil, err
		}
		end := err == io.EOF
		if end && len(line) == 0 {
			return s, nil
		}
		r, why := parseRecord(bytes.TrimSuffix(line, []byte("\n")))
		if why == "" {
			if t, seen := times[r.Seq]; seen && t != r.Time {
				why = "its number is that of another line"
			} else if !seen && r.Seq < s.last {
				why = "its number is lower than that of a line before it"
			}
		}
		switch {
		case why == "" && end:
			// Written in one go with its newline, so it is torn. The
			// loader takes it, and so do we.
			fallthrough
		case why == "":
			if torn != "" {
				s.bad = append(s.bad, torn)
				torn = ""
			}
			times[r.Seq] = r.Time
			s.last = max(s.last, r.Seq)
			if s.min == 0 || r.Seq < s.min {
				s.min = r.Seq
			}
			s.good = append(s.good, append(bytes.TrimSuffix(line, []byte("\n")), '\n'))
		case end || bytes.IndexByte(line, 0) >= 0:
			// Half a line, or blocks that did not reach the disk in a
			// power failure.
			if torn == "" {
				torn = fmt.Sprintf("line %d of the journal: %s", n, why)
			}
		default:
			s.bad = append(s.bad, fmt.Sprintf("line %d of the journal: %s", n, why))
		}
		if end {
			return s, nil
		}
	}
}

// parseRecord parses a line of the journal, and tells why it cannot be
// what cachefs wrote ("": it can).
func parseRecord(line []byte) (*Record, string) {
	r := &Record{}
	if err := json.Unmarshal(line, r); err != nil {
		return nil, "it cannot be read"
	}
	// Whatever changes the form of the line shows when it is written
	// again: unknown fields are ignored, for instance. Older versions
	// wrote bytes that are not UTF-8 as an escape.
	b, err := json.Marshal(r)
	if err != nil || !bytes.Equal(b, bytes.ReplaceAll(line, []byte(`\ufffd`), []byte("\ufffd"))) {
		return nil, "it is not as cachefs wrote it"
	}
	for _, x := range append([]*Record{r}, r.X...) {
		if x == nil || x.Seq == 0 {
			return nil, "a record without a number"
		}
		if why := x.wrong(); why != "" {
			return nil, why
		}
	}
	return r, ""
}

// wrong tells what in the record cannot be right ("": nothing).
func (r *Record) wrong() string {
	okPath := func(p string) bool {
		return p != "" && p != "." && path.Clean(p) == p && filepath.IsLocal(p) && strings.IndexByte(p, 0) < 0
	}
	switch r.Op {
	case OpNoop:
		return ""
	case OpChmod, OpChown, OpUtimes, OpSetxattr, OpRmxattr:
		if r.P == "" {
			return "" // the root
		}
	case OpData:
		if r.P == "" {
			return "" // versions before 20261255 could write that
		}
	case OpRename, OpLink:
		if !okPath(r.P2) {
			return fmt.Sprintf("%s with the bad path %q", r.Op, r.P2)
		}
	case OpMkdir, OpMknod, OpSymlink, OpUnlink, OpRmdir:
	default:
		return fmt.Sprintf("unknown operation %q", r.Op)
	}
	if !okPath(r.P) {
		return fmt.Sprintf("%s of the bad path %q", r.Op, r.P)
	}
	return ""
}

// checkJournal refuses a damaged journal. It comes before anything reads
// the journal, since the loader drops all that follows a bad line. With
// --force, the damaged files are kept in CACHE/journal.damaged-<time>/,
// the good lines are used, and nothing is written to backing until the
// user touches .cachefs/resume.
func (fs *FS) checkJournal() error {
	dir := fs.cfg.CacheDir
	s, err := scanJournal(filepath.Join(dir, "journal"))
	if err != nil {
		return err
	}
	posPath := filepath.Join(dir, "journal.pos")
	badPos := false
	if b, err := os.ReadFile(posPath); err == nil {
		pos, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		switch {
		case err != nil:
			badPos = true
			s.bad = append(s.bad, "journal.pos is not a number")
		case s.last > 0 && pos > s.last:
			badPos = true
			s.bad = append(s.bad, fmt.Sprintf("journal.pos is %d, but the journal ends at %d", pos, s.last))
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if len(s.bad) == 0 {
		return nil
	}
	what := s.bad[0]
	if n := len(s.bad) - 1; n > 0 {
		what += fmt.Sprintf(" (and %d more)", n)
	}
	if !fs.cfg.Force {
		return &DamagedError{what}
	}
	for _, b := range s.bad {
		fs.log.Printf("damaged: %s", b)
	}
	kept, err := fs.keepJournal()
	if err != nil {
		return fmt.Errorf("the damaged journal could not be saved: %w", err)
	}
	// Before the journal looks sound.
	if err := fs.holdDamaged(what + "; the damaged files are in " + filepath.Base(kept)); err != nil {
		return err
	}
	if err := writeFileSync(filepath.Join(dir, "journal"), bytes.Join(s.good, nil)); err != nil {
		return err
	}
	if badPos {
		// Which records are done is not known: all are taken for
		// pending. Doing one again does no harm.
		pos := uint64(0)
		if s.min > 0 {
			pos = s.min - 1
		}
		if err := writeFileSync(posPath, []byte(strconv.FormatUint(pos, 10)+"\n")); err != nil {
			return err
		}
	}
	fs.log.Printf("--force: %d lines of the journal are used, the damaged files are kept in %s", len(s.good), LogName(kept))
	return nil
}

// keepJournal copies the files of the journal to a new directory.
func (fs *FS) keepJournal() (string, error) {
	dir := filepath.Join(fs.cfg.CacheDir, "journal.damaged-"+time.Now().Format("20060102T150405.000000"))
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	for _, name := range []string{"journal", "journal.pos", "journal.done"} {
		b, err := os.ReadFile(filepath.Join(fs.cfg.CacheDir, name))
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			return "", err
		}
		if err := writeFileSync(filepath.Join(dir, name), b); err != nil {
			return "", err
		}
	}
	return dir, syncDir(fs.cfg.CacheDir)
}

// writeFileSync is writeFileAtomic that also survives a power failure.
func writeFileSync(p string, data []byte) error {
	f, err := os.OpenFile(p+".tmp", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(p+".tmp", p); err != nil {
		return err
	}
	return syncDir(filepath.Dir(p))
}

// holdDamaged holds all pending changes until the user releases them.
func (fs *FS) holdDamaged(what string) error {
	h := fs.readHold()
	if h == nil {
		h = &hold{}
	}
	h.Final, h.Changes, h.Example = true, 0, ""
	h.Why = "the cache is damaged: " + what
	return fs.writeHold(h)
}

// recoverChanged looks at the files and names that the pending records are
// about, before anything uses them.
//
// The meta file of a file is written up to CheckpointInterval after its
// data. If cachefs was killed in between, the journal knows of the change,
// but the meta file does not say which blocks it is in. Then all cached
// data in the file counts as changed.
//
// clean: the last unmount was clean. Then everything must fit, and what
// does not is damage: the changes are held.
func (fs *FS) recoverChanged(clean bool) error {
	recs := fs.j.pending // nothing else runs yet
	if len(recs) == 0 {
		return nil
	}
	var damage []string // not from a crash
	var odd []string    // damage if the unmount was clean
	tree := newNSTree()
	// The data records of each file. Not by inode number: that of a
	// deleted file is used again.
	var order []*nsNode
	files := map[*nsNode][]*Record{}
	type gone struct {
		dir  *nsNode
		name string
	}
	freed := map[gone]bool{}
	for _, r := range recs {
		s := tree.step(r)
		switch r.Op {
		case OpData:
			if r.P == "" {
				break
			}
			if files[s.obj] == nil {
				order = append(order, s.obj)
			}
			files[s.obj] = append(files[s.obj], r)
		case OpUnlink, OpRmdir, OpRename:
			if r.Op == OpRename && r.RIno != 0 && r.RIno == r.Ino {
				break // two names of one file: nothing happened
			}
			freed[gone{s.dir, r.P[strings.LastIndexByte(r.P, '/')+1:]}] = true
		}
	}
	for g := range freed {
		if c, seen := g.dir.kids[g.name]; !seen || c != nil {
			continue
		}
		for _, d := range tree.paths(g.dir) {
			p := joinPath(d, g.name)
			var st unix.Stat_t
			if unix.Lstat(fs.cpath(p), &st) == nil {
				odd = append(odd, fmt.Sprintf("%q is there, but was removed or renamed according to the journal", p))
			}
		}
	}
	for _, n := range order {
		bad, strange, err := fs.recoverFile(files[n], tree.paths(n), clean)
		if err != nil {
			return err
		}
		if bad != "" {
			damage = append(damage, bad)
		}
		if strange != "" {
			odd = append(odd, strange)
		}
	}
	if clean {
		damage = append(damage, odd...)
	}
	for i, d := range damage {
		if i == maxLogged {
			break
		}
		fs.log.Printf("damaged: %s", d)
	}
	switch {
	case len(damage) > 0:
		what := damage[0]
		if n := len(damage) - 1; n > 0 {
			what += fmt.Sprintf(" (and %d more)", n)
		}
		return fs.holdDamaged(what)
	case len(odd) > 0:
		// Killed between a change and its record, most likely.
		// Comparing with backing tells.
		fs.log.Printf("the journal does not quite fit the cache: %s", odd[0])
		return fs.holdPending(false, 0, "")
	}
	return nil
}

// recoverFile does it for the file that data records recs are about and
// that has the names paths. It returns what is damaged, and what is
// damaged unless a crash did it.
func (fs *FS) recoverFile(recs []*Record, paths []string, clean bool) (damage, odd string, err error) {
	if len(paths) == 0 {
		return "", "", nil // deleted since
	}
	ino := recs[len(recs)-1].Ino
	name := paths[0]
	var st unix.Stat_t
	var bt btime
	found, other := "", ""
	for _, p := range paths {
		b, err := lstatx(fs.cpath(p), &st)
		if err != nil {
			continue
		}
		if st.Ino == ino && st.Mode&unix.S_IFMT == unix.S_IFREG {
			found, bt = p, b
			break
		}
		other = p
	}
	linked := fs.linkIno(ino) == ino
	switch {
	case found != "":
		name = found
	case other != "":
		return "", fmt.Sprintf("%q is not the file that was changed", other), nil
	case !linked:
		return "", "", nil // the upload tells (uploadLost)
	default:
		// The name is lost. Or it was just removed, and that is not in
		// the journal: then nobody was told that it is removed.
		if os.Link(fs.linkPath(ino), fs.cpath(name)) != nil {
			return "", fmt.Sprintf("the changed file %q has lost its name", name), nil
		}
		fs.log.Printf("a changed file had no name, put back: %s", logName(name))
		odd = fmt.Sprintf("the changed file %q had lost its name", name)
		if bt, err = lstatx(fs.cpath(name), &st); err != nil {
			return "", odd, err
		}
	}
	if !linked {
		odd = fmt.Sprintf("the link in meta/ of the changed file %q was lost", name)
		os.MkdirAll(filepath.Dir(fs.linkPath(ino)), 0700)
		os.Remove(fs.linkPath(ino))
		if err := os.Link(fs.cpath(name), fs.linkPath(ino)); err != nil {
			return "", odd, fmt.Errorf("%q: %w", name, err)
		}
	}

	gen := recs[len(recs)-1].Gen
	h, bm, err := fs.readMetaFile(ino)
	all := false // all data in the file may be changed
	switch {
	case err != nil && !errors.Is(err, os.ErrNotExist):
		damage = fmt.Sprintf("the meta file of the changed file %q: %v", name, err)
	case err != nil:
		damage = fmt.Sprintf("the meta file of the changed file %q is lost", name)
	case h.bt != bt:
		damage = fmt.Sprintf("the meta file of the changed file %q is that of another file", name)
	case h.flags&fData == 0:
		odd = fmt.Sprintf("the meta file of the changed file %q says that nothing is cached", name)
		all = true
		h.flags |= fData
		h.gen, h.backingSize, bm = gen, st.Size, nil
		if h.flags&fSnap != 0 {
			h.backingSize = h.snapSize
		}
	case h.gen != gen:
		damage = fmt.Sprintf("the meta file of the changed file %q is of other data", name)
		all = true
		h.gen = gen
	}
	if h == nil || h.bt != bt {
		// Its size in backing is not known either: not to be cut there.
		h, bm, all = &metaHdr{flags: fData, bt: bt, gen: gen, backingSize: st.Size}, nil, true
	}
	if !all && !clean {
		// Written after the last change of the data, it knows all. Other
		// changes of the inode count too, that does no harm.
		var ms unix.Stat_t
		if err := unix.Stat(fs.metaPath(ino), &ms); err != nil {
			return damage, odd, err
		}
		all = unix.TimespecToNsec(ms.Mtim) <= unix.TimespecToNsec(st.Ctim)
	}
	if !all {
		return damage, odd, nil
	}
	for _, r := range recs {
		r.Gen = gen
	}
	fd, err := unix.Open(fs.linkPath(ino), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return damage, odd, fmt.Errorf("%q: %w", name, err)
	}
	defer unix.Close(fd)
	bm, n := fs.changedBlocks(fd, st.Size, h, bm)
	h.flags &^= fBlocks
	if h.atime == 0 {
		h.atime = time.Now().UnixNano()
	}
	if err := unix.Fdatasync(fd); err != nil {
		return damage, odd, err
	}
	if err := fs.writeMetaFile(ino, encodeMeta(fs.bs, h, bm), true); err != nil {
		return damage, odd, err
	}
	fs.mcache.drop(ino)
	if n > 0 {
		fs.log.Printf("%d blocks count as changed, the meta file was older than the data: %s", n, logName(name))
	}
	return damage, odd, nil
}

// changedBlocks returns the bitmap bm of the file fd with all blocks that
// hold data marked as changed, and how many were not before.
func (fs *FS) changedBlocks(fd int, size int64, h *metaHdr, bm []byte) ([]byte, int) {
	holes := fs.seesHoles()
	d := dataMap{fd: fd, bs: int(fs.bs)}
	blocks := fs.numBlocks(size)
	out := make([]byte, (blocks+3)/4)
	n := 0
	for b := int64(0); b < blocks; b++ {
		v := getBits(bm, b)
		if v == bNone {
			// Zeros are data only if they cannot be a hole.
			has := !d.hole(b)
			if has && !holes {
				has = !d.empty(b)
			}
			if has && holes && b*fs.bs < min(size, h.backingSize) {
				// A block that is in backing is fetched as a whole.
				// With a hole in it, cachefs was killed while it
				// wrote the block, and nobody was told that it is
				// written.
				to, err := unix.Seek(fd, b*fs.bs, unix.SEEK_HOLE)
				has = err != nil || to >= min((b+1)*fs.bs, size, h.backingSize)
			}
			if has {
				v = bDirty
				n++
			}
		} else if v != bDirty {
			v = bDirty
			n++
		}
		putBits(out, b, v)
	}
	return out, n
}

// seesHoles reports whether the file system of the cache tells where the
// holes of a file are.
func (fs *FS) seesHoles() bool {
	f, err := os.CreateTemp(fs.tmpDir, "holes")
	if err != nil {
		return false
	}
	defer f.Close()
	defer os.Remove(f.Name())
	if f.Truncate(1<<20) != nil {
		return false
	}
	_, err = unix.Seek(int(f.Fd()), 0, unix.SEEK_DATA)
	return err == unix.ENXIO
}
