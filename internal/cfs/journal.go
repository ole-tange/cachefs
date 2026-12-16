package cfs

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
}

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
	dirtyW  bool // buffered data not yet written+fsynced
	closing bool // WaitChange returns at once
	// inflight is the seq of the record the flusher took last; it and
	// older records are never changed by compaction.
	inflight uint64
	merged   int64 // records saved by compaction
	// applying holds the backing paths of the namespace record the
	// flusher is applying; readers holds the backing paths in use by
	// readers. A reader and the flusher never work on related paths at
	// the same time, unrelated ones proceed in parallel.
	applying []string
	readers  map[string]int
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
		if r.Op == OpNoop {
			continue
		}
		if !j.compact(r) {
			j.pending = append(j.pending, r)
		}
	}
	j.renames = 0
	for _, r := range j.pending {
		if r.Op == OpRename {
			j.renames++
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
	if j.compact(r) {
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
		if k.Seq <= j.inflight {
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

// rewrite appends a new version of an already written record; the
// loader keeps the last version of each seq. Caller holds j.mu.
func (j *Journal) rewrite(r *Record) {
	if j.w == nil {
		return // loading; the journal is rewritten afterwards
	}
	b, _ := json.Marshal(r)
	j.w.Write(b)
	j.w.WriteByte('\n')
	j.w.Flush()
	j.dirtyW = true
}

// Take returns the oldest pending record and protects it from
// compaction while the flusher applies it.
func (j *Journal) Take() *Record {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.pending) == 0 {
		return nil
	}
	j.inflight = j.pending[0].Seq
	return j.pending[0]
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

// Pop marks the head record as applied. When the journal becomes
// empty it is truncated.
func (j *Journal) Pop(r *Record) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.pending) == 0 || j.pending[0] != r {
		return fmt.Errorf("journal: pop of non-head record %d", r.Seq)
	}
	j.pending[0] = nil
	j.pending = j.pending[1:]
	if r.Op == OpRename {
		j.renames--
	}
	j.applied = r.Seq
	if err := writeFileAtomic(j.posPath, []byte(strconv.FormatUint(j.applied, 10)+"\n")); err != nil {
		return err
	}
	if len(j.pending) == 0 {
		// Everything is applied; start over with an empty file.
		j.w.Flush()
		if err := j.f.Truncate(0); err != nil {
			return err
		}
		j.pending = nil
	}
	j.cond.Broadcast()
	return nil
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
	if relatedAny(brel, j.applying) {
		return "", false, true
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

// WaitApply waits until the flusher finishes the namespace record it
// is applying.
func (j *Journal) WaitApply() {
	j.mu.Lock()
	defer j.mu.Unlock()
	for len(j.applying) > 0 && !j.closing {
		j.cond.Wait()
	}
}

// BeginApply marks the paths of r as being changed in backing and waits
// for readers of related paths to finish.
func (j *Journal) BeginApply(r *Record) {
	j.mu.Lock()
	defer j.mu.Unlock()
	paths := []string{r.P}
	if r.P2 != "" {
		paths = append(paths, r.P2)
	}
	// The paths are only claimed once no reader uses a related one, so
	// a reader that acquires more paths while holding one never waits
	// for us.
	for {
		busy := false
		for p := range j.readers {
			if relatedAny(p, paths) {
				busy = true
				break
			}
		}
		if !busy || j.closing {
			j.applying = paths
			return
		}
		j.cond.Wait()
	}
}

// EndApply ends BeginApply, after the record was popped (or failed).
func (j *Journal) EndApply() {
	j.mu.Lock()
	j.applying = nil
	j.cond.Broadcast()
	j.mu.Unlock()
}

func (j *Journal) toBackingLocked(p string) (string, bool) {
	if len(j.pending) == 0 {
		return p, true
	}
	for i := len(j.pending) - 1; i >= 0; i-- {
		r := j.pending[i]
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
