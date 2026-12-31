// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

// Command cachefs mounts a FUSE file system that caches a slow
// directory in a fast local one.
//
//	cachefs [options] BACKING CACHE MOUNTPOINT
//	cachefs fsck [options] CACHE
//	cachefs ls --full CACHE
//
// Options are written --name (or -name), and may also come after the
// positional arguments.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/hanwen/go-fuse/v2/fs"
	"github.com/hanwen/go-fuse/v2/fuse"
	"ole.tange.dk/software/cachefs/internal/cfs"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "fsck" {
		os.Exit(fsckMain(os.Args[2:], os.Stdout, os.Stderr))
	}
	if len(os.Args) > 1 && os.Args[1] == "ls" {
		os.Exit(lsMain(os.Args[2:], os.Stdout, os.Stderr))
	}
	log.SetFlags(0)
	log.SetOutput(cfs.NewLogger(os.Stderr).Writer())
	var (
		blockSize  = flag.String("block-size", "1M", "cache block size")
		cacheSize  = flag.String("cache-size", "50%", "max cached data: a size (1M, 0.1G, 0.01T) or a percentage of free space in CACHE + already cached, rechecked every minute")
		keepFree   = flag.String("keep-free", "1%", "space kept free on the disk of CACHE: a size, or a percentage of what is cached (then 64M to 1G, and at most 1/16 of the disk); 0 = none")
		readAhead  = flag.Int("read-ahead", 2, "blocks fetched in the background after a sequential read")
		stream     = flag.Bool("stream", true, "detect streaming readers and prefetch ahead of them")
		lead       = flag.Duration("stream-lead", 65*time.Second, "wanted lead in time for a stream with a tempo of its own")
		maxAhead   = flag.String("stream-max-ahead", "256M", "largest prefetch window of one stream")
		pfJobs     = flag.Int("prefetch-jobs", 4, "prefetch reads from BACKING at a time")
		closeGrace = flag.Duration("prefetch-close-grace", 0, "how long prefetch goes on after the last close (0 = max(5s, 20 × backing latency))")
		coldInsert = flag.Float64("prefetch-cold-insert", 0.9, "where prefetched data enters the LRU, 0 (front) to 1 (back)")
		pfRate     = flag.String("prefetch-rate", "0", "cap of the bandwidth of all prefetch, bytes per second (0 = no cap)")
		flushDelay = flag.Duration("flush-delay", 5*time.Second, "how long changes wait before they are written to BACKING")
		flushJobs  = flag.Int("flush-jobs", 8, "independent operations written to BACKING at the same time")
		ttl        = flag.Duration("ttl", time.Hour, "kernel cache time for names and attributes")
		allowOther = flag.Bool("allow-other", false, "allow other users to access the mount")
		copyXattr  = flag.Bool("copy-xattrs", true, "copy extended attributes from BACKING into the cache")
		ctlName    = flag.String("ctl-name", ".cachefs", "name of the hidden control directory")
		debug      = flag.Bool("debug", false, "print FUSE requests")
		offline    = flag.Bool("offline", false, "do not check cached files against BACKING after a mount")
		nearline   = flag.Bool("nearline", false, "for disks that spin down: touch BACKING only for what is not cached, and then write all pending changes")
		nlAwake    = flag.Duration("nearline-awake", time.Minute, "near-line: how long BACKING counts as awake after it was touched")
		paused     = flag.Bool("paused", false, "start with writing to BACKING paused (also: touch MOUNT/.cachefs/pause)")
		version    = flag.Bool("version", false, "print the version and exit")
		slowFlush  = flag.Bool("debug-slow-flush", false, "debug: apply at most ~30 operations per second to BACKING")
		force      = flag.Bool("force", false, "mount although BACKING does not look like the directory that CACHE belongs to (then changes from before are only written if they fit), or the journal in CACHE is damaged (what can be read of it is used, and nothing is written to BACKING before touch MOUNT/.cachefs/resume)")
		resume     = flag.Bool("resume", false, "clear a pause kept from an earlier mount")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: %s [options] BACKING CACHE MOUNTPOINT\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "       %s fsck [options] CACHE    (check CACHE while it is not mounted)\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "       %s ls --full CACHE         (list what is completely in it)\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Options are written --name VALUE or --name=VALUE (-name works too);\n")
		fmt.Fprintf(os.Stderr, "switch a default-on option off with --name=false.\n\n")
		printDefaults(flag.CommandLine, os.Stderr)
	}
	// flag's own messages would name the options -name; print them here.
	flag.CommandLine.Init(os.Args[0], flag.ContinueOnError)
	flag.CommandLine.SetOutput(io.Discard)
	flag.CommandLine.Usage = func() {}
	args, err := parseArgs(flag.CommandLine, os.Args[1:])
	if err == flag.ErrHelp {
		flag.Usage()
		return
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "cachefs: %s\n", longOptionMsg(err.Error()))
		fmt.Fprintf(os.Stderr, "Try '%s --help'.\n", os.Args[0])
		os.Exit(2)
	}
	if *version {
		fmt.Println("cachefs", cfs.VersionString())
		return
	}
	if len(args) != 3 {
		flag.Usage()
		os.Exit(2)
	}
	nofile := cfs.RaiseNofile()
	bs, err := cfs.ParseSize(*blockSize)
	if err != nil || bs < 4096 || bs%4096 != 0 {
		log.Fatalf("bad --block-size %q", *blockSize)
	}
	cs, cpct, err := cfs.ParseCacheSize(*cacheSize)
	if err != nil {
		log.Fatalf("bad --cache-size %q", *cacheSize)
	}
	kf, kfpct, err := cfs.ParseKeepFree(*keepFree)
	if err != nil {
		log.Fatalf("bad --keep-free %q", *keepFree)
	}
	ma, err := cfs.ParseSize(*maxAhead)
	if err != nil || ma <= 0 {
		log.Fatalf("bad --stream-max-ahead %q", *maxAhead)
	}
	if *pfJobs < 1 || *pfJobs > 64 {
		log.Fatalf("bad --prefetch-jobs %d (1..64)", *pfJobs)
	}
	if !(*coldInsert >= 0 && *coldInsert <= 1) {
		log.Fatalf("bad --prefetch-cold-insert %v (0..1)", *coldInsert)
	}
	rate, err := cfs.ParseSize(*pfRate)
	if err != nil {
		log.Fatalf("bad --prefetch-rate %q", *pfRate)
	}
	ci := *coldInsert
	if ci == 0 {
		ci = -1 // Config: 0 is the default, negative is 0
	}

	// Before cfs.New, which may take long (meta files, migration).
	log.Printf("CacheFS version %s: mounting %s with cache %s on %s", cfs.VersionString(),
		cfs.LogName(args[0]), cfs.LogName(args[1]), cfs.LogName(args[2]))

	mnt := absMount(args[2])
	// Until the process ends.
	if _, err := cfs.LockCache(args[1]); err != nil {
		log.Fatal(err)
	}
	c, err := cfs.New(cfs.Config{
		Backing:         args[0],
		CacheDir:        args[1],
		BlockSize:       bs,
		CacheSize:       cs,
		CachePercent:    cpct,
		KeepFree:        kf,
		KeepFreePercent: kfpct,
		ReadAhead:       *readAhead,
		NoStream:        !*stream,
		StreamLead:      *lead,
		StreamMaxAhead:  ma,
		PrefetchJobs:    *pfJobs,
		CloseGrace:      *closeGrace,
		ColdInsert:      ci,
		PrefetchRate:    rate,
		FlushDelay:      *flushDelay,
		FlushJobs:       *flushJobs,
		SlowFlush:       *slowFlush,
		CtlName:         *ctlName,
		MountPoint:      mnt,
		Offline:         *offline,
		Nearline:        *nearline,
		NearlineAwake:   *nlAwake,
		NoCopyXattrs:    !*copyXattr,
		Force:           *force,
	})
	if err != nil {
		log.Fatal(err)
	}

	if *paused || *resume {
		if err := c.SetPaused(*paused); err != nil {
			log.Fatal(err)
		}
	}

	opts := &fs.Options{
		EntryTimeout:    ttl,
		AttrTimeout:     ttl,
		NegativeTimeout: ttl,
		MountOptions: fuse.MountOptions{
			FsName:      args[0],
			Name:        "cachefs",
			AllowOther:  *allowOther,
			Options:     []string{"default_permissions"},
			Debug:       *debug,
			DirectMount: os.Geteuid() == 0,
			MaxWrite:    1 << 20,
		},
		NullPermissions: true,
	}
	server, err := fs.Mount(args[2], c.Root(), opts)
	if err != nil {
		log.Fatalf("mount: %v", err)
	}
	c.Start()
	if n := nofile; n < 1<<18 {
		log.Printf("open files limit %d: at most about %d files can be open at once (raise the hard limit, e.g. LimitNOFILE= or ulimit -Hn)", n, n/2)
	}
	// SIGUSR1 writes a goroutine dump to the log, for bug reports.
	usr1 := make(chan os.Signal, 1)
	signal.Notify(usr1, syscall.SIGUSR1)
	go func() {
		for range usr1 {
			log.Printf("goroutine dump:\n%s", c.Stacks())
		}
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		<-sig
		log.Printf("unmounting (press Ctrl-C again to quit at once)")
		// Abandon a long upload now: it stays queued for the next mount.
		c.Interrupt()
		if err := server.Unmount(); err != nil {
			log.Printf("unmount: %v", err)
			if isBusy(err) {
				logBusy(log.Printf, mnt, busyHint(mnt, *ctlName, *allowOther))
			}
		}
		<-sig
		// The journal and cache are crash safe, so nothing is lost
		// except the last checkpoint of read-cache bookkeeping.
		log.Printf("forced exit; pending operations are kept for the next mount")
		os.Exit(1)
	}()
	// The mount answers requests, and signals are handled, from here on.
	log.Printf("CacheFS version %s: ready", cfs.VersionString())
	server.Wait()
	log.Printf("unmounted; stopping")
	c.Stop()
	log.Printf("stopped; %d operations wait for the next mount", c.PendingOps())
}
