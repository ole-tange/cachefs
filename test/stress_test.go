// SPDX-FileCopyrightText: 2026 Ole Tange
//
// SPDX-License-Identifier: GPL-3.0-or-later

// Package test runs test/stress-race.sh as part of "go test ./...", so a
// suspected new race in the flusher can be checked with "make test".
package test

import (
	"os"
	"os/exec"
	"testing"
)

// runStress runs stress-race.sh with extra environment variables. It
// skips when FUSE or the tools the script needs are missing, and with
// -short. Any other non-zero exit fails the test.
func runStress(t *testing.T, env ...string) {
	if testing.Short() {
		t.Skip("stress test skipped with -short")
	}
	if _, err := os.Stat("/dev/fuse"); err != nil {
		t.Skip("no /dev/fuse")
	}
	for _, tool := range []string{"parallel", "shuf", "sha256sum", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	if os.Geteuid() != 0 {
		if _, err := exec.LookPath("fusermount3"); err != nil {
			t.Skip("not root and no fusermount3")
		}
	}
	cmd := exec.Command("bash", "./stress-race.sh")
	cmd.Env = append(os.Environ(), env...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("stress-race.sh %v: %v\n%s", env, err, out)
	}
	t.Logf("stress-race.sh %v:\n%s", env, out)
}

// TestStressRace: parallel mv and >> against a slowed flusher, then
// mount and backing must be identical.
func TestStressRace(t *testing.T) {
	runStress(t)
}

// TestStressRaceRestart: many flush workers, small blocks, plain renames
// (merged by journal compaction) and remounts in the middle of flushing.
func TestStressRaceRestart(t *testing.T) {
	runStress(t, "FLUSH_JOBS=32", "BLOCK_SIZE=4K", "PLAIN_RENAME=1", "RESTART_EVERY=3")
}

// TestStressFlatMv: 100 files and 100 directories in one directory,
// shuffled by parallel "ls | shuf | parallel -n2 mv": files into
// directories, directories into directories and files over files.
func TestStressFlatMv(t *testing.T) {
	runStress(t, "FLAT=100", "ROUNDS=3", "COPIES=5")
}
