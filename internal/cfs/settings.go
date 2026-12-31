// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// pfSettings are the prefetch settings that can be changed while
// mounted, through /.cachefs/prefetch. The flags give the start values;
// changes last until unmount.
type pfSettings struct {
	enabled    bool          // enabled: prefetch at all (read-ahead too)
	stream     bool          // stream: stream detection, adaptive window
	lead       time.Duration // lead: wanted lead of a paced stream in time
	readAhead  int           // read_ahead: blocks after a sequential read
	maxAhead   int64         // max_ahead: largest window of one stream
	jobs       int           // jobs: prefetch reads at a time
	coldInsert float64       // cold_insert: LRU insertion point, 0..1
	rate       int64         // rate: cap of all prefetch, bytes/s; 0 = none
	closeGrace time.Duration // close_grace: 0 = max(5s, 20 × latency)
}

// pfKeys lists the keys in the order they are shown.
var pfKeys = []string{"enabled", "stream", "read_ahead", "lead", "max_ahead", "jobs", "cold_insert", "rate", "close_grace"}

const (
	defaultLead       = 65 * time.Second
	defaultMaxAhead   = 256 << 20
	defaultCloseGrace = 5 * time.Second
)

func settingsFromConfig(c *Config) pfSettings {
	s := pfSettings{
		enabled:    true,
		stream:     !c.NoStream,
		lead:       c.StreamLead,
		readAhead:  c.ReadAhead,
		maxAhead:   c.StreamMaxAhead,
		jobs:       c.PrefetchJobs,
		coldInsert: c.ColdInsert,
		rate:       max(c.PrefetchRate, 0),
		closeGrace: c.CloseGrace,
	}
	switch {
	case s.coldInsert == 0:
		s.coldInsert = defaultColdInsert
	case s.coldInsert < 0:
		s.coldInsert = 0
	case s.coldInsert > 1:
		s.coldInsert = 1
	}
	if s.lead <= 0 {
		s.lead = defaultLead
	}
	if s.maxAhead <= 0 {
		s.maxAhead = defaultMaxAhead
	}
	if s.jobs <= 0 {
		s.jobs = defaultPrefetchJobs
	}
	if s.closeGrace < 0 {
		s.closeGrace = 0
	}
	return s
}

// format returns the settings as key=value lines.
func (s *pfSettings) format() string {
	var b strings.Builder
	for _, k := range pfKeys {
		fmt.Fprintf(&b, "%s=%s\n", k, s.get(k))
	}
	return b.String()
}

func fmtBool(v bool) string {
	if v {
		return "1"
	}
	return "0"
}

func (s *pfSettings) get(k string) string {
	switch k {
	case "enabled":
		return fmtBool(s.enabled)
	case "stream":
		return fmtBool(s.stream)
	case "read_ahead":
		return strconv.Itoa(s.readAhead)
	case "lead":
		return s.lead.String()
	case "max_ahead":
		return FormatSize(s.maxAhead)
	case "jobs":
		return strconv.Itoa(s.jobs)
	case "cold_insert":
		return strconv.FormatFloat(s.coldInsert, 'g', -1, 64)
	case "rate":
		return FormatSize(s.rate)
	case "close_grace":
		if s.closeGrace == 0 {
			return "auto"
		}
		return s.closeGrace.String()
	}
	return ""
}

func parseBool(v string) (bool, error) {
	switch strings.ToLower(v) {
	case "1", "true", "yes", "on":
		return true, nil
	case "0", "false", "no", "off":
		return false, nil
	}
	return false, fmt.Errorf("not a boolean: %q", v)
}

// set changes one setting.
func (s *pfSettings) set(k, v string) error {
	var err error
	switch k {
	case "enabled":
		s.enabled, err = parseBool(v)
	case "stream":
		s.stream, err = parseBool(v)
	case "read_ahead":
		var n int
		if n, err = strconv.Atoi(v); err == nil && (n < 0 || n > 1024) {
			err = fmt.Errorf("read_ahead must be 0..1024 blocks")
		}
		if err == nil {
			s.readAhead = n
		}
	case "lead":
		var d time.Duration
		if d, err = time.ParseDuration(v); err == nil && d <= 0 {
			err = fmt.Errorf("lead must be positive")
		}
		if err == nil {
			s.lead = d
		}
	case "max_ahead":
		var n int64
		if n, err = ParseSize(v); err == nil && n <= 0 {
			err = fmt.Errorf("max_ahead must be positive")
		}
		if err == nil {
			s.maxAhead = n
		}
	case "jobs":
		var n int
		if n, err = strconv.Atoi(v); err == nil && (n < 1 || n > 64) {
			err = fmt.Errorf("jobs must be 1..64")
		}
		if err == nil {
			s.jobs = n
		}
	case "cold_insert":
		var f float64
		if f, err = strconv.ParseFloat(v, 64); err == nil && !(f >= 0 && f <= 1) {
			err = fmt.Errorf("cold_insert must be 0..1")
		}
		if err == nil {
			s.coldInsert = f
		}
	case "rate":
		var n int64
		if n, err = ParseSize(v); err == nil {
			s.rate = n
		}
	case "close_grace":
		if v == "auto" || v == "0" {
			s.closeGrace = 0
			return nil
		}
		var d time.Duration
		if d, err = time.ParseDuration(v); err == nil && d < 0 {
			err = fmt.Errorf("close_grace must not be negative")
		}
		if err == nil {
			s.closeGrace = d
		}
	default:
		return fmt.Errorf("unknown key %q", k)
	}
	if err != nil {
		return fmt.Errorf("%s: %v", k, err)
	}
	return nil
}

// apply parses key=value lines (blank lines and lines starting with
// # are skipped) and returns the changed settings. On any error nothing
// is changed.
func (s pfSettings) apply(text string) (pfSettings, error) {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			return s, fmt.Errorf("not key=value: %q", line)
		}
		if err := s.set(strings.TrimSpace(k), strings.TrimSpace(v)); err != nil {
			return s, err
		}
	}
	return s, nil
}

// ParseSize parses a size like 4096, 128K, 1.5M, 256MiB or 2G (powers
// of 1024).
func ParseSize(s string) (int64, error) {
	s = strings.TrimSpace(strings.ToUpper(s))
	mult := int64(1)
	for _, u := range []struct {
		suf string
		m   int64
	}{{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}} {
		if strings.HasSuffix(s, u.suf) || strings.HasSuffix(s, u.suf+"B") || strings.HasSuffix(s, u.suf+"IB") {
			s = strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(s, "B"), "I"), u.suf)
			mult = u.m
			break
		}
	}
	s = strings.TrimSuffix(s, "B")
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, fmt.Errorf("bad size %q", s)
	}
	if v < 0 {
		return 0, fmt.Errorf("negative size %q", s)
	}
	return int64(v * float64(mult)), nil
}

// ParseCacheSize parses a cache size: an absolute size as ParseSize
// reads it (1M, 0.1G, 0.01T), or a percentage like 50% or 12.5%. It
// returns the bytes, or 0 and the percentage. "0" means the default,
// 50%.
func ParseCacheSize(s string) (int64, float64, error) {
	t := strings.TrimSpace(s)
	if p, ok := strings.CutSuffix(t, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || !(v > 0 && v <= 100) {
			return 0, 0, fmt.Errorf("bad percentage %q (want more than 0%% and at most 100%%)", s)
		}
		return 0, v, nil
	}
	n, err := ParseSize(t)
	if err != nil {
		return 0, 0, err
	}
	if n == 0 {
		return 0, 50, nil
	}
	return n, 0, nil
}

// ParseKeepFree parses how much is kept free: a size as ParseSize reads it, or
// a percentage of what is cached. It returns the bytes, or 0 and the
// percentage, which is -1 for "0": nothing.
func ParseKeepFree(s string) (int64, float64, error) {
	t := strings.TrimSpace(s)
	if p, ok := strings.CutSuffix(t, "%"); ok {
		v, err := strconv.ParseFloat(strings.TrimSpace(p), 64)
		if err != nil || !(v > 0 && v <= 100) {
			return 0, 0, fmt.Errorf("bad percentage %q (want more than 0%% and at most 100%%)", s)
		}
		return 0, v, nil
	}
	n, err := ParseSize(t)
	if err != nil {
		return 0, 0, err
	}
	if n == 0 {
		return 0, -1, nil
	}
	return n, 0, nil
}

// FormatSize shows a size the way ParseSize reads it.
func FormatSize(n int64) string {
	for _, u := range []struct {
		suf string
		m   int64
	}{{"T", 1 << 40}, {"G", 1 << 30}, {"M", 1 << 20}, {"K", 1 << 10}} {
		if n >= u.m && n%u.m == 0 {
			return fmt.Sprintf("%d%s", n/u.m, u.suf)
		}
	}
	return strconv.FormatInt(n, 10)
}

// humanSize shows a size (binary units) with 3-4 significant digits, for
// status and log lines: 1234, 12.3K, 123K, 1234K, 12.3M.
func humanSize(n float64) string {
	return sig4(n, 1<<10, "")
}

// humanRate shows bytes per second (decimal units) with 3-4 significant
// digits: 1234B/s, 12.3KB/s, 123KB/s, 1234KB/s, 12.3MB/s.
func humanRate(r float64) string {
	return sig4(r, 1e3, "B") + "/s"
}

// humanBytes shows a byte count (decimal units) like humanRate: 12.3MB.
func humanBytes(n float64) string {
	return sig4(n, 1e3, "B")
}

// sig4 writes v with up to 4 digits before the point: an integer below
// 10000 in the smallest unit, else 10.0-99.9 with one decimal or 100-9999
// as an integer in the largest unit that keeps it below 10000. The
// thresholds are checked after rounding, so 9999.7 becomes 10.0K, not 10000.
func sig4(v float64, base float64, suf string) string {
	neg := ""
	if v < 0 {
		neg, v = "-", -v
	}
	units := []string{"", "K", "M", "G", "T", "P"}
	for i, u := range units {
		if v < 9999.5 || i == len(units)-1 {
			if i > 0 && v < 99.95 {
				return fmt.Sprintf("%s%.1f%s%s", neg, v, u, suf)
			}
			return fmt.Sprintf("%s%.0f%s%s", neg, v, u, suf)
		}
		v /= base
	}
	panic("unreachable")
}
