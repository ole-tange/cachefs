// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"io"
	"log"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// isoWriter prefixes each log line with an ISO 8601 timestamp.
type isoWriter struct{ w io.Writer }

func (i isoWriter) Write(p []byte) (int, error) {
	ts := time.Now().Format("2006-01-02T15:04:05.000-07:00 ")
	if _, err := i.w.Write(append([]byte(ts), p...)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// NewLogger returns a logger writing ISO 8601 timestamps to w.
func NewLogger(w io.Writer) *log.Logger {
	return log.New(isoWriter{w}, "", 0)
}

// logName formats a file name for the end of a log line. Log lines
// put file names last, so a plain name needs no quotes; a name that
// is empty, has control characters or invalid UTF-8, or starts or
// ends with a space is quoted so the line stays one unambiguous line.
func logName(p string) string {
	if p == "" || strings.TrimSpace(p) != p || !utf8.ValidString(p) {
		return strconv.Quote(p)
	}
	for _, r := range p {
		if !unicode.IsPrint(r) {
			return strconv.Quote(p)
		}
	}
	return p
}

// LogName is logName for the log lines of the command.
func LogName(p string) string { return logName(p) }
