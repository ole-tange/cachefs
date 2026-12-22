// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "time"

// Near-line mode is for a backing directory on disks that spin down:
// neither offline (backing is never asked) nor online (backing is asked
// whenever it helps). While backing is asleep, cachefs does not touch
// it for anything that can wait: changes stay in the journal and the
// cache, cached files and directories are not checked against backing,
// and there is no prefetch. When backing has to be touched anyway (a
// block or a name that is not cached), it is woken, and then
// everything pending is written to it at once, while it spins. For
// NearlineAwake after the last touch backing counts as awake, and
// cachefs works as online.

// backingAwake reports whether backing may be touched for work that
// can wait. Always true outside near-line mode.
func (fs *FS) backingAwake() bool {
	if !fs.cfg.Nearline {
		return true
	}
	return time.Now().UnixNano() < fs.awakeUntil.Load()
}

// extendAwake marks backing as awake for NearlineAwake from now, and
// reports whether it was asleep.
func (fs *FS) extendAwake() bool {
	now := time.Now().UnixNano()
	until := now + int64(fs.cfg.NearlineAwake)
	for {
		old := fs.awakeUntil.Load()
		if old >= until {
			return false
		}
		if fs.awakeUntil.CompareAndSwap(old, until) {
			return now >= old
		}
	}
}

// touchBacking is called just before cachefs has to touch backing
// because a client needs something that is not in the cache (why says
// what, rel names it). In near-line mode it wakes backing: all pending
// changes are written now (unless paused), and prefetch may run.
func (fs *FS) touchBacking(why, rel string) {
	if !fs.cfg.Nearline {
		return
	}
	woke := fs.extendAwake()
	if woke {
		fs.nearlineWakes.Add(1)
		do := "writing"
		if fs.paused.Load() || fs.hold.Load().decided() {
			do = "not writing"
		}
		fs.log.Printf("near-line: backing is touched (%s); %s %d pending operations: %s",
			why, do, fs.j.PendingCount(), logName(rel))
	}
	if !fs.paused.Load() {
		if last := fs.j.LastSeq(); fs.flushUntil.Load() < last {
			fs.flushUntil.Store(last)
			fs.wakeFlusher()
		}
	}
	if woke {
		fs.pf.wakeOne()
	}
}

// awakeLeft is how long backing counts as awake, 0 when asleep.
func (fs *FS) awakeLeft() time.Duration {
	d := time.Duration(fs.awakeUntil.Load() - time.Now().UnixNano())
	if d < 0 {
		return 0
	}
	return d
}
