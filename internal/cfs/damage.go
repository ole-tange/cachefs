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
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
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
	return "the cache is damaged: " + e.What + ": run fsck, or use --force to mount it anyway (cachefs fsck --repair CACHE)"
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

// journalScan is what scanJournal finds.
type journalScan struct {
	good [][]byte // the lines that can be used, without their "ck"
	last uint64   // highest seq in them
	min  uint64   // lowest
	bad  []string // what is wrong

	probs  []lineProblem // the same, for fsck
	torn   *lineProblem  // the end is what a crash leaves
	sealed bool          // the lines have checksums
	lines  int
	times  map[uint64]int64 // Record.Time by seq
}

// lineProblem is something wrong with a line of the journal. code is that
// of fsck. seq is the number of the record, 0: not known.
type lineProblem struct {
	line      int
	seq       uint64
	code, why string
}

func (p *lineProblem) String() string {
	return fmt.Sprintf("line %d of the journal: %s", p.line, p.why)
}

func (s *journalScan) add(p lineProblem) {
	s.probs = append(s.probs, p)
	s.bad = append(s.bad, p.String())
}

// maxLine is the longest line of the journal that is read. cachefs writes
// none that is near it.
const maxLine = 1 << 26

// readLine reads the next line, with its newline if it has one. Of a line
// longer than maxLine only the start is returned; zeros: two zero bytes
// follow each other in it.
func readLine(rd *bufio.Reader) (line []byte, long, zeros bool, err error) {
	for {
		part, err := rd.ReadSlice('\n')
		// The two can also be in two parts.
		zeros = zeros || bytes.Contains(part, []byte{0, 0}) ||
			len(part) > 0 && part[0] == 0 && len(line) > 0 && line[len(line)-1] == 0
		if len(line)+len(part) > maxLine {
			long = true
		} else {
			line = append(line, part...)
		}
		if err != bufio.ErrBufferFull {
			return line, long, zeros, err
		}
	}
}

// scanJournal reads the journal at p.
func scanJournal(p string) (*journalScan, error) {
	f, err := os.Open(p)
	if os.IsNotExist(err) {
		return &journalScan{}, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	var good [][]byte
	s, err := scanLines(&sparseReader{f: f}, func(n int, body []byte, r *Record) { good = append(good, body) })
	if err == nil {
		s.good = good
	}
	return s, err
}

// scanLines reads the lines of a journal from in, and calls good for each
// that can be used, with its number and without its "ck".
func scanLines(in io.Reader, good func(n int, body []byte, r *Record)) (*journalScan, error) {
	times := map[uint64]int64{}
	s := &journalScan{times: times}
	// A bad line that may be the tail torn by a crash: only if no good
	// one follows.
	var torn *lineProblem
	// plain: there were lines without a checksum. follows: the next line
	// must follow one with checksum chain (not known after a bad line).
	plain := false
	follows, chain := true, uint32(0)
	rd := bufio.NewReaderSize(in, 1<<20)
	for n := 1; ; n++ {
		line, long, zeros, err := readLine(rd)
		if err != nil && err != io.EOF {
			return nil, err
		}
		end := err == io.EOF
		if end && len(line) == 0 && !long {
			s.torn = torn
			return s, nil
		}
		s.lines = n
		p := lineProblem{line: n, code: "J-PARSE", why: "it is too long"}
		var body []byte
		var ck lineCk
		var r *Record
		if !long {
			body, ck = openLine(bytes.TrimSuffix(line, []byte("\n")))
			if r, p.why = parseRecord(body); r != nil {
				p.seq = r.Seq
			}
			if strings.Contains(p.why, "bad path") {
				p.code = "J-PATH"
			}
		}
		switch {
		case ck.sealed && !ck.good:
			p.code, p.why = "J-SUM", "it does not fit its checksum"
		case p.why == "" && (s.sealed && !ck.sealed || plain && ck.sealed):
			// Older versions wrote none, but the first thing we do with
			// their journal is to add them all.
			p.code, p.why = "J-SUM", "only some of the lines have a checksum"
		}
		s.sealed = s.sealed || ck.sealed
		if p.why == "" {
			p.code = "J-SEQ"
			if t, seen := times[r.Seq]; seen && t != r.Time {
				p.why = "its number is that of another line"
			} else if !seen && r.Seq < s.last {
				p.why = "its number is lower than that of a line before it"
			}
		}
		switch {
		case p.why == "": // also without its newline: the loader takes it
			if torn != nil {
				s.add(*torn)
				torn = nil
			}
			times[r.Seq] = r.Time
			s.last = max(s.last, r.Seq)
			if s.min == 0 || r.Seq < s.min {
				s.min = r.Seq
			}
			plain = plain || !ck.sealed
			if ck.sealed && follows && ck.link != chain {
				// The line itself can be used.
				s.add(lineProblem{n, r.Seq, "J-CHAIN", "lines before it are missing or in another order"})
			}
			follows, chain = true, ck.own
			good(n, body, r)
		case (end || zeros) && (long || !newlineLost(line)):
			// Half a line, or blocks that did not reach the disk in a
			// power failure.
			if torn == nil {
				torn = &p
			}
		default:
			s.add(p)
		}
		follows = follows && p.why == ""
		if end {
			s.torn = torn
			return s, nil
		}
	}
}

// sparseReader reads a file, but gives a few zeros only for a large hole:
// damage can make a file any size.
type sparseReader struct {
	f     *os.File
	at    int64 // the next byte
	to    int64 // no hole before this
	zeros int   // to be given before the next byte
}

const maxZeros = 8 << 10

func (s *sparseReader) Read(p []byte) (int, error) {
	if s.zeros == 0 && s.at >= s.to {
		fd := int(s.f.Fd())
		from, err := unix.Seek(fd, s.at, unix.SEEK_DATA)
		if err == unix.ENXIO {
			var st unix.Stat_t
			if err := unix.Fstat(fd, &st); err != nil {
				return 0, err
			}
			from, err = max(st.Size, s.at), nil
		}
		switch {
		case err != nil:
			s.to = math.MaxInt64 // holes are not known here
		case from-s.at > maxZeros:
			s.at, s.zeros = from, maxZeros
		default:
			if s.to, err = unix.Seek(fd, from, unix.SEEK_HOLE); err != nil {
				s.to = math.MaxInt64
			}
		}
	}
	if s.zeros > 0 {
		n := min(len(p), s.zeros)
		clear(p[:n])
		s.zeros -= n
		return n, nil
	}
	n, err := s.f.ReadAt(p, s.at)
	s.at += int64(n)
	if n > 0 {
		err = nil
	}
	return n, err
}

// newlineLost reports whether line is a whole line of the journal with
// another byte instead of the newline: a crash does not leave that.
func newlineLost(line []byte) bool {
	_, ck := openLine(line[:len(line)-1])
	return ck.good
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
		return p != "" && p != "." && len(p) < unix.PathMax && path.Clean(p) == p && filepath.IsLocal(p) && strings.IndexByte(p, 0) < 0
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
			return fmt.Sprintf("%s with the bad path %.300q", r.Op, r.P2)
		}
	case OpMkdir, OpMknod, OpSymlink, OpUnlink, OpRmdir:
	default:
		return fmt.Sprintf("unknown operation %q", r.Op)
	}
	if !okPath(r.P) {
		return fmt.Sprintf("%s of the bad path %.300q", r.Op, r.P)
	}
	if r.Op == OpRename && r.P != r.P2 && related(r.P, r.P2) {
		return fmt.Sprintf("rename of the bad path %q into itself", r.P)
	}
	return ""
}

// checkJournal refuses a damaged journal. It comes before anything reads
// the journal, since the loader drops all that follows a bad line. With
// --force, the damaged files are kept in CACHE/journal.damaged-<time>/,
// the good lines are used, and nothing is written to backing until the
// user touches .cachefs/resume.
//
// m, if not nil, tells what the files must be.
func (fs *FS) checkJournal(m *manifest) error {
	dir := fs.cfg.CacheDir
	s, err := scanJournal(filepath.Join(dir, "journal"))
	if err != nil {
		return err
	}
	posPath := filepath.Join(dir, "journal.pos")
	badPos := false
	if b, err := readSmall(posPath); err == nil {
		pos, _, err := openNum(strings.TrimSpace(string(b)), " ")
		switch {
		case err != nil:
			badPos = true
			s.bad = append(s.bad, "journal.pos: "+err.Error())
		case s.last > 0 && pos > s.last:
			badPos = true
			s.bad = append(s.bad, fmt.Sprintf("journal.pos is %d, but the journal ends at %d", pos, s.last))
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if len(s.bad) == 0 && m != nil {
		if s.bad, err = m.check(dir); err != nil {
			return err
		}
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
	// It would call the journal damaged again.
	if err := os.Remove(fs.manifestPath()); err != nil && !os.IsNotExist(err) {
		return err
	}
	// Before the journal looks sound.
	if err := fs.holdDamaged(what + "; the damaged files are in " + filepath.Base(kept)); err != nil {
		return err
	}
	var lines []byte
	chain := uint32(0)
	for _, l := range s.good {
		l, chain = sealLine(l, chain)
		lines = append(lines, l...)
	}
	if err := writeFileSync(filepath.Join(dir, "journal"), lines); err != nil {
		return err
	}
	if badPos {
		// Which records are done is not known: all are taken for
		// pending. Doing one again does no harm.
		pos := uint64(0)
		if s.min > 0 {
			pos = s.min - 1
		}
		if err := writeFileSync(posPath, []byte(sealNum(pos, " ")+"\n")); err != nil {
			return err
		}
	}
	fs.forced = true
	fs.log.Printf("--force: %d lines of the journal are used, the damaged files are kept in %s", len(s.good), LogName(kept))
	return nil
}

// keepJournal copies the files of the journal to a new directory.
func (fs *FS) keepJournal() (string, error) {
	dir := filepath.Join(fs.cfg.CacheDir, "journal.damaged-"+time.Now().Format("20060102T150405.000000"))
	if err := os.Mkdir(dir, 0700); err != nil {
		return "", err
	}
	for _, name := range []string{"journal", "journal.pos", "journal.done", "manifest"} {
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
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(p+".tmp", p)
	}
	if err != nil {
		os.Remove(p + ".tmp") // it takes space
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
	h.damaged(what)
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
//
// changed: it wrote meta files, so what was counted before is wrong.
func (fs *FS) recoverChanged(clean bool) (changed bool, err error) {
	recs := fs.j.pending // nothing else runs yet
	if len(recs) == 0 {
		return false, nil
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
		writes := fs.metaWrites.Load()
		bad, strange, err := fs.recoverFile(files[n], tree.paths(n), clean)
		if err != nil {
			return true, err
		}
		changed = changed || fs.metaWrites.Load() != writes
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
		return changed, fs.holdDamaged(what)
	case len(odd) > 0:
		// Killed between a change and its record, most likely.
		// Comparing with backing tells.
		fs.log.Printf("the journal does not quite fit the cache: %s", odd[0])
		return changed, fs.holdPending(false, 0, "")
	}
	return changed, nil
}

// recoverFile does it for the file that data records recs are about and
// that has the names paths. It returns what is damaged, and what is
// damaged unless a crash did it.
func (fs *FS) recoverFile(recs []*Record, paths []string, clean bool) (damage, odd string, err error) {
	ino := recs[len(recs)-1].Ino
	var st unix.Stat_t
	var bt btime
	lives := false
	if len(paths) == 0 {
		// Deleted since. Or only this name of it: the journal does not
		// tell of hard links that it did not make.
		if bt, err = lstatx(fs.linkPath(ino), &st); err != nil || st.Ino != ino || st.Nlink <= 1 {
			return "", "", nil
		}
		h, err := fs.readHeader(ino)
		if err != nil || h.flags&fData != 0 && h.gen != recs[len(recs)-1].Gen {
			return "", "", nil // a newer file with its inode number
		}
		lives, paths = true, []string{recs[len(recs)-1].P}
	}
	name := paths[0]
	found, other := "", ""
	for _, p := range paths {
		if lives {
			break
		}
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
	case lives:
	case found != "":
		name = found
	case other != "":
		return "", fmt.Sprintf("%q is not the file that was changed", other), fs.setAside(ino)
	case !linked:
		return "", "", nil // the upload tells (uploadLost)
	default:
		// The name is lost. Or it was just removed, and that is not in
		// the journal: then nobody was told that it is removed.
		if os.Link(fs.linkPath(ino), fs.cpath(name)) != nil {
			return "", fmt.Sprintf("the changed file %q has lost its name", name), fs.setAside(ino)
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
	h, words, err := fs.readMetaFile(ino)
	j := fs.judgeMeta(name, h, words, err, bt, gen, st.Size, clean)
	if h == nil && fs.j.HasMknod(ino) {
		j.h.backingSize = 0 // it is not there yet
	}
	h, words = j.h, j.words
	all, sums := j.all, j.sums
	damage = j.damage
	if j.odd != "" {
		odd = j.odd
	}
	if !clean {
		// Written after the last change of the data, it knows all. Other
		// changes of the inode count too, that does no harm. After a power
		// failure, it can be an old one with a new mtime. That has another
		// ctime of the data in it.
		var ms unix.Stat_t
		if err := unix.Stat(fs.metaPath(ino), &ms); err != nil && !os.IsNotExist(err) {
			return damage, odd, err
		}
		all = all || olderMeta(h, &ms, &st)
		sums = false
	}
	if !all && h.dataCtime != ctimePunching {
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
	if !all {
		// Killed while it evicted blocks. Until all of them are gone, the
		// meta file keeps the mark.
		fs.punchFile(fd, &st, words)
		if err := unix.Fstat(fd, &st); err != nil {
			return damage, odd, err
		}
		h.dataCtime = unix.TimespecToNsec(st.Ctim)
		return damage, odd, fs.writeMeta(ino, h, words, nil, true)
	}
	words, n := fs.changedBlocks(fd, st.Size, h, words, sums, seesHoles(fs.tmpDir))
	h.flags &^= fBlocks
	// If it was just cut, what is beyond must not be fetched again.
	h.backingSize = min(h.backingSize, st.Size)
	if h.atime == 0 {
		h.atime = time.Now().UnixNano()
	}
	if err := unix.Fdatasync(fd); err != nil {
		return damage, odd, err
	}
	h.dataCtime = 0
	if err := fs.writeMeta(ino, h, words, nil, true); err != nil {
		return damage, odd, err
	}
	fs.mcache.drop(ino)
	if n > 0 {
		fs.log.Printf("%d blocks count as changed, the meta file was older than the data: %s", n, logName(name))
	}
	return damage, odd, nil
}

// setAside gives a changed file a name in CACHE/unplaced if it has none but
// that in meta/. scanMeta would take it for a deleted file.
func (fs *FS) setAside(ino uint64) error {
	var st unix.Stat_t
	if unix.Lstat(fs.linkPath(ino), &st) != nil || st.Ino != ino || st.Nlink > 1 {
		return nil
	}
	dir := filepath.Join(fs.cfg.CacheDir, "unplaced")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	p := filepath.Join(dir, fmt.Sprintf("inode-%d", ino))
	for pathExists(p) { // of another file, long ago
		p += "x"
	}
	fs.log.Printf("a changed file has no name: saved: %s", logName(p))
	return os.Link(fs.linkPath(ino), p)
}

// judged is what can be used of the meta file of a changed file.
type judged struct {
	h     *metaHdr
	words []uint32
	all   bool // all data in the file may be changed
	sums  bool // the checksums can be right
	// damage is what is wrong, odd what is wrong unless a crash did it.
	damage, odd string
}

// judgeMeta looks at h, words and err, which readMetaFile returned for the
// changed file name. The file has the birth time bt and the given size, and
// the journal says that gen is its generation.
func (fs *FS) judgeMeta(name string, h *metaHdr, words []uint32, err error, bt btime, gen uint64, size int64, clean bool) judged {
	j := judged{h: h, words: words, sums: true}
	switch {
	case err == errEmptyMeta && !clean: // a crash can do that
	case err != nil && !errors.Is(err, os.ErrNotExist):
		j.damage = fmt.Sprintf("the meta file of the changed file %q: %v", name, err)
	case err != nil:
		j.damage = fmt.Sprintf("the meta file of the changed file %q is lost", name)
	case h.bt != bt:
		j.damage = fmt.Sprintf("the meta file of the changed file %q is that of another file", name)
	case h.flags&fData == 0:
		j.odd = fmt.Sprintf("the meta file of the changed file %q says that nothing is cached", name)
		j.all = true
		h.flags |= fData
		h.gen, h.backingSize, j.words = gen, size, nil
		if h.flags&fSnap != 0 {
			h.backingSize = h.snapSize
		}
	case h.gen != gen:
		j.damage = fmt.Sprintf("the meta file of the changed file %q is of other data", name)
		j.all = true
		h.gen, j.sums = gen, false
	case slices.ContainsFunc(words, impossible):
		j.damage = fmt.Sprintf("the meta file of the changed file %q has blocks in a state that does not exist", name)
		j.all = true
	case h.torn, h.version != 2 && int64(h.nwords) != fs.numBlocks(size):
		if clean { // else a crash can do that
			j.damage = fmt.Sprintf("the meta file of the changed file %q does not fit its checksum or the file", name)
		}
		j.all = true
	}
	if h == nil || h.bt != bt {
		// Its size in backing is not known either: not to be cut there.
		j.h, j.words, j.all = &metaHdr{flags: fData, bt: bt, gen: gen, backingSize: size}, nil, true
	}
	return j
}

// olderMeta reports whether a meta file with header h and stat ms can be
// older than the data file with stat st.
func olderMeta(h *metaHdr, ms, st *unix.Stat_t) bool {
	if h.dataCtime == ctimePunching {
		return false
	}
	ctime := unix.TimespecToNsec(st.Ctim)
	return unix.TimespecToNsec(ms.Mtim) <= ctime || h.dataCtime != 0 && h.dataCtime != ctime
}

// changedBlocks returns words, those of the file fd, with all blocks that
// hold data marked as changed, and how many were not before. sums: the
// checksums are kept. holes: see seesHoles.
func (fs *FS) changedBlocks(fd int, size int64, h *metaHdr, words []uint32, sums, holes bool) ([]uint32, int) {
	d := dataMap{fd: fd, bs: int(fs.bs)}
	odd := h.torn || slices.ContainsFunc(words, impossible)
	out := make([]uint32, fs.numBlocks(size))
	n := 0
	for i := range out {
		b := int64(i)
		w := wordAt(words, b)
		if isCached(w) && (odd || wordState(w) == bClean) && holes && b*fs.bs < h.backingSize && d.hole(b) {
			// Not a change: what is written or fetched is no hole.
			w = 0
		}
		if isCached(w) {
			if wordState(w) != bDirty {
				n++
			}
			if out[i] = bDirty; sums {
				out[i] |= w & sumMask
			}
			continue
		}
		// Zeros are data only if they cannot be a hole.
		has := !d.hole(b)
		if has && !holes {
			has = !d.empty(b)
		}
		if has && holes && w == 0 && b*fs.bs < min(size, h.backingSize) {
			// A block that is in backing is fetched as a whole. With a
			// hole in it, cachefs was killed while it wrote the block,
			// and nobody was told that it is written.
			to, err := unix.Seek(fd, b*fs.bs, unix.SEEK_HOLE)
			has = err != nil || to >= min((b+1)*fs.bs, size, h.backingSize)
		}
		if has {
			out[i] = bDirty
			n++
		}
	}
	return out, n
}

// usableWords is for words of the file fd that do not fit the header, when
// no change of the file is pending. The words with a checksum can be used,
// since it tells if they are wrong. The others may be of blocks that are
// not cached. It returns the new words and how many are not used.
func (fs *FS) usableWords(fd int, size int64, words []uint32) ([]uint32, int) {
	d := dataMap{fd: fd, bs: int(fs.bs)}
	out := make([]uint32, fs.numBlocks(size))
	n := 0
	for i, w := range words[:min(len(words), len(out))] {
		switch {
		case w == 0:
		case isCached(w) && hasSum(w), w == bDirty && !d.empty(int64(i)):
			out[i] = w
		default:
			n++
		}
	}
	return out, n
}

// seesHoles reports whether the file system of the cache tells where the
// holes of a file are. It makes a file in dir to find out.
func seesHoles(dir string) bool {
	f, err := os.CreateTemp(dir, "holes")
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
