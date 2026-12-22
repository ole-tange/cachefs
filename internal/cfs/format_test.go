// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

package cfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A cache of a newer format is refused, and nothing in it changes.
func TestNewerFormatRefused(t *testing.T) {
	e := newEnv(t, Config{})
	must(t, os.WriteFile(e.b("f"), []byte("x"), 0644))
	e.mount()
	e.readsAs("f", []byte("x"))
	e.unmount()
	p := filepath.Join(e.cache, "blocksize")
	bs := formatNoted(t, p)
	for _, c := range []struct{ holds, err string }{
		{fmt.Sprintf("%s (cache format %d: needs cachefs 20991231 or newer)\n", bs, cacheFormat+1),
			fmt.Sprintf("the cache has format %d, but this cachefs (version %s) supports at most format %d", cacheFormat+1, VersionString(), cacheFormat)},
		{bs + " something else\n", "the format of the cache is unknown"},
		{"1 (cache format 3: needs cachefs 20261252 or newer)\n", "uses block size 1, configured"},
		{"1\n", "uses block size 1, configured"},
	} {
		must(t, os.WriteFile(p, []byte(c.holds), 0600))
		was := exact(t, e.cache)
		_, err := New(Config{Backing: e.back, CacheDir: e.cache, Logger: e.cfg.Logger})
		if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%q: %v", c.holds, err)
		}
		if exact(t, e.cache) != was {
			t.Errorf("%q: the cache was changed", c.holds)
		}
	}
	// One of an older version is taken over.
	must(t, os.WriteFile(p, []byte(bs+"\n"), 0600))
	e.mount()
	e.readsAs("f", []byte("x"))
	formatNoted(t, p)
}

// formatNoted checks that p notes our format, and returns the block size
// in it. Versions before 20261252 mount the cache only if p holds the
// block size alone.
func formatNoted(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	must(t, err)
	bs, more, _ := strings.Cut(string(b), " ")
	if !strings.HasPrefix(more, fmt.Sprintf("(cache format %d:", cacheFormat)) {
		t.Fatalf("%s: %q", p, b)
	}
	return bs
}
