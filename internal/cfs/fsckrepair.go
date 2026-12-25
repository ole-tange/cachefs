// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// The repair of what fsck found (DESIGN.md, "Repair"). It makes a plan
// (fsckplan.go) by these rules:
//
//   - Clean data in doubt is thrown away. It is fetched again.
//   - What may be the only copy of a change stays, or goes to lost/.
//   - The journal is right about names, as far as its lines are good.
//   - Names that may be missing are looked up in backing again.
//   - If a change was in danger, nothing is written to backing before the
//     user says so.
//
// What a crash leaves (INFO) is left to the next mount.

// RepairResult tells what Repair did.
type RepairResult struct {
	// Finished are the interrupted repairs and undos that were finished
	// first, and Forgotten those that could not be, and why.
	Finished, Forgotten []string
	ID                  string // of the new repair, "": there was nothing to do
	Lost                string // the directory with what was set aside, "": nothing was
	Done                int    // the number of findings that were repaired
	Left                int    // and of those that were not
}

// The phases of a plan: steps are done in this order.
const (
	phaseHold = iota
	phaseMarks
	phaseSmall
	phaseJournal
	phaseBadLinks // links in meta/ that are other files go
	phaseLinks    // and are made anew
	phaseAway     // names in data/, and files that are thrown away, go
	phaseDirs
	phaseNames // names are made
	phasePunch
	phaseMeta
	phaseUnlist
)

type planner struct {
	c    *Fsck
	ctx  context.Context
	d    repairDir // id is "" as long as there is nothing to do
	plan *repairPlan
	real map[string]bool // for noLink
	n    int             // files made in new/ and old/
	nl   int             // and in lost/
	list []string        // of lost/
	w    *fsckWorker
	// hasHoles: see seesHoles.
	hasHoles bool

	why      string            // the changes are to be held
	did      map[uint64]string // what is done about an inode
	code     map[string]string // and about the findings with a code
	left     map[uint64]bool   // inodes that are not repaired as a whole
	names    map[uint64][]string
	files    map[uint64]*repairFile
	tree     *nsTree         // the names after the pending records
	mention  map[string]bool // paths in the journal
	taken    map[string]bool // paths in data/ that are free after the plan began
	made     map[string]uint64
	moved    map[string]bool       // paths that go to old/ or lost/
	dirs     map[string]bool       // in plan.Dirs
	unlisted map[string]bool       // directories in data/ to be listed again
	allDirs  bool                  // all of them
	allData  bool                  // all cached blocks of changed files count as changed
	noRecs   bool                  // the journal may have lost records
	marked   map[uint64]bool       // files with a new meta file
	touched  map[uint64]bool       // files whose data gets a new ctime
	objects  map[*nsNode][]*Record // the records about each
	add      []*Record             // new records, after all others
	front    []*Record             // and before all others
	before   map[*Record][]*Record // and before a record
	drop     map[*Record]bool
}

// repairFile is a file that is to be repaired.
type repairFile struct {
	ino             uint64
	names           []string // in data/
	linked, badLink bool     // "<ino>.d" is the file, or something else
	src             string   // a path of the data, relative to CACHE; "": there is none
	st              unix.Stat_t
	bt              btime
	// h and words are from a meta file that can be used. h is nil if there
	// is none; then err tells why.
	h       *metaHdr
	words   []uint32
	err     error
	hasMeta bool // there is something at its path
	older   bool // it can be older than the data
	rec     *fsckRec
	done    bool
}

func (f *repairFile) show() string {
	if len(f.names) > 0 {
		return f.names[0]
	}
	if f.rec != nil {
		return f.rec.name
	}
	return fmt.Sprintf("inode %d", f.ino)
}

// Repair finishes a repair that was interrupted, checks the cache, repairs
// what it finds, and checks the cache again. It calls Found for each finding.
// After an error the result tells what was done; nothing was changed if it
// has no ID, and nothing in Finished and Forgotten. If ctx ends, it stops at
// a safe point.
func (c *Fsck) Repair(ctx context.Context) (*RepairResult, error) {
	res := &RepairResult{}
	if err := c.finishRepairs(ctx, res); err != nil {
		return res, err
	}
	if err := c.start(); err != nil {
		return res, err
	}
	err := c.Run(ctx)
	p, err := c.planRepair(ctx, res, err)
	if err != nil || p.d.id == "" {
		return res, err
	}
	c.phase.Store("repairing")
	if err := p.plan.write(p.d); err != nil && !p.d.planned() {
		p.giveUp()
		return res, err
	} else if err != nil {
		res.ID = p.d.id
		return res, err
	}
	res.ID = p.d.id
	if p.nl > 0 {
		res.Lost = p.d.path("lost")
	}
	if err := p.run().finish(ctx); err != nil {
		return res, err
	}
	return res, c.checkAgain(ctx, res)
}

// finishRepairs finishes what was interrupted. What cannot be finished is
// given up: then the cache is checked as it is.
func (c *Fsck) finishRepairs(ctx context.Context, res *RepairResult) error {
	cache := c.cfg.CacheDir
	ds, err := repairs(cache)
	if err != nil {
		return err
	}
	for _, d := range ds {
		what := d.unfinished()
		if what == "" {
			continue
		}
		c.phase.Store("finishing the " + what + " " + d.id)
		r := &planRun{d: d, real: map[string]bool{}}
		why := ""
		r.plan, err = readPlan(d)
		if e := errnoOf(err); err != nil && e != unix.EIO && e != unix.EINVAL {
			return err
		} else if err != nil {
			why = err.Error()
		} else if r.plan.Session != sessionOf(cache) {
			why = "the cache was mounted since"
		} else if why = c.movedNow(); why != "" {
			why = "the cache was moved since: " + why
		}
		if why != "" {
			if err := r.mark("given-up"); err != nil {
				return err
			}
			res.Forgotten = append(res.Forgotten, fmt.Sprintf("the %s %s cannot be finished (%s)", what, d.id, why))
			continue
		}
		if what == "undo" {
			if err = r.undo(ctx); err == nil && r.plan.Lock {
				c.Close() // the lock is not there any more
				c.hadLock = false
			}
		} else {
			err = r.finish(ctx)
		}
		if err != nil {
			return fmt.Errorf("the %s %s: %w", what, d.id, err)
		}
		res.Finished = append(res.Finished, fmt.Sprintf("the %s %s", what, d.id))
	}
	return nil
}

// movedNow tells why the inode numbers do not fit the cache, "" if they do.
func (c *Fsck) movedNow() string {
	n := newFsck(FsckConfig{CacheDir: c.cfg.CacheDir})
	n.readMetaDirs()
	if n.readBlockSize() != nil {
		return ""
	}
	n.checkIdentity()
	return n.moved
}

// checkAgain checks the cache after its repair. It does not read the data
// again.
func (c *Fsck) checkAgain(ctx context.Context, res *RepairResult) error {
	left := map[string]bool{}
	key := func(f *Finding) string { return fmt.Sprint(f.Code, f.Ino, f.File) }
	for _, f := range c.all {
		if f.Class != FsckInfo && f.left {
			left[key(f)] = true
		}
	}
	cfg := c.cfg
	cfg.ReadData, cfg.Repair = false, false
	cfg.Found = func(f *Finding) {
		if f.Class == FsckInfo || left[key(f)] {
			return
		}
		res.Left++
		if f.After = true; c.cfg.Found != nil {
			c.cfg.Found(f)
		}
	}
	n := newFsck(cfg)
	n.lockFd, n.hadLock, n.allSeen = c.lockFd, c.hadLock, c.allSeen
	c.after.Store(n)
	if err := n.start(); err != nil {
		return err
	}
	return n.Run(ctx)
}

// planRepair plans the repair, and shows all findings. err is that of the
// check.
func (c *Fsck) planRepair(ctx context.Context, res *RepairResult, err error) (*planner, error) {
	c.phase.Store("planning the repair")
	p := &planner{
		c: c, ctx: ctx, d: repairDir{cache: c.cfg.CacheDir},
		plan: &repairPlan{Version: planVersion, BS: c.fs.bs, Session: sessionOf(c.cfg.CacheDir)},
		real: map[string]bool{},
		w:    &fsckWorker{ctx: ctx, c: c, raw: make([]byte, 256<<10), data: make([]byte, sumPiece), full: true},
		did:  map[uint64]string{}, code: map[string]string{}, left: map[uint64]bool{},
		files: map[uint64]*repairFile{}, mention: map[string]bool{},
		taken: map[string]bool{}, made: map[string]uint64{}, moved: map[string]bool{}, dirs: map[string]bool{},
		unlisted: map[string]bool{}, marked: map[uint64]bool{}, touched: map[uint64]bool{},
		objects: map[*nsNode][]*Record{}, before: map[*Record][]*Record{}, drop: map[*Record]bool{},
	}
	p.findNames()
	if err == nil && c.Count(FsckClean)+c.Count(FsckDirty)+c.Count(FsckFatal) > 0 {
		if err = p.refuse(); err == nil {
			err = p.make()
		}
	}
	if err != nil {
		p.giveUp()
	}
	for _, f := range c.sorted(p.names) {
		if f.Class != FsckInfo && err == nil {
			if f.Repair == "" {
				f.Repair = p.told(f)
			}
			if f.left = f.Repair == "" || p.left[f.Ino]; f.left {
				res.Left++
			} else {
				res.Done++
			}
			if f.Repair == "" {
				f.Repair = "not repaired"
			}
		}
		c.mu.Lock()
		c.showLocked(f)
		c.mu.Unlock()
	}
	return p, err
}

// giveUp removes the directory of a repair without a plan: nothing in the
// cache was changed.
func (p *planner) giveUp() {
	if p.d.id != "" && !p.d.planned() {
		os.RemoveAll(p.d.path(""))
		os.Remove(repairsDir(p.d.cache)) // if it is empty
		if p.c.newLock {
			os.Remove(p.abs("lock"))
			p.c.hadLock = false
		}
		// Only CACHE itself has changed.
		p.plan.Dirs = p.plan.Dirs[:1]
		p.run().times(func(string) bool { return true })
	}
	p.d.id = ""
}

func (p *planner) run() *planRun {
	return &planRun{d: p.d, plan: p.plan, real: map[string]bool{}}
}

// told returns what is done about finding f.
func (p *planner) told(f *Finding) string {
	if f.Ino != 0 && f.Code != "J-REPLAY" {
		return p.did[f.Ino]
	}
	if s := p.code[f.Code+" "+f.File]; s != "" {
		return s
	}
	if s := p.code[f.Code]; s != "" {
		return s
	}
	return p.did[f.Ino]
}

// sorted returns all findings, those about files with their names at the
// end.
func (c *Fsck) sorted(names map[uint64][]string) []*Finding {
	for _, f := range c.all {
		if f.Ino != 0 && f.Path == "" && len(names[f.Ino]) > 0 {
			f.Path = names[f.Ino][0]
		}
	}
	slices.SortStableFunc(c.all, func(a, b *Finding) int {
		about := func(f *Finding) int {
			if f.Ino != 0 && f.Code != "J-REPLAY" {
				return 1
			}
			return 0
		}
		if d := about(a) - about(b); d != 0 || about(a) == 0 {
			return d
		}
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(a.Ino, b.Ino))
	})
	return c.all
}

// findNames finds all names of the files that something is found about, or
// that pending records are about.
func (p *planner) findNames() {
	c := p.c
	p.names = map[uint64][]string{}
	want := map[uint64]bool{}
	for _, f := range c.all {
		want[f.Ino] = true
	}
	if len(want) > 0 && c.unchecked == "" && c.moved == "" {
		for ino := range c.inos {
			want[ino] = true
		}
		for _, r := range c.replays {
			var st unix.Stat_t
			if _, err := c.lstat(r.path, &st); err == nil {
				want[st.Ino] = true
			}
		}
	}
	delete(want, 0)
	if len(want) == 0 || c.unchecked != "" {
		return
	}
	var mu sync.Mutex
	c.walk(p.ctx, c.fs.dataDir, func(rel string, st *unix.Stat_t, _ btime) {
		mu.Lock()
		defer mu.Unlock()
		if want[st.Ino] {
			p.names[st.Ino] = append(p.names[st.Ino], rel)
		}
	}, func(string, error) {})
	for _, n := range p.names {
		slices.Sort(n)
	}
}

// refuse returns why the cache cannot be repaired, nil if it can.
func (p *planner) refuse() error {
	c := p.c
	for _, f := range c.all {
		if f.Class == FsckFatal && (f.Code != "U-READ" || f.Ino == 0) {
			return fmt.Errorf("not repaired, since not all of the cache can be read: %s: %s", logName(f.File), f.Detail)
		}
	}
	switch {
	case c.unchecked != "":
		return fmt.Errorf("not repaired: %s. A mount can finish or undo it", c.unchecked)
	case c.moved != "" && !c.resealed:
		return fmt.Errorf("not repaired: the cache was moved, copied or restored (%s), so its files are not known by their inode numbers: mount it, which finds them again, and then check it again", c.moved)
	case c.oldDirs:
		return errors.New("not repaired: the cache is of a very old version: mount it first, which converts it")
	}
	return nil
}

// make makes the plan. Nothing in the cache changes by that.
func (p *planner) make() error {
	c := p.c
	p.tree = newNSTree()
	for _, r := range c.j.pending {
		s := p.tree.step(r)
		p.mention[r.P] = true
		if r.P2 != "" {
			p.mention[r.P2] = true
		}
		if s.obj == nil || s.obj == p.tree.root {
			continue
		}
		p.objects[s.obj] = append(p.objects[s.obj], r)
		if s.over != nil && r.Flags&renameExchange != 0 {
			p.objects[s.over] = append(p.objects[s.over], r)
		}
	}
	for n := range p.objects {
		for _, path := range p.tree.paths(n) {
			p.mention[path] = true
		}
	}
	steps := []func() error{p.small, p.journalLines}
	if c.moved == "" {
		steps = append(steps, p.replay, p.eachFile, p.changedFiles, p.newEntries, p.listAgain, p.keepSums)
	}
	for _, do := range append(steps, p.strangeFiles, p.journal, p.hold, p.marks, p.lostList) {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		if err := do(); err != nil {
			return fmt.Errorf("not repaired, and nothing was changed: %w", err)
		}
	}
	slices.SortStableFunc(p.plan.steps, func(a, b repairStep) int { return a.phase - b.phase })
	if err := p.run().try(); err != nil {
		return fmt.Errorf("not repaired, and nothing was changed: the plan does not work: %w", err)
	}
	return nil
}

// begin makes the directory of the repair when there is something to do.
func (p *planner) begin() error {
	if p.d.id != "" {
		return nil
	}
	c := p.c
	p.noteDir("")
	if err := repairPoint("make the directory"); err != nil {
		return err
	}
	// Or a mount could begin meanwhile.
	if err := c.makeLock(); err != nil {
		return err
	}
	p.plan.Lock = c.newLock
	root := repairsDir(p.d.cache)
	if err := os.Mkdir(root, 0700); err != nil && !os.IsExist(err) {
		return err
	}
	ds, err := repairs(p.d.cache)
	if err != nil {
		return err
	}
	id := time.Now().Format("20060102T150405")
	// The ids must tell which repair was the last.
	if n := len(ds); n > 0 && ds[n-1].id >= id {
		base, _, _ := strings.Cut(ds[n-1].id, "-")
		for i := 1; ds[n-1].id >= id; i++ {
			id = fmt.Sprintf("%s-%04d", base, i)
		}
	}
	d := repairDir{p.d.cache, id}
	if err := os.Mkdir(d.path(""), 0700); err != nil {
		return err
	}
	p.d, p.plan.ID = d, id
	for _, name := range []string{"new", "old"} {
		if err := os.Mkdir(d.path(name), 0700); err != nil {
			return err
		}
	}
	p.hasHoles = seesHoles(d.path("new"))
	return nil
}

func (p *planner) abs(rel string) string { return filepath.Join(p.d.cache, rel) }

// fsckRel is the path of a file of the repair, relative to CACHE.
func (p *planner) fsckRel(name string) string { return "fsck/" + p.d.id + "/" + name }

// noteDir keeps the times of a directory that is going to change.
func (p *planner) noteDir(rel string) {
	if p.dirs[rel] {
		return
	}
	p.dirs[rel] = true
	if t, err := saveTimes(p.abs(rel)); err == nil {
		p.plan.Dirs = append(p.plan.Dirs, dirTimes{planPath(rel), t[0].Nano(), t[1].Nano()})
	}
}

func (p *planner) step(phase int, s repairStep) {
	s.phase = phase
	p.noteDir(parentPath(string(s.Path)))
	p.plan.steps = append(p.plan.steps, s)
}

// spare is how much must be free after the repair.
const spare = 16 << 20

// room makes sure that n more bytes can be written.
func (p *planner) room(n int64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(p.d.cache, &st); err != nil {
		return err
	}
	if free := int64(st.Bavail) * int64(st.Bsize); n+spare > free {
		return fmt.Errorf("there is no room in %s: %s are needed to save what the repair changes, and %s are free", logName(p.d.cache), humanSize(float64(n+spare)), humanSize(float64(free)))
	}
	return nil
}

// put plans that the file at rel gets the content b.
func (p *planner) put(phase int, rel string, b []byte) error {
	if err := p.begin(); err != nil {
		return err
	}
	var st unix.Stat_t
	err := unix.Lstat(p.abs(rel), &st)
	if err == nil && st.Mode&unix.S_IFMT != unix.S_IFREG {
		if err := p.away(phase, rel, "old", ""); err != nil {
			return err
		}
		err = unix.ENOENT
	}
	s := repairStep{Do: stepPut, Path: planPath(rel), Size: int64(len(b)), CRC: dataCRC(b)}
	if err == nil {
		if st.Size == s.Size && sameSum(p.abs(rel), s.Size, s.CRC) {
			return nil
		}
	} else if err != unix.ENOENT {
		return &os.PathError{Op: "lstat", Path: p.abs(rel), Err: err}
	}
	if err := repairPoint("make " + rel); err != nil {
		return err
	}
	if err := p.room(int64(len(b))); err != nil {
		return err
	}
	p.n++
	s.New = p.fsckRel(fmt.Sprintf("new/%d", p.n))
	if err := os.WriteFile(p.abs(s.New), b, 0600); err != nil {
		return err
	}
	if err == nil {
		s.Old = p.fsckRel(fmt.Sprintf("old/%d", p.n))
		if err := os.Link(p.abs(rel), p.abs(s.Old)); err != nil {
			return err
		}
	}
	p.step(phase, s)
	return nil
}

// away plans that the file or directory at rel goes to old/, or to lost/.
// Then why is for the list.
func (p *planner) away(phase int, rel, where, why string) error {
	if p.moved[rel] {
		return nil
	}
	if err := p.begin(); err != nil {
		return err
	}
	var st unix.Stat_t
	if err := unix.Lstat(p.abs(rel), &st); err == unix.ENOENT {
		return nil
	} else if err != nil {
		return &os.PathError{Op: "lstat", Path: p.abs(rel), Err: err}
	}
	var to string
	if where == "lost" {
		name, err := p.lostName(rel)
		if err != nil {
			return err
		}
		p.note(name, rel, why)
		to = "lost/" + name
	} else {
		p.n++
		to = fmt.Sprintf("old/%d", p.n)
	}
	p.moved[rel] = true
	p.step(phase, repairStep{Do: stepMove, Path: planPath(rel), To: planPath(p.fsckRel(to)), Ino: st.Ino})
	return nil
}

// lostName returns the name of a new file in lost/ for what is at rel.
func (p *planner) lostName(rel string) (string, error) {
	if err := p.begin(); err != nil {
		return "", err
	}
	if err := os.Mkdir(p.d.path("lost"), 0700); err != nil && !os.IsExist(err) {
		return "", err
	}
	p.nl++
	base := strings.Map(func(r rune) rune {
		if r < ' ' || r == 0x7f || r == '/' || r == '\ufffd' {
			return '_'
		}
		return r
	}, filepath.Base(rel))
	for len(base) > 100 {
		base = base[1:]
	}
	return fmt.Sprintf("%d-%s", p.nl, strings.ToValidUTF8(base, "_")), nil
}

// note adds a line to lost/list.txt. name is "" if nothing could be saved.
func (p *planner) note(name, path, why string) {
	if name == "" {
		name = "-"
	}
	p.list = append(p.list, fmt.Sprintf("%s\t%s\t%s\n", name, logName(path), why))
}

func (p *planner) lostList() error {
	if len(p.list) == 0 {
		return nil
	}
	if _, err := p.lostName("list.txt"); err != nil {
		return err
	}
	head := "What cachefs fsck --repair " + p.d.id + " set aside, or could not save. For each: the file here (-: none), what it was in the cache, and why.\n" +
		"In a file with changed blocks, the others are holes. The changes are not in BACKING unless this says so.\n\n"
	return os.WriteFile(p.d.path("lost/list.txt"), []byte(head+strings.Join(p.list, "")), 0600)
}

// tell notes what is done about an inode.
func (p *planner) tell(ino uint64, what string) {
	if was := p.did[ino]; was == "" {
		p.did[ino] = what
	} else if !strings.Contains(was, what) {
		p.did[ino] = was + "; " + what
	}
}

// danger notes that a change was in danger.
func (p *planner) danger(what string) {
	if p.why == "" {
		p.why = what
	}
}

const tellDrop = "removed from the cache, it is fetched again"

// small plans the files in CACHE itself, but those of the journal.
func (p *planner) small() error {
	c := p.c
	for _, f := range c.all {
		if f.Class == FsckInfo {
			continue
		}
		switch f.Code {
		case "U-CLEAN", "U-LRU":
			p.code[f.Code] = "removed: the next mount reads all meta files"
			if err := p.begin(); err != nil {
				return err
			}
		case "J-MANIFEST":
			if f.Class == FsckClean {
				p.code[f.Code+" manifest"] = "removed: the next mount does not need it"
				if err := p.begin(); err != nil {
					return err
				}
			}
		case "B-COUNT":
			p.code[f.Code] = "the next mount counts them again"
			if f.Class == FsckDirty && !p.explained() {
				p.code[f.Code] = "all cached data of files with pending changes counts as changed"
				p.allData = true
				p.danger("fewer blocks were changed than at the last unmount")
			}
			if err := p.begin(); err != nil {
				return err
			}
		case "U-PAUSED":
			p.code[f.Code] = "paused again"
			if err := p.begin(); err != nil {
				return err
			}
		case "U-SIZE":
			p.code[f.Code] = "written anew"
			if err := p.begin(); err != nil {
				return err
			}
		case "U-IDENT":
			p.code[f.Code] = "removed: the next mount makes another one, and looks at all files"
			if err := p.away(phaseSmall, "identity", "old", ""); err != nil {
				return err
			}
			if err := p.begin(); err != nil {
				return err
			}
			p.plan.Session = ""
		case "U-HOLD":
			p.code[f.Code] = "removed: nothing is pending"
			if len(c.j.pending) > 0 {
				p.code[f.Code] = "the changes are held again"
				p.danger("CACHE/hold was damaged")
			} else if err := p.away(phaseSmall, "hold", "old", ""); err != nil {
				return err
			}
		}
	}
	return nil
}

// explained reports whether fewer changed blocks were counted than at the
// last unmount because those of some files could not be. They are repaired
// one by one.
func (p *planner) explained() bool {
	n, known := int64(0), true
	for ino := range p.c.codes {
		f := p.file(ino)
		if e := p.c.shards[ino&0xfff].find(ino); e != nil && e.flags&entData != 0 || f.rec == nil && !f.changed() {
			continue // counted
		}
		if f.h == nil {
			known = false
			n += p.c.numBlocks(f.st.Size)
		}
		for _, w := range f.words {
			if wordState(w) == bDirty {
				n++
			}
		}
	}
	return n == p.c.missing || !known && n > p.c.missing
}

// marks plans that the next mount looks at everything, and that versions
// which do not know the files we write refuse the cache.
func (p *planner) marks() error {
	if p.d.id == "" {
		return nil
	}
	c, fs := p.c, p.c.fs
	if c.man != nil && c.man.Paused && !pathExists(fs.pausePath()) {
		if err := p.put(phaseMarks, "paused", []byte("paused\n")); err != nil {
			return err
		}
	}
	for _, name := range []string{"clean", "tmp/clean", "manifest", "lru.snap"} {
		if err := p.away(phaseMarks, name, "old", ""); err != nil {
			return err
		}
	}
	note := fmt.Sprintf("%d (cache format %d: needs cachefs %d or newer)\n", fs.bs, cacheFormat, formatSince)
	return p.put(phaseSmall, "blocksize", []byte(note))
}

// hold plans CACHE/hold.
func (p *planner) hold() error {
	if p.why == "" || len(p.c.j.pending) == 0 {
		p.why = ""
		return nil
	}
	if err := p.begin(); err != nil {
		return err
	}
	h := &hold{}
	if b, err := readSmall(p.c.fs.holdPath()); err != nil || json.Unmarshal(b, h) != nil {
		h = &hold{}
	}
	h.Final, h.Damaged, h.Changes, h.Example = true, false, 0, ""
	h.Why = fmt.Sprintf("the cache was damaged, and repaired by cachefs fsck --repair (%s): %s", p.d.id, p.why)
	if p.nl > 0 || len(p.list) > 0 {
		h.Why += fmt.Sprintf("; CACHE/fsck/%s/lost/list.txt tells what was set aside", p.d.id)
	}
	b, err := json.MarshalIndent(h, "", " ")
	if err != nil {
		return err
	}
	return p.put(phaseHold, "hold", append(b, '\n'))
}

// journalLines looks at what is wrong with the files of the journal.
func (p *planner) journalLines() error {
	c := p.c
	for _, code := range []string{"J-PARSE", "J-PATH", "J-SEQ", "J-SUM"} {
		p.code[code] = "the line is set aside, the good ones are used"
	}
	p.code["J-TAIL"] = p.code["J-SUM"]
	p.code["J-CHAIN"] = "the good lines are used"
	p.code["J-POS"] = "found out from the manifest"
	if c.redone {
		p.code["J-POS"] = "changes that may be in backing already are pending again"
	}
	p.code["J-MANIFEST journal"] = "the good lines are used, and names that may have changed are looked up in backing again"
	p.code["J-MANIFEST journal.pos"] = p.code["J-POS"]
	p.code["J-MANIFEST journal.done"] = "changes that may be in backing already are pending again"
	p.code["J-DONE"] = "written anew: " + p.code["J-MANIFEST journal.done"]
	if !c.resealed {
		return nil
	}
	p.danger("the journal was damaged")
	if !c.lost {
		return nil
	}
	p.allDirs = true
	return p.saveJournal()
}

// saveJournal keeps the files of the journal in lost/.
func (p *planner) saveJournal() error {
	for _, name := range []string{"journal", "journal.pos", "journal.done"} {
		var st unix.Stat_t
		if unix.Lstat(p.abs(name), &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		to, err := p.lostName(name)
		if err != nil {
			return err
		}
		// It gets another file in its place.
		if err := os.Link(p.abs(name), p.d.path("lost/"+to)); err != nil {
			return err
		}
		what := "the file as it was"
		if probs := p.c.scan.probs; name == "journal" && len(probs) > 0 {
			what += fmt.Sprintf(": %d lines are wrong", len(probs))
			for i, l := range probs {
				if i == 20 {
					what += ", ..."
					break
				}
				what += fmt.Sprintf(", line %d: %s", l.line, l.why)
			}
		} else if name == "journal" && p.c.lost {
			what += ": lines at its end are lost"
		}
		p.note(to, name, what)
	}
	return nil
}

// journal plans the files of the journal, if anything in them changes.
func (p *planner) journal() error {
	c := p.c
	if len(p.add)+len(p.front)+len(p.before)+len(p.drop) == 0 && !c.resealed {
		return nil
	}
	if len(p.drop) > 0 && !c.lost {
		if err := p.saveJournal(); err != nil {
			return err
		}
	}
	j := c.j
	recs := p.front
	for _, r := range j.pending {
		if recs = append(recs, p.before[r]...); !p.drop[r] {
			recs = append(recs, r)
		}
	}
	if len(recs) > len(j.pending) || len(p.drop) > 0 || len(p.add) > 0 {
		// All get new numbers, since some are between the others.
		recs = append(recs, p.add...)
		for _, r := range recs {
			r.Seq = j.nextSeq
			j.nextSeq++
		}
	}
	j.pending = recs
	var lines []byte
	chain := uint32(0)
	pos := j.nextSeq - 1
	for _, r := range j.pending {
		pos = min(pos, r.Seq-1)
		b, err := json.Marshal(r)
		if err != nil {
			return err
		}
		b, chain = sealLine(b, chain)
		lines = append(lines, b...)
	}
	if err := p.put(phaseJournal, "journal", lines); err != nil {
		return err
	}
	if err := p.put(phaseJournal, "journal.pos", []byte(sealNum(pos, " ")+"\n")); err != nil {
		return err
	}
	return p.away(phaseJournal, "journal.done", "old", "")
}

// file finds out what there is of an inode.
func (p *planner) file(ino uint64) *repairFile {
	if f := p.files[ino]; f != nil {
		return f
	}
	c, fs := p.c, p.c.fs
	f := &repairFile{ino: ino, names: p.names[ino], err: os.ErrNotExist}
	p.files[ino] = f
	link, meta := p.relTo(fs.linkPath(ino)), p.relTo(fs.metaPath(ino))
	if bt, err := lstatx(p.abs(link), &f.st); err == nil {
		if f.st.Ino == ino && f.st.Mode&unix.S_IFMT == unix.S_IFREG {
			f.linked, f.src, f.bt = true, link, bt
		} else {
			f.badLink = true
		}
	}
	if !f.linked {
		for _, n := range f.names {
			if bt, err := lstatx(fs.cpath(n), &f.st); err == nil && f.st.Ino == ino {
				f.src, f.bt = "data", bt
				if n != "" {
					f.src += "/" + n
				}
				break
			}
		}
	}
	if r := c.recs[ino]; r != nil {
		f.rec = r
	}
	var ms unix.Stat_t
	if unix.Lstat(p.abs(meta), &ms) == nil {
		f.hasMeta = true
		if ms.Mode&unix.S_IFMT != unix.S_IFREG {
			f.err = errors.New("the meta file is no file")
		} else {
			f.h, f.words, f.err = fs.readMetaFile(ino)
		}
	}
	reg := f.st.Mode&unix.S_IFMT == unix.S_IFREG
	dir := f.st.Mode&unix.S_IFMT == unix.S_IFDIR
	if f.err == nil && f.src != "" && (f.h.bt != f.bt || f.h.bt.nsec >= 1e9 || f.h.flags&fListed != 0 && !dir || f.h.flags&fData != 0 && !reg) {
		f.err = errors.New("the meta file is that of another file")
	}
	if f.err != nil {
		f.h, f.words = nil, nil
	}
	if f.h != nil && f.src != "" {
		f.older = !c.strict && olderMeta(f.h, &ms, &f.st)
	}
	if f.rec != nil && f.rec.gone && (f.h == nil || f.h.gen != f.rec.gen) {
		f.rec = nil // the record is about an older file
	}
	return f
}

func (p *planner) relTo(abs string) string {
	rel, _ := filepath.Rel(p.d.cache, abs)
	return rel
}

func (p *planner) linkRel(ino uint64) string { return p.relTo(p.c.fs.linkPath(ino)) }
func (p *planner) metaRel(ino uint64) string { return p.relTo(p.c.fs.metaPath(ino)) }

// changed reports whether the meta file says that blocks are changed.
func (f *repairFile) changed() bool { return f.h != nil && hasState(f.words, bDirty) }

// about reports whether pending records are about the file or its names.
func (p *planner) about(f *repairFile) bool {
	return p.c.inos[f.ino] || slices.ContainsFunc(f.names, func(n string) bool { return p.mention[n] })
}

// replay puts the names in data/ right where they are not as the journal
// says. It is right about them, unless it has no checksums.
func (p *planner) replay() error {
	c := p.c
	for _, r := range c.replays {
		var err error
		switch r.kind {
		case replayLost:
			p.danger("a record of the journal is missing")
			p.unlist(parentPath(r.path))
			err = p.recordLost(r)
		case replayBack:
			err = p.nameBack(r)
		case replayName:
			err = p.nameLost(r)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// recordLost: rec is about something that the records before it do not leave
// there.
func (p *planner) recordLost(r replayProblem) error {
	if err := p.begin(); err != nil {
		return err
	}
	for n, recs := range p.objects {
		if !slices.Contains(recs, r.rec) {
			continue
		}
		for _, path := range p.tree.paths(n) {
			p.create(path)
		}
		if n.old || n.made {
			break
		}
		// Not known where it is in backing.
		for _, x := range recs {
			if x.Op == OpRename || x.Op == OpLink {
				p.drop[x] = true
				p.note("", x.P, fmt.Sprintf("the change \"%s to %s\" is not written to BACKING, since it is not known what is to get this name", x.Op, logName(x.P2)))
			}
		}
	}
	p.tellReplay(r, "it is written to backing as far as it can be")
	return nil
}

func (p *planner) tellReplay(r replayProblem, what string) {
	for _, f := range p.c.all {
		if f.Code == "J-REPLAY" && f.Seq == r.rec.Seq && f.Path == r.path && f.Ino == r.ino && f.Class != FsckInfo {
			f.Repair = what
		}
	}
}

// strictReplay: a crash cannot have left the names as they are.
func (p *planner) strictReplay() bool { return p.c.class(true, true) != FsckInfo }

// nameBack: the journal says that a name was removed, and it is there.
func (p *planner) nameBack(r replayProblem) error {
	if !p.strictReplay() {
		return nil // the next mount compares the changes with backing
	}
	c := p.c
	p.danger(fmt.Sprintf("%q is there, but was removed or renamed", r.path))
	var st unix.Stat_t
	if _, err := c.lstat(r.path, &st); err != nil {
		return nil
	}
	only := r.rec.Op == OpUnlink || r.rec.Op == OpRmdir
	for _, x := range c.j.pending {
		if x != r.rec && (related(x.P, r.rec.P) || x.P2 != "" && related(x.P2, r.rec.P)) {
			only = false
		}
	}
	if only {
		p.drop[r.rec] = true
		p.note("", r.path, fmt.Sprintf("the file is still there, so the change \"%s\" is not written to BACKING: remove it again if you want that", r.rec.Op))
		p.tellReplay(r, "it stays, and its removal is forgotten")
		p.unlist(parentPath(r.path))
		return p.begin()
	}
	p.tellReplay(r, "the name is removed")
	return p.clear(r.path, &st)
}

// nameLost: the file that the journal names is not there.
func (p *planner) nameLost(r replayProblem) error {
	if !p.strictReplay() {
		return nil
	}
	c := p.c
	p.danger(fmt.Sprintf("%q is not the file that was changed", r.path))
	n := p.tree.at(r.path)
	if p.isDir(n) {
		p.tellReplay(r, "the directory is made again")
		p.unlist(parentPath(r.path))
		return p.makeDirs(r.path)
	}
	var f *repairFile
	if r.ino != 0 {
		f = p.file(r.ino)
	}
	if f != nil && !c.scan.sealed && f.rec != nil && !f.rec.gone && f.rec.last.P == r.path && p.rename(f) {
		p.tellReplay(r, fmt.Sprintf("the record is corrected: the file is %q", f.names[0]))
		return p.begin()
	}
	if f == nil || f.src == "" {
		return p.forgetObject(r, n)
	}
	p.tellReplay(r, "the file gets the name back that it has in the journal")
	had := f.names // without the new one
	if err := p.name(r.path, f); err != nil {
		return err
	}
	// Its other names are wrong, unless it has hard links in backing.
	if f.h == nil || f.h.bino != "" || int(f.st.Nlink) > len(had)+1 {
		return nil
	}
	right := map[string]bool{}
	for _, x := range c.j.pending {
		if x.Ino == f.ino {
			for _, n := range c.j.NamesNow(x) {
				right[n] = true
			}
		}
	}
	for _, n := range had {
		if !right[n] && !p.taken[n] {
			if err := p.unname(n, f); err != nil {
				return err
			}
		}
	}
	return nil
}

// isDir reports whether an object of the journal is a directory, as far as it
// tells.
func (p *planner) isDir(n *nsNode) bool {
	return len(n.kids) > 0 || slices.ContainsFunc(p.objects[n], func(r *Record) bool { return r.Op == OpMkdir })
}

// forgetObject is for a file or link that is not in the cache any more,
// although records are about it. What they say of it is only written to
// backing if a later record needs it: otherwise the name would get there
// without the file, or would be there and not be seen in the cache.
func (p *planner) forgetObject(r replayProblem, n *nsNode) error {
	recs := p.objects[n]
	exchange := func(x *Record) bool { return x.Flags&renameExchange != 0 }
	keep := slices.ContainsFunc(recs, exchange)
	if !n.made && !keep {
		paths := map[string]bool{}
		for _, x := range recs {
			paths[x.P] = true
			paths[x.P2] = true
		}
		delete(paths, "")
		for m, list := range p.objects {
			keep = keep || m != n && slices.ContainsFunc(list, func(x *Record) bool { return paths[x.P] || paths[x.P2] })
		}
	}
	var what []string
	for _, x := range recs {
		if keep && x.Op != OpData || p.drop[x] {
			continue
		}
		p.drop[x] = true
		s := x.Op
		if x.P2 != "" {
			s += " to " + logName(x.P2)
		} else if x.Name != "" {
			s += " " + logName(x.Name)
		}
		if what = append(what, s); x.Op == OpData && x.Ino != 0 && p.c.recs[x.Ino] != nil {
			p.file(x.Ino).rec = nil
			delete(p.c.recs, x.Ino)
		}
	}
	if len(what) > 0 {
		p.note("", r.path, "it is not in the cache any more, so these changes of it are not written to BACKING: "+strings.Join(what, ", "))
	}
	p.tellReplay(r, "it is gone: its changes are not written to backing")
	if keep {
		p.tellReplay(r, "it is gone: its data is not written to backing")
	}
	p.unlist(parentPath(r.path))
	return p.begin()
}

// rename corrects the path in the data record of file f, from a journal
// without checksums. The inode number and the generation must be right, the
// file must have one name, and no other record may be about the two names.
func (p *planner) rename(f *repairFile) bool {
	r := f.rec.last
	if f.h == nil || f.h.gen != r.Gen || len(f.names) != 1 {
		return false
	}
	for _, x := range p.c.j.pending {
		if x != r && x.Op != OpNoop && (related(x.P, r.P) || related(x.P, f.names[0]) ||
			x.P2 != "" && (related(x.P2, r.P) || related(x.P2, f.names[0]))) {
			return false
		}
	}
	p.note("", f.names[0], fmt.Sprintf("a record of the journal called this file %q, which is corrected", r.P))
	r.P = f.names[0]
	f.rec.name = r.P
	p.c.resealed = true
	return true
}

// name plans that file f gets the name path in data/.
func (p *planner) name(path string, f *repairFile) error {
	if p.made[path] == f.ino {
		return nil
	}
	if err := p.begin(); err != nil {
		return err
	}
	c := p.c
	var st unix.Stat_t
	if _, err := lstatx(c.fs.cpath(path), &st); err == nil && realDirs(c.fs.dataDir, parentPath(path), p.real) == nil {
		if st.Ino == f.ino {
			return nil
		}
		if err := p.clear(path, &st); err != nil {
			return err
		}
	}
	if err := p.makeDirs(parentPath(path)); err != nil {
		return err
	}
	if err := p.fixLink(f); err != nil {
		return err
	}
	p.tell(f.ino, "it gets the name back that it has in the journal")
	p.step(phaseNames, repairStep{Do: stepLink, Path: planPath("data/" + path), To: planPath(p.linkRel(f.ino)), Ino: f.ino})
	p.made[path], p.touched[f.ino] = f.ino, true
	f.names = slices.Insert(slices.Clone(f.names), 0, path)
	p.unlist(parentPath(path))
	return nil
}

// makeDirs plans the directories in data/ that are missing.
func (p *planner) makeDirs(dir string) error {
	var above unix.Stat_t
	if err := unix.Lstat(p.c.fs.dataDir, &above); err != nil {
		return err
	}
	for at := 0; at < len(dir); at++ {
		if n := strings.IndexByte(dir[at:], '/'); n >= 0 {
			at += n
		} else {
			at = len(dir)
		}
		d := dir[:at]
		if p.made[d] != 0 {
			continue
		}
		var st unix.Stat_t
		if realDirs(p.c.fs.dataDir, parentPath(d), p.real) == nil && unix.Lstat(p.c.fs.cpath(d), &st) == nil {
			if st.Mode&unix.S_IFMT == unix.S_IFDIR {
				above = st
				continue
			}
			if err := p.clear(d, &st); err != nil {
				return err
			}
		}
		s := repairStep{Do: stepMkdir, Path: planPath("data/" + d), Mode: above.Mode & 07777, Uid: above.Uid, Gid: above.Gid}
		for _, r := range p.c.j.pending {
			if r.Op == OpMkdir && slices.Contains(p.c.j.NamesNow(r), d) {
				s.Mode, s.Uid, s.Gid = r.Mode&07777, uint32(r.Uid), uint32(r.Gid)
			}
		}
		if !p.c.fs.isRoot {
			s.Mode |= 0700
		}
		p.step(phaseDirs, s)
		p.made[d] = 1
		p.unlist(parentPath(d))
	}
	return nil
}

// clear plans that nothing is at path in data/, where st is now.
func (p *planner) clear(path string, st *unix.Stat_t) error {
	if p.taken[path] {
		return nil
	}
	p.unlist(parentPath(path))
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		p.taken[path] = true
		if st.Mode&unix.S_IFMT == unix.S_IFDIR {
			return p.away(phaseAway, "data/"+path, "lost", "the directory was there instead of another file")
		}
		return p.away(phaseAway, "data/"+path, "old", "")
	}
	f := p.file(st.Ino)
	switch {
	case f.rec != nil || p.about(f) && f.linked:
		// Another record tells what its name is.
		return p.unname(path, f)
	case f.changed() || f.h == nil:
		// Changed, but not in the journal. Or nobody knows what it is.
		p.taken[path] = true
		what := "the file was there instead of the one that the journal names"
		if f.changed() {
			what += "; its changes are in " + blocksOf(f.words)
		}
		f.done = true
		p.tell(f.ino, "set aside in lost/")
		if err := p.away(phaseAway, "data/"+path, "lost", what); err != nil {
			return err
		}
		return p.forget(f)
	}
	return p.throw(f)
}

// blocksOf names the changed blocks.
func blocksOf(words []uint32) string {
	l := &blockList{}
	for b, w := range words {
		if wordState(w) == bDirty {
			l.add(int64(b), 1)
		}
	}
	return showRuns(l.runs)
}

func showRuns(runs []BlockRun) string {
	s := "blocks "
	if len(runs) == 1 && runs[0].N == 1 {
		s = "block "
	}
	for i, r := range runs {
		if i == 20 {
			return s + ", ..."
		}
		if i > 0 {
			s += ", "
		}
		if s += fmt.Sprint(r.From); r.N > 1 {
			s += fmt.Sprintf("-%d", r.From+r.N-1)
		}
	}
	return s
}

// unname plans that file f loses a name in data/, but not the last one.
func (p *planner) unname(path string, f *repairFile) error {
	if err := p.fixLink(f); err != nil {
		return err
	}
	p.taken[path], p.touched[f.ino] = true, true
	f.names = slices.DeleteFunc(slices.Clone(f.names), func(n string) bool { return n == path })
	p.unlist(parentPath(path))
	p.step(phaseAway, repairStep{Do: stepUnlink, Path: planPath("data/" + path), To: planPath(p.linkRel(f.ino)), Ino: f.ino})
	return nil
}

// fixLink plans "<ino>.d" if it is not there or another file.
func (p *planner) fixLink(f *repairFile) error {
	if f.linked {
		return nil
	}
	if err := p.begin(); err != nil {
		return err
	}
	rel := p.linkRel(f.ino)
	if err := p.badLink(f); err != nil {
		return err
	}
	if !isDir(p.abs(parentPath(rel))) && p.made[parentPath(rel)] == 0 {
		p.made[parentPath(rel)] = 1
		p.step(phaseBadLinks, repairStep{Do: stepMkdir, Path: planPath(parentPath(rel)), Mode: 0700, Uid: uint32(os.Geteuid()), Gid: uint32(os.Getegid())})
	}
	p.step(phaseLinks, repairStep{Do: stepLink, Path: planPath(rel), To: planPath(f.src), Ino: f.ino})
	f.linked, p.touched[f.ino] = true, true
	return nil
}

// badLink plans that a wrong "<ino>.d" goes away.
func (p *planner) badLink(f *repairFile) error {
	if !f.badLink {
		return nil
	}
	f.badLink = false
	rel := p.linkRel(f.ino)
	var st unix.Stat_t
	if err := unix.Lstat(p.abs(rel), &st); err != nil {
		return nil
	}
	if st.Mode&unix.S_IFMT == unix.S_IFREG && p.c.shards[st.Ino&0xfff].find(st.Ino) == nil && p.c.fs.linkIno(st.Ino) != st.Ino {
		p.danger("a file without a name was found")
		return p.away(phaseBadLinks, rel, "lost", "a data file without a name")
	}
	return p.away(phaseBadLinks, rel, "old", "")
}

// throw plans that a file goes from the cache with all that it has there.
// Its names are looked up in backing again.
func (p *planner) throw(f *repairFile) error {
	if f.done {
		return nil
	}
	f.done = true
	p.tell(f.ino, tellDrop)
	for _, n := range f.names {
		if p.taken[n] {
			continue
		}
		p.taken[n] = true
		p.unlist(parentPath(n))
		if err := p.away(phaseAway, "data/"+n, "old", ""); err != nil {
			return err
		}
	}
	return p.forget(f)
}

// forget plans that the files in meta/ and links/ of an inode go.
func (p *planner) forget(f *repairFile) error {
	if f.badLink {
		if err := p.badLink(f); err != nil {
			return err
		}
	} else if err := p.away(phaseAway, p.linkRel(f.ino), "old", ""); err != nil {
		return err
	}
	if err := p.away(phaseAway, p.metaRel(f.ino), "old", ""); err != nil {
		return err
	}
	if f.h != nil && binoName.MatchString(f.h.bino) && p.c.fs.indexIno(f.h.bino) == f.ino {
		return p.away(phaseAway, "links/"+f.h.bino, "old", "")
	}
	return nil
}

// unlist notes that a directory is to be listed again.
func (p *planner) unlist(dir string) { p.unlisted[dir] = true }

// eachFile repairs the files that something was found about.
func (p *planner) eachFile() error {
	for _, ino := range slices.Sorted(maps.Keys(p.c.codes)) {
		if err := p.ctx.Err(); err != nil {
			return err
		}
		codes := p.c.codes[ino]
		if slices.ContainsFunc(codes, func(s string) bool { return s != "J-REPLAY" }) {
			if err := p.repairFile(p.file(ino), codes); err != nil {
				return fmt.Errorf("%s: %w", logName(p.file(ino).show()), err)
			}
		}
	}
	return nil
}

func (p *planner) repairFile(f *repairFile, codes []string) error {
	c := p.c
	has := func(cs ...string) bool {
		return slices.ContainsFunc(cs, func(s string) bool { return slices.Contains(codes, s) })
	}
	if f.done {
		return nil
	}
	if err := p.begin(); err != nil {
		return err
	}
	if has("E-NLINK") {
		// A name in data/ is lost, or a program made a link of its own.
		p.allDirs = true
		p.tell(f.ino, "all directories are listed again")
	}
	if f.src == "" {
		// Only a meta file, and a link to something else.
		p.tell(f.ino, "what is left of it in meta/ is removed")
		f.done = true
		return p.forget(f)
	}
	if f.st.Mode&unix.S_IFMT != unix.S_IFREG {
		if f.h != nil {
			return nil
		}
		p.tell(f.ino, "its meta file is removed")
		if f.st.Mode&unix.S_IFMT == unix.S_IFDIR {
			p.did[f.ino] = "its meta file is removed, and it is listed again"
		}
		return p.away(phaseAway, p.metaRel(f.ino), "old", "")
	}

	if len(f.names) == 0 && !slices.Contains(slices.Collect(maps.Values(p.made)), f.ino) {
		if f.rec != nil && !f.rec.gone {
			p.danger(fmt.Sprintf("the changed file %q had lost its name", f.rec.name))
			if err := p.name(f.rec.name, f); err != nil {
				return err
			}
		} else {
			return p.orphan(f)
		}
	}
	if has("L-BINO") {
		if err := p.fixIndex(f); err != nil {
			return err
		}
	}
	if f.badLink || !f.linked && f.h != nil && f.h.flags&fData != 0 || !f.linked && f.rec != nil {
		if f.rec != nil || f.changed() {
			p.danger(fmt.Sprintf("the link in meta/ of the changed file %q was wrong", f.show()))
		}
		p.tell(f.ino, "its link in meta/ is made anew")
		if err := p.fixLink(f); err != nil {
			return err
		}
	}
	if f.rec != nil || f.changed() {
		return p.changedFile(f, has("M-LEN", "S-SIZE", "S-BSIZE"))
	}
	if f.h == nil && c.lost && f.st.Blocks > 0 {
		// The record of a change may be lost, and with it the only sign
		// of that.
		p.danger(fmt.Sprintf("whether %q was changed is not known", f.show()))
		p.tell(f.ino, "set aside in lost/")
		f.done = true
		for i, n := range f.names {
			p.taken[n] = true
			p.unlist(parentPath(n))
			where, why := "old", ""
			if i == 0 {
				where, why = "lost", "its meta file is damaged, and so is the journal: whether it was changed is not known"
			}
			if err := p.away(phaseAway, "data/"+n, where, why); err != nil {
				return err
			}
		}
		return p.forget(f)
	}
	if f.h == nil || has("S-SIZE", "S-BSIZE", "C-READ") {
		if p.about(f) {
			return p.reset(f)
		}
		return p.throw(f)
	}
	if !has("M-LEN", "M-SUM", "B-RESV", "B-BEYOND", "B-HOLE", "B-DATA00", "C-DATA") {
		return nil
	}
	return p.cleanFile(f)
}

// orphan is for a data file that has no name in data/, and that no record
// names.
func (p *planner) orphan(f *repairFile) error {
	f.done = true
	if f.changed() || f.h == nil && p.c.lost {
		why := "a file that lost its name: whether it was changed is not known"
		if f.changed() {
			why = "a changed file that lost its name; its changes are in " + blocksOf(f.words)
		}
		p.danger("a changed file had lost its name")
		p.tell(f.ino, "set aside in lost/")
		p.allDirs = true
		if err := p.away(phaseAway, p.linkRel(f.ino), "lost", why); err != nil {
			return err
		}
		return p.away(phaseAway, p.metaRel(f.ino), "old", "")
	}
	p.tell(f.ino, "removed from the cache, and all directories are listed again")
	p.allDirs = true
	return p.forget(f)
}

// fixIndex plans the entry in links/ of a file with hard links in backing.
func (p *planner) fixIndex(f *repairFile) error {
	if f.h == nil || f.h.bino == "" {
		return nil
	}
	rel := "links/" + f.h.bino
	if binoName.MatchString(f.h.bino) && !pathExists(p.abs(rel)) && p.made[rel] == 0 {
		p.tell(f.ino, "its link in links/ is made anew")
		if !isDir(p.abs("links")) && p.made["links"] == 0 {
			p.made["links"] = 1
			p.step(phaseDirs, repairStep{Do: stepMkdir, Path: "links", Mode: 0700, Uid: uint32(os.Geteuid()), Gid: uint32(os.Getegid())})
		}
		p.made[rel], p.touched[f.ino] = f.ino, true
		p.step(phaseNames, repairStep{Do: stepLink, Path: planPath(rel), To: planPath(f.src), Ino: f.ino})
		return nil
	}
	// It is that of another file. Names that are not in the cache yet get
	// a file of their own.
	p.tell(f.ino, "its link in links/ is not used any more")
	f.h.bino, f.h.unseen = "", 0
	return p.putMeta(f, f.h, f.words)
}

// putMeta plans a new meta file.
func (p *planner) putMeta(f *repairFile, h *metaHdr, words []uint32) error {
	n := *h
	if n.dataCtime = 0; f.rec != nil && !f.older {
		// The words know all changes, whatever the ctime is now.
		n.dataCtime = ctimePunching
	} else if f.older {
		n.dataCtime = 1 // surely another one
	}
	rel := p.metaRel(f.ino)
	// Only the last one counts.
	p.plan.steps = slices.DeleteFunc(p.plan.steps, func(s repairStep) bool {
		if s.Do != stepPut || string(s.Path) != rel {
			return false
		}
		os.Remove(p.abs(s.New))
		if s.Old != "" {
			os.Remove(p.abs(s.Old))
		}
		return true
	})
	if d := parentPath(rel); !isDir(p.abs(d)) && p.made[d] == 0 {
		p.made[d] = 1
		p.step(phaseBadLinks, repairStep{Do: stepMkdir, Path: planPath(d), Mode: 0700, Uid: uint32(os.Geteuid()), Gid: uint32(os.Getegid())})
	}
	p.marked[f.ino] = true
	return p.put(phaseMeta, rel, encodeMeta(p.c.fs.bs, f.ino, &n, words))
}

// cleanFile is for a file without changes whose blocks are not all right.
func (p *planner) cleanFile(f *repairFile) error {
	h, words := f.h, f.words
	if h.flags&fData == 0 {
		if !p.marked[f.ino] && p.did[f.ino] == "" {
			p.tell(f.ino, "its meta file is written anew")
			return p.putMeta(f, h, words)
		}
		return nil
	}
	df, err := openRead(p.abs(f.src), 0)
	if err != nil {
		return err
	}
	defer df.Close()
	fd := int(df.Fd())
	if p.c.numBlocks(f.st.Size) > 1<<26 && p.c.numBlocks(f.st.Size) != int64(len(words)) {
		return p.throw(f)
	}
	if p.odd(h, words, f.st.Size) {
		words, _ = p.c.fs.usableWords(fd, f.st.Size, words)
	}
	k, err := p.look(f, h, words, df, f.st.Size)
	if err != nil {
		return err
	}
	if len(k.failed[0].runs) > 0 {
		if p.about(f) {
			return p.reset(f)
		}
		return p.throw(f)
	}
	words = slices.Clone(words)
	var gone blockList
	gone.all = true
	for _, l := range []*blockList{&k.hole[0], &k.wrong[0]} {
		eachBlock(l.runs, func(b int64) { words[b] = 0 })
	}
	d := dataMap{fd: fd, bs: int(p.c.fs.bs)}
	for b := range int64(len(words)) {
		if !isCached(words[b]) && !d.hole(b) {
			gone.add(b, 1)
		}
	}
	p.tell(f.ino, "blocks in doubt are removed from the cache, they are fetched again")
	if err := p.punch(f, df, gone.runs, f.st.Size); err != nil {
		return err
	}
	return p.putMeta(f, h, words)
}

func eachBlock(runs []BlockRun, fn func(b int64)) {
	for _, r := range runs {
		for b := r.From; b < r.From+r.N; b++ {
			fn(b)
		}
	}
}

// odd reports whether the words of a file with the given size cannot be all
// right.
func (p *planner) odd(h *metaHdr, words []uint32, size int64) bool {
	return h.torn || slices.ContainsFunc(words, impossible) || h.version != 2 && int64(len(words)) != p.c.numBlocks(size)
}

// look compares words with the data as the check does.
func (p *planner) look(f *repairFile, h *metaHdr, words []uint32, df *os.File, size int64) (*wordCheck, error) {
	path := p.d.path("new/look")
	defer os.Remove(path)
	buf := encodeMeta(p.c.fs.bs, f.ino, h, words)
	if err := os.WriteFile(path, buf, 0600); err != nil {
		return nil, err
	}
	mf, err := openRead(path, 0)
	if err != nil {
		return nil, err
	}
	defer mf.Close()
	nh, err := decodeHeader(buf, f.ino, p.c.fs.bs)
	if err != nil {
		return nil, err
	}
	st := f.st
	st.Size = size
	k, err := p.w.checkWords(mf, copy(p.w.raw, buf), int64(len(buf)), nh, df, &st)
	if err == nil {
		err = p.ctx.Err()
	}
	return k, err
}

// punch plans that blocks of a file are removed, and gives it another size.
// They are saved in old/.
func (p *planner) punch(f *repairFile, df *os.File, runs []BlockRun, size int64) error {
	if len(runs) == 0 && size == f.st.Size {
		return nil
	}
	s := repairStep{Do: stepPunch, Path: planPath(f.src), Ino: f.ino, Blocks: runs, Was: f.st.Size, Size: size, Mtime: f.st.Mtim.Nano()}
	if len(runs) > 0 {
		p.n++
		s.Old = p.fsckRel(fmt.Sprintf("old/%d", p.n))
		if err := p.copy(df, runs, f.st.Size, p.abs(s.Old), &f.st); err != nil {
			return err
		}
	}
	p.touched[f.ino] = true
	p.step(phasePunch, s)
	return nil
}

// copy makes a file at path with the given blocks of file df, and holes.
func (p *planner) copy(df *os.File, runs []BlockRun, size int64, path string, st *unix.Stat_t) error {
	var n int64
	for _, r := range runs {
		n += r.N * p.c.fs.bs
	}
	if err := p.room(min(n, st.Blocks*512+p.c.fs.bs)); err != nil {
		return err
	}
	if err := repairPoint("save " + path); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		return err
	}
	if err := copyRuns(int(df.Fd()), int(f.Fd()), runs, p.c.fs.bs, size); err != nil {
		return err
	}
	return futimens(int(f.Fd()), []unix.Timespec{st.Atim, st.Mtim})
}

// save copies blocks of a file to lost/.
func (p *planner) save(f *repairFile, df *os.File, runs []BlockRun, why string) error {
	if len(runs) == 0 {
		return nil
	}
	name, err := p.lostName(f.show())
	if err != nil {
		return err
	}
	if err := p.copy(df, runs, f.st.Size, p.d.path("lost/"+name), &f.st); err != nil {
		return err
	}
	p.note(name, f.show(), fmt.Sprintf("%s of %d bytes: %s", showRuns(runs), p.c.fs.bs, why))
	return nil
}

// reset is for a file without changes that pending records are about: it
// stays, but nothing of it is cached any more.
func (p *planner) reset(f *repairFile) error {
	f.done = true
	size := f.st.Size
	h := &metaHdr{bt: f.bt}
	if f.h != nil {
		*h = *f.h
		h.flags &^= fData | fBlocks
		if h.flags&fSnap != 0 {
			size = h.snapSize
		}
	}
	df, err := openRead(p.abs(f.src), 0)
	if err != nil {
		return err
	}
	defer df.Close()
	bs := p.c.fs.bs
	data := blockList{all: true}
	for off := int64(0); off < f.st.Size; {
		from, err := unix.Seek(int(df.Fd()), off, unix.SEEK_DATA)
		if err != nil {
			break
		}
		if off, err = unix.Seek(int(df.Fd()), from, unix.SEEK_HOLE); err != nil {
			return err
		}
		first := from / bs
		if n := len(data.runs); n > 0 {
			first = max(first, data.runs[n-1].From+data.runs[n-1].N)
		}
		if end := p.c.numBlocks(off); end > first {
			data.add(first, end-first)
		}
	}
	p.tell(f.ino, "its cached data is removed, it is fetched again")
	if err := p.punch(f, df, data.runs, size); err != nil {
		return err
	}
	return p.putMeta(f, h, nil)
}

// changedFiles is for files with pending changes that all count as changed
// where they are cached.
func (p *planner) changedFiles() error {
	if !p.allData {
		return nil
	}
	for _, ino := range slices.Sorted(maps.Keys(p.c.recs)) {
		f := p.file(ino)
		if f.done || f.rec == nil || f.src == "" || f.st.Mode&unix.S_IFMT != unix.S_IFREG {
			continue
		}
		if err := p.fixLink(f); err != nil {
			return err
		}
		if err := p.changedFile(f, false); err != nil {
			return fmt.Errorf("%s: %w", logName(f.show()), err)
		}
	}
	return nil
}

// changedFile is for a file with changes: rec is their record, nil if there
// is none. unsure: its size is in doubt, so the changes are also saved.
func (p *planner) changedFile(f *repairFile, unsure bool) error {
	c, fs := p.c, p.c.fs
	f.done = true
	bs := fs.bs
	df, err := openRead(p.abs(f.src), 0)
	if err != nil {
		return err
	}
	defer df.Close()
	fd := int(df.Fd())
	size := f.st.Size
	h, words := f.h, slices.Clone(f.words)
	same := h != nil && (f.rec == nil || f.rec.gen == h.gen) && h.flags&fData != 0
	if same && !f.older && !h.torn && h.version != 2 && !slices.ContainsFunc(words, impossible) {
		if n := p.sizeBefore(h, words, df, size); n > 0 {
			p.tell(f.ino, fmt.Sprintf("it gets its size of %d bytes back", n))
			p.danger(fmt.Sprintf("the changed file %q had another size", f.show()))
			size = n
		}
	}
	if c.numBlocks(size) > 1<<28 {
		return fmt.Errorf("a changed file of %d bytes: its size is damaged", size)
	}
	j := judged{h: h, words: words, sums: true}
	if f.rec != nil {
		j = fs.judgeMeta(f.show(), h, words, f.err, f.bt, f.rec.gen, size, true)
	} else if p.odd(h, words, size) {
		j.words, _ = fs.usableWords(fd, size, words)
	}
	h, words = j.h, j.words
	if n := c.numBlocks(size); int64(len(words)) < n {
		words = append(words, make([]uint32, n-int64(len(words)))...)
	}
	words = words[:c.numBlocks(size)]
	var gone, bad blockList
	gone.all, bad.all = true, true
	// The words of a file whose data is newer say little.
	if !j.all && !f.older {
		k, err := p.look(f, h, words, df, size)
		if err != nil {
			return err
		}
		if len(k.failed[0].runs)+len(k.failed[1].runs) > 0 {
			p.left[f.ino] = true
			p.tell(f.ino, fmt.Sprintf("not repaired: data cannot be read (%v)", k.err))
			p.danger(fmt.Sprintf("changed data of %q cannot be read", f.show()))
		}
		eachBlock(k.hole[0].runs, func(b int64) { words[b] = 0 })
		eachBlock(k.hole[1].runs, func(b int64) { words[b] = 0; bad.add(b, 1) })
		if len(bad.runs) > 0 {
			p.danger(fmt.Sprintf("changed data of %q was lost", f.show()))
			p.tell(f.ino, "the lost blocks are fetched again from backing without the change, or are zeros if it does not have them")
			p.note("", f.show(), showRuns(bad.runs)+" of "+fmt.Sprint(bs)+" bytes: changed, but only holes are there now: the changes are lost")
		}
		eachBlock(k.wrong[0].runs, func(b int64) { words[b] = 0; gone.add(b, 1) })
		if len(k.wrong[0].runs) > 0 {
			p.tell(f.ino, "the wrong blocks are removed from the cache, they are fetched again")
		}
		if err := p.save(f, df, k.wrong[1].runs, "changed, but the data does not fit its checksum"); err != nil {
			return err
		}
		var back, kept bool
		eachBlock(k.wrong[1].runs, func(b int64) {
			if (b+1)*bs <= h.backingSize || size <= h.backingSize {
				words[b], back = 0, true
				gone.add(b, 1)
			} else {
				words[b], kept = bDirty, true // better than zeros
			}
		})
		if back || kept {
			p.danger(fmt.Sprintf("changed data of %q did not fit its checksum", f.show()))
		}
		if back {
			p.tell(f.ino, "the wrong blocks are set aside in lost/, and fetched again from backing without the change")
		}
		if kept {
			p.tell(f.ino, "the wrong blocks stay, since backing does not have them; a copy is in lost/")
		}
		if len(k.data.runs) > 0 {
			if err := p.save(f, df, k.data.runs, "the data was in the cache, but not said to be changed or cached"); err != nil {
				return err
			}
			p.danger(fmt.Sprintf("%q had data that was not said to be cached", f.show()))
			p.tell(f.ino, "the data that is not said to be cached is set aside in lost/")
			eachBlock(k.data.runs, func(b int64) { gone.add(b, 1) })
		}
	} else if !f.older {
		p.danger(cmp.Or(j.damage, j.odd))
		if j.sums {
			// A word that is damaged says nothing about the data.
			k, err := p.look(f, h, words, df, size)
			if err != nil {
				return err
			}
			for i := range 2 {
				eachBlock(k.wrong[i].runs, func(b int64) { words[b] &= 3 })
			}
			if f.h != nil && p.odd(f.h, f.words, size) {
				h.torn = true
			}
		}
	}
	slices.SortFunc(gone.runs, func(a, b BlockRun) int { return cmp.Compare(a.From, b.From) })
	if j.all || f.older || p.allData && f.rec != nil {
		p.tell(f.ino, "all its cached data counts as changed")
		cut := gone
		words, _ = fs.changedBlocks(fd, size, h, words, j.sums && !f.older, p.hasHoles)
		eachBlock(cut.runs, func(b int64) { words[b] = 0 })
		p.danger(fmt.Sprintf("which blocks of %q were changed was not known", f.show()))
	}
	h.flags &^= fBlocks
	h.backingSize = min(h.backingSize, size)
	if h.version == 2 && h.flags&fSnap != 0 && h.snapSize >= 0 {
		h.backingSize = min(h.backingSize, h.snapSize)
	}
	if h.atime == 0 {
		h.atime = time.Now().UnixNano()
	}
	f.older = false // not any more
	if err := p.punch(f, df, gone.runs, size); err != nil {
		return err
	}
	if f.rec == nil && hasState(words, bDirty) {
		if err := p.addRecord(f, h); err != nil {
			return err
		}
	}
	if c.lost && f.rec == nil || unsure {
		var l blockList
		l.all = true
		for b, w := range words {
			if wordState(w) == bDirty {
				l.add(int64(b), 1)
			}
		}
		why := "a copy of the changes, since the size of the file is in doubt"
		if c.lost && f.rec == nil {
			why = "a copy of the changes, since the journal had lost their record, and maybe another name of the file"
		}
		p.danger(fmt.Sprintf("the changed file %q was damaged", f.show()))
		if err := p.save(f, df, l.runs, why); err != nil {
			return err
		}
	}
	if p.did[f.ino] == "" {
		p.tell(f.ino, "its meta file is written anew")
	}
	if f.rec == nil {
		f.rec = &fsckRec{name: f.show(), gen: h.gen} // for putMeta
	}
	return p.putMeta(f, h, words)
}

// sizeBefore returns the size that a file had before damage made it longer,
// 0 if it was not, or if that is not known. The checksum of the last block
// tells, since it covers its length.
func (p *planner) sizeBefore(h *metaHdr, words []uint32, df *os.File, size int64) int64 {
	c := p.c
	bs := c.fs.bs
	n := int64(len(words))
	have := c.numBlocks(size)
	if n == 0 || have < n {
		return 0
	}
	if _, err := unix.Seek(int(df.Fd()), n*bs, unix.SEEK_DATA); have > n && err != unix.ENXIO {
		return 0
	}
	last := words[n-1]
	if isCached(last) && hasSum(last) {
		buf := make([]byte, min(bs, size-(n-1)*bs))
		if _, err := df.ReadAt(buf, (n-1)*bs); err != nil {
			return 0
		}
		data := len(bytes.TrimRight(buf, "\x00"))
		crc := uint32(0)
		for i := range buf {
			crc = crc32.Update(crc, castagnoli, buf[i:i+1])
			if l := int64(i + 1); i+1 >= data && blockSum(crc, h.gen, n-1, l) == last&sumMask {
				if (n-1)*bs+l == size {
					return 0
				}
				return (n-1)*bs + l
			}
		}
	}
	if have == n {
		return 0
	}
	for _, s := range []int64{h.backingSize, h.snapSize} {
		if c.numBlocks(s) == n {
			return s
		}
	}
	return n * bs
}

// addRecord adds a data record for a file with changes that has none, and
// what makes the file if it was never in backing.
func (p *planner) addRecord(f *repairFile, h *metaHdr) error {
	name := f.show()
	if len(f.names) == 0 {
		name = f.rec.name
	}
	p.danger(fmt.Sprintf("the changes of %q were not in the journal", name))
	p.tell(f.ino, "a record of the change is added to the journal")
	// Records of names may be lost too.
	p.noRecs, p.allDirs = true, true
	if h.flags&fSnap == 0 {
		p.create(name)
	}
	p.add = append(p.add, &Record{Time: time.Now().UnixNano(), Op: OpData, P: name, Ino: f.ino, Gen: h.gen})
	return nil
}

// create adds the records that make the file or directory at path in data/,
// and the directories above it, if it was made here and no record says so.
func (p *planner) create(path string) {
	for at := 0; at <= len(path); at++ {
		if n := strings.IndexByte(path[at:], '/'); n >= 0 {
			at += n
		} else {
			at = len(path)
		}
		rel := path[:at]
		n := p.tree.at(rel)
		var st unix.Stat_t
		bt, err := p.c.lstat(rel, &st)
		if n.made || err != nil {
			continue
		}
		dir := st.Mode&unix.S_IFMT == unix.S_IFDIR
		if e := p.c.shards[st.Ino&0xfff].find(st.Ino); (dir || rel != path) && (e == nil || e.flags&entNew == 0) {
			continue
		}
		p.c.fs.fixStat(&st, bt)
		r := &Record{Time: time.Now().UnixNano(), Op: OpMknod, P: rel, Mode: st.Mode, Uid: int(st.Uid), Gid: int(st.Gid), Ino: st.Ino}
		if dir {
			r.Op, r.Mode = OpMkdir, st.Mode&07777
		}
		var up unix.Stat_t
		if unix.Lstat(p.c.fs.cpath(parentPath(rel)), &up) == nil {
			r.Pd = up.Ino
		}
		n.made = true
		p.danger(fmt.Sprintf("the new file or directory %q was not in the journal", rel))
		// It has the name that the first record about it says.
		if recs := p.objects[n]; n.old {
			r.P = n.back
			p.front = append(p.front, r)
		} else if len(recs) > 0 {
			if r.P = recs[0].P; recs[0].Op == OpLink {
				r.P = recs[0].P2
			}
			p.before[recs[0]] = append(p.before[recs[0]], r)
		} else {
			p.add = append(p.add, r)
		}
	}
}

// newEntries adds records for files and directories that were made here if
// the journal has lost some: otherwise they would go when their directory is
// listed again.
func (p *planner) newEntries() error {
	c := p.c
	if !c.lost && !p.noRecs {
		return nil
	}
	since := int64(0) // the first change that is pending, or was
	for _, t := range c.scan.times {
		if since == 0 || t < since {
			since = t
		}
	}
	var paths, links []string
	var mu sync.Mutex
	c.walk(p.ctx, c.fs.dataDir, func(rel string, st *unix.Stat_t, _ btime) {
		e := c.shards[st.Ino&0xfff].find(st.Ino)
		link := st.Mode&unix.S_IFMT == unix.S_IFLNK && st.Ctim.Nano() >= since
		if rel == "" || !link && (e == nil || e.flags&entNew == 0) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if link {
			links = append(links, rel)
		} else {
			paths = append(paths, rel)
		}
	}, func(string, error) {})
	slices.Sort(links)
	for _, rel := range links {
		// Nothing in the cache tells whether it is in backing.
		if to, err := os.Readlink(c.fs.cpath(rel)); err == nil && c.lost && !p.tree.at(rel).made {
			p.note("", rel, fmt.Sprintf("a symbolic link to %s: if it was made here, its record may be lost, and it will vanish", logName(to)))
		}
	}
	slices.Sort(paths)
	for _, rel := range paths {
		if !p.taken[rel] {
			p.create(rel)
		}
	}
	return nil
}

// listAgain plans the directories that are to be listed again.
func (p *planner) listAgain() error {
	c := p.c
	one := func(ino uint64) error {
		e := c.shards[ino&0xfff].find(ino)
		if e == nil || e.flags&entDir == 0 || e.flags&entListed == 0 {
			return nil
		}
		if err := p.begin(); err != nil {
			return err
		}
		var ms unix.Stat_t
		if err := unix.Lstat(c.fs.metaPath(ino), &ms); err != nil {
			return err
		}
		e.flags &^= entListed
		p.step(phaseUnlist, repairStep{Do: stepUnlist, Path: planPath(p.metaRel(ino)), Ino: ino, Mtime: ms.Mtim.Nano()})
		return nil
	}
	if p.allDirs {
		for i := range c.shards {
			for k := range c.shards[i].ents {
				if err := one(c.shards[i].ents[k].ino); err != nil {
					return err
				}
			}
		}
		return nil
	}
	for _, dir := range slices.Sorted(maps.Keys(p.unlisted)) {
		// Or the one above it, if it is lost.
		for {
			var st unix.Stat_t
			if _, err := c.lstat(dir, &st); err == nil || dir == "" {
				if err := one(st.Ino); err != nil {
					return err
				}
				break
			}
			dir = parentPath(dir)
		}
	}
	return nil
}

// keepSums is for the other files with pending changes. Without the clean
// markers, the next mount takes all their cached data for changed if the
// meta file seems to be older than the data, and forgets the checksums. We
// know better, and data that is damaged would not be found any more.
func (p *planner) keepSums() error {
	if p.d.id == "" {
		return nil
	}
	for _, ino := range slices.Sorted(maps.Keys(p.c.recs)) {
		f := p.file(ino)
		if p.marked[ino] || f.done || f.rec == nil || f.h == nil || f.src == "" || f.older || f.h.torn || f.h.flags&fData == 0 {
			continue
		}
		var ms unix.Stat_t
		if err := unix.Lstat(p.c.fs.metaPath(ino), &ms); err != nil {
			return err
		}
		if p.touched[ino] || olderMeta(f.h, &ms, &f.st) {
			if err := p.putMeta(f, f.h, f.words); err != nil {
				return err
			}
		}
	}
	return nil
}

// strangeFiles sets aside what does not belong in meta/. It can be a link
// to data that has no other name.
func (p *planner) strangeFiles() error {
	for _, rel := range p.c.strange {
		p.code["M-NAME"] = "set aside in lost/"
		var st unix.Stat_t
		if unix.Lstat(p.abs(rel), &st) == nil && (st.Mode&unix.S_IFMT == unix.S_IFDIR || strings.HasSuffix(rel, ".d")) {
			p.danger("data was found where it does not belong")
		}
		if err := p.away(phaseBadLinks, rel, "lost", "it does not belong in meta/"); err != nil {
			return err
		}
	}
	return nil
}

// UndoRepair takes back repair id of the cache in dir. It fails if the cache
// has changed since.
func UndoRepair(ctx context.Context, dir, id string) error {
	c, err := lockForFsck(FsckConfig{CacheDir: dir})
	if err != nil {
		return err
	}
	defer c.Close()
	cache := c.cfg.CacheDir
	ds, err := repairs(cache)
	if err != nil {
		return err
	}
	k := slices.IndexFunc(ds, func(d repairDir) bool { return d.id == id })
	if k < 0 || !ds[k].planned() {
		return fmt.Errorf("the cache has no repair %q", id)
	}
	d := ds[k]
	switch {
	case d.has("undone"):
		return fmt.Errorf("the repair %s is undone already", id)
	case d.has("given-up"):
		return fmt.Errorf("the repair %s was not finished, and the cache has changed since", id)
	}
	for _, l := range ds[k+1:] {
		if l.planned() && !l.has("undone") {
			return fmt.Errorf("the cache was repaired again since: undo %s first", l.id)
		}
	}
	r := &planRun{d: d, real: map[string]bool{}}
	if r.plan, err = readPlan(d); err != nil {
		return err
	}
	if r.plan.Session != sessionOf(cache) {
		return errors.New("the cache was mounted since the repair, so it cannot be undone")
	}
	if why := c.movedNow(); why != "" {
		return fmt.Errorf("the cache was moved since the repair, so it cannot be undone: %s", why)
	}
	if d.unfinished() == "" {
		made := map[string]bool{}
		for _, s := range r.plan.steps {
			if s.Do != stepMove && s.Do != stepUnlink {
				made[string(s.Path)] = true
			}
		}
		for _, s := range r.plan.steps {
			if err := ctx.Err(); err != nil {
				return err
			}
			if what, err := s.check(r, made); err != nil {
				return err
			} else if what != "" {
				return fmt.Errorf("the cache was changed since the repair, so it cannot be undone: %s", what)
			}
		}
	}
	return r.undo(ctx)
}
