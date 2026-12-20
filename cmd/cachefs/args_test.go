// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package main

import (
	"bytes"
	"flag"
	"io"
	"reflect"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	for _, c := range []struct {
		args    []string
		pos     []string
		size    string
		offline bool
	}{
		{[]string{"b", "c", "m"}, []string{"b", "c", "m"}, "50%", false},
		{[]string{"--cache-size", "1G", "--offline", "b", "c", "m"}, []string{"b", "c", "m"}, "1G", true},
		{[]string{"-cache-size=1G", "-offline", "b", "c", "m"}, []string{"b", "c", "m"}, "1G", true},
		{[]string{"b", "--cache-size=2G", "c", "m", "--offline"}, []string{"b", "c", "m"}, "2G", true},
		{[]string{"--offline", "--", "b", "--c", "-m"}, []string{"b", "--c", "-m"}, "50%", true},
		{[]string{"b", "c", "--", "--offline"}, []string{"b", "c", "--offline"}, "50%", false},
	} {
		fs := flag.NewFlagSet("t", flag.ContinueOnError)
		size := fs.String("cache-size", "50%", "")
		offline := fs.Bool("offline", false, "")
		pos, err := parseArgs(fs, c.args)
		if err != nil {
			t.Errorf("%q: %v", c.args, err)
			continue
		}
		if !reflect.DeepEqual(pos, c.pos) || *size != c.size || *offline != c.offline {
			t.Errorf("%q: got %q %q %v, want %q %q %v", c.args, pos, *size, *offline, c.pos, c.size, c.offline)
		}
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	if _, err := parseArgs(fs, []string{"b", "--no-such-option"}); err == nil {
		t.Error("unknown option was accepted")
	}
}

func TestPrintDefaults(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.String("cache-size", "50%", "max cached `SIZE`")
	fs.Bool("offline", false, "no check")
	var b bytes.Buffer
	printDefaults(fs, &b)
	out := b.String()
	for _, want := range []string{"--cache-size SIZE", `(default "50%")`, "--offline\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "\n  -c") || strings.HasPrefix(out, "  -c") {
		t.Errorf("single dash in:\n%s", out)
	}
}

func TestLongOptionMsg(t *testing.T) {
	for in, want := range map[string]string{
		"flag provided but not defined: -bogus":        "option provided but not defined: --bogus",
		`invalid value "x" for flag -ttl: parse error`: `invalid value "x" for option --ttl: parse error`,
		"flag needs an argument: -ttl":                 "option needs an argument: --ttl",
	} {
		if got := longOptionMsg(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
