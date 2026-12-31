// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// The control directory (default "/.cachefs") is hidden from listings.
// It holds:
//
//	sync    writes everything to the backing directory and waits until it
//	        is done (the "magic button"); works while paused too, but not
//	        while the changes are held (hold.go)
//	flush   starts writing everything in the background and returns at
//	        once
//	pause   pauses writing to the backing directory (kept across
//	        remounts)
//	resume  resumes writing, or releases a hold
//
// These four are the action files. Reading must never change anything, so
// they act when they are changed: by touch, > or a write (see ctlRun).
// Reading one tells what it does and how it went the last time. The others
// show something:
//
//	status  counters
//	version version of the running binary
//	stacks  goroutine dump
//	lru     the cached data in LRU order, next to be evicted first:
//	        Start (MiB into the file), Size (MiB cached) and Name, one
//	        line per run of extents of one file that follow each other
//	        both in the LRU and in the file (see lrulist.go)
//	full    a directory with the files that are completely in the cache
//	        (full.go)
//	prefetch
//	        prefetch settings as key=value lines; writing key=value
//	        lines changes them (EINVAL and no change on a bad line)
//	list-open-files
//	        a Perl program that lists what keeps the mount busy (see
//	        scripts/list-open-files); run it with sudo to see the
//	        processes of all users
const ctlIno = 1<<63 - 2

type ctlDir struct {
	fs.Inode
	cfs *FS
}

type ctlFile struct {
	fs.Inode
	cfs  *FS
	name string
}

var _ = (fs.NodeLookuper)((*ctlDir)(nil))
var _ = (fs.NodeReaddirer)((*ctlDir)(nil))
var _ = (fs.NodeGetattrer)((*ctlDir)(nil))
var _ = (fs.NodeOpener)((*ctlFile)(nil))
var _ = (fs.NodeGetattrer)((*ctlFile)(nil))

func (cfs *FS) ctlInode(ctx context.Context, parent *Node, out *fuse.EntryOut) *fs.Inode {
	out.Attr.Mode = syscall.S_IFDIR | 0555
	out.Attr.Ino = ctlIno
	return parent.NewInode(ctx, &ctlDir{cfs: cfs}, fs.StableAttr{Mode: syscall.S_IFDIR, Ino: ctlIno})
}

var ctlFiles = []string{"sync", "flush", "pause", "resume", "status", "version", "stacks", "prefetch", "list-open-files", "lru"}

// ctlFull is the directory of full files (full.go).
const ctlFull = "full"

// ctlWritable reports whether a control file can be written.
func ctlWritable(name string) bool { return name == "prefetch" || ctlIsAction(name) }

// ctlAttr fills in the attributes of a control file.
func (cfs *FS) ctlAttr(name string, a *fuse.Attr) {
	a.Mode = syscall.S_IFREG | 0444
	if name == "list-open-files" {
		a.Mode = syscall.S_IFREG | 0555
	}
	if ctlWritable(name) {
		// The user who mounted may change it.
		a.Mode = syscall.S_IFREG | 0644
		a.Uid, a.Gid = uint32(cfs.euid), uint32(cfs.egid)
	}
	if ctlIsAction(name) {
		// Everybody who can use the mount may use them.
		a.Mode = syscall.S_IFREG | 0666
	}
	a.Nlink = 1
}

func (d *ctlDir) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFDIR | 0555
	out.Ino = ctlIno
	out.Nlink = 3 // itself, its name and full/
	return 0
}

func (d *ctlDir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	if name == ctlFull {
		return d.cfs.fullDirInode(ctx, &d.Inode, "", out)
	}
	for i, n := range ctlFiles {
		if n == name {
			ino := uint64(ctlIno + 1 + i)
			d.cfs.ctlAttr(name, &out.Attr)
			out.Attr.Ino = ino
			out.Attr.Size = d.cfs.ctlSize(name)
			// The name may be cached for --ttl (a timeout of 0
			// means that to go-fuse); the size may not.
			out.SetAttrTimeout(ctlAttrTimeout)
			return d.NewInode(ctx, &ctlFile{cfs: d.cfs, name: name}, fs.StableAttr{Mode: syscall.S_IFREG, Ino: ino}), 0
		}
	}
	return nil, syscall.ENOENT
}

func (d *ctlDir) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	es := []fuse.DirEntry{{Name: ctlFull, Mode: syscall.S_IFDIR, Ino: fullDirIno("")}}
	for i, n := range ctlFiles {
		es = append(es, fuse.DirEntry{Name: n, Mode: syscall.S_IFREG, Ino: uint64(ctlIno + 1 + i)})
	}
	return fs.NewListDirStream(es), 0
}

func (f *ctlFile) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	f.cfs.ctlAttr(f.name, &out.Attr)
	if h, ok := fh.(*ctlHandle); ok {
		out.Size = uint64(len(h.data))
	} else {
		out.Size = f.cfs.ctlSize(f.name)
	}
	out.SetTimeout(ctlAttrTimeout)
	return 0
}

// ctlAttrTimeout is how long the kernel may keep the attributes of a
// control file. Their size changes with their content, and tail takes
// it from fstat or lseek(SEEK_END) and reads only up to it, so a size
// kept from an earlier stat cut the last line. go-fuse replaces a
// timeout of 0 by the mount's timeout (--ttl), so this is the smallest
// one above; the kernel rounds it up to one clock tick.
const ctlAttrTimeout = time.Nanosecond

// ctlActions tells what the action files do.
var ctlActions = map[string]string{
	"sync":   "write all changes to the backing directory and wait until it is done",
	"flush":  "write all changes to the backing directory in the background",
	"pause":  "stop writing to the backing directory",
	"resume": "write to the backing directory again, or write held changes",
}

// ctlIsAction reports whether name is an action file.
func ctlIsAction(name string) bool { return ctlActions[name] != "" }

// ctlState is what is known of the action files.
type ctlState struct {
	mu   sync.Mutex
	last map[string]string // by name: when it was run last, and the answer
	// writers are the handles open for writing. The value is true if a
	// write has nothing left to do.
	writers map[*ctlHandle]bool
}

// ctlText is the content of an action file. The answer has a line of its
// own after the time, so nobody takes an old "ok" for a new one.
func (cfs *FS) ctlText(name string) string {
	cfs.ctl.mu.Lock()
	defer cfs.ctl.mu.Unlock()
	last := cfs.ctl.last[name]
	if last == "" {
		last = "not run since the mount\n"
	}
	return "touch this file to " + ctlActions[name] + "\n" + last
}

// ctlRun runs an action file. The caller of touch or > only gets an error
// number, so the answer is kept for who reads the file, and an error is
// logged.
func (cfs *FS) ctlRun(name string) syscall.Errno {
	start := time.Now()
	var answer string
	var err error
	switch name {
	case "sync":
		if err = cfs.SyncAll(24 * time.Hour); err == nil {
			answer = fmt.Sprintf("ok %.3fs", time.Since(start).Seconds())
		}
	case "flush":
		cfs.FlushInBackground()
		answer = "flushing in background"
		if h := cfs.hold.Load(); h.decided() {
			err = fmt.Errorf("%v; %s", h, howToRelease)
		}
	case "pause":
		answer = "paused"
		err = cfs.SetPaused(true)
	case "resume":
		answer, err = cfs.Resume()
	}
	if err != nil {
		answer = fmt.Sprintf("error: %v", err)
		cfs.log.Printf("%s: %v", name, err)
	}
	cfs.ctl.mu.Lock()
	defer cfs.ctl.mu.Unlock()
	if cfs.ctl.last == nil {
		cfs.ctl.last = map[string]string{}
	}
	cfs.ctl.last[name] = fmt.Sprintf("last run %s:\n%s\n", start.Format(time.RFC3339), answer)
	if err != nil {
		return syscall.EIO
	}
	return 0
}

// ctlSize is the size shown for a control file. Reads are direct I/O,
// but some kernels and tools trust the size, so the others report their
// real length.
func (cfs *FS) ctlSize(name string) uint64 {
	if ctlIsAction(name) {
		return uint64(len(cfs.ctlText(name)))
	}
	switch name {
	case "status":
		return uint64(len(cfs.Status()))
	case "version":
		return uint64(len(VersionString()) + 1)
	case "stacks":
		return uint64(len(cfs.stackSnapshot(true)))
	case "prefetch":
		return uint64(len(cfs.PrefetchSettings()))
	case "list-open-files":
		return uint64(len(ListOpenFilesFor(cfs.cfg.MountPoint)))
	case "lru":
		return uint64(len(cfs.lruListSnapshot(true)))
	}
	return 0
}

var _ = (fs.NodeSetattrer)((*ctlFile)(nil))

// Setattr runs an action file when its size or time is set. That is all
// that > file and touch do, and some versions of touch do not even open the
// file. One command must run it only once: a second resume would release a
// hold that the user was not told of. So opening it does nothing, and what
// is written after > (echo 1 > resume) does nothing more: the kernel sends
// the truncation of > after the open, from the same thread.
//
// For the other files it only lets "echo key=value > prefetch" truncate the
// file first; it changes nothing.
func (f *ctlFile) Setattr(ctx context.Context, fh fs.FileHandle, in *fuse.SetAttrIn, out *fuse.AttrOut) syscall.Errno {
	if !ctlWritable(f.name) {
		return syscall.EPERM
	}
	if ctlIsAction(f.name) {
		if in.Valid&(fuse.FATTR_MODE|fuse.FATTR_UID|fuse.FATTR_GID) != 0 {
			return syscall.EPERM
		}
		if in.Valid&(fuse.FATTR_SIZE|fuse.FATTR_ATIME|fuse.FATTR_MTIME) != 0 {
			c := &f.cfs.ctl
			c.mu.Lock()
			for h := range c.writers {
				if h.name == f.name && h.pid == in.Pid {
					c.writers[h] = true
				}
			}
			c.mu.Unlock()
			if e := f.cfs.ctlRun(f.name); e != 0 {
				return e
			}
		}
	}
	return f.Getattr(ctx, fh, out)
}

// The content is produced at open and read with direct I/O. The
// kernel's attributes are dropped, so the size that fstat and
// lseek(SEEK_END) see on the new file is that of its content (Getattr
// with a handle), not one shown before the open (within a clock tick of
// ctlAttrTimeout).
func (f *ctlFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	if flags&syscall.O_ACCMODE != syscall.O_RDONLY && !ctlWritable(f.name) {
		return nil, 0, syscall.EACCES
	}
	var content string
	switch f.name {
	case "sync", "flush", "pause", "resume":
		h := &ctlHandle{data: []byte(f.cfs.ctlText(f.name))}
		if flags&syscall.O_ACCMODE != syscall.O_RDONLY {
			f.cfs.ctlWriter(ctx, f.name, h)
		}
		f.NotifyContent(-1, 0)
		return h, fuse.FOPEN_DIRECT_IO, 0
	case "status":
		content = f.cfs.Status()
	case "version":
		content = VersionString() + "\n"
	case "stacks":
		content = f.cfs.stackSnapshot(false)
	case "list-open-files":
		content = ListOpenFilesFor(f.cfs.cfg.MountPoint)
	case "lru":
		content = f.cfs.lruListSnapshot(false)
	case "prefetch":
		h := &ctlHandle{data: []byte(f.cfs.PrefetchSettings())}
		h.write = func(b []byte) syscall.Errno {
			if err := f.cfs.SetPrefetch(string(b)); err != nil {
				f.cfs.log.Printf("prefetch settings: %v", err)
				return syscall.EINVAL
			}
			return 0
		}
		f.NotifyContent(-1, 0)
		return h, fuse.FOPEN_DIRECT_IO, 0
	}
	// A negative offset drops only the attributes.
	f.NotifyContent(-1, 0)
	return &ctlHandle{data: []byte(content)}, fuse.FOPEN_DIRECT_IO, 0
}

// ctlWriter makes the first write to h run action file name (>> file),
// unless the file was truncated for it.
func (cfs *FS) ctlWriter(ctx context.Context, name string, h *ctlHandle) {
	c := &cfs.ctl
	h.name = name
	if caller, ok := fuse.FromContext(ctx); ok {
		h.pid = caller.Pid
	}
	h.write = func([]byte) syscall.Errno {
		c.mu.Lock()
		done := c.writers[h]
		c.writers[h] = true
		c.mu.Unlock()
		if done {
			return 0
		}
		return cfs.ctlRun(name)
	}
	h.release = func() {
		c.mu.Lock()
		delete(c.writers, h)
		c.mu.Unlock()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.writers == nil {
		c.writers = map[*ctlHandle]bool{}
	}
	c.writers[h] = false
}

type ctlHandle struct {
	data    []byte
	write   func([]byte) syscall.Errno // nil: read only
	release func()                     // nil: nothing to do
	name    string                     // of an action file open for writing
	pid     uint32                     // the thread that opened it
}

var _ = (fs.FileReader)((*ctlHandle)(nil))
var _ = (fs.FileWriter)((*ctlHandle)(nil))
var _ = (fs.FileReleaser)((*ctlHandle)(nil))

func (h *ctlHandle) Release(ctx context.Context) syscall.Errno {
	if h.release != nil {
		h.release()
	}
	return 0
}

// Write applies the key=value lines of one write call at once, or runs an
// action file.
func (h *ctlHandle) Write(ctx context.Context, data []byte, off int64) (uint32, syscall.Errno) {
	if h.write == nil {
		return 0, syscall.EBADF
	}
	if e := h.write(data); e != 0 {
		return 0, e
	}
	return uint32(len(data)), 0
}

func (h *ctlHandle) Read(ctx context.Context, dest []byte, off int64) (fuse.ReadResult, syscall.Errno) {
	if off >= int64(len(h.data)) {
		return fuse.ReadResultData(nil), 0
	}
	end := off + int64(len(dest))
	if end > int64(len(h.data)) {
		end = int64(len(h.data))
	}
	return fuse.ReadResultData(h.data[off:end]), 0
}

// Status returns the counters shown in the status file.
func (cfs *FS) Status() string {
	ferr := cfs.flushError()
	cfs.statesMu.Lock()
	nstates := len(cfs.states)
	cfs.statesMu.Unlock()
	n, data, oldest := cfs.j.Stats()
	age := 0.0
	if n > 0 {
		age = time.Since(oldest).Seconds()
	}
	head := cfs.j.Head()
	held := cfs.hold.Load()
	flushing := n > 0 && held == nil && cfs.backingHere() && (cfs.forceFlush.Load() > 0 || head != nil && head.Seq <= cfs.flushUntil.Load() ||
		!cfs.paused.Load() && cfs.backingAwake() && age >= cfs.cfg.FlushDelay.Seconds())
	var b strings.Builder
	p := func(k string, v any) { fmt.Fprintf(&b, "%-20s %v\n", k, v) }
	p("version", VersionString())
	p("paused", cfs.paused.Load())
	if held != nil {
		s := held.Error()
		if held.decided() {
			s += "; " + howToRelease
		}
		p("held", s)
	}
	if a := cfs.away.Load(); a != nil {
		p("backing_gone", a.why)
	}
	if lost := lostFiles(cfs.cfg.CacheDir); len(lost) > 0 {
		p("lost_changes", fmt.Sprintf("set aside by cachefs fsck: see list.txt in %s, and remove it when it is not needed", strings.Join(lost, " and ")))
	}
	if cfs.moved != "" {
		p("moved", "rekeyed at this mount: "+cfs.moved)
	}
	if cfs.cfg.Nearline {
		if left := cfs.awakeLeft(); left > 0 {
			p("nearline", fmt.Sprintf("awake %.0fs more", left.Seconds()))
		} else {
			p("nearline", "asleep")
		}
		p("nearline_wakes", cfs.nearlineWakes.Load())
	}
	p("flushing", flushing)
	p("pending_ops", n)
	p("pending_files", data)
	p("oldest_pending_s", fmt.Sprintf("%.1f", age))
	p("dirty_bytes", cfs.dirtyBlocks.Load()*cfs.bs)
	p("cached_bytes", cfs.cachedBlocks.Load()*cfs.bs)
	p("capacity_bytes", cfs.capacity.Load())
	free, keep, space := cfs.space.state()
	p("free_bytes", free)
	p("keep_free_bytes", keep)
	p("space", space)
	p("uncached_reads", cfs.uncachedReads.Load())
	p("space_errors", cfs.space.errors.Load())
	p("fetched_bytes", cfs.fetchedByte.Load())
	p("demand_fetch_bytes", cfs.demandFetchByte.Load())
	p("prefetch_bytes", cfs.prefetchByte.Load())
	p("prefetch_used_bytes", cfs.prefetchUsedByte.Load())
	p("prefetch_wasted_bytes", cfs.prefetchWastedByte.Load())
	p("demand_stalls", cfs.demandStalls.Load())
	p("demand_stall_s", fmt.Sprintf("%.3f", float64(cfs.demandStallNs.Load())/1e9))
	lat, _ := cfs.bstats.latency()
	p("backing_read_mbps", fmt.Sprintf("%.2f", cfs.bstats.bandwidth()/1e6))
	p("backing_read_latency_ms", fmt.Sprintf("%.1f", float64(lat)/1e6))
	active, streams := cfs.pf.streamStatus()
	p("streams_active", active)
	for _, l := range streams {
		p("stream", l)
	}
	p("uploaded_bytes", cfs.uploaded.Load())
	p("evicted_blocks", cfs.evictions.Load())
	p("loaded_files", nstates)
	p("block_size", cfs.bs)
	p("flush_delay_s", cfs.cfg.FlushDelay.Seconds())
	p("flush_error", fmt.Sprintf("%q", ferr))
	for _, l := range cfs.listings() {
		p("listing", l)
	}
	if cur := cfs.currentOp(); cur.op != "" {
		op, since := cur.desc, cur.since
		p("flush_current", op)
		p("flush_current_s", fmt.Sprintf("%.1f", time.Since(since).Seconds()))
		if t := cfs.upTotal.Load(); t > 0 {
			d := cfs.upDone.Load()
			s := time.Since(since).Seconds()
			p("flush_current_bytes", fmt.Sprintf("%d of %d (%s)", d, t, humanRate(float64(d)/s)))
		}
	}
	p("flushed_ops", cfs.flushedOps.Load())
	p("flush_running", cfs.j.Running())
	p("journal_unwritten", cfs.j.Unwritten())
	p("compacted_ops", cfs.j.Merged())
	p("skipped_uploads", cfs.skippedUploads.Load())
	p("backing_ino_changes", cfs.inoChanges.Load())
	p("checksum_errors", cfs.sumErrors.Load())
	p("flush_ops_per_s", fmt.Sprintf("%.1f", cfs.flushRate()))
	return b.String()
}

// stacks returns a dump of all goroutines, for bug reports.
func stacks() string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return string(buf[:n])
		}
		buf = make([]byte, 2*len(buf))
	}
}

// Stacks returns a dump of all goroutines.
func (cfs *FS) Stacks() string { return stacks() }

// stackSnapshot returns a goroutine dump. The dump taken for stat is
// reused by the open that follows, so the size shown matches the
// content on kernels that do not honour direct I/O.
func (cfs *FS) stackSnapshot(fresh bool) string {
	cfs.stackMu.Lock()
	defer cfs.stackMu.Unlock()
	if fresh || time.Since(cfs.stackAt) > 2*time.Second {
		cfs.stack = stacks()
		cfs.stackAt = time.Now()
	}
	return cfs.stack
}

// PendingOps returns the number of journal records not yet applied.
func (cfs *FS) PendingOps() int { return cfs.j.PendingCount() }
