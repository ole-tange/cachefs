// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"flag"
	"fmt"
	"io"
	"strings"
)

// parseArgs parses args GNU style: options may be written --name or
// -name, with the value as --name=VALUE or --name VALUE, and they may
// come before, between or after the positional arguments. A lone "--"
// ends the options: everything after it is positional. It returns the
// positional arguments in order.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		// flag stops at "--" (and drops it) or at the first
		// non-option. After "--" all that is left is positional.
		if used := len(args) - len(rest); used > 0 && args[used-1] == "--" {
			return append(pos, rest...), nil
		}
		pos = append(pos, rest[0])
		args = rest[1:]
	}
}

// printDefaults is flag.PrintDefaults with the long options shown as
// --name, as they are written in the docs.
func printDefaults(fs *flag.FlagSet, w io.Writer) {
	fs.VisitAll(func(f *flag.Flag) {
		name, usage := flag.UnquoteUsage(f)
		var b strings.Builder
		dash := "--"
		if len(f.Name) == 1 {
			dash = "-"
		}
		fmt.Fprintf(&b, "  %s%s", dash, f.Name)
		if name != "" {
			if _, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok {
				b.WriteString(" " + name)
			}
		}
		b.WriteString("\n    \t")
		b.WriteString(strings.ReplaceAll(usage, "\n", "\n    \t"))
		if d := f.DefValue; d != "" && d != "0" && d != "false" && d != "0s" {
			if fmt.Sprintf("%T", f.Value) == "*flag.stringValue" {
				fmt.Fprintf(&b, " (default %q)", d)
			} else {
				fmt.Fprintf(&b, " (default %v)", d)
			}
		}
		fmt.Fprintln(w, b.String())
	})
}

// longOptionMsg rewrites flag's error messages to name options --name.
// flag writes the name as -name whether it was given as -name or --name.
func longOptionMsg(msg string) string {
	msg = strings.Replace(msg, "not defined: -", "not defined: --", 1)
	msg = strings.Replace(msg, "for flag -", "for option --", 1)
	msg = strings.Replace(msg, "needs an argument: -", "needs an argument: --", 1)
	msg = strings.Replace(msg, "flag provided", "option provided", 1)
	msg = strings.Replace(msg, "flag needs", "option needs", 1)
	return msg
}
