// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "strings"

// nsTree replays the pending records of the journal on the names they
// mention, without looking at any file system. It tells which object a
// record is about: where that object is in backing before the records,
// and where it is in the cache after them. Rekeying (rekey.go) and the
// check of the pending records (hold.go) use it.
type nsTree struct {
	root *nsNode
}

// nsNode is a file or directory.
type nsNode struct {
	// old: it is in backing at path back. Otherwise a pending record
	// makes it (made), or the journal does not say where it comes from.
	// If it is made, back is where it is in backing if that record was
	// applied already, "" if that is not known.
	old, made bool
	back      string
	// kids are the names in the directory seen so far; nil: the name
	// is free, because a record removed what was there.
	kids  map[string]*nsNode
	names []nsName // where it is after the records
	busy  bool     // pathsOf is looking for its paths
}

type nsName struct {
	dir  *nsNode
	name string
}

func newNSTree() *nsTree { return &nsTree{&nsNode{old: true}} }

// child returns the object at name in directory d. A name not seen
// before is that of an object in backing, if d is in backing.
func (d *nsNode) child(name string) *nsNode {
	c, seen := d.kids[name]
	if c != nil {
		return c
	}
	c = &nsNode{}
	if !seen && d.old {
		c.old, c.back = true, joinPath(d.back, name)
	}
	d.put(name, c)
	return c
}

// free returns the backing path that must be free when a record gives the
// new name name to something in directory d: "" if a record before it
// freed the name, or if the path is not known.
func (d *nsNode) free(name string) string {
	if c, seen := d.kids[name]; seen && c == nil || !d.old && d.back == "" {
		return ""
	}
	return joinPath(d.back, name)
}

// put sets what is at name in directory d (nil: nothing).
func (d *nsNode) put(name string, c *nsNode) {
	if was := d.kids[name]; was != nil {
		for i, n := range was.names {
			if n == (nsName{d, name}) {
				was.names = append(was.names[:i:i], was.names[i+1:]...)
				break
			}
		}
	}
	if d.kids == nil {
		d.kids = map[string]*nsNode{}
	}
	d.kids[name] = c
	if c != nil {
		c.names = append(c.names, nsName{d, name})
	}
}

// at returns the object at path p.
func (t *nsTree) at(p string) *nsNode {
	n := t.root
	if p == "" {
		return n
	}
	for _, name := range strings.Split(p, "/") {
		n = n.child(name)
	}
	return n
}

// split returns the directory of p, and the last name in p.
func (t *nsTree) split(p string) (*nsNode, string) {
	return t.at(parentPath(p)), p[strings.LastIndexByte(p, '/')+1:]
}

// paths returns the paths of n after the records: none if it, or a
// directory above it, was removed.
func (t *nsTree) paths(n *nsNode) []string {
	// With damaged records a directory can be inside itself, or have so
	// many names that there is no end to it.
	steps := maxPaths
	return t.pathsOf(n, &steps)
}

func (t *nsTree) pathsOf(n *nsNode, steps *int) []string {
	if n == t.root {
		return []string{""}
	}
	if *steps--; n.busy || *steps < 0 {
		return nil
	}
	n.busy = true
	defer func() { n.busy = false }()
	var out []string
	for _, at := range n.names {
		for _, d := range t.pathsOf(at.dir, steps) {
			if len(out) < maxPaths {
				out = append(out, joinPath(d, at.name))
			}
		}
	}
	return out
}

const maxPaths = 1000000

// nsStep is what a record is about, as it was just before the record.
type nsStep struct {
	dir, dir2 *nsNode // the directories of P and P2 (nil: no rename)
	// obj is the object at P; for a link and a create the file that
	// gets the name P.
	obj *nsNode
	// over is what a rename replaces at P2 (for an exchange: what it
	// swaps with), nil if P2 was a new name.
	over *nsNode
	// taken is the backing path that a new name takes (see free), or that
	// of a removed name that no record made.
	taken string
	// lost: a record is missing before this one. It is about an object
	// that no record left there, or gives something a name in use.
	lost bool
}

// step replays record r.
func (t *nsTree) step(r *Record) (s nsStep) {
	if r.P == "" {
		return nsStep{dir: t.root, obj: t.root}
	}
	dir, name := t.split(r.P)
	s.dir = dir
	take := func(d *nsNode, name string) {
		s.taken = d.free(name)
		s.lost = s.lost || d.kids[name] != nil
	}
	// remove returns what is at name in d. The records that made it may
	// have been cancelled without those that remove it. Then nothing is
	// there.
	remove := func(d *nsNode, name string) *nsNode {
		free := d.free(name)
		n := d.child(name)
		if !n.old && !n.made {
			s.taken = free
		}
		return n
	}
	change := func(n *nsNode) *nsNode {
		s.lost = s.lost || !n.old && !n.made
		return n
	}
	switch r.Op {
	case OpMkdir, OpMknod, OpSymlink:
		take(dir, name)
		s.obj = &nsNode{made: true, back: s.taken}
		dir.put(name, s.obj)
	case OpLink:
		s.obj = change(t.at(r.P2))
		take(dir, name)
		dir.put(name, s.obj)
	case OpUnlink, OpRmdir:
		s.obj = remove(dir, name)
		dir.put(name, nil)
	case OpRename:
		s.obj = change(dir.child(name))
		dir2, name2 := t.split(r.P2)
		s.dir2 = dir2
		if r.Flags&renameExchange != 0 {
			s.over = change(dir2.child(name2))
			dir.put(name, s.over)
			dir2.put(name2, s.obj)
			break
		}
		if r.NW {
			take(dir2, name2)
		} else if s.over = remove(dir2, name2); s.over == s.obj {
			// Two names of one file: rename(2) does nothing.
			s.over = nil
			break
		}
		dir.put(name, nil)
		dir2.put(name2, s.obj)
	default:
		s.obj = change(dir.child(name))
	}
	return s
}
