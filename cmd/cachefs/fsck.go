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
	fsckRepaired    = 1  // errors were repaired
	fsckErrors      = 4  // errors were found, and are still there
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
		repair   = fl.Bool("repair", false, "repair what is found, after saving what is changed in CACHE/fsck/")
		undo     = fl.String("undo", "", "take back the repair `ID`, if CACHE was not mounted since")
		asJSON   = fl.Bool("json", false, "write one JSON object per line")
		jobs     = fl.Int("j", 0, "check `N` files at the same time (default 8, but read the data of one)")
	)
	usage := func(w io.Writer) {
		fmt.Fprintf(w, "usage: %s fsck [options] CACHE\n", os.Args[0])
		fmt.Fprintf(w, "       %s fsck --undo ID CACHE\n\n", os.Args[0])
		fmt.Fprintf(w, "Checks the cache directory CACHE of a cachefs that is not mounted. Without\n")
		fmt.Fprintf(w, "--repair and --undo it only reads. It never touches BACKING.\n\n")
		printDefaults(fl, w)
		fmt.Fprintf(w, "\nEach finding is INFO (normal, or left by a crash), CLEAN (data must be fetched\n")
		fmt.Fprintf(w, "again), DIRTY (changes that are not in BACKING are in danger) or FATAL (this\n")
		fmt.Fprintf(w, "could not be checked).\n\n")
		fmt.Fprintf(w, "Exit code: 0 no errors, 1 errors were repaired, 4 errors are left, 8 it could\n")
		fmt.Fprintf(w, "not do all, 16 wrong options, 32 interrupted; they are added together.\n")
	}
	pos, err := parseArgs(fl, args)
	undoing := false
	fl.Visit(func(f *flag.Flag) { undoing = undoing || f.Name == "undo" })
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
	case *repair && *pending:
		fmt.Fprintf(stderr, "cachefs fsck: --show-pending is not for --repair: use it afterwards\n")
	case undoing && (*undo == "" || fl.NFlag() > 1):
		fmt.Fprintf(stderr, "cachefs fsck: --undo needs an ID, and no other options\n")
	default:
		ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
		defer stop()
		if undoing {
			return fsckUndo(ctx, pos[0], *undo, stdout, stderr)
		}
		return fsck(ctx, pos[0], *readData, *pending, *repair, *asJSON, *jobs, stdout, stderr)
	}
	fmt.Fprintf(stderr, "Try '%s fsck --help'.\n", os.Args[0])
	return fsckUsage
}

// fsckUndo is cachefs fsck --undo.
func fsckUndo(ctx context.Context, dir, id string, stdout, stderr io.Writer) int {
	err := cfs.UndoRepair(ctx, dir, id)
	switch {
	case err == nil:
		fmt.Fprintf(stdout, "The repair %s is undone: the cache is as it was before.\n", id)
		return 0
	case ctx.Err() != nil:
		fmt.Fprintf(stderr, "cachefs fsck: interrupted: give the same command again to finish it\n")
		return fsckInterrupted
	}
	fmt.Fprintf(stderr, "cachefs fsck: %v\n", err)
	return fsckFailed
}

func fsck(ctx context.Context, dir string, readData, pending, repair, asJSON bool, jobs int, stdout, stderr io.Writer) (code int) {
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
		Repair:   repair,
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
	var res *cfs.RepairResult
	if repair {
		res, err = c.Repair(ctx)
	} else {
		err = c.Run(ctx)
	}
	close(done)
	<-ended

	info, clean, dirty, fatal := c.Count(cfs.FsckInfo), c.Count(cfs.FsckClean), c.Count(cfs.FsckDirty), c.Count(cfs.FsckFatal)
	if clean+dirty+fatal > 0 {
		code |= fsckErrors
	}
	if fatal > 0 {
		code |= fsckFailed
	}
	if repair {
		return fsckRepair(ctx, c, res, err, code, asJSON, enc, out, stderr)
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

// fsckRepair tells what a repair did, and returns the exit code. code is
// that of what was found.
func fsckRepair(ctx context.Context, c *cfs.Fsck, res *cfs.RepairResult, err error, code int, asJSON bool, enc *json.Encoder, out, stderr io.Writer) int {
	if err == nil {
		code = 0
		if res.Done > 0 || len(res.Finished) > 0 {
			code |= fsckRepaired
		}
		if res.Left > 0 {
			code |= fsckErrors
		}
	} else if ctx.Err() != nil {
		code |= fsckInterrupted
	} else {
		code |= fsckFailed
	}
	held := c.Held()
	if asJSON {
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		enc.Encode(struct {
			Type      string   `json:"type"`
			ID        string   `json:"id,omitempty"`
			Repaired  int      `json:"repaired"`
			Left      int      `json:"left"`
			Lost      string   `json:"lost,omitempty"`
			Finished  []string `json:"finished,omitempty"`
			Forgotten []string `json:"given_up,omitempty"`
			Held      string   `json:"held,omitempty"`
			Error     string   `json:"error,omitempty"`
			Exit      int      `json:"exit"`
		}{"repair", res.ID, res.Done, res.Left, res.Lost, res.Finished, res.Forgotten, held, msg, code})
		return code
	}
	for _, s := range res.Finished {
		fmt.Fprintf(out, "Finished first: %s, which was interrupted.\n", s)
	}
	for _, s := range res.Forgotten {
		fmt.Fprintf(out, "Given up: %s.\n", s)
	}
	switch {
	case ctx.Err() != nil && err != nil:
		fmt.Fprintf(out, "Interrupted. ")
	case err != nil:
		fmt.Fprintf(stderr, "cachefs fsck: %v\n", err)
	}
	if err != nil && res.ID != "" {
		fmt.Fprintf(out, "The repair %s may not be finished: run cachefs fsck --repair again.\n", res.ID)
		return code
	} else if err != nil {
		fmt.Fprintf(out, "No new repair was begun.\n")
		return code
	}
	if res.ID == "" {
		fmt.Fprintf(out, "Nothing to repair.\n")
		return code
	}
	fmt.Fprintf(out, "%d errors repaired, %d left.\n", res.Done, res.Left)
	if res.Lost != "" {
		fmt.Fprintf(out, "What may be the only copy of a change was set aside: see list.txt in %s\n", cfs.LogName(res.Lost))
	}
	if held != "" {
		fmt.Fprintf(out, "The next mount does not write the pending changes to BACKING before you say so: %s\n", held)
	}
	fmt.Fprintf(out, "To take the repair back before the next mount: cachefs fsck --undo %s CACHE\n", res.ID)
	return code
}
