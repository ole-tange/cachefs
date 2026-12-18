// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"context"
	"fmt"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
)

// The control directory (default "/.cachefs") is hidden from listings.
// It holds:
//
//	sync    reading it writes everything to the backing directory and
//	        returns "ok" when done (the "magic button"); works while
//	        paused too
//	flush   reading it starts writing everything in the background and
//	        returns at once
//	pause   reading it pauses writing to the backing directory (kept
//	        across remounts)
//	resume  reading it resumes writing
//	status  counters
//	version version of the running binary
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

var ctlFiles = []string{"sync", "flush", "pause", "resume", "status", "version", "stacks"}

func (d *ctlDir) Getattr(ctx context.Context, f fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFDIR | 0555
	out.Ino = ctlIno
	out.Nlink = 2
	return 0
}

func (d *ctlDir) Lookup(ctx context.Context, name string, out *fuse.EntryOut) (*fs.Inode, syscall.Errno) {
	for i, n := range ctlFiles {
		if n == name {
			ino := uint64(ctlIno + 1 + i)
			out.Attr.Mode = syscall.S_IFREG | 0444
			out.Attr.Ino = ino
			out.Attr.Nlink = 1
			out.Attr.Size = d.cfs.ctlSize(name)
			out.SetEntryTimeout(0)
			out.SetAttrTimeout(0)
			return d.NewInode(ctx, &ctlFile{cfs: d.cfs, name: name}, fs.StableAttr{Mode: syscall.S_IFREG, Ino: ino}), 0
		}
	}
	return nil, syscall.ENOENT
}

func (d *ctlDir) Readdir(ctx context.Context) (fs.DirStream, syscall.Errno) {
	var es []fuse.DirEntry
	for i, n := range ctlFiles {
		es = append(es, fuse.DirEntry{Name: n, Mode: syscall.S_IFREG, Ino: uint64(ctlIno + 1 + i)})
	}
	return fs.NewListDirStream(es), 0
}

func (f *ctlFile) Getattr(ctx context.Context, fh fs.FileHandle, out *fuse.AttrOut) syscall.Errno {
	out.Mode = syscall.S_IFREG | 0444
	out.Nlink = 1
	if h, ok := fh.(*ctlHandle); ok {
		out.Size = uint64(len(h.data))
	} else {
		out.Size = f.cfs.ctlSize(f.name)
	}
	out.SetTimeout(0)
	return 0
}

// ctlSize is the size shown for a control file. Reads are direct I/O,
// but some kernels and tools trust the size, so status reports its
// real length. The action files show 0: stat must not trigger them.
func (cfs *FS) ctlSize(name string) uint64 {
	switch name {
	case "status":
		return uint64(len(cfs.Status()))
	case "version":
		return uint64(len(VersionString()) + 1)
	case "stacks":
		return uint64(len(cfs.stackSnapshot(true)))
	}
	return 0
}

// The content is produced at open; reads are direct I/O so size 0 in
// stat does not matter.
func (f *ctlFile) Open(ctx context.Context, flags uint32) (fs.FileHandle, uint32, syscall.Errno) {
	var content string
	switch f.name {
	case "sync":
		start := time.Now()
		if err := f.cfs.SyncAll(24 * time.Hour); err != nil {
			content = fmt.Sprintf("error: %v\n", err)
		} else {
			content = fmt.Sprintf("ok %.3fs\n", time.Since(start).Seconds())
		}
	case "flush":
		f.cfs.FlushInBackground()
		content = "flushing in background\n"
	case "pause", "resume":
		if err := f.cfs.SetPaused(f.name == "pause"); err != nil {
			content = fmt.Sprintf("error: %v\n", err)
		} else if f.name == "pause" {
			content = "paused\n"
		} else {
			content = "resumed\n"
		}
	case "status":
		content = f.cfs.Status()
	case "version":
		content = VersionString() + "\n"
	case "stacks":
		content = f.cfs.stackSnapshot(false)
	}
	return &ctlHandle{data: []byte(content)}, fuse.FOPEN_DIRECT_IO, 0
}

type ctlHandle struct{ data []byte }

var _ = (fs.FileReader)((*ctlHandle)(nil))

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
	cfs.flushMu.Lock()
	ferr := cfs.flushErr
	cfs.flushMu.Unlock()
	cfs.statesMu.Lock()
	nstates := len(cfs.states)
	cfs.statesMu.Unlock()
	n, data, oldest := cfs.j.Stats()
	age := 0.0
	if n > 0 {
		age = time.Since(oldest).Seconds()
	}
	head := cfs.j.Head()
	flushing := n > 0 && (cfs.forceFlush.Load() > 0 || head != nil && head.Seq <= cfs.flushUntil.Load() ||
		!cfs.paused.Load() && age >= cfs.cfg.FlushDelay.Seconds())
	var b strings.Builder
	p := func(k string, v any) { fmt.Fprintf(&b, "%-20s %v\n", k, v) }
	p("version", VersionString())
	p("paused", cfs.paused.Load())
	p("flushing", flushing)
	p("pending_ops", n)
	p("pending_files", data)
	p("oldest_pending_s", fmt.Sprintf("%.1f", age))
	p("dirty_bytes", cfs.dirtyBlocks.Load()*cfs.bs)
	p("cached_bytes", cfs.cachedBlocks.Load()*cfs.bs)
	p("capacity_bytes", cfs.capacity)
	p("fetched_bytes", cfs.fetchedByte.Load())
	p("demand_fetch_bytes", cfs.demandFetchByte.Load())
	p("prefetch_bytes", cfs.prefetchByte.Load())
	p("demand_stalls", cfs.demandStalls.Load())
	p("demand_stall_s", fmt.Sprintf("%.3f", float64(cfs.demandStallNs.Load())/1e9))
	lat, _ := cfs.bstats.latency()
	p("backing_read_mbps", fmt.Sprintf("%.2f", cfs.bstats.bandwidth()/1e6))
	p("backing_read_latency_ms", fmt.Sprintf("%.1f", float64(lat)/1e6))
	p("uploaded_bytes", cfs.uploaded.Load())
	p("evicted_blocks", cfs.evictions.Load())
	p("loaded_files", nstates)
	p("block_size", cfs.bs)
	p("flush_delay_s", cfs.cfg.FlushDelay.Seconds())
	p("flush_error", fmt.Sprintf("%q", ferr))
	for _, l := range cfs.listings() {
		p("listing", l)
	}
	if op, since := cfs.currentOp(); op != "" {
		p("flush_current", op)
		p("flush_current_s", fmt.Sprintf("%.1f", time.Since(since).Seconds()))
		if t := cfs.upTotal.Load(); t > 0 {
			d := cfs.upDone.Load()
			s := time.Since(since).Seconds()
			p("flush_current_bytes", fmt.Sprintf("%d of %d (%.1f kB/s)", d, t, float64(d)/1e3/s))
		}
	}
	p("flushed_ops", cfs.flushedOps.Load())
	p("flush_running", cfs.j.Running())
	p("compacted_ops", cfs.j.Merged())
	p("skipped_uploads", cfs.skippedUploads.Load())
	p("backing_ino_changes", cfs.inoChanges.Load())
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
