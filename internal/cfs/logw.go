// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"io"
	"log"
	"time"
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
