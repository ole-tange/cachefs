// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import "strings"

// nsTree replays the pending records of the journal on the names they
// mention, without looking at any file system. It tells which object a
// record is about: where that object is in backing before the records,
// and where it is in the cache after them. Rekeying (rekey.go) uses it.
type nsTree struct {
	root *nsNode
}

// nsNode is a file or directory.
type nsNode struct {
	// old: it is in backing at path back. Otherwise a pending record
	// makes it (made), or the journal does not say where it comes from.
	old, made bool
	back      string
	// kids are the names in the directory seen so far; nil: the name
	// is free, because a record removed what was there.
	kids  map[string]*nsNode
	names []nsName // where it is after the records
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
	if n == t.root {
		return []string{""}
	}
	var out []string
	for _, at := range n.names {
		for _, d := range t.paths(at.dir) {
			out = append(out, joinPath(d, at.name))
		}
	}
	return out
}

// nsStep is what a record is about, as it was just before the record.
type nsStep struct {
	dir, dir2 *nsNode // the directories of P and P2 (nil: no rename)
	// obj is the object at P; for a link and a create the file that
	// gets the name P.
	obj *nsNode
	// over is what a rename replaces at P2 (for an exchange: what it
	// swaps with), nil if P2 was a new name.
	over *nsNode
}

// step replays record r.
func (t *nsTree) step(r *Record) nsStep {
	if r.P == "" {
		return nsStep{dir: t.root, obj: t.root}
	}
	dir, name := t.split(r.P)
	s := nsStep{dir: dir}
	switch r.Op {
	case OpMkdir, OpMknod, OpSymlink:
		s.obj = &nsNode{made: true}
		dir.put(name, s.obj)
	case OpLink:
		s.obj = t.at(r.P2)
		dir.put(name, s.obj)
	case OpUnlink, OpRmdir:
		s.obj = dir.child(name)
		dir.put(name, nil)
	case OpRename:
		s.obj = dir.child(name)
		dir2, name2 := t.split(r.P2)
		s.dir2 = dir2
		if r.Flags&renameExchange != 0 {
			s.over = dir2.child(name2)
			dir.put(name, s.over)
			dir2.put(name2, s.obj)
			break
		}
		if !r.NW {
			if s.over = dir2.child(name2); s.over == s.obj {
				// Two names of one file: rename(2) does nothing.
				s.over = nil
				break
			}
		}
		dir.put(name, nil)
		dir2.put(name2, s.obj)
	default:
		s.obj = dir.child(name)
	}
	return s
}
