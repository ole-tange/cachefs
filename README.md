<!--
SPDX-FileCopyrightText: 2026 Ole Tange

SPDX-License-Identifier: GPL-3.0-or-later
-->

# cachefs

A FUSE file system that caches a slow directory (NFS, sshfs, USB disk, ...) in a
fast local directory. It fetches only the blocks that are read, writes changes
back in the background (write-behind), and can be paused, e.g. on an expensive
connection.

See [DESIGN.md](DESIGN.md) for how it works.

## Build

```
make            # builds ./cachefs
make test       # runs the test suite (needs FUSE)
sudo make install
sudo make install-man   # man pages (needs pod2man from perl)
```

Requires Linux with FUSE (`/dev/fuse`, and `fusermount3` when not run as root).

Or with Go:

```
go install ole.tange.dk/software/cachefs/cmd/cachefs@latest
```

The module path `ole.tange.dk/software/cachefs` is a vanity path: the code
lives on GitHub. `https://ole.tange.dk/software/cachefs?go-get=1` (and the same
for `/cmd/cachefs`) must answer with:

```
<meta name="go-import" content="ole.tange.dk/software/cachefs git https://github.com/ole-tange/cachefs">
```

While the repository is private, tell Go not to use the public proxy:
`GOPRIVATE=ole.tange.dk/software/cachefs go install ...`.

### Packages

```
make packages   # .deb, .rpm, Arch Linux and Alpine packages in dist/
make deb        # only one kind: deb, rpm, archlinux or apk
```

This needs only Go and network access, not the tools of the distributions. It
makes packages for amd64 and arm64; `ARCHES=amd64` makes them for one. They are
not signed. Install the one for your distribution:

```
sudo apt install ./cachefs_*_amd64.deb                     # Debian, Ubuntu
sudo dnf install ./cachefs-*.x86_64.rpm                    # Fedora
sudo pacman -U cachefs-*-x86_64.pkg.tar.zst                # Arch Linux
sudo apk add --allow-untrusted ./cachefs_*_x86_64.apk      # Alpine
```

For the distributions themselves, `make source-packages` makes source packages
in `dist/`, from which they build their own packages. It needs the tools
`dpkg-source` (Debian: dpkg-dev) and `rpmbuild` (Debian: rpm, Fedora: rpm-build):

```
make dsc        # Debian: dist/cachefs_*.dsc, build with dpkg-buildpackage
make srpm       # Fedora: dist/cachefs-*.src.rpm, build with rpmbuild --rebuild or mock
make pkgbuild   # Arch Linux: dist/arch/, build with makepkg
make apkbuild   # Alpine: dist/alpine/, build with abuild -r
```

The recipes are in `packaging/`. They expect a release to have a tag that is the
version alone, e.g. `20261257`. Go 1.26 or newer is needed (Debian 13: from
backports), and a 64-bit machine.

## Usage

```
cachefs [options] BACKING CACHE MOUNTPOINT
cachefs fsck [options] CACHE                 # check a cache that is not mounted
cachefs ls --full [-0] CACHE                 # list the files that are completely in it
```

Options are written `--name VALUE` or `--name=VALUE`, before or after the
three directories; `--` ends the options. The old form `-name` still works.
A boolean option is turned on with `--name` and off with `--name=false`
(e.g. `--stream=false`). `cachefs --help` lists them all.

| Option | Default | Meaning |
|---|---|---|
| `--block-size` | `1M` | block size (cannot be changed for an existing cache) |
| `--cache-size` | `50%` | max cached data: a size (`1M`, `0.1G`, `0.01T`) or a percentage (`25%`) of the free space in CACHE (without what `--keep-free` keeps free) plus what the cache already holds, recomputed every minute; `0` = `50%` |
| `--keep-free` | `1%` | space kept free on the disk of CACHE (see *Full disk*): a size (`2G`), or a percentage of what the cache holds, then at least 64 MiB, and at most 1 GiB and 1/16 of the disk; `0` = none |
| `--read-ahead` | `2` | blocks prefetched in the background after a sequential read; also the smallest stream window |
| `--stream` | `true` | detect streaming readers (players, copies) and prefetch ahead of them |
| `--stream-lead` | `65s` | wanted lead in time for a stream that reads at a tempo of its own (a player) |
| `--stream-max-ahead` | `256M` | largest prefetch window of one stream |
| `--prefetch-jobs` | `4` | prefetch reads from BACKING at a time, for all streams |
| `--prefetch-cold-insert` | `0.9` | where prefetched, unread data enters the LRU: 0 = front, 1 = back |
| `--prefetch-rate` | `0` | cap of the bandwidth of all prefetch in bytes per second, e.g. `2M`; 0 = no cap |
| `--prefetch-close-grace` | `0` | how long prefetch goes on after the last close; 0 = max(5 s, 20 × backing latency) |
| `--flush-delay` | `5s` | how long changes wait before they are written to BACKING |
| `--flush-jobs` | `8` | how many independent operations are written to BACKING at a time |
| `--debug-slow-flush` | `false` | debug: sleep 1/30 s before each operation, so the flusher lags behind |
| `--paused` / `--resume` | | start paused / clear a saved pause (not held changes, see *Moving the cache*) |
| `--force` | `false` | mount although BACKING looks like another directory than before (see *Wrong backing*), or the journal in CACHE is damaged (see *Damaged cache*) |
| `--offline` | `false` | do not check cached files against BACKING after mount |
| `--nearline` | `false` | for disks that spin down: touch BACKING only for what is not cached, and then write all pending changes (see below) |
| `--nearline-awake` | `1m` | near-line: how long BACKING counts as awake after it was touched |
| `--ttl` | `1h` | the kernel's cache time for names and attributes |
| `--allow-other` | `false` | let other users access the mount |
| `--copy-xattrs` | `true` | copy xattrs from BACKING |
| `--ctl-name` | `.cachefs` | name of the control directory |

The first log line, `CacheFS version N: mounting BACKING with cache CACHE on
MOUNTPOINT`, shows when cachefs started, and `CacheFS version N: ready` when
the mount serves requests. Reading CACHE in between can take a while.

Stop with `fusermount3 -u MOUNTPOINT` (or Ctrl-C). Unwritten changes stay in
CACHE and are written out at the next mount.

A clean unmount leaves `CACHE/lru.snap` (what is cached, in LRU order) and
`CACHE/clean`, so the next mount reads one small file instead of every meta
file in CACHE. After a crash, a second Ctrl-C or a flusher that hung at
unmount, the mount reads all meta files, which takes a while with millions of
cached files (100,000 took about 8 s against 0.1 s from `lru.snap`).

The default block of 1 MiB takes about 2 s on a BACKING at 500 KB/s
(e.g. sshfs over a long link), which works well. On a much slower
BACKING (say 500 kbit/s, where 1 MiB takes about 17 s) a smaller block
size, e.g. `--block-size 128K`, makes reads that are not cached wait less.

## Wrong backing

A cache belongs to one BACKING. Before cachefs mounts, it looks up at most 64 of
the files and directories that the cache knows in BACKING, and mounts only if

* at least half of them are there, and
* at least one file is unchanged (size and mtime; the target of a symlink).

So a wrong directory is refused, and so is the empty directory that is left when
sshfs, NFS or a disk is not mounted. Neither the cache nor BACKING is changed:

```
"/mnt/srv" does not look like the directory that this cache belongs to: 16 of 16 files and directories that the cache knows are gone (one: "doc/a.txt"). Is it the right one, and mounted?
```

It does not matter what path BACKING has or what file system it is on, and
nothing is written to BACKING to recognize it. A copy with the same times
(`rsync -a`) therefore counts as the same directory. If the cache knows no files
with content, only the names count, and an empty cache fits any directory.

If it is right although so much has changed, use `--force`. Then cached data that
does not fit is dropped. Changes that were not written yet are compared with
BACKING one by one, and if any does not fit, nothing is written before you touch
`.cachefs/resume`. Do not make `--force` a habit: it turns the check off.

The same check is made if something else is mounted on BACKING, or it is
unmounted, while cachefs runs. Until the right directory is back, what is not
cached gives an I/O error, changes are kept in the cache, and `.cachefs/status`
has a line `backing_gone`. When it is mounted again, cachefs goes on by itself.

With `--offline` there is no check, and with `--nearline` it may spin up the disk.

## Near-line: disks that spin down

`--nearline` is for a BACKING on disks that spin down: neither offline nor
online. While BACKING sleeps, changes stay in the journal and CACHE, cached
files are not checked against BACKING, and nothing is prefetched, so reading
and writing what is cached never wakes the disks. When BACKING has to be
touched anyway (a block or a name that is not cached), all pending changes
are written at once while the disks spin. For `--nearline-awake` after the last
touch (or the last write) cachefs works as online. A shorter value than the
disks' spin-down time is the safe side. `.cachefs/sync` and `.cachefs/flush`
still write at once, and `pause` also holds the writes after a wake.
`status` shows `nearline asleep` or `awake Ns more`, and `nearline_wakes`.

## Full disk

cachefs needs a little space on the disk of CACHE to note a change before it can
write it to BACKING. So it keeps some free (`--keep-free`, by default 64 MiB to
1 GiB). It goes by what is free now, as other programs may fill the disk too:

* When less than twice as much is free, nothing is prefetched, and data that is
  also in BACKING is removed from the cache, the least recently used first,
  whatever `--cache-size` says.
* When less than that is free, what is read comes from BACKING and is not stored.
  A write that needs space waits until older changes are in BACKING and can be
  removed from the cache; `--flush-delay` is not waited for. It fails with *No
  space left on device* if that cannot help: writing is paused, the changes are
  held, BACKING is away, or no space was made for 10 seconds.
* When less than half of it is free, or fewer than 100 inodes, no files,
  directories or links can be made. They can still be removed, renamed and
  truncated.

Changes are never removed from the cache before they are in BACKING. `status`
shows `free_bytes`, `keep_free_bytes`, and `space`: `ok`, `low` (the first of
these) or `full` (the others).

With `--keep-free 0` cachefs goes on until the disk is full. Then an operation
that cannot be noted fails and changes nothing.

## Backup, moving and restoring the cache

CACHE can be copied to another place, or restored from a backup. Unmount it
first:

```
rsync -aHAXS --numeric-ids --delete --ignore-times CACHE/ COPY/
```

The files get new inode numbers in the copy. The next mount notices that and
rekeys the cache by itself. It logs how long it took: about 10 seconds for
100,000 small files. A cache that an older cachefs has copied works too.

| Left out | Cost |
|---|---|
| `-H` | the copy takes twice the space until its first mount, which is slower; files that are alike in size, mtime and data are fetched again |
| `-S` | the copy takes the full size of the files, also what is not cached, and the first mount is slower |
| `-A`, `-X` | ACLs and other extended attributes are missing in the mount |
| `--delete` | when COPY exists already: old files are left in it |
| `--ignore-times` | when COPY exists already: faster, but some cached data may be missing and is fetched again |

If the cache was mounted while it was copied, or was not unmounted cleanly, only
the changes that were not written to BACKING yet are kept. The rest is fetched
again. Do not use `--inplace` over an existing cache, and never use two copies of
a cache with the same BACKING: they do not know of each other.

**Pending changes** in the copy are compared with BACKING before they are written.
If BACKING is as the cache last saw it, they are written as usual. If not (the
backup is old, and the files were changed since), nothing is written, not even by
`sync`. The mount works, and `status` has a line `held` that tells why:

```
cat MOUNTPOINT/.cachefs/status   # held: which file does not fit, and how many
touch MOUNTPOINT/.cachefs/resume # write the changes anyway, over what is in BACKING
```

To drop the held changes instead, unmount and start with an empty CACHE.

An older cachefs refuses a cache that a newer one has used, if the format of the
cache is newer than it supports. That is so for all versions before 20261258: from
then on the cache has checksums. To go back to one of them, touch `.cachefs/sync`,
unmount, and start the older one with an empty CACHE. A cache of an older version
can be used without doing anything.

With `--offline` nothing is compared, so the changes are held until the next mount
without it, or `resume`. With `--nearline` they are compared when BACKING is awake.

If BACKING itself was restored, files with the same size and mtime count as
unchanged, so their cached data is kept. Pending changes are compared as above.

## Many open files

cachefs needs one open file of its own for every file that is open through
the mount. At start it raises its limit of open files as far as it is allowed
(as root up to `fs.nr_open`, normally 1,048,576) and warns if the limit is
below 262,144. Running as another user, raise the hard limit first (e.g.
`LimitNOFILE=1048576` in a systemd unit, or `ulimit -Hn`).

## Control

```
cat MOUNTPOINT/.cachefs/status   # status
touch MOUNTPOINT/.cachefs/sync   # write everything to BACKING and wait
touch MOUNTPOINT/.cachefs/flush  # write everything in the background
touch MOUNTPOINT/.cachefs/pause  # stop writing to BACKING
touch MOUNTPOINT/.cachefs/resume # resume, or write held changes
ls MOUNTPOINT/.cachefs/full/     # the files that are completely in the cache
cat MOUNTPOINT/.cachefs/version  # version of the running cachefs
cat MOUNTPOINT/.cachefs/prefetch # prefetch settings, key=value
cat MOUNTPOINT/.cachefs/lru      # cached data, next to be evicted first: Start Size Name
echo rate=2M > MOUNTPOINT/.cachefs/prefetch    # cap prefetch on an expensive link
echo enabled=0 > MOUNTPOINT/.cachefs/prefetch  # no prefetch at all
cachefs --version                 # version of the binary (YYYYMMDD)
make bump                        # next version number in VERSION (YYYYMMDD, else +1)
make reuse                       # add missing REUSE license headers and lint
cat MOUNTPOINT/.cachefs/stacks   # goroutine dump if flush hangs (for bug reports)
kill -USR1 PID                   # same dump in the log, without stopping cachefs
sudo list-open-files PATH        # what keeps the file system of PATH busy (umount fails)
sudo MOUNTPOINT/.cachefs/list-open-files    # the same for the mount (--allow-other)
sudo perl < MOUNTPOINT/.cachefs/list-open-files  # the same for the mount, also
                                 # without --allow-other and without installing it
scripts/cachefs-ino CACHE INO -m MOUNTPOINT -b BACKING
                                 # or: scripts/cachefs-ino CACHE/meta/xxx/INO
                                 # file behind an inode number from the log
                                 # (decimal, 0xhex, hex as in meta/, or meta path)
```

`sync`, `flush`, `pause` and `resume` act when they are changed: `touch FILE`,
`> FILE` and `echo 1 > FILE` do the same. `touch` returns when it is done, for
`sync` when everything is in BACKING, and fails if it could not be done. Reading
them changes nothing: `cat FILE` tells what the file does, and when it was last
run and with what answer. (Before version 20261261 reading them triggered them.)

### Which files are completely in the cache

`.cachefs/full/` has the same directories as the mount, but only the files that
can be read to the end without BACKING. A directory without such files is empty,
and one that was never looked at in the mount may be missing:

```
ls MOUNTPOINT/.cachefs/full/films/           # what can be seen without the network
find MOUNTPOINT/.cachefs/full -type f
mpv MOUNTPOINT/.cachefs/full/films/foo.mov   # the files can be read there, too
```

Nothing in it can be changed. It takes no space, and is always up to date: each
listing looks at what is cached at that moment. Listing it never reads from
BACKING. Files without cached data, such as empty files, are not in it.

It is no promise for later: a file in it can be evicted when the space is needed.

When the cache is not mounted, `cachefs ls --full CACHE` lists the names, one on
each line, or with `-0` with a NUL after each. Do not use `du` or `find` on
`CACHE/data` for this: a copy of the cache can have zeros on the disk where nothing
is cached. Exit code: 0, 1 if it failed (also if the cache is mounted) or not all
could be read, 2 for wrong options.

`prefetch` takes one or more `key=value` lines (`enabled`, `stream`,
`read_ahead`, `lead`, `max_ahead`, `jobs`, `cold_insert`, `rate`,
`close_grace`). An unknown key or a bad value gives `EINVAL` and changes
nothing. The values start from the flags and last until unmount. `pause` only
stops writing; it does not stop reading or prefetch.

During a flush, progress is logged every 30 seconds. If a single operation
against backing hangs for more than 30 seconds, that is logged too.
`fusermount -u` or Ctrl-C interrupts an upload in progress, and it continues at
the next mount. A second Ctrl-C exits immediately. The journal is crash safe.

### Damaged cache

CACHE has checksums of the cached data and of cachefs' own files, so that damage
(by a bad disk, for instance) is found when the data is used and does not get to
BACKING. What happens depends on what is damaged:

* **Cached data that is also in BACKING** is fetched again. The log says so, and
  `checksum_errors` in `.cachefs/status` counts the blocks. If it is not 0, the
  disk (or the memory) is worth a check.
* **Changes that are not in BACKING yet**: reading the damaged block gives an I/O
  error, and no changes are written to BACKING any more, also not those of other
  files. `status` has a line `held` that tells which file it is. If you have a
  good version of the file, write it again. Then touch `.cachefs/resume`: all
  changes are written, and a damaged block that was not replaced is written as
  it is.
* **The journal** (the list of what is to be written to BACKING): cachefs does not
  mount:

```
the cache is damaged: line 2 of the journal: it does not fit its checksum: run fsck, or use --force to mount it anyway (cachefs fsck --repair CACHE)
```

`cachefs fsck CACHE` tells what is damaged, and `cachefs fsck --repair CACHE`
repairs it (see below). Or mount with `--force`: cachefs uses the changes that can
still be read. The damaged files are kept in
`CACHE/journal.damaged-<time>/`. Nothing is written to BACKING until you have
looked at the files in the mount and touched `.cachefs/resume`. Other damage that
is found in files with unwritten changes holds the changes in the same way, but
needs no `--force`.

Data from before 20261258 has no checksums until it is written or fetched again.
After a power failure or `kill -9` nothing needs to be done.

### Checking the cache

```
cachefs fsck [--read-data] [--show-pending] [--json] [-j N] CACHE
```

checks a cache that is not mounted. It only reads: it changes nothing in CACHE
and does not touch BACKING. To repair what it finds, see below.

| Option | Meaning |
|---|---|
| `--read-data` | also read all cached data from the disk, and compare it with its checksums |
| `--show-pending` | list the changes that the next mount would write to BACKING |
| `--json` | write one JSON object per line: findings, then pending changes, then a summary |
| `-j N` | check N files at a time (default 8, but read the data of one; more is faster on an SSD) |

```
$ cachefs fsck --read-data /var/cache/photos
C-DATA      CLEAN 2025/img_1234.jpg: block 3 (at 3145728): the cached data does not fit its checksum
C-DATA      DIRTY notes.txt: block 0 (at 0): the cached data does not fit its checksum
4711 files and directories, 1 changes pending, 2 findings (0 INFO, 1 CLEAN, 1 DIRTY, 0 FATAL). Nothing was changed.
```

Each line has a code (listed in DESIGN.md, *fsck*), how bad it is, the name and
what is wrong:

* `INFO`: no damage. After a crash some things do not fit, and the next mount puts
  them right.
* `CLEAN`: only data that is also in BACKING. It is fetched again.
* `DIRTY`: changes that are not in BACKING yet are lost or in danger.
* `FATAL`: this could not be checked, for instance because it cannot be read.

The exit code is 0 if there is nothing but `INFO`, 1 if errors were repaired, 4 for
errors that are still there, 8 if it could not
check all (also if the cache is mounted), 16 for wrong options and 32 if it was
interrupted. They are added together.

100,000 files of 8 KB take about a second, or 4 if nothing is in memory. With
`--read-data` it takes as long as the disk needs to read them. Run it as the user
that mounts the cache, or as root. A cachefs before
20261255 took no lock, so its process is looked for; if not all processes can be
seen, the output says so.

### Repairing the cache

```
cachefs fsck --repair [--read-data] [--json] [-j N] CACHE
cachefs fsck --undo ID CACHE
```

`--repair` checks the cache and repairs what it finds. It does not touch BACKING.
Give it `--read-data` too, or damage inside the cached data is not found.

* Damaged data that is also in BACKING is thrown away. It is fetched again.
* What may be the only copy of a change is never deleted. If it cannot stay where
  it is, it goes to `CACHE/fsck/<id>/lost/`, and `list.txt` there tells what it was.
  `.cachefs/status` has a line `lost_changes` as long as there is something.
* If any change was damaged, **no** pending change is written to BACKING before
  you say so: mount the cache, look at the files, and touch `.cachefs/resume`.
  Writes to a file while the changes are held are safe, they wait too.
* If it is not sure that all names are in the cache, the directories are listed
  again. So a file that you removed can come back.

Everything that is changed is saved in `CACHE/fsck/<id>/` first. So the repair can be
undone with `--undo ID`, until the cache is mounted. If the repair is killed, the
cache cannot be mounted (also not with `--force`) before `--repair` has finished it,
or `--undo` has taken it back. Remove `CACHE/fsck/<id>/` when you do not need it any
more: cachefs never does.

Some damage it does not repair, and says why: a cache that was moved or copied
(mount it first, that finds the files again), a cache that cannot be read, and too
little free space for what must be saved. Then it changes nothing.

## Test

```
sudo make test                                     # backing on the same fs
sudo CFS_TEST_BACKING=/mnt/sshfs go test ./internal/cfs/
CFS_TEST_SEEDS=40 sudo go test -run TestRandomOps ./internal/cfs/
sudo CFS_TEST_SEEDS=40 go test -run TestKill ./cmd/cachefs/    # kill -9 at random times
sudo CFS_TEST_OLD_BINARY=/path/to/older/cachefs go test -run TestCacheOfOlderVersion ./cmd/cachefs/
sudo go test -run 'Prefetch|Stream|Throttled|ReadAhead|Jump|Paced|Bulk|Seek|Scrub|LRU|Detect|LinkParams|BackingStats' -v ./internal/cfs/
```

The prefetch tests make BACKING slow inside the test (latency and bandwidth),
so they need no slow network; `-v` logs the measured throughput and waits.

Stress test of the flusher (also needs GNU parallel and shuf). It is part of
`make test` (`go test ./test/`, about 25 seconds, skipped with `-short` or if
the tools are missing) and can also be run on its own:

```
sudo make test-stress                              # only the stress test
test/stress-race.sh                                # about 15 seconds
FLUSH_JOBS=32 BLOCK_SIZE=4K PLAIN_RENAME=1 RESTART_EVERY=3 test/stress-race.sh
FLAT=1000 test/stress-race.sh                      # files and dirs shuffled by mv
FLAT=100 BACKING=/mnt/sshfs test/stress-race.sh    # backing on another file system
```

The script builds cachefs, mounts with `--debug-slow-flush` and runs many `mv`
of directories and `>>` to files in parallel over several rounds, several
copies at a time. After `.cachefs/sync` the mount and BACKING must be the same
(names, types, permissions, sizes, contents and mtime), also after unmount and
a new mount, and no appended lines may be missing. The settings (`ROUNDS`,
`COPIES`, `FLUSH_JOBS`, ...) are at the top of the script. On differences they
are shown, the exit status is 1, and the work directory with the log is kept.
`FLAT=N` instead puts N files and N directories in one directory and shuffles
them with `ls | shuf | parallel -n2 mv` (files into directories, directories
into directories, files over files). `BACKING=dir` puts BACKING under `dir`.

## License

GPL-3.0-or-later; see `LICENSES/GPL-3.0-or-later.txt`.
