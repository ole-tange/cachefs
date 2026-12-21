// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Journal operations. Namespace ops are replayed against the backing
// directory in order. OpData means "upload the dirty blocks (and size)
// of the file that, at this point in the journal, lives at P".
const (
	OpMkdir    = "mkdir"
	OpMknod    = "mknod" // regular files (create), fifos, devices, sockets
	OpSymlink  = "symlink"
	OpLink     = "link"
	OpUnlink   = "unlink"
	OpRmdir    = "rmdir"
	OpRename   = "rename"
	OpChmod    = "chmod"
	OpChown    = "chown"
	OpUtimes   = "utimes"
	OpSetxattr = "setxattr"
	OpRmxattr  = "rmxattr"
	OpData     = "data"
	OpNoop     = "noop" // a record cancelled by compaction
)

// Record is one journal entry. Paths are relative to the root of the
// file system ("" is the root itself).
type Record struct {
	Seq   uint64 `json:"s"`
	Time  int64  `json:"t"`
	Op    string `json:"o"`
	P     string `json:"p"`
	P2    string `json:"p2,omitempty"`
	Mode  uint32 `json:"m,omitempty"`
	Rdev  uint64 `json:"r,omitempty"`
	Uid   int    `json:"u,omitempty"`
	Gid   int    `json:"g,omitempty"`
	Flags uint32 `json:"f,omitempty"`
	Ino   uint64 `json:"i,omitempty"`
	Gen   uint64 `json:"gn,omitempty"`
	// Pd and P2d are the cache inodes of the directories holding P and
	// P2, so the flusher can update their backing snapshots.
	Pd    uint64 `json:"pd,omitempty"`
	P2d   uint64 `json:"p2d,omitempty"`
	Name  string `json:"n,omitempty"`
	Val   []byte `json:"v,omitempty"`
	Atime int64  `json:"at,omitempty"`
	Mtime int64  `json:"mt,omitempty"`
	AOmit bool   `json:"ao,omitempty"`
	MOmit bool   `json:"mo,omitempty"`
	// NW: the rename target did not exist (a new name). Only then can
	// the rename be merged with a later one.
	NW bool `json:"nw,omitempty"`

	// In memory only, for the parallel flusher.
	state     int       // recIdle, recRunning or recApplied
	notBefore time.Time // retry after an error
	retries   int
}

const (
	recIdle = iota
	recRunning
	recApplied // applied, waiting for older records before it is popped
)

// Journal is an append-only log of operations that still have to be
// applied to the backing directory. Records with Seq <= applied have
// been applied. The pending records are kept in memory as well; they
// are needed to translate current paths to backing paths.
type Journal struct {
	mu      sync.Mutex
	cond    *sync.Cond
	f       *os.File
	w       *bufio.Writer
	posPath string
	path    string
	nextSeq uint64
	applied uint64
	pending []*Record
	// renames counts pending rename records, so translation can be
	// skipped in the common case.
	renames int
	// dataPend counts the data records per inode not popped yet.
	dataPend map[uint64]int
	dirtyW   bool  // buffered data not yet written+fsynced
	closing  bool  // WaitChange returns at once
	merged   int64 // records saved by compaction
	// applying holds the backing paths of the namespace record the
	// flusher is applying; readers holds the backing paths in use by
	// readers. A reader and the flusher never work on related paths at
	// the same time, unrelated ones proceed in parallel.
	applying map[uint64][]string
	readers  map[string]int
	// done holds seqs applied out of order (journal.done), so they are
	// not applied again after a restart.
	doneF    *os.File
	donePath string
}

func OpenJournal(dir string) (*Journal, error) {
	j := &Journal{
		path:    filepath.Join(dir, "journal"),
		posPath: filepath.Join(dir, "journal.pos"),
	}
	j.cond = sync.NewCond(&j.mu)
	if b, err := os.ReadFile(j.posPath); err == nil {
		v, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
		if err != nil {
			return nil, fmt.Errorf("bad journal.pos: %v", err)
		}
		j.applied = v
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	j.nextSeq = j.applied + 1
	j.donePath = filepath.Join(dir, "journal.done")
	doneSet := map[uint64]bool{}
	if b, err := os.ReadFile(j.donePath); err == nil {
		for _, l := range strings.Fields(string(b)) {
			if v, err := strconv.ParseUint(l, 10, 64); err == nil {
				doneSet[v] = true
			}
		}
	}

	// Load records not yet applied. A torn last line (crash in the
	// middle of an append) is ignored.
	bySeq := map[uint64]int{}
	if f, err := os.Open(j.path); err == nil {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<26)
		for sc.Scan() {
			var r Record
			if err := json.Unmarshal(sc.Bytes(), &r); err != nil {
				break
			}
			if r.Seq >= j.nextSeq {
				j.nextSeq = r.Seq + 1
			}
			if r.Seq > j.applied {
				rr := r
				if i, ok := bySeq[r.Seq]; ok {
					// A compacted record replaces its first version.
					j.pending[i] = &rr
					continue
				}
				bySeq[r.Seq] = len(j.pending)
				j.pending = append(j.pending, &rr)
			}
		}
		f.Close()
	}
	// Compact what is left from the last run.
	loaded := j.pending
	j.pending = nil
	for _, r := range loaded {
		if r.Op == OpNoop || doneSet[r.Seq] {
			continue
		}
		if !j.compact(r) {
			j.pending = append(j.pending, r)
		}
	}
	j.renames = 0
	j.dataPend = map[uint64]int{}
	for _, r := range j.pending {
		if r.Op == OpRename {
			j.renames++
		}
		if r.Op == OpData {
			j.dataPend[r.Ino]++
		}
	}

	// Rewrite the journal with only the pending records so a torn
	// tail is removed before we start appending.
	tmp := j.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return nil, err
	}
	w := bufio.NewWriter(f)
	for _, r := range j.pending {
		b, _ := json.Marshal(r)
		w.Write(b)
		w.WriteByte('\n')
	}
	if err := w.Flush(); err != nil {
		return nil, err
	}
	if err := f.Sync(); err != nil {
		return nil, err
	}
	f.Close()
	if err := os.Rename(tmp, j.path); err != nil {
		return nil, err
	}
	// The records it listed are gone from the rewritten journal.
	if err := os.Truncate(j.donePath, 0); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	j.f, err = os.OpenFile(j.path, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return nil, err
	}
	j.w = bufio.NewWriterSize(j.f, 256<<10)
	return j, nil
}

// Append adds a record. The record is written to the OS page cache
// immediately; Sync makes it durable.
func (j *Journal) Append(r *Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	r.Time = time.Now().UnixNano()
	if !noCompactOnAppend && j.compact(r) {
		// The merged record was rewritten instead.
		j.cond.Broadcast()
		return nil
	}
	r.Seq = j.nextSeq
	j.nextSeq++
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	j.w.Write(b)
	j.w.WriteByte('\n')
	if err := j.w.Flush(); err != nil {
		return err
	}
	j.dirtyW = true
	j.pending = append(j.pending, r)
	if r.Op == OpData {
		if j.dataPend == nil {
			j.dataPend = map[uint64]int{}
		}
		j.dataPend[r.Ino]++
	}
	if r.Op == OpRename {
		j.renames++
	}
	j.cond.Broadcast()
	return nil
}

// related reports whether paths a and b are the same or one is inside
// the other.
func related(a, b string) bool {
	if a == b {
		return true
	}
	if len(a) < len(b) {
		a, b = b, a
	}
	return b == "" || strings.HasPrefix(a, b) && a[len(b)] == '/'
}

func touches(r *Record, p string) bool {
	if related(r.P, p) {
		return true
	}
	return r.P2 != "" && related(r.P2, p)
}

// noCompactOnAppend is for tests: journals of older versions were not
// compacted when written, only when loaded.
var noCompactOnAppend bool

// compactWindow bounds how far back a merge partner is searched.
const compactWindow = 20000

// compact tries to fold rename r (B -> C) into the record that put the
// object at B: a create at B becomes a create at C, a rename A -> B
// becomes A -> C, and C -> B followed by B -> C cancels out. This is only
// done when no record in between touches A, B or C (or anything inside
// or above them), so nobody could have seen the difference, and when B
// was a new name, so the earlier rename did not replace anything there.
// It reports whether r was absorbed. Caller holds j.mu.
func (j *Journal) compact(r *Record) bool {
	if r.Op == OpUnlink || r.Op == OpRmdir {
		return j.compactRemove(r)
	}
	if r.Op != OpRename || r.Flags != 0 || r.P == r.P2 {
		return false
	}
	b, c := r.P, r.P2
	lo := len(j.pending) - compactWindow
	if lo < 0 {
		lo = 0
	}
	for i := len(j.pending) - 1; i >= lo; i-- {
		k := j.pending[i]
		if k.state != recIdle {
			return false
		}
		if !touches(k, b) && !touches(k, c) {
			continue
		}
		var a string
		switch {
		case k.Op == OpRename && k.Flags == 0 && k.P2 == b && k.NW:
			a = k.P
		case (k.Op == OpMknod || k.Op == OpMkdir || k.Op == OpSymlink) && k.P == b && r.NW:
			// A create cannot replace an existing C.
		default:
			return false
		}
		if a != "" {
			for _, x := range j.pending[i+1:] {
				if touches(x, a) {
					return false
				}
			}
		}
		if a == c {
			// C -> B -> C: back where it was, B never existed.
			j.pending = append(j.pending[:i], j.pending[i+1:]...)
			j.renames--
			j.merged += 2
			j.rewrite(&Record{Seq: k.Seq, Time: k.Time, Op: OpNoop})
			return true
		}
		if a != "" {
			k.P2 = c
			k.P2d = r.P2d
			k.NW = r.NW
		} else {
			k.P = c
			k.Pd = r.P2d
		}
		if r.Ino != 0 {
			k.Ino = r.Ino
		}
		j.merged++
		j.rewrite(k)
		return true
	}
	return false
}

// compactRemove handles unlink/rmdir r: if the object it removes was
// put there by a record still waiting in the queue, it never needs to
// exist in backing, and that record, r and everything in between that
// is only about the object go. "seq 153 > tmp/153; rm tmp/153" then
// costs nothing to flush, also when the file was renamed or its
// directory was moved in between.
//
// The object is followed back through the journal by its path, which
// is exact as the journal's order is the cache's order: a rename that
// moved it (or a directory above it) gives the path it had before.
// Its inode, where the records have one, must agree. Walking back from
// r, a record that touches the object's path at that point
//
//   - changes the object (data, chmod, chown, utimes, xattrs): dropped
//   - moved the object there (rename X -> P onto a new name): dropped,
//     the object was at X before
//   - moved a directory above it: kept, the object was below the old
//     name before
//   - changes a directory above it (chmod, utimes, ...): kept
//   - created it (mknod/symlink for unlink, mkdir for rmdir): dropped,
//     and the search ends: the object never reaches backing
//   - linked it there (link P -> X, for unlink): if no change of the
//     object was in between, only this name never needs to exist: the
//     link and the renames of the name go, the file stays under X
//
// Anything else means no: a hard link to the object (the unlink only
// removes one name), a rename that replaced something or swapped two
// objects, records inside a removed directory, a record already
// running or done (the create is on its way to backing, so the
// removal must follow it), or a record about the same inode under a
// name not followed. The only trace left in backing is that the
// directory the object was in does not get a new mtime.
// It reports whether r was absorbed. Caller holds j.mu.
func (j *Journal) compactRemove(r *Record) bool {
	cur := r.P
	ino := r.Ino
	create := OpMknod
	if r.Op == OpRmdir {
		create = OpMkdir
	}
	sameIno := func(k *Record) bool {
		return ino == 0 || k.Ino == 0 || k.Ino == ino
	}
	lo := len(j.pending) - compactWindow
	if lo < 0 {
		lo = 0
	}
	var drop []int     // descending order
	changed := false   // drop has a change of the object
	renamed := false   // drop has a rename
	elsewhere := false // a record about the inode under another name
	for i := len(j.pending) - 1; i >= lo; i-- {
		k := j.pending[i]
		if !touches(k, cur) {
			if ino != 0 && k.Ino == ino {
				elsewhere = true
			}
			continue
		}
		if k.state != recIdle {
			return false
		}
		switch {
		case k.P == cur && k.P2 == "" && isChange(k.Op):
			if !sameIno(k) {
				return false
			}
			drop = append(drop, i)
			changed = true
		case k.Op == OpRename && k.P2 == cur:
			// Not onto an existing object (it would have to be
			// removed instead), not a swap (the other object moves
			// too).
			if !plainRename(k) || !k.NW || related(k.P, cur) || !sameIno(k) {
				return false
			}
			drop = append(drop, i)
			renamed = true
			cur = k.P
		case k.Op == OpRename && strictlyBelow(cur, k.P2):
			// A directory above it was moved.
			if !plainRename(k) || related(k.P, cur) {
				return false
			}
			cur, _ = replacePrefix(cur, k.P2, k.P)
		case k.P2 == "" && strictlyBelow(cur, k.P) && isChange(k.Op) && k.Op != OpData:
			// A change of a directory above it.
		case k.P == cur && k.P2 == "" && (k.Op == create || k.Op == OpSymlink && r.Op == OpUnlink):
			// Created here. A hard link made under a name we did not
			// follow would show up with the same inode.
			if elsewhere || !sameIno(k) {
				return false
			}
			drop = append(drop, i)
			j.cancel(drop, renamed)
			return true
		case k.Op == OpLink && k.P == cur && r.Op == OpUnlink:
			// A second name, removed again. The file itself stays
			// (under k.P2), so a change of it made via this name must
			// still reach backing.
			if changed || !sameIno(k) {
				return false
			}
			drop = append(drop, i)
			j.cancel(drop, renamed)
			return true
		default:
			return false
		}
	}
	return false
}

// cancel drops the pending records at idx (descending; the last one
// put the object there) together with the record being appended.
//
// The noops are written in one write. Should only a part of it survive
// a crash, what is left must still be replayable. Changes of a missing
// file are harmless, so the create is cancelled first. But a rename of
// a missing file never succeeds, so when renames are among them, the
// create goes last: a crash may then leave an object nobody removes,
// but not a record that blocks the journal. Caller holds j.mu.
func (j *Journal) cancel(idx []int, originLast bool) {
	var b []byte
	add := func(x *Record) {
		l, _ := json.Marshal(&Record{Seq: x.Seq, Time: x.Time, Op: OpNoop})
		b = append(append(b, l...), '\n')
	}
	origin := idx[len(idx)-1]
	if !originLast {
		add(j.pending[origin])
	}
	for _, d := range idx[:len(idx)-1] {
		add(j.pending[d]) // newest first
	}
	if originLast {
		add(j.pending[origin])
	}
	j.rewriteRaw(b)
	for _, d := range idx {
		x := j.pending[d]
		if x.Op == OpData && j.dataPend != nil {
			if j.dataPend[x.Ino]--; j.dataPend[x.Ino] <= 0 {
				delete(j.dataPend, x.Ino)
			}
		}
		if x.Op == OpRename {
			j.renames--
		}
		j.pending = append(j.pending[:d], j.pending[d+1:]...)
	}
	j.merged += int64(len(idx) + 1)
}

// isChange reports whether op changes an object without changing any
// name.
func isChange(op string) bool {
	switch op {
	case OpData, OpChmod, OpChown, OpUtimes, OpSetxattr, OpRmxattr:
		return true
	}
	return false
}

// plainRename reports whether rename r only moves one object (no swap,
// no whiteout). RENAME_NOREPLACE moves only onto a new name.
func plainRename(r *Record) bool {
	return r.Flags&^renameNoreplace == 0
}

// strictlyBelow reports whether p lies inside directory d.
func strictlyBelow(p, d string) bool {
	return p != d && related(p, d) && len(p) > len(d)
}

// rewrite appends a new version of an already written record; the
// loader keeps the last version of each seq. Caller holds j.mu.
func (j *Journal) rewrite(r *Record) {
	b, _ := json.Marshal(r)
	j.rewriteRaw(append(b, '\n'))
}

// rewriteRaw writes lines of rewritten records. The writer's buffer is
// empty here (every write is flushed at once), so this is a single
// write. Caller holds j.mu.
func (j *Journal) rewriteRaw(b []byte) {
	if j.w == nil {
		return // loading; the journal is rewritten afterwards
	}
	j.w.Write(b)
	j.w.Flush()
	j.dirtyW = true
}

// Next picks the oldest record that can be applied now: it is idle,
// not waiting for a retry, eligible (flush delay, pause), and touches
// no path that an older record not yet applied touches, nor one a
// reader uses. It is marked running. Only the first window records are
// considered. nil if there is none.
func (j *Journal) Next(window int, eligible func(*Record) bool) *Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	now := time.Now()
	var blockers []string
	// Records about one object go in journal order even under
	// different names (hard links): two uploads of one file must not
	// overlap.
	var inos map[uint64]bool
	block := func(r *Record) {
		if r.Ino != 0 {
			if inos == nil {
				inos = map[uint64]bool{}
			}
			inos[r.Ino] = true
		}
		blockers = append(blockers, r.P)
		if r.P2 != "" {
			blockers = append(blockers, r.P2)
		}
	}
	for i, r := range j.pending {
		if i >= window {
			break
		}
		switch r.state {
		case recApplied:
			continue
		case recRunning:
			block(r)
			continue
		}
		if !eligible(r) {
			break
		}
		if now.Before(r.notBefore) || r.Ino != 0 && inos[r.Ino] || relatedAny(r.P, blockers) || r.P2 != "" && relatedAny(r.P2, blockers) {
			block(r)
			continue
		}
		paths := []string{r.P}
		if r.P2 != "" {
			paths = append(paths, r.P2)
		}
		busy := false
		if r.Op != OpData {
			for p := range j.readers {
				if relatedAny(p, paths) {
					busy = true
					break
				}
			}
		}
		if busy {
			block(r)
			continue
		}
		r.state = recRunning
		if r.Op != OpData {
			if j.applying == nil {
				j.applying = map[uint64][]string{}
			}
			j.applying[r.Seq] = paths
		}
		return r
	}
	return nil
}

// Done ends a Next. On success the record counts as applied; records
// are popped from the head as soon as all older ones are applied. On
// failure it becomes idle again and is retried after backoff.
func (j *Journal) Done(r *Record, err error, backoff time.Duration) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	defer j.cond.Broadcast()
	delete(j.applying, r.Seq)
	if err != nil {
		r.state = recIdle
		r.notBefore = time.Now().Add(backoff)
		return nil
	}
	r.state = recApplied
	if len(j.pending) == 0 || j.pending[0] != r {
		// Out of order: remember it in case we restart before the
		// older records are done.
		if j.doneF == nil {
			f, err := os.OpenFile(j.donePath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			j.doneF = f
		}
		if _, err := fmt.Fprintf(j.doneF, "%d\n", r.Seq); err != nil {
			return err
		}
	}
	popped := false
	for len(j.pending) > 0 && j.pending[0].state == recApplied {
		h := j.pending[0]
		j.pending[0] = nil
		j.pending = j.pending[1:]
		if h.Op == OpRename {
			j.renames--
		}
		if h.Op == OpData {
			if j.dataPend[h.Ino]--; j.dataPend[h.Ino] <= 0 {
				delete(j.dataPend, h.Ino)
			}
		}
		j.applied = h.Seq
		popped = true
	}
	if !popped {
		return nil
	}
	if err := writeFileAtomic(j.posPath, []byte(strconv.FormatUint(j.applied, 10)+"\n")); err != nil {
		return err
	}
	if len(j.pending) == 0 {
		// Everything is applied; start over with empty files.
		j.w.Flush()
		if err := j.f.Truncate(0); err != nil {
			return err
		}
		if j.doneF != nil {
			j.doneF.Truncate(0)
		}
		j.pending = nil
	}
	return nil
}

// Running returns the number of records being applied.
func (j *Journal) Running() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	n := 0
	for _, r := range j.pending {
		if r.state == recRunning {
			n++
		}
	}
	return n
}

// Merged returns how many records compaction has saved.
func (j *Journal) Merged() int64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.merged
}

// Sync makes all appended records durable.
func (j *Journal) Sync() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.dirtyW {
		return nil
	}
	if err := j.w.Flush(); err != nil {
		return err
	}
	if err := j.f.Sync(); err != nil {
		return err
	}
	j.dirtyW = false
	return nil
}

// Head returns the oldest pending record, or nil.
func (j *Journal) Head() *Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.pending) == 0 {
		return nil
	}
	return j.pending[0]
}

// Stats returns the number of pending records, how many of them are
// data uploads, and the time of the oldest.
func (j *Journal) Stats() (n, data int, oldest time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if r.Op == OpData {
			data++
		}
	}
	if len(j.pending) > 0 {
		oldest = time.Unix(0, j.pending[0].Time)
	}
	return len(j.pending), data, oldest
}

// LastSeq returns the sequence number of the newest record.
func (j *Journal) LastSeq() uint64 {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.nextSeq - 1
}

// PendingCount returns the number of records not yet applied.
func (j *Journal) PendingCount() int {
	j.mu.Lock()
	defer j.mu.Unlock()
	return len(j.pending)
}

// WaitChange blocks until the journal changes or the timeout passes.
func (j *Journal) WaitChange(d time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closing {
		return
	}
	t := time.AfterFunc(d, func() {
		j.mu.Lock()
		j.cond.Broadcast()
		j.mu.Unlock()
	})
	j.cond.Wait()
	t.Stop()
}

// ToBacking translates a current path (relative to the root) to the
// path where the same object lives in the backing directory, by undoing
// pending renames, newest first. ok is false if the object does not
// exist in the backing directory yet (it was created locally).
func (j *Journal) ToBacking(p string) (string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.toBackingLocked(p)
}

func relatedAny(p string, ps []string) bool {
	for _, q := range ps {
		if related(p, q) {
			return true
		}
	}
	return false
}

// TryAcquire translates rel to its backing path and registers it as in
// use, unless the flusher is changing a related path (busy; call
// WaitApply and try again). Release the path with Release(brel).
func (j *Journal) TryAcquire(rel string) (brel string, ok, busy bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	brel, ok = j.toBackingLocked(rel)
	if !ok {
		return "", false, false
	}
	for _, ps := range j.applying {
		if relatedAny(brel, ps) {
			return "", false, true
		}
	}
	if j.readers == nil {
		j.readers = map[string]int{}
	}
	j.readers[brel]++
	return brel, true, false
}

// Acquire is TryAcquire that waits while the path is busy.
func (j *Journal) Acquire(rel string) (string, bool) {
	for {
		brel, ok, busy := j.TryAcquire(rel)
		if !busy {
			return brel, ok
		}
		j.WaitApply()
	}
}

func (j *Journal) Release(brel string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.readers[brel]--; j.readers[brel] <= 0 {
		delete(j.readers, brel)
	}
	j.cond.Broadcast()
}

// WaitApply waits until a namespace record being applied finishes.
func (j *Journal) WaitApply() {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.applying) > 0 && !j.closing {
		j.cond.Wait()
	}
}

func (j *Journal) toBackingLocked(p string) (string, bool) {
	if len(j.pending) == 0 {
		return p, true
	}
	for i := len(j.pending) - 1; i >= 0; i-- {
		r := j.pending[i]
		if r.state == recApplied {
			continue // already in backing
		}
		switch r.Op {
		case OpRename:
			if r.Flags&renameExchange != 0 {
				if q, ok := replacePrefix(p, r.P2, r.P); ok {
					p = q
				} else if q, ok := replacePrefix(p, r.P, r.P2); ok {
					p = q
				}
			} else if q, ok := replacePrefix(p, r.P2, r.P); ok {
				p = q
			}
		case OpLink:
			// P is the new name, P2 the existing file it links to.
			if p == r.P {
				p = r.P2
			}
		case OpMkdir, OpMknod, OpSymlink:
			if _, ok := replacePrefix(p, r.P, r.P); ok {
				return "", false
			}
		}
	}
	return p, true
}

// Survives follows a backing path forward through the pending records.
// It returns the path the object will have once they are applied, or
// false if a pending record removes it.
func (j *Journal) Survives(p string) (string, bool) {
	j.mu.Lock()
	defer j.mu.Unlock()
	for _, r := range j.pending {
		if r.state == recApplied {
			continue
		}
		switch r.Op {
		case OpUnlink, OpRmdir:
			if _, ok := replacePrefix(p, r.P, r.P); ok {
				return "", false
			}
		case OpRename:
			if r.Flags&renameExchange != 0 {
				if q, ok := replacePrefix(p, r.P, r.P2); ok {
					p = q
				} else if q, ok := replacePrefix(p, r.P2, r.P); ok {
					p = q
				}
			} else if q, ok := replacePrefix(p, r.P, r.P2); ok {
				p = q
			} else if _, ok := replacePrefix(p, r.P2, r.P2); ok {
				return "", false // replaced by the rename
			}
		}
	}
	return p, true
}

// Shutdown makes current and future WaitChange calls return at once.
func (j *Journal) Shutdown() {
	j.mu.Lock()
	j.closing = true
	j.cond.Broadcast()
	j.mu.Unlock()
}

func (j *Journal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.w.Flush()
	j.f.Sync()
	if j.doneF != nil {
		j.doneF.Close()
	}
	return j.f.Close()
}

// replacePrefix replaces the path prefix old with new in p, if p is old
// or lies below old.
func replacePrefix(p, old, new string) (string, bool) {
	if p == old {
		return new, true
	}
	if old == "" {
		return joinPath(new, p), true
	}
	if strings.HasPrefix(p, old+"/") {
		return joinPath(new, p[len(old)+1:]), true
	}
	return "", false
}

func joinPath(a, b string) string {
	if a == "" {
		return b
	}
	if b == "" {
		return a
	}
	return a + "/" + b
}

func writeFileAtomic(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Readers lists the backing paths readers hold right now (at most 5).
func (j *Journal) Readers() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []string
	for p := range j.readers {
		out = append(out, strconv.Quote(p))
	}
	sort.Strings(out)
	if len(out) > 5 {
		out = append(out[:5], "...")
	}
	return out
}

// HasData reports whether a data record for inode ino is not done yet.
func (j *Journal) HasData(ino uint64) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.dataPend[ino] > 0
}
