#!/usr/bin/env bash

# SPDX-FileCopyrightText: 2026 Ole Tange
#
# SPDX-License-Identifier: GPL-3.0-or-later

# stress-race.sh: try to make cachefs write something wrong to BACKING.
#
# Many "mv" of directories and ">>" appends to files run in parallel in
# the mount while the flusher is slowed down (--debug-slow-flush), so the
# parallel flush workers apply the journal while new changes keep coming.
# When all commands are done, .cachefs/sync writes everything out, and the
# mount and BACKING must be identical: names, types, modes, sizes, file
# contents (sha256) and file mtimes. The check is repeated after an
# unmount and a remount with the same cache. Also checked: no appended
# line is lost (all files together have the initial lines plus 101 per
# successful append), and the flusher logged no errors.
#
#   test/stress-race.sh                     # defaults, about 15 s
#   FLAT=100 test/stress-race.sh            # files and dirs shuffled by mv
#   FLAT=100 BACKING=/mnt/sshfs test/stress-race.sh
#   FLUSH_JOBS=32 BLOCK_SIZE=4K PLAIN_RENAME=1 RESTART_EVERY=3 test/stress-race.sh
#
# Needs Go, FUSE (/dev/fuse; fusermount3 when not root), GNU parallel,
# shuf and sha256sum. Exit status 0: identical; 1: a difference (printed,
# work directory kept); 2: the test could not run.
#
# Settings (environment variables):
#   ROUNDS=8          rounds; each starts COPIES appenders and COPIES movers
#                     at once and waits for them
#   COPIES=4          copies of each command per round
#   JOBS=8            parallel -j of each copy
#   FLUSH_JOBS=8      cachefs --flush-jobs
#   FLUSH_DELAY=0s    cachefs --flush-delay (0s: flushing starts at once)
#   SLOW=1            1: cachefs --debug-slow-flush; 0: full speed
#   BLOCK_SIZE=       cachefs --block-size (default: cachefs default, 1M)
#   DEPTH=3 FANOUT=3 FILES=3
#                     tree in BACKING: FANOUT subdirectories per directory,
#                     DEPTH levels, FILES files per directory
#   SYNC_TIMEOUT=600  seconds the final sync may take
#   CHECK_MTIME=1     0: report differing file mtimes, but do not fail
#   PLAIN_RENAME=0    1: also run COPIES movers that use plain rename(2)
#                     (perl) instead of mv, which uses RENAME_NOREPLACE;
#                     only plain renames are merged by journal compaction
#   RESTART_EVERY=0   N > 0: unmount and mount again after every N-th round,
#                     without a sync, so the journal is replayed after a
#                     restart in the middle of flushing
#   FLAT=0            N > 0: instead of the tree, BACKING gets the files
#                     1..N ("seq i > i") and the directories a1..aN, and
#                     each round runs COPIES of "ls | shuf | parallel -n2
#                     mv" in the top directory: files into directories,
#                     directories into directories and files over files
#                     (no appends; the line count is then not checked)
#   BACKING=          put BACKING in a new directory under this one (e.g.
#                     on sshfs or encfs) instead of in the work directory
#   KEEP=0            1: keep the work directory also when the test passes
#   WORK=             work directory (default: a new one under /tmp)
#   CACHEFS=          test this binary instead of building ./cmd/cachefs

set -u

ROUNDS=${ROUNDS:-8}
COPIES=${COPIES:-4}
JOBS=${JOBS:-8}
FLUSH_JOBS=${FLUSH_JOBS:-8}
FLUSH_DELAY=${FLUSH_DELAY:-0s}
SLOW=${SLOW:-1}
BLOCK_SIZE=${BLOCK_SIZE:-}
DEPTH=${DEPTH:-3}
FANOUT=${FANOUT:-3}
FILES=${FILES:-3}
SYNC_TIMEOUT=${SYNC_TIMEOUT:-600}
KEEP=${KEEP:-0}
CHECK_MTIME=${CHECK_MTIME:-1}
RESTART_EVERY=${RESTART_EVERY:-0}
PLAIN_RENAME=${PLAIN_RENAME:-0}
FLAT=${FLAT:-0}
BACKING=${BACKING:-}

here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/.." && pwd)

say() { echo "stress-race: $*"; }
die() { say "$*" >&2; exit 2; }

tools="parallel shuf sha256sum diff find mountpoint setsid pgrep timeout"
[ "$PLAIN_RENAME" = 1 ] && tools="$tools perl"
for t in $tools; do
	command -v "$t" >/dev/null || die "$t not found (apt install parallel coreutils diffutils findutils util-linux procps)"
done
[ -c /dev/fuse ] || die "no /dev/fuse: FUSE is not available here"
if [ "$(id -u)" -ne 0 ]; then
	command -v fusermount3 >/dev/null || command -v fusermount >/dev/null ||
		die "fusermount3 not found (apt install fuse3)"
fi

work=${WORK:-$(mktemp -d /tmp/stress-race.XXXXXX)}
mkdir -p "$work" || die "cannot create $work"
work=$(cd "$work" && pwd)
back=$work/back
if [ -n "$BACKING" ]; then
	back=$(mktemp -d "$BACKING/stress-race.XXXXXX") || die "cannot create a directory in $BACKING"
fi
cache=$work/cache
mnt=$work/mnt
log=$work/cachefs.log
mkdir -p "$back" "$cache" "$mnt"

bin=${CACHEFS:-$work/cachefs}
if [ -z "${CACHEFS:-}" ]; then
	(cd "$repo" && go build -o "$bin" ./cmd/cachefs) || die "build failed"
fi

pid=
round_pid=
result=2

unmount_fs() {
	[ -n "$pid" ] || return 0
	local i
	for i in $(seq 300); do
		if mountpoint -q "$mnt"; then
			fusermount3 -u "$mnt" 2>/dev/null || fusermount -u "$mnt" 2>/dev/null ||
				umount "$mnt" 2>/dev/null
		fi
		kill -0 "$pid" 2>/dev/null || break
		sleep 0.1
	done
	if kill -0 "$pid" 2>/dev/null; then
		say "cachefs (pid $pid) did not stop; killing it" >&2
		kill -9 "$pid" 2>/dev/null
	fi
	wait "$pid" 2>/dev/null
	if mountpoint -q "$mnt"; then
		umount -l "$mnt" 2>/dev/null || fusermount3 -uz "$mnt" 2>/dev/null
	fi
	pid=
}

# tree_pids PID: PID and all its descendants, children first.
tree_pids() {
	local c
	for c in $(pgrep -P "$1"); do
		tree_pids "$c"
	done
	echo "$1"
}

cleanup() {
	# Commands still running in the mount (after Ctrl-C) would keep it
	# busy.
	[ -n "$round_pid" ] && kill $(tree_pids "$round_pid") 2>/dev/null
	unmount_fs
	if [ "$result" = 0 ] && [ "$KEEP" != 1 ]; then
		rm -rf "$work"
		[ -n "$BACKING" ] && rm -rf "$back"
	else
		say "work directory kept: $work (log: $log)"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

mount_fs() {
	[ -n "$pid" ] || return 0
	if mountpoint -q "$mnt"; then
		fusermount3 -u "$mnt" 2>/dev/null || fusermount -u "$mnt" 2>/dev/null || umount "$mnt" 2>/dev/null
	fi
	local i
	for i in $(seq 300); do
		kill -0 "$pid" 2>/dev/null || break
		sleep 0.1
	done
	if kill -0 "$pid" 2>/dev/null; then
		say "cachefs (pid $pid) did not stop; killing it" >&2
		kill -9 "$pid" 2>/dev/null
		umount -l "$mnt" 2>/dev/null || fusermount3 -uz "$mnt" 2>/dev/null
	fi
	wait "$pid" 2>/dev/null
	pid=
}

cleanup() {
	# Commands still running in the mount (after Ctrl-C) must not keep
	# it busy.
	local kids
	kids=$(jobs -p)
	[ -n "$kids" ] && kill $kids 2>/dev/null
	unmount_fs
	if [ "$result" = 0 ] && [ "$KEEP" != 1 ]; then
		rm -rf "$work"
	else
		say "work directory kept: $work (log: $log)"
	fi
}
trap cleanup EXIT
trap 'exit 130' INT TERM

mount_fs() {
	local args=(--flush-jobs "$FLUSH_JOBS" --flush-delay "$FLUSH_DELAY")
	[ "$SLOW" = 1 ] && args+=(--debug-slow-flush)
	[ -n "$BLOCK_SIZE" ] && args+=(--block-size "$BLOCK_SIZE")
	echo "=== mount: ${args[*]}" >>"$log"
	# In its own session: Ctrl-C is for this script, which unmounts.
	setsid -w "$bin" "${args[@]}" "$back" "$cache" "$mnt" >>"$log" 2>&1 &
	pid=$!
	local i
	for i in $(seq 100); do
		if mountpoint -q "$mnt" && [ -r "$mnt/.cachefs/version" ]; then
			return 0
		fi
		kill -0 "$pid" 2>/dev/null || break
		sleep 0.1
	done
	cat "$log" >&2
	die "mount failed"
}

status_val() { awk -v k="$1" '$1 == k { print $2 }' "$mnt/.cachefs/status"; }

# populate DIR LEVEL: files and FANOUT subdirectories, DEPTH levels deep.
# Names are unique (d1, d2, ..., f1, f2, ...), so a moved directory
# rarely lands on an existing name.
ndirs=0
nfiles=0
populate() {
	local d=$1 lvl=$2 i
	for ((i = 0; i < FILES; i++)); do
		nfiles=$((nfiles + 1))
		{ echo "f$nfiles"; seq $((nfiles * 50)); } >"$d/f$nfiles"
	done
	((lvl >= DEPTH)) && return
	for ((i = 0; i < FANOUT; i++)); do
		ndirs=$((ndirs + 1))
		mkdir "$d/d$ndirs"
		populate "$d/d$ndirs" $((lvl + 1))
	done
}

# snapshot DIR: one line per entry (path, type, mode; size for files;
# target for symlinks), then the sha256 of every file. Directory sizes
# and times are left out: the backing directory gets them when the
# flusher gets there.
snapshot() {
	(
		cd "$1" || exit 1
		LC_ALL=C find . -mindepth 1 \( -type d -printf '%P %y %m\n' \) -o \
			\( -type f -printf '%P %y %m %s\n' \) -o -printf '%P %y %m %l\n' | LC_ALL=C sort
		LC_ALL=C find . -type f -print0 | LC_ALL=C sort -z | xargs -0 -r sha256sum
	)
}

# mtimes DIR: path and mtime of every file.
mtimes() { (cd "$1" && LC_ALL=C find . -type f -printf '%P %T@\n' | LC_ALL=C sort); }

total_lines() { (cd "$1" && find . -type f -print0 | xargs -0 -r cat | wc -l); }

failed=0
fail() {
	say "FAIL: $*" >&2
	failed=1
}

# compare NAME A B: the trees A and B must have the same entries, file
# contents and (unless CHECK_MTIME=0) file mtimes.
compare() {
	local name=$1 a=$2 b=$3
	snapshot "$a" >"$work/$name.a" || fail "$name: cannot list $a"
	snapshot "$b" >"$work/$name.b" || fail "$name: cannot list $b"
	if ! diff -u "$work/$name.a" "$work/$name.b" >"$work/$name.diff"; then
		fail "$name: entries or contents of $a and $b differ:"
		head -n 60 "$work/$name.diff" >&2
	fi
	if ! diff -r --no-dereference "$a" "$b" >"$work/$name.diff-r" 2>&1; then
		fail "$name: diff -r $a $b:"
		head -n 30 "$work/$name.diff-r" >&2
	fi
	mtimes "$a" >"$work/$name.mtime.a"
	mtimes "$b" >"$work/$name.mtime.b"
	if ! diff -u "$work/$name.mtime.a" "$work/$name.mtime.b" >"$work/$name.mtime.diff"; then
		local n
		n=$(grep -c '^-[^-]' "$work/$name.mtime.diff")
		if [ "$CHECK_MTIME" = 1 ]; then
			fail "$name: $n file mtimes differ between $a and $b:"
			head -n 20 "$work/$name.mtime.diff" >&2
		else
			say "$name: $n file mtimes differ (ignored: CHECK_MTIME=0)"
		fi
	fi
}

check_log() {
	# Errors of the flusher, or uploads that found no file at their path.
	if grep -E 'flush: |journal: ' "$log" | grep -vE 'operations done in|has run for|operations waiting while|pending operations from last run|backing renumbers inodes' >"$work/flush-errors"; then
		fail "the flusher logged errors:"
		head -n 20 "$work/flush-errors" >&2
	fi
}

# populate_flat N: files 1..N with "seq i" and empty directories a1..aN.
populate_flat() {
	local i
	for ((i = 1; i <= $1; i++)); do
		seq "$i" >"$back/$i"
		mkdir "$back/a$i"
	done
	nfiles=$1 ndirs=$1
}

if ((FLAT > 0)); then
	populate_flat "$FLAT"
else
	populate "$back" 0
fi
init_lines=$(total_lines "$back")
say "work $work${BACKING:+ (backing $back)}"
say "backing: $ndirs dirs, $nfiles files, $init_lines lines"
say "settings: ROUNDS=$ROUNDS COPIES=$COPIES JOBS=$JOBS FLUSH_JOBS=$FLUSH_JOBS FLUSH_DELAY=$FLUSH_DELAY SLOW=$SLOW BLOCK_SIZE=${BLOCK_SIZE:-default}"

mount_fs

export PARALLEL_SHELL=/bin/bash
append='(echo $RANDOM; seq 100) >>{}'
# mv A B with rename(2) and no flags: into B if B is a directory.
rename='perl -e '\''($a, $b) = @ARGV; $b .= "/" . ($a =~ m{([^/]+)$})[0] if -d $b; rename($a, $b) or die "rename $a $b: $!\n"'\'' {}'
start=$SECONDS
for ((r = 1; r <= ROUNDS; r++)); do
	(
		cd "$mnt" || exit 1
		for ((c = 1; c <= COPIES; c++)); do
			if ((FLAT > 0)); then
				ls | shuf | parallel --will-cite -j "$JOBS" -n2 --joblog "$work/mv.$r.$c" mv {} &
				continue
			fi
			find . -type f | shuf | parallel --will-cite -j "$JOBS" --joblog "$work/append.$r.$c" "$append" &
			find . -type d | shuf | parallel --will-cite -j "$JOBS" -n2 --joblog "$work/mv.$r.$c" mv {} &
			if [ "$PLAIN_RENAME" = 1 ]; then
				find . -type d | shuf | parallel --will-cite -j "$JOBS" -n2 --joblog "$work/mv.plain.$r.$c" "$rename" &
			fi
		done
		wait
	) 2>>"$work/commands.err" &
	round_pid=$!
	wait "$round_pid"
	round_pid=
	say "round $r done after $((SECONDS - start))s: $(status_val pending_ops) operations pending, $(status_val flush_running) running"
	if ((RESTART_EVERY > 0 && r % RESTART_EVERY == 0 && r < ROUNDS)); then
		unmount_fs
		say "restart: $(grep 'operations wait for the next mount' "$log" | tail -n 1 | sed 's/.*stopped; //')"
		mount_fs
	fi
done

appends=$(cat "$work"/append.* 2>/dev/null | awk 'FNR > 1 && $7 == 0' | wc -l)
moves=$(cat "$work"/mv.* | awk 'FNR > 1 && $7 == 0' | wc -l)
tried=$(cat "$work"/mv.* | awk 'FNR > 1' | wc -l)
say "$appends appends and $moves of $tried mv succeeded (failed ones are expected: stale paths, moves into own subdirectory)"

t0=$SECONDS
if timeout "$SYNC_TIMEOUT" touch "$mnt/.cachefs/sync"; then
	say "sync: $(tail -n 1 "$mnt/.cachefs/sync") (waited $((SECONDS - t0))s)"
else
	fail "sync: '$(cat "$mnt/.cachefs/sync")'"
	cat "$mnt/.cachefs/status" >&2
fi
pending=$(status_val pending_ops)
[ "$pending" = 0 ] || fail "$pending operations pending after sync"
say "status: flushed_ops $(status_val flushed_ops), compacted_ops $(status_val compacted_ops), skipped_uploads $(status_val skipped_uploads)"

# Reading every file also fetches the blocks that are not cached yet.
want=$((init_lines + 101 * appends))
got=$(total_lines "$mnt")
((FLAT > 0)) || [ "$got" = "$want" ] || fail "mount has $got lines, want $want ($init_lines + 101 x $appends appends)"
compare mounted "$mnt" "$back"

unmount_fs
left=$(grep 'operations wait for the next mount' "$log" | tail -n 1)
case $left in *"stopped; 0 operations"*) ;; *) fail "operations left at unmount: $left" ;; esac
got=$(total_lines "$back")
((FLAT > 0)) || [ "$got" = "$want" ] || fail "backing has $got lines, want $want"

mount_fs
compare remounted "$mnt" "$back"
if ! diff -u "$work/mounted.a" "$work/remounted.a" >"$work/remount.diff"; then
	fail "entries or contents of the mount changed across unmount/remount:"
	head -n 40 "$work/remount.diff" >&2
fi
if [ "$CHECK_MTIME" = 1 ] && ! diff -u "$work/mounted.mtime.a" "$work/remounted.mtime.a" >"$work/remount.mtime.diff"; then
	fail "file mtimes in the mount changed across unmount/remount:"
	head -n 20 "$work/remount.mtime.diff" >&2
fi
unmount_fs
check_log

if [ "$failed" = 0 ]; then
	result=0
	say "PASS: mount and backing are identical ($(grep -c . "$work/mounted.b") lines compared)"
	exit 0
fi
result=1
exit 1
