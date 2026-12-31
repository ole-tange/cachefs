// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Config holds the settings of a mounted cache file system.
type Config struct {
	Backing   string // slow directory
	CacheDir  string // local cache directory (data/, meta/, ...)
	BlockSize int64  // cache block size, default 1 MiB
	// ReadAhead is the number of extra blocks fetched after a missing
	// block when reading.
	ReadAhead int
	// FlushDelay is how long a change waits in the journal before it
	// is written to the backing directory.
	FlushDelay time.Duration
	// FlushJobs is how many independent operations are applied to the
	// backing directory at the same time (default 8).
	FlushJobs int
	// SlowFlush (debug) sleeps 1s/30 before each journal operation is
	// applied, so the flusher lags behind.
	SlowFlush bool
	// CacheSize is the maximum number of bytes of file data kept in
	// the cache. If it is 0, CachePercent is used instead.
	CacheSize int64
	// CachePercent (when CacheSize is 0) sets the capacity to this
	// percentage of (free space in the cache directory + what is already
	// cached), recomputed every CacheResize. 0 means 50.
	CachePercent float64
	// CacheResize is how often a percentage capacity is recomputed
	// (default 1 minute).
	CacheResize time.Duration
	// KeepFree is how much of the disk of the cache is kept free, in bytes.
	// If it is 0, it is KeepFreePercent of what is cached, but 64 MiB to
	// 1 GiB, and at most 1/16 of the disk (space.go). 0 means 1, a negative
	// value that nothing is kept free.
	KeepFree        int64
	KeepFreePercent float64
	// CheckpointInterval is how often the block words are written to the meta
	// files and the journal is fsynced.
	CheckpointInterval time.Duration
	// Prefetch of file data (pool.go); the zero values mean the
	// defaults. All can be changed while mounted through
	// /.cachefs/prefetch.
	//
	// NoStream turns off stream detection and the adaptive window;
	// the read-ahead stays.
	NoStream bool
	// StreamLead is the lead in time that is wanted for a stream that
	// reads at a tempo of its own, like a player (default 65s).
	StreamLead time.Duration
	// StreamMaxAhead is the largest prefetch window of one stream
	// (default 256 MiB).
	StreamMaxAhead int64
	// PrefetchJobs is the largest number of reads from the backing
	// directory that prefetch file data at a time (default 4).
	PrefetchJobs int
	// CloseGrace is how long prefetch goes on after the last close of
	// a file; 0 means max(5s, 20 × the backing latency).
	CloseGrace time.Duration
	// ColdInsert is where in the LRU prefetched data is inserted, from
	// the front (0) to the back (1); 0 means 0.9, a negative value 0.
	ColdInsert float64
	// PrefetchRate caps the bandwidth of all prefetch, in bytes per
	// second; 0 means no cap. Client reads are not capped.
	PrefetchRate int64
	// ExtentBlocks is the LRU granularity in blocks.
	ExtentBlocks int64
	// CtlName is the name of the hidden control directory in the root.
	CtlName string
	// MountPoint is the absolute mount point, put in the control file
	// "busy"; empty: the script finds it from its own path.
	MountPoint string
	// Offline: do not compare cached files with the backing directory
	// at the first open after a mount.
	Offline bool
	// Nearline: backing is on disks that spin down. It is only touched
	// when a client needs something that is not cached; then all
	// pending changes are written at once (see nearline.go).
	Nearline bool
	// NearlineAwake is how long backing counts as awake after it was
	// last touched (default 1 minute).
	NearlineAwake time.Duration
	NoCopyXattrs  bool
	// Force: mount although the journal is damaged (damage.go), or backing
	// does not look like the directory of this cache (here.go).
	Force  bool
	Logger *log.Logger
}

func (c *Config) setDefaults() {
	if c.BlockSize == 0 {
		c.BlockSize = 1 << 20
	}
	if c.ReadAhead < 0 {
		c.ReadAhead = 0
	}
	if c.CheckpointInterval == 0 {
		c.CheckpointInterval = 2 * time.Second
	}
	if c.KeepFree == 0 && c.KeepFreePercent == 0 {
		c.KeepFreePercent = 1
	}
	if c.ExtentBlocks == 0 {
		c.ExtentBlocks = 16
	}
	if c.FlushJobs == 0 {
		c.FlushJobs = 8
	}
	if c.NearlineAwake <= 0 {
		c.NearlineAwake = time.Minute
	}
	if c.CtlName == "" {
		c.CtlName = ".cachefs"
	}
	if c.Logger == nil {
		c.Logger = NewLogger(os.Stderr)
	}
}

// testHookLRUSnapTaken, if set (tests), is called at mount right after
// the clean marker was removed.
var testHookLRUSnapTaken func(*FS)

// FS is the cache file system.
type FS struct {
	cfg      Config
	bs       int64
	backing  string
	dataDir  string
	metaDir  string
	linksDir string
	// tmpDir holds placeholders while they are made; they are renamed
	// into data/ when complete (see placeholderStat).
	tmpDir string
	tmpSeq atomic.Uint64
	isRoot bool
	euid   int
	egid   int
	umask  uint32
	// noRename2: the backing directory does not support renameat2 flags.
	noRename2 atomic.Bool
	// prefetch: directories being listed in the background.
	prefetch    sync.Map
	prefetchSem chan struct{}
	snapMu      sync.Mutex
	snapPend    map[uint64]string
	snapBusy    map[uint64]int // taken from snapPend, being refreshed
	rootIno     uint64         // inode of cache/data
	log         *log.Logger
	mcache      metaCache

	j *Journal
	// nsMu serializes namespace changes of the cache together with
	// their journal records, so the journal order is the cache order.
	nsMu sync.Mutex

	statesMu sync.Mutex
	states   map[uint64]*fileState

	cachedBlocks atomic.Int64
	dirtyBlocks  atomic.Int64
	capacity     atomic.Int64
	lru          *lru
	space        spaceGuard
	// cacheID is the random id in CACHE/cacheid; lruFrom says how the
	// LRU was built at mount: "snapshot" (lru.snap) or "scan".
	cacheID uint64
	lruFrom string

	// CACHE/identity (identity.go): what it says in this mount, why the
	// cache was rekeyed at this mount ("": it was not moved), and the
	// device number of the backing directory.
	ident      identity
	moved      string
	backingDev uint64
	// Its mtime (unix ns), and the writes to meta files and the journal
	// when it was set (touchIdentity).
	idStamp    int64
	idWrites   int64
	metaWrites atomic.Int64

	dirLocks [256]sync.Mutex
	// linkLocks guard the entries of cache/links (see linkLock).
	linkLocks [64]sync.Mutex
	listMu    sync.Mutex
	listJobs  map[uint64]*listJob

	flushMu    sync.Mutex
	flushErr   string        // last error of the flusher ...
	flushErrAt uint64        // ... and the record it was about
	forceFlush atomic.Int32  // a blocking sync is running
	flushUntil atomic.Uint64 // background flush: records up to this seq go now
	paused     atomic.Bool
	// hold, if not nil, keeps the flusher from writing anything (hold.go).
	// holdMu guards changes of it. checkedAt is the flusher's.
	hold      atomic.Pointer[hold]
	holdMu    sync.Mutex
	checkedAt time.Time
	// Near-line mode: backing counts as awake until this time (unix
	// ns); times it was woken.
	awakeUntil    atomic.Int64
	nearlineWakes atomic.Int64
	uploaded      atomic.Int64
	dirMerges     atomic.Int64
	evictions     atomic.Int64
	fetchedByte   atomic.Int64

	// Reading: bytes fetched for clients (demand) and in advance
	// (prefetch); reads that had to wait for backing, and how long.
	bstats          *backingStats
	pf              *prefetcher
	demandFetchByte atomic.Int64
	prefetchByte    atomic.Int64
	demandStalls    atomic.Int64
	demandStallNs   atomic.Int64
	demandInflight  atomic.Int32 // client fetches running
	readRetries     atomic.Int64 // reads redone after an eviction
	uncachedReads   atomic.Int64 // reads from backing without storing the data
	// Prefetched bytes later read by a client, and evicted unread.
	prefetchUsedByte   atomic.Int64
	prefetchWastedByte atomic.Int64
	evictKick          chan struct{}
	ckptKick           chan struct{}
	lingering          int // closed states waiting for their meta (statesMu)

	// forced: the journal was damaged and --force was given.
	forced bool

	// Where backing was when it was compared with the cache, and why what
	// is there now is not that (nil: it is). See here.go.
	backingAt atomic.Pointer[mountOf]
	away      atomic.Pointer[awayWhy]
	awayMu    sync.Mutex

	// Blocks that did not fit their checksum, and the changed files among
	// them (badMu).
	sumErrors atomic.Int64
	badMu     sync.Mutex
	badFiles  map[uint64]bool

	validMu   sync.Mutex
	validated map[uint64]bool
	// adopted: cache files with several names from an earlier mount
	// that were matched to a backing file in this one. Their other
	// names are checked when they are looked up (hardlink.go).
	adopted map[uint64]bool

	statfsMu   sync.Mutex
	statfsAt   time.Time
	statfsLast unix.Statfs_t

	stop     chan struct{}
	stopOnce sync.Once

	curMu      sync.Mutex
	curOps     map[uint64]curOp
	flushedOps atomic.Int64
	// skippedUploads counts data records not uploaded because the file
	// was deleted or replaced before the flush.
	skippedUploads    atomic.Int64
	mountID           uint64       // random, identifies this mount in snapshots
	inoChanges        atomic.Int64 // backing objects found replaced
	inoRenumberLogged atomic.Bool  // the backing was seen renumbering an inode
	upDone            atomic.Int64 // bytes of the current upload written
	upTotal           atomic.Int64 // dirty bytes of the current upload
	rateMu            sync.Mutex
	rate              float64

	ctl ctlState // control.go

	stackMu sync.Mutex
	stack   string
	stackAt time.Time

	lruListMu sync.Mutex
	lruList   string
	lruListAt time.Time

	wg sync.WaitGroup
}

// New opens (or creates) the cache directory and prepares the file
// system. Call Start to run the background workers.
func New(cfg Config) (*FS, error) {
	cfg.setDefaults()
	var err error
	if cfg.Backing, err = filepath.Abs(cfg.Backing); err != nil {
		return nil, err
	}
	if cfg.CacheDir, err = filepath.Abs(cfg.CacheDir); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(cfg.Backing); err != nil || !fi.IsDir() {
		return nil, fmt.Errorf("backing %q is not a directory", cfg.Backing)
	}
	fs := &FS{
		cfg:         cfg,
		bs:          cfg.BlockSize,
		backing:     cfg.Backing,
		dataDir:     filepath.Join(cfg.CacheDir, "data"),
		metaDir:     filepath.Join(cfg.CacheDir, "meta"),
		linksDir:    filepath.Join(cfg.CacheDir, "links"),
		tmpDir:      filepath.Join(cfg.CacheDir, "tmp"),
		isRoot:      os.Geteuid() == 0,
		euid:        os.Geteuid(),
		egid:        os.Getegid(),
		umask:       getUmask(),
		snapPend:    map[uint64]string{},
		snapBusy:    map[uint64]int{},
		prefetchSem: make(chan struct{}, prefetchJobs),
		listJobs:    map[uint64]*listJob{},
		log:         cfg.Logger,
		states:      map[uint64]*fileState{},
		validated:   map[uint64]bool{},
		badFiles:    map[uint64]bool{},
		adopted:     map[uint64]bool{},
		lru:         newLRU(cfg.ExtentBlocks),
		stop:        make(chan struct{}),
		bstats:      newBackingStats(),
		evictKick:   make(chan struct{}, 1),
		ckptKick:    make(chan struct{}, 1),
	}
	fs.space.fs = fs
	fs.pf = newPrefetcher(fs)
	fs.lru.setColdInsert(fs.pf.coldInsert())
	if err := checkRepairs(cfg.CacheDir); err != nil {
		return nil, err
	}
	if err := fs.checkFormat(); err != nil {
		return nil, err
	}
	rekeyed, err := fs.resumeRekey()
	if err != nil {
		return nil, fmt.Errorf("rekey: %w", err)
	}
	// Before anything reads the journal.
	var m *manifest
	if !rekeyed { // else the journal is another one now
		m = fs.readManifest()
	}
	if err := fs.checkJournal(m); err != nil {
		return nil, err
	}
	// Before anything in the cache changes. What is mounted there is noted
	// first: it may change meanwhile.
	at, err := fs.backingMount()
	if err != nil {
		return nil, fmt.Errorf("backing: %w", err)
	}
	fs.backingAt.Store(&at)
	otherDir, unsure, err := fs.checkBackingAtMount()
	if err != nil {
		return nil, err
	}
	for _, d := range []string{fs.dataDir, fs.metaDir, fs.linksDir} {
		if err := os.MkdirAll(d, 0700); err != nil {
			return nil, err
		}
	}
	var rst unix.Stat_t
	if err := unix.Stat(fs.dataDir, &rst); err != nil {
		return nil, err
	}
	fs.rootIno = rst.Ino
	// Before anything in the cache changes: see if it was moved, take
	// the LRU snapshot of a clean unmount, and remove the clean markers.
	place, err := fs.findPlace()
	if err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	fs.moved = place.moved
	if otherDir {
		// As if its birth time had told.
		place.otherBacking = true
		fs.ident.BackingID = newGen()
		fs.ident.IndexDev = fs.backingDev
	}
	if !rekeyed && fs.moved != "" && !testHookNoRekey {
		fs.log.Printf("the cache was moved, copied or restored (%s): its files are rekeyed to their new inode numbers", fs.moved)
		if err := fs.rekey(place); err != nil {
			return nil, fmt.Errorf("rekey: %w", err)
		}
		rekeyed = true
	}
	if place.otherBacking || unsure {
		if err := fs.holdPending(place.otherBacking, 0, ""); err != nil {
			return nil, fmt.Errorf("hold: %w", err)
		}
	}
	fs.cacheID = fs.readCacheID()
	snap, err := fs.takeLRUSnap(place.clean && !rekeyed)
	if err != nil {
		return nil, fmt.Errorf("clean marker: %w", err)
	}
	// Also placeholders left half made by a crash. Not the directory: on a
	// full disk it could not be made again.
	if ents, err := os.ReadDir(fs.tmpDir); err == nil {
		for _, e := range ents {
			os.RemoveAll(filepath.Join(fs.tmpDir, e.Name()))
		}
	}
	if err := os.MkdirAll(fs.tmpDir, 0700); err != nil {
		return nil, err
	}
	if err := fs.writeIdentity(); err != nil {
		return nil, fmt.Errorf("identity: %w", err)
	}
	if rekeyed {
		if err := fs.rekeyDone(); err != nil {
			return nil, fmt.Errorf("rekey: %w", err)
		}
	}
	if err := fs.ensureCacheID(); err != nil {
		return nil, fmt.Errorf("cache id: %w", err)
	}
	if testHookLRUSnapTaken != nil {
		testHookLRUSnapTaken(fs)
	}

	if _, err := os.Stat(fs.pausePath()); err == nil {
		fs.paused.Store(true)
	} else if m != nil && m.Paused {
		fs.log.Printf("CACHE/paused is lost: paused again")
		if err := writeFileAtomic(fs.pausePath(), []byte("paused\n")); err != nil {
			return nil, err
		}
		fs.paused.Store(true)
	}
	if !fs.isListed("") && !(rekeyed && (fs.isRoot || fs.hasMeta(""))) {
		// Fresh cache: the root gets the attributes of the backing root.
		var st unix.Stat_t
		if err := unix.Stat(fs.backing, &st); err == nil {
			if fs.isRoot {
				unix.Chown(fs.dataDir, int(st.Uid), int(st.Gid))
				unix.Chmod(fs.dataDir, st.Mode&07777)
			} else {
				fs.setOwnerMode(fs.dataDir, unix.S_IFDIR, st.Mode, st.Uid, st.Gid, 0)
			}
			unix.UtimesNano(fs.dataDir, []unix.Timespec{st.Atim, st.Mtim})
		}
	}
	if fs.j, err = OpenJournal(cfg.CacheDir); err != nil {
		return nil, err
	}
	if n := fs.j.PendingCount(); n > 0 {
		fs.log.Printf("journal: %d pending operations from last run", n)
		// Data records from before the restart: let the files know
		// they are queued.
	}
	// Left by older versions, which compared inode numbers across mounts.
	os.Remove(filepath.Join(fs.cfg.CacheDir, "backing-probe"))
	if fs.cfg.Nearline && !fs.cfg.Offline {
		fs.log.Printf("near-line: backing is only touched for what is not cached; then all pending changes are written (backing counts as awake for %v after)", fs.cfg.NearlineAwake)
	}
	if !fs.cfg.Offline {
		fs.log.Printf("cached files are checked against backing at first access: size, mtime and ctime must be as when cached (inode numbers are not compared across mounts: sshfs and encfs renumber them)")
	}
	fs.mountID = newGen()
	if err := fs.migrateMetaDirs(); err != nil {
		return nil, fmt.Errorf("migrate meta: %w", err)
	}
	if !rekeyed && !testHookNoRekey { // that looked at every file already
		changed, err := fs.recoverChanged(place.clean)
		if err != nil {
			return nil, fmt.Errorf("pending changes: %w", err)
		}
		if changed || fs.forced {
			// Its counts are wrong now, or scanMeta is to tell which
			// changes the journal has lost.
			snap = nil
		}
	}
	if err := fs.loadHold(); err != nil {
		return nil, fmt.Errorf("hold: %w", err)
	}
	if snap != nil {
		fs.useLRUSnap(snap)
	} else {
		t0 := time.Now()
		if err := fs.scanMeta(); err != nil {
			return nil, err
		}
		fs.lruFrom = "scan"
		fs.log.Printf("LRU built from the meta files: %d extents in %v", fs.lru.len(), time.Since(t0).Round(time.Millisecond))
	}
	if cfg.CacheSize > 0 {
		fs.capacity.Store(cfg.CacheSize)
	} else {
		if fs.cfg.CachePercent <= 0 {
			fs.cfg.CachePercent = 50
		}
		if fs.cfg.CacheResize <= 0 {
			fs.cfg.CacheResize = time.Minute
		}
		fs.capacity.Store(fs.percentCapacity())
	}
	how := ""
	if cfg.CacheSize == 0 {
		how = fmt.Sprintf(" (%g%% of free + cached, rechecked every %v)", fs.cfg.CachePercent, fs.cfg.CacheResize)
	}
	if free, r, _ := fs.space.state(); r > 0 {
		fs.log.Printf("the disk of the cache has %d MiB free, %d MiB of them are kept free", free>>20, r>>20)
		if r >= fs.space.size {
			fs.log.Printf("--keep-free is more than the whole disk has: nothing will be cached")
		}
	}
	fs.log.Printf("cache capacity %d MiB%s, cached %d MiB, block size %d KiB",
		fs.capacity.Load()>>20, how, fs.cachedBlocks.Load()*fs.bs>>20, fs.bs>>10)
	return fs, nil
}

// cacheFormat is the format of the cache directory. Raise it with every
// change that older versions would misread or ignore to the harm of the
// user's changes: versions that support less refuse to mount the cache.
//
//	1, 2  not written down: versions before 20261252
//	3     identity, hold and rekey; names in the journal as bytes
//	4     checksums in the meta files and the journal
const cacheFormat = 4

// formatSince is the version that this format came with.
const formatSince = 20261258

// checkFormat refuses a cache of a newer format or another block size,
// and otherwise notes our format, before anything in the cache changes.
//
// Both are in the file "blocksize". Versions before 20261252 know only
// the number, demand that the file holds nothing else, and show what it
// holds when they refuse. So the text is for their users.
func (fs *FS) checkFormat() error {
	p := filepath.Join(fs.cfg.CacheDir, "blocksize")
	b, err := readSmall(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	have := strings.TrimSpace(string(b))
	want := fmt.Sprintf("%d (cache format %d: needs cachefs %d or newer)", fs.bs, cacheFormat, formatSince)
	if err == nil && have != want {
		size, more, _ := strings.Cut(have, " ")
		if more != "" {
			var format int
			if _, err := fmt.Sscanf(more, "(cache format %d:", &format); err != nil {
				return fmt.Errorf("the format of the cache is unknown: %s: %q", p, have)
			}
			if format > cacheFormat {
				return fmt.Errorf("the cache has format %d, but this cachefs (version %s) supports at most format %d: use a newer cachefs", format, VersionString(), cacheFormat)
			}
		}
		if size != strconv.FormatInt(fs.bs, 10) {
			return fmt.Errorf("cache directory uses block size %s, configured %d", size, fs.bs)
		}
	}
	if have == want {
		return nil
	}
	if err := os.MkdirAll(fs.cfg.CacheDir, 0700); err != nil {
		return err
	}
	tmp := p + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.WriteString(want + "\n"); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		return err
	}
	return syncDir(fs.cfg.CacheDir)
}

// scanMeta walks the meta directory at startup to count cached blocks,
// fill the LRU and remove leftovers of deleted files.
func (fs *FS) scanMeta() error {
	type ent struct {
		ino   uint64
		atime int64
		exts  [][2]int64 // runs of extents with cached blocks
	}
	var ents []ent
	lost := 0
	dirs, err := os.ReadDir(fs.metaDir)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		if !d.IsDir() {
			continue
		}
		sub := filepath.Join(fs.metaDir, d.Name())
		files, err := os.ReadDir(sub)
		if err != nil {
			continue
		}
		// ".d" links first: removing a dead one also removes its meta.
		sortSlice(files, func(a, b os.DirEntry) bool {
			return strings.HasSuffix(a.Name(), ".d") && !strings.HasSuffix(b.Name(), ".d")
		})
		for _, f := range files {
			name := f.Name()
			var ino uint64
			if strings.HasSuffix(name, ".d") {
				if _, err := fmt.Sscanf(strings.TrimSuffix(name, ".d"), "%x", &ino); err != nil {
					continue
				}
				// A ".d" link whose file has no other name left
				// belongs to a deleted file.
				var s unix.Stat_t
				if unix.Lstat(filepath.Join(sub, name), &s) == nil && s.Nlink <= 1 {
					fs.log.Printf("removing cache of deleted file ino %d", ino)
					fs.dropMeta(ino)
				}
				continue
			}
			if strings.HasSuffix(name, ".tmp") {
				os.Remove(filepath.Join(sub, name)) // left by a crash
				continue
			}
			if _, err := fmt.Sscanf(name, "%x", &ino); err != nil {
				continue
			}
			h, words, err := fs.readMetaFile(ino)
			if err != nil {
				continue
			}
			if h.flags&fData == 0 {
				continue
			}
			var s unix.Stat_t
			if unix.Lstat(fs.linkPath(ino), &s) != nil || s.Ino != ino {
				continue
			}
			words = fs.tidyFile(ino, h, words, &s)
			if hasState(words, bDirty) && !fs.j.HasData(ino) {
				lost++
			}
			fs.accountWords(words, 1)
			e := ent{ino: ino, atime: h.atime}
			for b, w := range words {
				if !isCached(w) {
					continue
				}
				x := int64(b) / fs.lru.extBlocks
				if n := len(e.exts) - 1; n < 0 || e.exts[n][1] < x {
					e.exts = append(e.exts, [2]int64{x, x + 1})
				} else if e.exts[n][1] == x {
					e.exts[n][1]++
				}
			}
			ents = append(ents, e)
		}
	}
	if lost > 0 {
		fs.log.Printf("%d files have changes that the journal does not know: they stay in the cache only", lost)
	}
	// Oldest first, so the newest end up at the front of the LRU.
	sortSlice(ents, func(a, b ent) bool { return a.atime < b.atime })
	for _, e := range ents {
		for _, r := range e.exts {
			for x := r[0]; x < r[1]; x++ {
				fs.lru.touch(e.ino, x*fs.lru.extBlocks)
			}
		}
	}
	return nil
}

// tidyFile is for a file that cachefs may have been killed while it
// changed: data that is not in the cache according to words is removed. If
// it stayed, it would count as changed after another crash
// (changedBlocks). st is the stat of the data file. It returns the words
// that can be used. Files with pending changes are left alone.
func (fs *FS) tidyFile(ino uint64, h *metaHdr, words []uint32, st *unix.Stat_t) []uint32 {
	odd := h.torn || slices.ContainsFunc(words, impossible)
	var cached int64
	for _, w := range words {
		if isCached(w) {
			cached += fs.bs
		}
	}
	if fs.j.HasData(ino) || !odd && h.dataCtime != ctimePunching && st.Blocks*512 <= (min(cached, st.Size)+4095)&^4095 {
		return words
	}
	fd, err := unix.Open(fs.linkPath(ino), unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return words
	}
	defer unix.Close(fd)
	if odd {
		n := 0
		words, n = fs.usableWords(fd, st.Size, words)
		fs.log.Printf("the meta file of inode %d does not fit its checksum: %d blocks are not used", ino, n)
		if err := fs.writeMeta(ino, h, words, nil, true); err != nil {
			fs.log.Printf("write meta of ino %d: %v", ino, err)
			return words
		}
	}
	fs.punchFile(fd, st, words)
	if h.dataCtime == ctimePunching {
		// The mark is only for the changes that were pending then.
		h.dataCtime = 0
		if err := fs.writeMeta(ino, h, words, nil, true); err != nil {
			fs.log.Printf("write meta of ino %d: %v", ino, err)
		}
	}
	return words
}

// Paths.

func (fs *FS) cpath(rel string) string {
	if rel == "" {
		return fs.dataDir
	}
	return fs.dataDir + "/" + rel
}

// bpath returns the path of rel in backing. While something else is mounted
// there, it is a path that gives an error (here.go).
func (fs *FS) bpath(rel string) string {
	if !fs.backingHere() {
		return awayPath
	}
	if rel == "" {
		return fs.backing
	}
	return fs.backing + "/" + rel
}

// fdRel returns the current path of an open cache data file relative
// to the data directory, as the kernel sees it right now.
func (fs *FS) fdRel(fd int) (string, bool) {
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
	if err != nil || strings.HasSuffix(p, " (deleted)") {
		return "", false
	}
	if p == fs.dataDir {
		return "", true
	}
	if !strings.HasPrefix(p, fs.dataDir+"/") {
		return "", false
	}
	return p[len(fs.dataDir)+1:], true
}

func isInternalXattr(name string) bool { return false }

func (fs *FS) dirLock(ino uint64) *sync.Mutex {
	return &fs.dirLocks[ino%uint64(len(fs.dirLocks))]
}

// setFlushErr notes that record seq failed with error s.
func (fs *FS) setFlushErr(seq uint64, s string) {
	fs.flushMu.Lock()
	fs.flushErr, fs.flushErrAt = s, seq
	fs.flushMu.Unlock()
}

// flushError returns the last error of the flusher, "" when the record
// it was about is done or no longer in the journal. Other records that
// succeed do not hide it: one that is held back stays visible.
func (fs *FS) flushError() string {
	fs.flushMu.Lock()
	s, seq := fs.flushErr, fs.flushErrAt
	fs.flushMu.Unlock()
	if s == "" || !fs.j.Waiting(seq) {
		return ""
	}
	return s
}

// Start runs the background workers: flusher, checkpointer, evicter.
func (fs *FS) Start() {
	fs.wg.Add(5)
	go fs.flushLoop()
	go fs.progressLoop()
	go fs.checkpointLoop()
	go fs.evictLoop()
	go fs.pf.janitor()
	if fs.cfg.CacheSize == 0 {
		fs.wg.Add(1)
		go fs.capacityLoop()
	}
}

// Stop flushes local state (not the backing directory) and stops the
// workers.
// Interrupt tells the background workers to stop as soon as possible:
// an upload in progress is abandoned between blocks and stays queued for
// the next mount. It may be called before the file system is unmounted.
func (fs *FS) Interrupt() {
	fs.stopOnce.Do(func() {
		fs.pf.close()
		close(fs.stop)
		fs.j.Shutdown()
	})
}

func (fs *FS) stopping() bool {
	select {
	case <-fs.stop:
		return true
	default:
		return false
	}
}

func (fs *FS) Stop() {
	fs.Interrupt()
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			fs.log.Printf("waiting for the flusher to finish its current backing operation")
		}
	}()
	waited := make(chan struct{})
	go func() {
		fs.wg.Wait()
		close(waited)
	}()
	abandoned := false
	select {
	case <-waited:
	case <-time.After(15 * time.Second):
		// A backing system call that never returns (hung network
		// or disk) must not keep us from exiting. The operation
		// stays in the journal and is redone at the next mount.
		cur := fs.currentOp()
		fs.log.Printf("giving up waiting for the flusher (%s); it is redone at the next mount: %s", cur.op, cur.names)
		abandoned = true
	}
	close(done)
	fs.pf.shutdown()
	ok := fs.checkpoint(true)
	if err := fs.j.Close(); err != nil {
		fs.log.Printf("journal close: %v", err)
		ok = false
	}
	if !abandoned {
		fs.touchIdentity()
	}
	switch {
	case abandoned:
		// It may still change the cache: no clean marker, so the
		// next mount reads all meta files.
		fs.log.Printf("no lru.snap: the flusher was abandoned")
	case !ok:
		fs.log.Printf("no lru.snap: the meta files or the journal could not be written")
	default:
		if err := fs.writeLRUSnap(); err != nil {
			fs.log.Printf("lru.snap: %v; the next mount reads all meta files", err)
		}
	}
}

func (fs *FS) checkpointLoop() {
	defer fs.wg.Done()
	t := time.NewTicker(fs.cfg.CheckpointInterval)
	defer t.Stop()
	for {
		select {
		case <-fs.stop:
			return
		case <-t.C:
			fs.checkpoint(false)
			fs.touchIdentity()
		case <-fs.ckptKick:
			fs.checkpoint(false)
		}
	}
}

// checkpoint persists all dirty meta files and syncs the journal. It
// returns false if something could not be written.
func (fs *FS) checkpoint(syncAll bool) bool {
	ok := true
	fs.statesMu.Lock()
	var sts []*fileState
	for _, st := range fs.states {
		st.refs++
		sts = append(sts, st)
	}
	fs.statesMu.Unlock()
	// While all is written to backing, an upload makes the checksum of what
	// it reads anyway.
	uploads := fs.forceFlush.Load() > 0 && !syncAll
	for _, st := range sts {
		if !uploads {
			st.makeSums(syncAll || st.opens.Load() == 0)
		}
		st.mu.Lock()
		if err := st.persistLocked(syncAll); err != nil {
			fs.log.Printf("persist meta of ino %d: %v", st.ino, err)
			ok = false
		}
		st.mu.Unlock()
		fs.putState(st)
	}
	if err := fs.j.Sync(); err != nil {
		fs.log.Printf("journal sync: %v", err)
		ok = false
	}
	return ok
}

func errnoOf(err error) syscall.Errno {
	if err == nil {
		return 0
	}
	if e, ok := err.(syscall.Errno); ok {
		return e
	}
	var pe *os.PathError
	if ok := asPathErr(err, &pe); ok {
		if e, ok := pe.Err.(syscall.Errno); ok {
			return e
		}
	}
	var le *os.LinkError
	if ok := asLinkErr(err, &le); ok {
		if e, ok := le.Err.(syscall.Errno); ok {
			return e
		}
	}
	return syscall.EIO
}

func (fs *FS) pausePath() string { return filepath.Join(fs.cfg.CacheDir, "paused") }

// SetPaused pauses or resumes writing to the backing directory. The
// setting is kept in the cache directory and survives remounts.
func (fs *FS) SetPaused(p bool) error {
	var err error
	if p {
		err = writeFileAtomic(fs.pausePath(), []byte("paused\n"))
	} else {
		err = os.Remove(fs.pausePath())
		if os.IsNotExist(err) {
			err = nil
		}
	}
	if err != nil {
		return err
	}
	fs.paused.Store(p)
	fs.wakeFlusher()
	return nil
}

// FlushInBackground makes the flusher write everything recorded so far
// now, ignoring the delay and a pause, but not a hold.
func (fs *FS) FlushInBackground() {
	fs.flushUntil.Store(fs.j.LastSeq())
	fs.wakeFlusher()
}

func (fs *FS) wakeFlusher() {
	fs.j.mu.Lock()
	fs.j.cond.Broadcast()
	fs.j.mu.Unlock()
}
