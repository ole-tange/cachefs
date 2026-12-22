// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ole.tange.dk/software/cachefs/internal/cfs"
)

// Exit codes of cachefs fsck, as in fsck(8). They are added together.
const (
	fsckErrors      = 4  // errors were found
	fsckFailed      = 8  // it could not check the cache, or not all of it
	fsckUsage       = 16 // wrong options
	fsckInterrupted = 32
)

// progressEvery is how often fsck tells how far it is.
const progressEvery = 10 * time.Second

// fsckMain is the command cachefs fsck. It returns the exit code.
func fsckMain(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("fsck", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	fl.Usage = func() {}
	var (
		readData = fl.Bool("read-data", false, "read all cached data, and compare it with its checksums")
		pending  = fl.Bool("show-pending", false, "list the changes that the next mount would write to BACKING")
		asJSON   = fl.Bool("json", false, "write one JSON object per line")
		jobs     = fl.Int("j", 0, "check `N` files at the same time (default 8, but read the data of one)")
	)
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "usage: %s fsck [options] CACHE\n\n", os.Args[0])
		fmt.Fprintf(w, "Checks the cache directory CACHE of a cachefs that is not mounted. It only\n")
		fmt.Fprintf(w, "reads: it repairs nothing, and does not touch BACKING.\n\n")
		printDefaults(fl, w)
		fmt.Fprintf(w, "\nEach finding is INFO (normal, or left by a crash), CLEAN (data must be fetched\n")
		fmt.Fprintf(w, "again), DIRTY (changes that are not in BACKING are in danger) or FATAL (this\n")
		fmt.Fprintf(w, "could not be checked).\n\n")
		fmt.Fprintf(w, "Exit code: 0 no errors, 4 errors, 8 it could not check all, 16 wrong options,\n")
		fmt.Fprintf(w, "32 interrupted; they are added together.\n")
	}
	pos, err := parseArgs(fl, args)
	switch {
	case err == flag.ErrHelp:
		usage(stdout)
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "cachefs fsck: %s\n", longOptionMsg(err.Error()))
	case len(pos) != 1:
		fmt.Fprintf(stderr, "cachefs fsck: give one cache directory\n")
	case *jobs < 0 || *jobs > 1024:
		fmt.Fprintf(stderr, "cachefs fsck: bad -j %d (1..1024)\n", *jobs)
	default:
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		return fsck(ctx, pos[0], *readData, *pending, *asJSON, *jobs, stdout, stderr)
	}
	fmt.Fprintf(stderr, "Try '%s fsck --help'.\n", os.Args[0])
	return fsckUsage
}

func fsck(ctx context.Context, dir string, readData, pending, asJSON bool, jobs int, stdout, stderr io.Writer) (code int) {
	cfs.RaiseNofile()
	out := bufio.NewWriter(stdout)
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	defer func() {
		if err := out.Flush(); err != nil {
			fmt.Fprintf(stderr, "cachefs fsck: %v\n", err)
			code |= fsckFailed
		}
	}()
	c, err := cfs.NewFsck(cfs.FsckConfig{
		CacheDir: dir,
		ReadData: readData,
		Jobs:     jobs,
		Found: func(f *cfs.Finding) {
			if asJSON {
				enc.Encode(struct {
					Type string `json:"type"`
					*cfs.Finding
				}{"finding", f})
			} else {
				fmt.Fprintln(out, f)
			}
			out.Flush()
		},
	})
	if err != nil {
		fmt.Fprintf(stderr, "cachefs fsck: %v\n", err)
		return fsckFailed
	}
	defer c.Close()

	done := make(chan struct{})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		t := time.NewTicker(progressEvery)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				fmt.Fprintf(stderr, "cachefs fsck: %s\n", c.Progress())
			}
		}
	}()
	err = c.Run(ctx)
	close(done)
	<-ended

	info, clean, dirty, fatal := c.Count(cfs.FsckInfo), c.Count(cfs.FsckClean), c.Count(cfs.FsckDirty), c.Count(cfs.FsckFatal)
	if clean+dirty+fatal > 0 {
		code |= fsckErrors
	}
	if fatal > 0 {
		code |= fsckFailed
	}
	if err != nil {
		code |= fsckInterrupted
	}
	changes := 0
	if err == nil {
		c.Pending(func(p *cfs.PendingChange) {
			if changes++; !pending {
				return
			}
			if asJSON {
				enc.Encode(struct {
					Type string `json:"type"`
					*cfs.PendingChange
				}{"pending", p})
			} else {
				fmt.Fprintf(out, "pending: %v\n", p)
			}
		})
	}
	held := c.Held()
	if asJSON {
		enc.Encode(struct {
			Type        string `json:"type"`
			Files       int64  `json:"files"`
			Info        int64  `json:"info"`
			Clean       int64  `json:"clean"`
			Dirty       int64  `json:"dirty"`
			Fatal       int64  `json:"fatal"`
			Pending     int    `json:"pending"`
			Held        string `json:"held,omitempty"`
			Interrupted bool   `json:"interrupted"`
			Exit        int    `json:"exit"`
		}{"summary", c.Files(), info, clean, dirty, fatal, changes, held, err != nil, code})
		return code
	}
	if pending && held != "" {
		fmt.Fprintf(out, "pending: not written before the user says so: %s\n", held)
	}
	if err != nil {
		fmt.Fprintf(out, "Interrupted: not all was checked. ")
	}
	fmt.Fprintf(out, "%d files and directories, %d changes pending, %d findings (%d INFO, %d CLEAN, %d DIRTY, %d FATAL). Nothing was changed.\n",
		c.Files(), changes, info+clean+dirty+fatal, info, clean, dirty, fatal)
	return code
}
