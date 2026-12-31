// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"ole.tange.dk/software/cachefs/internal/cfs"
)

// lsMain is the command cachefs ls. It returns the exit code.
func lsMain(args []string, stdout, stderr io.Writer) int {
	fl := flag.NewFlagSet("ls", flag.ContinueOnError)
	fl.SetOutput(io.Discard)
	fl.Usage = func() {}
	full := fl.Bool("full", false, "list the files that are completely in the cache")
	null := fl.Bool("0", false, "end each name with a NUL, not a newline (for xargs -0)")
	pos, err := parseArgs(fl, args)
	switch {
	case err == flag.ErrHelp:
		fmt.Fprintf(stdout, "usage: %s ls --full [-0] CACHE\n\n", os.Args[0])
		fmt.Fprintf(stdout, "Lists files in the cache directory CACHE of a cachefs that is not mounted.\n")
		fmt.Fprintf(stdout, "It only reads. If it is mounted, look in MOUNTPOINT/.cachefs/full/ instead.\n\n")
		printDefaults(fl, stdout)
		return 0
	case err != nil:
		fmt.Fprintf(stderr, "cachefs ls: %s\n", longOptionMsg(err.Error()))
	case !*full:
		fmt.Fprintf(stderr, "cachefs ls: --full is needed\n")
	case len(pos) != 1:
		fmt.Fprintf(stderr, "cachefs ls: give one cache directory\n")
	default:
		return lsFull(pos[0], *null, stdout, stderr)
	}
	fmt.Fprintf(stderr, "Try '%s ls --help'.\n", os.Args[0])
	return 2
}

func lsFull(dir string, null bool, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfs.RaiseNofile()
	end := byte('\n')
	if null {
		end = 0
	}
	out := bufio.NewWriter(stdout)
	err := cfs.ListFull(ctx, dir, func(name string) {
		out.WriteString(name)
		out.WriteByte(end)
	})
	if e := out.Flush(); err == nil {
		err = e
	}
	if err != nil {
		fmt.Fprintf(stderr, "cachefs ls: %v\n", err)
		if errors.Is(err, cfs.ErrInUse) {
			fmt.Fprintf(stderr, "or look in MOUNTPOINT/.cachefs/full/\n")
		}
		return 1
	}
	return 0
}
