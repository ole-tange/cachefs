// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The part of fsck about the journal, and about the names in data/ that it
// tells of.

func (c *Fsck) journalFinding(code string, class FsckClass, file, what string) {
	c.found(Finding{Code: code, Class: class, File: file, Detail: what})
}

// checkJournal reads the journal as checkJournal and loadJournal of a
// mount do. Of a damaged journal it uses the good lines, as --force.
func (c *Fsck) checkJournal(context.Context) {
	dir := c.cfg.CacheDir
	c.j = newJournal(dir)
	pos := uint64(0)
	badPos := false
	if b, err := readSmall(c.j.posPath); err == nil {
		sealed := false
		pos, sealed, err = openNum(strings.TrimSpace(string(b)), " ")
		if err != nil {
			badPos = true
			c.journalFinding("J-POS", FsckDirty, "journal.pos", err.Error())
		} else if want := sealNum(pos, " ") + "\n"; sealed && string(b) != want {
			c.journalFinding("J-POS", FsckInfo, "journal.pos", "it is not as cachefs wrote it")
		}
	} else if !os.IsNotExist(err) {
		c.unread(c.j.posPath, err)
	}
	c.scan = &journalScan{}
	if f, err := openRead(c.j.path, 0); err == nil {
		read := func() {
			bySeq := map[uint64]int{}
			c.j.applied = pos
			c.scan, err = scanLines(&sparseReader{f: f}, func(n int, _ []byte, r *Record) {
				c.lines[r.Seq] = n
				c.j.load(r, bySeq)
			})
			if err != nil {
				c.unread(c.j.path, err)
				c.scan = &journalScan{}
			}
		}
		if read(); c.scan.last > 0 && pos > c.scan.last {
			c.journalFinding("J-POS", FsckDirty, "journal.pos", fmt.Sprintf("it is %d, but the journal ends at %d", pos, c.scan.last))
			badPos, pos = true, 0
			c.j = newJournal(dir)
			read()
		}
		f.Close()
	} else if !os.IsNotExist(err) {
		c.unread(c.j.path, err)
	}
	s := c.scan
	for _, p := range s.probs {
		c.found(Finding{Code: p.code, Class: FsckDirty, File: "journal", Line: p.line, Seq: p.seq, Detail: p.why})
	}
	if s.torn != nil {
		f := Finding{Code: "J-TAIL", File: "journal", Line: s.torn.line, Detail: "the last change was not written to the end: " + s.torn.why}
		if c.strict && c.man == nil {
			f.Class = FsckDirty // the manifest would tell
		}
		c.found(f)
	}
	if c.man != nil {
		bad, err := c.man.check(dir)
		if err != nil {
			c.unread(filepath.Join(dir, "manifest"), err)
		}
		for _, b := range bad {
			name, what, _ := strings.Cut(b, " ")
			c.journalFinding("J-MANIFEST", FsckDirty, name, "it "+what)
		}
	}
	c.checkDone(pos, badPos)
	for _, r := range c.j.pending {
		if r.Ino != 0 {
			c.inos[r.Ino] = true
		}
		if r.RIno != 0 {
			c.inos[r.RIno] = true
		}
	}
	c.checkHold()
}

// checkDone reads journal.done, and ends the loading of the journal.
func (c *Fsck) checkDone(pos uint64, badPos bool) {
	seqs := map[uint64]bool{}
	defer func() { c.j.loaded(seqs) }()
	f, err := openRead(c.j.donePath, 0)
	if os.IsNotExist(err) {
		return
	} else if err != nil {
		c.unread(c.j.donePath, err)
		return
	}
	defer f.Close()
	class := c.class(true, false)
	var bad, unknown int64
	what, one := "", uint64(0)
	sc := bufio.NewScanner(&sparseReader{f: f})
	for sc.Scan() {
		l := strings.TrimSpace(sc.Text())
		if l == "" {
			continue
		}
		v, sealed, err := openNum(l, ":")
		switch {
		case err == nil && !sealed && c.scan.sealed:
			err = fmt.Errorf("%q has no checksum", l)
			fallthrough
		case err != nil:
			if bad++; bad == 1 {
				what = fmt.Sprintf("%.200v", err)
			}
			continue
		}
		seqs[v] = true
		if _, known := c.scan.times[v]; !known && v > pos && !badPos && len(c.scan.probs) == 0 {
			if unknown++; unknown == 1 {
				one = v
			}
		}
	}
	if err := sc.Err(); err == bufio.ErrTooLong {
		bad++
		what = "a line is too long"
	} else if err != nil {
		c.unread(c.j.donePath, err)
	}
	if bad > 0 {
		c.found(Finding{Code: "J-DONE", Class: class, File: "journal.done", Count: bad, Detail: fmt.Sprintf("%d lines are damaged (%s): what they say is done is done again", bad, what)})
	}
	if unknown > 0 {
		c.found(Finding{Code: "J-DONE", Class: class, File: "journal.done", Seq: one, Count: unknown, Detail: fmt.Sprintf("%d records in it are not in the journal (one is %d)", unknown, one)})
	}
}

// lstat is lstatx for path rel in data/ that comes from the journal. It
// does not follow a link on the way.
func (c *Fsck) lstat(rel string, st *unix.Stat_t) (btime, error) {
	if dir := parentPath(rel); dir != c.lastDir {
		for at := 0; at < len(dir); {
			if n := strings.IndexByte(dir[at:], '/'); n >= 0 {
				at += n
			} else {
				at = len(dir)
			}
			var ds unix.Stat_t
			if err := unix.Lstat(c.fs.cpath(dir[:at]), &ds); err != nil {
				return btime{}, err
			}
			if ds.Mode&unix.S_IFMT != unix.S_IFDIR {
				return btime{}, unix.ENOTDIR
			}
			at++
		}
		c.lastDir = dir
	}
	return lstatx(c.fs.cpath(rel), st)
}

// checkReplay replays the pending records on the names, and compares the
// result with data/, as recoverChanged does.
func (c *Fsck) checkReplay(ctx context.Context) {
	if c.moved != "" || c.unchecked != "" {
		// The inode numbers do not fit. Only the numbers in the records
		// are known.
		for _, r := range c.j.dataRecords() {
			c.recs[r.Ino] = &fsckRec{name: r.P, gen: r.Gen, last: r}
		}
		return
	}
	type object struct {
		n    *nsNode
		ino  uint64
		last *Record // about it
		data *Record // the last one about its data
	}
	type gone struct {
		dir  *nsNode
		name string
	}
	var order []*object
	objects := map[*nsNode]*object{}
	freed := map[gone]*Record{}
	tree := newNSTree()
	bad := func(r *Record, ino uint64, name, what string) {
		c.found(Finding{Code: "J-REPLAY", Class: c.class(true, true), File: "journal", Line: c.lines[r.Seq], Seq: r.Seq, Ino: ino, Path: name, Detail: what})
	}
	for _, r := range c.j.pending {
		if ctx.Err() != nil {
			return
		}
		s := tree.step(r)
		if r.P == "" || s.obj == nil {
			continue
		}
		if s.lost {
			bad(r, 0, r.P, fmt.Sprintf("%s: a record before it is missing", r.Op))
		}
		o := objects[s.obj]
		if o == nil {
			o = &object{n: s.obj}
			objects[s.obj] = o
			order = append(order, o)
		}
		o.last = r
		if r.Ino != 0 {
			o.ino = r.Ino
		}
		switch r.Op {
		case OpData:
			o.data = r
		case OpUnlink, OpRmdir, OpRename:
			if r.Op == OpRename && r.RIno != 0 && r.RIno == r.Ino {
				break // two names of one file: nothing happened
			}
			freed[gone{s.dir, r.P[strings.LastIndexByte(r.P, '/')+1:]}] = r
		}
	}
	for g, r := range freed {
		if n, seen := g.dir.kids[g.name]; !seen || n != nil {
			continue
		}
		for _, d := range tree.paths(g.dir) {
			p := joinPath(d, g.name)
			var st unix.Stat_t
			if _, err := c.lstat(p, &st); err == nil {
				bad(r, 0, p, "it is there, but was removed or renamed according to the journal")
			}
		}
	}
	for _, o := range order {
		if ctx.Err() != nil {
			return
		}
		paths := tree.paths(o.n)
		if len(paths) == 0 {
			// Deleted since. Or only this name of it, see recoverFile.
			if o.data != nil && c.recs[o.data.Ino] == nil {
				c.recs[o.data.Ino] = &fsckRec{name: o.data.P, gen: o.data.Gen, last: o.data, gone: true}
			}
			continue
		}
		slices.Sort(paths)
		if o.data != nil {
			c.recs[o.data.Ino] = &fsckRec{name: paths[0], gen: o.data.Gen, last: o.data}
		}
		for _, p := range paths {
			var st unix.Stat_t
			_, err := c.lstat(p, &st)
			switch {
			case err != nil:
				var ls unix.Stat_t
				if o.data != nil && unix.Lstat(c.fs.linkPath(o.ino), &ls) == nil && ls.Ino == o.ino {
					// checkFile tells it if it has no name at all.
					if ls.Nlink > 1 {
						bad(o.last, o.ino, p, "the changed file does not have this name, but another")
					}
					break
				}
				bad(o.last, o.ino, p, fmt.Sprintf("%s: it is not in data/: %v", o.last.Op, err))
			case o.ino != 0 && st.Ino != o.ino:
				bad(o.last, o.ino, p, fmt.Sprintf("%s: it was inode %d, and is another file now (inode %d)", o.last.Op, o.ino, st.Ino))
			case o.data != nil && st.Mode&unix.S_IFMT != unix.S_IFREG:
				bad(o.last, o.ino, p, "its data was changed, but it is no file")
			}
		}
	}
}

// PendingChange is a change that waits to be written to backing.
type PendingChange struct {
	Seq  uint64    `json:"seq"`
	Line int       `json:"line"`
	Time time.Time `json:"time"`
	Op   string    `json:"op"`
	// Path and Path2 (of a rename: the new name, of a link: the file that
	// gets the name Path) are those in backing when it is written.
	Path   string `json:"path"`
	Path2  string `json:"path2,omitempty"`
	PathB  []byte `json:"path_bytes,omitempty"` // if they are not UTF-8
	Path2B []byte `json:"path2_bytes,omitempty"`
	Ino    uint64 `json:"ino,omitempty"`
	// Blocks and Bytes are the changed data of the file, by its meta file.
	// Stale: that is older than the data, and the next mount finds out
	// which blocks to write.
	Blocks int64  `json:"blocks,omitempty"`
	Bytes  int64  `json:"bytes,omitempty"`
	Stale  bool   `json:"stale,omitempty"`
	Detail string `json:"detail,omitempty"`
}

func (p *PendingChange) String() string {
	s := fmt.Sprintf("%d %s %s", p.Seq, p.Time.Format("2006-01-02T15:04:05"), p.Op)
	if p.Detail != "" {
		s += " (" + p.Detail + ")"
	}
	s += ": " + logName(p.Path)
	if p.Path2 != "" {
		s += " -> " + logName(p.Path2)
	}
	return s
}

// Pending calls fn for each change that the next mount would write to
// backing, in order. Run must have ended.
func (c *Fsck) Pending(fn func(*PendingChange)) {
	if c.j == nil {
		return
	}
	for _, r := range c.j.pending {
		p := &PendingChange{Seq: r.Seq, Line: c.lines[r.Seq], Time: time.Unix(0, r.Time), Op: r.Op, Path: r.P, Path2: r.P2, Ino: r.Ino}
		if p.Path != strings.ToValidUTF8(p.Path, "") {
			p.PathB = []byte(p.Path)
		}
		if p.Path2 != strings.ToValidUTF8(p.Path2, "") {
			p.Path2B = []byte(p.Path2)
		}
		ns := func(ns int64, omit bool) string {
			if omit {
				return "as it is"
			}
			return fmtNs(ns)
		}
		switch r.Op {
		case OpMkdir, OpMknod:
			p.Detail = fmt.Sprintf("mode %o, owner %d:%d", r.Mode, r.Uid, r.Gid)
		case OpSymlink:
			p.Detail = "to " + logName(r.Name)
		case OpChmod:
			p.Detail = fmt.Sprintf("mode %o", r.Mode&07777)
		case OpChown:
			p.Detail = fmt.Sprintf("owner %d:%d", r.Uid, r.Gid)
		case OpUtimes:
			p.Detail = fmt.Sprintf("atime %s, mtime %s", ns(r.Atime, r.AOmit), ns(r.Mtime, r.MOmit))
		case OpSetxattr:
			p.Detail = fmt.Sprintf("%s, %d bytes", logName(r.Name), len(r.Val))
		case OpRmxattr:
			p.Detail = logName(r.Name)
		case OpRename:
			if r.Flags&renameExchange != 0 {
				p.Detail = "they swap names"
			}
		case OpData:
			rec := c.recs[r.Ino]
			switch {
			case rec == nil || rec.last != r:
				p.Detail = "its data then is not known any more, or is written by a later change"
			case rec.stale:
				p.Blocks, p.Bytes, p.Stale = rec.blocks, rec.bytes, true
				p.Detail = "the next mount finds out which blocks"
			default:
				p.Blocks, p.Bytes = rec.blocks, rec.bytes
				p.Detail = fmt.Sprintf("%d blocks, %d bytes", rec.blocks, rec.bytes)
			}
		}
		fn(p)
	}
}

// Held tells why the next mount does not write the pending changes at
// once, "" if it does.
func (c *Fsck) Held() string {
	var s []string
	if pathExists(c.fs.pausePath()) || c.man != nil && c.man.Paused {
		s = append(s, "writing to backing is paused")
	}
	if h := c.fs.readHold(); h != nil {
		s = append(s, h.Error())
	}
	return strings.Join(s, "; ")
}
