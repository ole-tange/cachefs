// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

// After a file is opened, the directories on its path are listed in the
// background: whoever opens foo/sub/sab/bar will likely want to see the
// other entries there soon, and over a slow network a listing takes
// long. The open itself does not wait.

const prefetchJobs = 4

// prefetchParents lists the directories above n, top down, in the
// background. Directories already listed are skipped.
func (fs *FS) prefetchParents(n *Node) {
	if fs.stopping() || !fs.backingAwake() {
		// Near-line: the listing can wait until backing is awake.
		return
	}
	var chain []*Node
	for p := n; ; {
		_, parent := p.Parent()
		if parent == nil {
			break
		}
		pn, ok := parent.Operations().(*Node)
		if !ok {
			break
		}
		chain = append(chain, pn)
		if pn.IsRoot() {
			break
		}
		p = pn
	}
	var todo []*Node
	for i := len(chain) - 1; i >= 0; i-- {
		d := chain[i]
		if fs.isListed(d.rel()) && fs.dirValidated(d.ino()) {
			continue
		}
		if _, busy := fs.prefetch.LoadOrStore(d.ino(), true); busy {
			continue
		}
		todo = append(todo, d)
	}
	if len(todo) == 0 {
		return
	}
	// Stop waits for it: a merge with backing may drop cached files,
	// which must happen before the LRU snapshot is written.
	fs.wg.Add(1)
	go func() {
		defer fs.wg.Done()
		defer func() {
			for _, d := range todo {
				fs.prefetch.Delete(d.ino())
			}
		}()
		select {
		case fs.prefetchSem <- struct{}{}:
		case <-fs.stop:
			return
		}
		defer func() { <-fs.prefetchSem }()
		for _, d := range todo {
			if fs.stopping() {
				return
			}
			rel := d.rel()
			if e := fs.validateDir(d, d.ino(), rel); e != 0 {
				fs.log.Printf("prefetch listing: %v: %s", e, logName(rel))
				return
			}
			if e := fs.ensureListed(d.ino(), rel); e != 0 {
				fs.log.Printf("prefetch listing: %v: %s", e, logName(rel))
				return
			}
		}
	}()
}
