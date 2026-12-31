<!--
SPDX-FileCopyrightText: 2026 Ole Tange

SPDX-License-Identifier: GPL-3.0-or-later
-->

# cachefs – design

cachefs is a FUSE file system that shows a slow directory (*backing*) through a
fast local directory (*cache*). The result is a *frontend* directory (the mount
point), where reading fetches only the blocks that are actually used, and where
writing goes to the cache and is only later written to backing (write-behind).

```
cachefs [options] BACKING CACHE MOUNTPOINT
```

## Requirements

| Requirement | Solution |
|---|---|
| Cache parts of files (`tail -n 10` fetches only the tail) | A state per block of a file, 1 MiB blocks, sparse cache files |
| Renaming directories keeps the cache | The cache mirrors the name tree in `cache/data`; rename is a local rename. Meta is keyed on inode, not path |
| Write-behind | Journal of operations, replayed after `--flush-delay`. Operations on related paths run in order, independent ones in parallel (`--flush-jobs`) |
| Only user of backing (v1) | The cache is authoritative while mounted; no invalidation along the way. Outside changes are only detected on first access after a remount (see *Check after remount*) |
| Fast listings and stat | `readdir` and `stat` are answered from `cache/data` + meta header; the kernel caches listings (`FOPEN_CACHE_DIR`), names and attributes (`--ttl`) |
| May read a bit too much | Whole blocks are fetched. Sequential reads get `--read-ahead` blocks in the background, streams a window that follows their tempo (see *Streaming and prefetch*). When a file is opened, the directories above it are listed in the background |
| Films and copies over a slow link | Streams are detected by their access pattern only and prefetched in the background, a lead in time ahead of the reader; client reads go first. Prefetched data that is not read yet enters the LRU near its cold end |
| Not root | Everything works without root; things that need root (chown, mknod) are stored in meta and shown correctly |
| No xattrs on the cache file system | All internal information lives in `cache/meta` |
| Generic backing | Backing is only used via ordinary POSIX calls |
| Unmount with unwritten data | Journal and dirty blocks are on disk; the next mount continues |
| Buttons: background flush, blocking flush, pause | `/.cachefs/flush`, `/.cachefs/sync`, `/.cachefs/pause`, `/.cachefs/resume` |
| Check the cache after remount, only on access | The first `open` of a file and the first `readdir` of a directory in a mount compare mtime, ctime, size and inode with backing; `--offline` turns it off |

## Layout of the cache directory

```
CACHE/
  data/              mirror of the frontend tree: directories, sparse files, symlinks, ...
  meta/xxx/<ino>     meta file for the data entry with inode <ino> (hex; xxx = ino & 0xfff)
  meta/xxx/<ino>.d   hard link to the data file (only files with cached data)
  links/<dev>-<ino>  index of hard links in backing (hex)
  tmp/               placeholders while they are made (emptied at mount); after a clean
                     unmount tmp/clean, a second clean marker (see *Rekey*)
  journal            pending operations (JSON lines)
  journal.pos        sequence number: this and all older operations are done
  journal.done       operations done out of order (see *Parallel flush*)
  manifest           what the journal was like at the last clean unmount (see *Damage*)
  blocksize          the block size the cache was created with, and the format of the cache
                     (see *Format*)
  cacheid            random id of this cache, created at the first mount
  identity           which place and which backing the cache belongs to (see *Moved cache*)
  hold               why pending changes are not written after a move (see *Held changes*)
  lru.snap           LRU snapshot written at clean unmount (see *LRU snapshot*)
  clean              exists after a clean unmount, until the next mount changes anything;
                     holds the session in identity
  paused             exists when flushing is paused
  rekey/             new files while the cache is rekeyed (see *Rekey*)
  unplaced/          changed files whose names a rekey or a mount could not find
  fsck/<id>/         a repair by cachefs fsck: its plan, what it replaced, lost/
  lock               locked (flock) while the cache is mounted
  journal.damaged-*/ the files of a damaged journal that was mounted with --force
```

Older caches with 256 meta directories (`meta/xx`) are moved automatically to
the new layout with 4096 directories at mount.

### cache/data

Each entry in the frontend exists as a real entry in `cache/data` with the
correct type, size, mode, owner (as root) and times. Entries fetched from
backing are called *placeholders*: regular files are created as sparse files
with the right size, and the contents are fetched block by block as needed.

A placeholder is made in `cache/tmp` – size, owner, mode, xattrs, meta file and
times – and renamed into place with `RENAME_NOREPLACE` only when complete (a
further name of a file with hard links in backing is one `link`). Lookups do
not take the directory lock when the entry already exists, so an entry made in
place could be opened half made: read as empty before its size was set, or
seen as changed in backing (and its cached data dropped) before its meta file
and times were written.

### Hard link index

A file with several names in backing has one cache file. Its names are found one
at a time, over many mounts, and further names are linked to the cache file
through `links/<dev>-<ino>`. Between mounts, backing may have been restored or
made anew, with its inode numbers given to other files. So before a name is
linked, the cache file's snapshot is compared with the `lstat` of the new name:

* Snapshot from this mount: the inode number decides.
* Snapshot of another backing directory (see *Restored backing*): another file.
  Its inode number says nothing here, and two files with the same size and mtime
  are common.
* From an earlier mount: the same size, mtime and ctime is the same file. If
  they differ, the birth time (`statx`, one more call) decides where backing has
  one. Born after the snapshot's ctime: another file. Born before, with a ctime
  that is not older and the same size and mtime (as the snapshot or the cache
  file): the same file, which got a link or another mode.
* Otherwise, if we may have made the difference ourselves (a record about the
  file in the journal, dirty blocks, an upload running, a deferred snapshot), it
  is the same file: two names of one file must not get two cache files, which
  would no longer see each other's changes.
* Otherwise it is another file.

For another file, the index entry is removed, the old cache file forgets it
(`bino`, and the names still to come), and the new name gets a cache file and
index entry of its own.

When a cache file turns out to stand for another backing inode than its index
entry says (at the check after remount, an upload or a snapshot), the entry is
moved to the new inode, and the names to come are counted anew.

The names a cache file has from earlier mounts may have become different files
too (one of them was replaced in backing). The first one that is opened, or
added through the index, decides which backing file the cache file stands for
in this mount. The others are compared with it by one `lstat` each when they are
looked up after that, and all names in a changed directory when it is merged. A
name that is another file gets a new cache file, renamed over the old name.
Files with local changes are left alone.

A file system can have another device number at each mount. When backing is
surely the same directory as at the last mount, its files keep the device number
in the index that they had when the index was begun (`index_dev` in
`identity`), so entries are still found. When that cannot be told, the names
that come are looked up by the new number, and a file whose snapshot is renewed
moves its entry. Other file systems mounted below backing always go by their
number now.

### Open files

cachefs holds one fd per open file (the cache file; the backing file only while
fetching or uploading), and keeps it a while after the last close: until the
checkpointer has written the meta file, and during the prefetch grace. Both
are bounded, so reading many files quickly does not use up the open files:

* at most 512 closed files wait for the checkpointer; beyond that the closer
  writes the meta file itself (each needs an fdatasync, which the checkpointer
  alone cannot keep up with when many clients read at once), and the
  checkpointer is started at once;
* at most 64 closed files get a prefetch grace.

At start, cachefs raises its limit of open files as far as allowed: the hard
limit up to `fs.nr_open` (root, or `CAP_SYS_RESOURCE`), the soft limit to the
hard one. It logs a warning when the limit is below 262,144. 150,000 files open
at once therefore need a hard limit above 150,000 (as root this is automatic;
otherwise e.g. `LimitNOFILE=` in a systemd unit, or `ulimit -Hn`).

A directory is *listed* when all its entries exist in the cache. Then the cache
is authoritative for it, and a missing name means `ENOENT` without asking
backing. An unlisted directory contains only the names that have been looked
up; other names are looked up in backing, and a placeholder is created.
`readdir` lists the directory first. When listing, up to 32 `lstat` calls run
against backing at a time, because that is the slow part over a network; the
placeholders are then created in order. Changes in a directory (create,
unlink, rename, ...) require the directory to be listed, so backing never has
to be asked about a directory with pending changes. `rmdir` and rename over a
directory also require the target directory to be listed, so it can be decided
whether it is empty.

### Meta files

The meta file is keyed on the inode number in `cache/data` and therefore
follows the file through renames and is shared by hard links. Header (256
bytes, little endian, version 3):

| Offset | Field |
|---|---|
| 0 | magic `CFSM` |
| 4 | version |
| 8 | block size |
| 12 | flags: listed directory, st_blocks valid, override, has data, snapshot valid |
| 16 | backing size: blocks in state 00 can be fetched from backing for bytes `[0, backingSize)`; the rest are zeros |
| 24 | last access (LRU after restart) |
| 32 | generation (random id for the cached data) |
| 40 | birth time (btime) of the entry; together with the inode number its identity |
| 52 | checksum of all block words |
| 56 | st_blocks from backing |
| 64, 68, 72, 80 | override: mode incl. type, uid, gid, rdev (when the cache cannot hold them) |
| 76 | CRC32C of the inode number (from the file name) and of the rest of the header |
| 88 | bino: name in `links/` for a hard link in backing |
| 192 | number of names of the backing hard link not yet in the cache |
| 196 | number of block words |
| 200–224 | snapshot of the backing file/directory: mtime, ctime, size, inode |
| 232 | mount id for the snapshot (random id for the mount it was taken in) |
| 240 | backing id for the snapshot (see *Restored backing*); 0: unknown |
| 248 | ctime of the data file when the words were written; 0: unknown |
| 256 | one 32-bit word per block |

The word of block *b* is at 256 + 4 × *b*. Bits 0 and 1 are the state of the
block, the other 30 are its checksum (see *Checksums*):

| Word | State |
|---|---|
| 0 | not cached |
| sum + 1 | cached and clean |
| sum + 2 | changed (dirty), not in backing yet |
| all others | never written: damage |

So no single flipped bit turns a changed block into a clean one.

A file of 1 TiB with 1 MiB blocks has 4 MiB of words. Therefore only the pages
(4 KiB) with changed words are written. A meta file of one page is written with
one call, and if cachefs is killed, all of it is written or nothing. In a larger
one the first page, which has the header, is written last. If cachefs is killed
before that, the checksum of the words does not fit, and the words count as
older than the data (see *Meta files older than the data*).

Version 2 (before 20261258) had 2 bits per block at 256 (`11` was dirty) and no
checksums. Such a meta file is read as one where the sums are not made yet, and
is written in the new form when it changes.

The birth time protects against reuse of inode numbers: a meta file with the
wrong btime is ignored. Files with cached data also have `<ino>.d`, a hard link
to the data file. It lets the flusher and eviction open the file without
knowing its path (and without `open_by_handle_at`, which needs root), and it
keeps the inode number taken as long as data is cached. The extra link is
subtracted from `st_nlink`.

The meta header is cached in memory (also "has no meta file"), so `stat` and
lookups do not read files. At start after a crash (or without a valid LRU
snapshot), `meta/` is scanned: cached blocks are counted, the LRU list is
rebuilt from the last access, and `.d` links to files that have no other names
left are removed together with their meta file. This reads one meta file per
cached file, which takes long with millions of cached files.

### LRU snapshot

After a clean unmount the scan is skipped: the LRU and the block counters are
read from `lru.snap` in one sequential read.

Unmount, after the flusher and the checkpointer have stopped and all meta files
and the journal are fsynced:

1. write `lru.snap.tmp`, fsync it, rename it to `lru.snap`
2. fsync the cache directory, and write `manifest` (see *Damage*)
3. create `tmp/clean` and then `clean` with the session of this mount (from
   `identity`), fsync them and the cache directory

Mount, before anything in the cache is changed (journal replay, eviction,
writes, the `meta/` migration):

1. if the cache was moved, rekey it (see *Rekey*); otherwise, if `clean` exists
   and holds the session in `identity`, read and check `lru.snap`
2. remove `clean`, `lru.snap` and `manifest`, fsync the cache directory (if that fails,
   the mount fails: a `clean` left behind would make the mount after a crash
   trust an old snapshot)
3. write a new `identity` with a new session
4. with a valid snapshot: load it; otherwise run the full scan

So a crash at any point after the mount, or before `clean` was written at
unmount, leads to the full scan. A `lru.snap` without `clean` is stale and
ignored.

Format: a header of 72 bytes (little endian), then the body compressed with
gzip.

| Offset | Field | Note |
|---|---|---|
| 0 | magic `CFSL` | |
| 4 | version | 1 |
| 8 | block size | must match the mount |
| 16 | blocks per extent | must match the mount |
| 24 | cache id | must match `cacheid`, so a snapshot from another cache is refused |
| 32 | number of records | |
| 40 | clean blocks | the counters the scan would have built |
| 48 | dirty blocks | |
| 56 | marker position | number of records in front of the cold-insert marker |
| 64 | CRC32 | of the uncompressed body followed by header bytes 0–63 |
| 68 | reserved | 0 |

The body has one record per extent, from the front of the LRU (most recently
used) to the back, without the marker:

| Field | Encoding |
|---|---|
| inode | zigzag varint, difference to the previous record's inode |
| extent number | uvarint |
| `pf << 1 \| cold` | uvarint: prefetched blocks not read yet, cold flag |

There is no count of the cached blocks per extent: the LRU in memory does not
know it (the block words of files that are not open are only in the meta files,
and reading them at unmount would be the seeks the snapshot saves), and the
LRU does not need it. The block counters are in the header.

The snapshot is refused on a wrong magic, version, block size, extent size or
cache id, a marker beyond the last record, a wrong number of records (too few
in the body, or data after the last), a truncated body, a wrong checksum
(gzip's own CRC also covers the compressed stream, and the CRC in the header
also covers the header), an extent that comes twice, or a cold extent in front
of the marker. Then the full scan runs.

Size: a record is 3–15 bytes before compression, mostly 3–6. Measured with 1
million extents (`BenchmarkLRUSnap`): 0.6 MB when the extents of a file lie
together in the LRU and 4.2 MB in random order, so 5 million extents are 3–21
MB. Writing takes 0.15 s per million extents; reading 0.6–1.1 s, most of it
building the LRU's maps, which the scan does as well (on a 2.3 GHz Xeon). With
100,000 cached files (`TestLRUSnapMountTime`, cold page cache) the mount took
0.12 s with the snapshot and 7.7 s with the scan.

Compared to the scan, the snapshot keeps the order of the extents, the cold
segment and the count of prefetched, unread blocks (`prefetch_wasted_bytes`
and `prefetch_used_bytes` stay right after a restart). The scan only knows one
last-access time per file and puts all extents of a file together, hot.

`.d` links of deleted files are only looked for in the full scan: a file
deleted while mounted has its `.d` link, meta file and LRU entries removed at
once, and nothing changes the cache between a clean unmount and the next
mount, so such links can only be left after a crash. An LRU entry whose meta
file has disappeared anyway is skipped by the evicter (no state for the
inode). The last-access time in the meta file is still written, as the
fallback for the full scan.

### Format

`cacheFormat` in `fs.go` is the format of the whole cache directory. It must be
raised with every change that an older version would misread, or ignore to the
harm of the user's changes. A mount first reads the format, and refuses a newer
one before it changes anything; it notes its own format before the first change
too.

The format is in `blocksize`, because all versions read that file, and versions
before 20261252, which know no format, demand that it holds the number only:

```
1048576 (cache format 4: needs cachefs 20261258 or newer)
```

They refuse with "cache directory uses block size 1048576 (cache format 4: needs
cachefs 20261258 or newer), configured 1048576".

Format 4 has the checksums. A cache of format 3 or older is used as it is: the
journal is written anew at the first mount, and a meta file when it changes.
There is no way back to an older version but to `sync` and start with an empty
cache.

## Reading

1. Find the blocks in the requested range.
2. Blocks in state `00` below `backingSize` are fetched from backing in one
   contiguous call – only the blocks asked for; everything else is prefetched
   in the background (see *Streaming and prefetch*). A block that a prefetch is
   fetching already is waited for (one chunk at most). If the backing file is
   shorter, the rest is filled with zeros.
3. The data is written to the cache file, and the blocks get their checksum and
   state `01`, but only those that are still `00` (a concurrent write wins).
4. Blocks that were cached before this mount are compared with their checksum
   the first time (see *Checksums*). A wrong one is fetched again.
5. Read from the cache file. If blocks of the range read were evicted
   meanwhile, try again (evictions elsewhere in the file do not count).
6. The read is passed to the stream detection, which plans the prefetch.

The backing path is found by taking the file's current path and rolling
pending renames in the journal backwards. So a file in a renamed directory can
be read before the rename has reached backing. The backing file is opened once
per loaded file and reused; after an upload it is closed, so the next fetch
opens it again (some network file systems only revalidate their cache on
`open`). If an open file loses its last name (unlink or rename over it), the
backing file is opened first, so blocks that are not cached can still be read.

The kernel may keep file contents between opens (`FOPEN_KEEP_CACHE`), except
when the check after remount has thrown cached data away. Listings are read in
full at `opendir` and cached by the kernel (`FOPEN_CACHE_DIR`).

### Background listing of the directories above an opened file

Whoever opens `foo/sub/sab/bar` will probably soon look at the other entries
there. So a listing (and check after remount) of `/`, `foo`, `foo/sub` and
`foo/sub/sab` is started in the background, top down, without `open` waiting.
Directories that are already listed and checked in this mount are skipped, and
at most 4 such listings run at a time.

## Streaming and prefetch

A client read waits only for its own blocks. Everything fetched ahead of a
reader is fetched by a pool of background workers, one chunk per backing read,
so a player streaming a film over sshfs gets its data before it asks, and a
copy keeps the link busy.

### Detection

Only the access pattern is used, never names or contents (cachefs may sit below
encfs and see encrypted names). Each loaded file has a table of up to 4 streams
(like ZFS' zfetch). A read that lands near the front of a stream continues it,
also when the kernel sends its readahead out of order (up to 4 MiB behind the
front) or skips pages it had (up to 2 MiB, or the window, beyond). Any other
read starts a new stream, a *candidate*, which replaces the stream used least
recently: a seek, or a second reader of the same file.

A candidate enters *streaming mode* when 4 MiB that it read moved its front
forward (bytes, not reads; gaps do not count, so random reads never make a
stream). The threshold is 1 MiB (at least 2 blocks) when nothing else on the
file competes, after a seek in a file that was streamed, and when the blocks
just before the new position are cached. A candidate does not need to start at
offset 0: a player that resumes a film reads the header, the index at the end,
and then streams from the middle – the third candidate becomes a stream, with
no history needed. A candidate that reads sequentially gets the ordinary
`--read-ahead` (`read_ahead` blocks after its last read, in the background; one
block on a link slower than 512 KiB/s). A stream without reads for 10 s is
idle and gets nothing more; after 60 s it is forgotten.

### Measurements

* **Backing:** the bandwidth is the bytes fetched divided by the time at least
  one fetch ran, over the last 10 s (or the last 4 fetches); the latency is
  the smallest open or small read of the last 30 s. Both are shown in
  `status`.
* **Stream:** the rate is an average over 1 s intervals in which it read (a
  pause does not count). A stream is *bulk* (a copy) when its reads waited for
  backing more than half of the last 10 s, else *paced* (a player).

### Window

A stream in streaming mode gets a window: prefetch is kept up to that many
bytes ahead of its position (cached blocks are skipped and do not count). The
window starts at max(`read_ahead`, 2) blocks and doubles each time the reader
has used half of it, and at once when a read had to wait for backing, up to
the goal:

* paced: rate × (`lead` + chunk time) + chunk × reads in flight – a lead in
  time (65 s), not in bytes;
* bulk: enough to keep the backing busy, max(2 × bandwidth × latency, 4
  chunks), at most 32 MiB, so a copy of 50 GB does not fill the cache with
  prefetch;
* until the rate is known (3 s): the cap.

The cap is `max_ahead`, and (1 − `cold_insert`) × capacity / 2 / active
streams (see *Eviction*); it is halved for a stream whose prefetch was evicted
unread. Prefetch follows the position: when the reader pauses, so does the
prefetch. The window is refilled when it is down to 3/4, so backing sees
chunks, not single blocks, and a read never goes beyond the window.

### Scheduling

* One queue for all streams, earliest deadline first: the time the reader
  gets to the next chunk at its rate. Streams share the backing by need and
  slow down alike when it is too slow.
* A chunk is clamp(bandwidth × 2 s, block, 1 MiB); reads in flight per stream
  and in all are 1 + ceil(bandwidth × latency / chunk − 1/4), 1 to 4, at most
  `jobs`. On a slow link (500 KB/s or less, 300 ms) that is one read of one block at
  a time: more reads do not add bandwidth there, but would delay the next
  client read, and a seek waits for at most one block (hence the advice of a
  small `--block-size` on such mounts).
* Client reads go first: they never wait for a worker, and while one fetches,
  workers hold back chunks whose deadline is more than 2 chunk times away.
* Workers are started as needed, up to `jobs`, and exit after 5 s without
  work. While the cache is over its capacity, or its disk has little space,
  prefetch waits for the evicter.
* `rate` caps all prefetch (not client reads): each prefetch read reserves its
  transfer time at the cap before it starts, and the window and chunks are
  planned with the cap as the bandwidth.
* A stream in streaming mode gives `FADV_SEQUENTIAL` on the backing fd once,
  so NFS or sshfs below reads further ahead. A prefetch read that fails pauses
  the stream's prefetch for 5 s; the client's own reads report the error.

A seek (a new candidate) drops what was planned for the other streams of the
file; reads in flight finish. After the last close, what is planned or running
goes on for `close_grace` (default max(5 s, 20 × latency)), because players
and file servers close and reopen. The stream table and the open backing fd
(at most 16) are kept for 30 s, so a reopen continues where it was without a
new open over a link where that can take a second.

### Settings and messages

`/.cachefs/prefetch` shows the settings as `key=value` lines and takes one or
more such lines to change them while mounted. An unknown key or a bad value
gives `EINVAL`, and nothing is changed. The flags give the start values; the
values are not kept across mounts.

| Key | Flag | Default | Meaning |
|---|---|---|---|
| `enabled` | | `1` | prefetch at all (also the read-ahead) |
| `stream` | `--stream` | `1` | stream detection and windows; `0` leaves only the read-ahead |
| `read_ahead` | `--read-ahead` | `2` | blocks after a sequential read; smallest window |
| `lead` | `--stream-lead` | `65s` | lead in time of a paced stream |
| `max_ahead` | `--stream-max-ahead` | `256M` | largest window of one stream |
| `jobs` | `--prefetch-jobs` | `4` | prefetch reads at a time, all streams |
| `cold_insert` | `--prefetch-cold-insert` | `0.9` | where prefetched data enters the LRU |
| `rate` | `--prefetch-rate` | `0` | cap of all prefetch in bytes/s; 0 = none |
| `close_grace` | `--prefetch-close-grace` | `auto` | prefetch after the last close; `auto` (0) = max(5 s, 20 × latency) |

`status` shows `demand_fetch_bytes` and `prefetch_bytes` (what was fetched for
clients and ahead of them), `prefetch_used_bytes` and `prefetch_wasted_bytes`
(prefetched data later read, and evicted unread), `demand_stalls` and
`demand_stall_s` (client reads that waited for backing),
`backing_read_mbps`, `backing_read_latency_ms`, `streams_active`, and a line
per stream in streaming mode (`mode` is `paced`, `bulk`, or `warming` while
the rate is not known yet):

```
stream               pos=1229M rate=7.1MB/s  lead=28s window=210M  ahead=198M  inflight=2 stalls=0 mode=paced "film.mkv"
stream               pos=237M  rate=202KB/s  lead=5s  window=15.2M ahead=2512K inflight=0 stalls=1 mode=paced "video/foo.mp4"
```

The log says when a stream enters streaming mode and when it goes idle (path,
position, window, rate), when its prefetch was evicted unread, and warns when
the streams have read faster than backing delivers for more than 10 s
(`backing too slow: the streams read 9000KB/s, backing gives 6000KB/s`). At
most one line per file per minute.

## Writing and write-behind

Writes always go to the cache file. Blocks that are only partly overwritten are
fetched first, and compared with their checksum if that was not done yet.
Affected blocks are marked `10` without a checksum, and get a new version number.
If the file does not already have a pending `data` record, one is
written to the journal with the file's current path, inode and generation. That
is done before the data is changed: if cachefs is killed, there is no changed
data that the journal does not know of, and if the journal cannot be written
(disk full), the write fails and changes nothing. The
path is found via `/proc/self/fd` for the cache file. If the name it was opened
by is gone, but it has other names (hard links in backing), one is taken from the
FUSE tree, or searched for in `data/`. A name in a directory that was never listed
is not known: then nothing is uploaded, and the log says so. Writes to an `O_APPEND` handle go to the cache's size, not the kernel's
offset, as the kernel's idea of the size may be stale if the file was changed
in backing before `open`.

The space for blocks that are not cached is allocated before data is written to
them, both for a write and for a fetch. So a full disk does not stop the write
halfway, and if cachefs is killed there, the space counts as a hole. If data
still cannot be written, or only a part of it (a short write), what is in blocks
that were not cached is removed again. Such a block never counts as cached or
changed with only a part of its data: the rest would be uploaded as zeros. The
client gets the number of bytes that are kept, or the error. Cached blocks stay
as they are.

`truncate` lowers `backingSize` if the file becomes shorter than it, and the
meta file is written and fsynced right away, so a crash can never make the
cache fetch stale data beyond the new size. A partial last block becomes dirty
(its zero tail does not exist in backing yet).

Namespace operations (mkdir, create/mknod, symlink, link, unlink, rmdir, rename,
chmod, chown, utimes, setxattr, removexattr) are done in `cache/data` and
written to the journal under the same lock, so the journal's order is the
cache's order. The space for the record is allocated before the cache is changed.
If there is none (disk full), the operation fails and changes nothing. It is
allocated 128 KiB at a time beyond the end of the journal, which keeps its size:
so files can still be removed on a full disk. If writing the line fails all the
same, the record is kept in memory and flushed, the line is written before the
next one, and until then `fsync` and `sync` are errors.

### Checksums of the journal

The last field of each line is `"ck":"<16 hex digits>"`. The first 8 digits are
the checksum of the line before (0 in the first line). The others are the CRC32C
of these 4 bytes (little endian) and of the line without `ck`. So a changed line
(its own checksum is wrong) is told from lines that are lost or in another order
(the link is wrong). The chain starts anew when the journal is rewritten or
emptied. A journal without `ck` is of an older version, and gets it at mount. One
where only some lines have it is damaged.

`journal.pos` holds `<number> <CRC32C>`, and `journal.done` a line
`<number>:<CRC32C>` for each record. A wrong checksum in `journal.pos` is damage.
A wrong line in `journal.done` is ignored: that record is applied again, unless a
related younger one is done, as then it was done too.

### Journal compaction

A rename (B → C) is merged with the record that put the object at B, when no
record in between touches A, B or C (or anything above or below them), so
nobody can have seen the difference, and when no existing entry was replaced
along the way (B was a new name at `A → B`, C a new name after `create B`, or,
at `B → C`, C is known to be another file than the one moved: `rename(2)`
between two names of one file does nothing):

* `create B` + `B → C` becomes `create C`
* `A → B` + `B → C` becomes `A → C` (not when C is A's directory or below A)
* `C → B` + `B → C` cancel each other (the first becomes a `noop`, the second
  is not written)

A utimes is merged into the previous utimes of the same object (same path and
inode), when no record in between touches the object (its path, anything above
or below it, its inode under another name): the earlier record keeps its place
and gets the new times (a time the new one leaves alone stays). Above a
directory, anything made or removed in it stops the merge, as it changes the
directory's mtime. A stamp file touched once per cycle costs one utimes
however many cycles wait. Only 1000 records back are searched (a utimes of a
file not in the queue, as by `rsync -t`, would otherwise search the whole
window).

A file or directory that is created and removed again before it is flushed is
never flushed: the create, the removal and everything in between that is only
about the object go. A temp file that is written, renamed and deleted thousands
of records later, while backing is far behind, never reaches backing; the only
trace is that its directory in backing does not get a new mtime. A rename onto
an existing name removes what was there just like an unlink, so the same goes
for the object it replaced: "write tmp; mv cur cur.old; mv tmp cur" over and
over while backing is far behind sends only the last two versions. The rename
itself stays.

From the `unlink`, `rmdir` or replacing rename, the object is followed back by
its path, which is exact as the journal's order is the cache's order. Create,
unlink and rmdir records carry the cache inode, a rename the inode of what it
moved and of what it replaced (`ri`); where known they must agree. Going back,
a record that touches the object's path at that point

* changes the object (data, chmod, chown, utimes, xattrs): dropped
* moved it there (`X → P`, onto a new name): dropped, the object was at X
* moved it there over another object (`X → P` replaced something, as
  `mv cur cur.old` does each time): becomes `unlink P` (`rmdir P` for a
  directory), which is what it did to the object that was there, at the same
  place in the queue; it is dropped instead when the record touching P before
  it is a removal of P (P is free then, as after the first such `unlink`)
* moved a directory above it: kept, the object was below the old name
* changes a directory above it (chmod, utimes, ...): kept
* created it (`mknod`/`symlink`, `mkdir` for `rmdir`, any of them for a
  replacing rename): dropped, done
* linked it there (`link P → X`) with no change via P in between: the link,
  the renames of that name and the removal go; the file stays under X. A
  rename over another name on the way must know (`ri`) that it replaced
  another file, as `rename(2)` between two names of one file does nothing.

Anything else keeps everything: a hard link to the object (the removal only
removes one name), a swap (`RENAME_EXCHANGE`), pending records inside a
removed directory, a record about the same inode under another name, a
replacing rename that moves the replaced object itself (two names of one
file), and above all a record that is running or done (applied, not yet
popped): once the create is on its way to backing, the removal must follow it.
For the replaced object the rename stays and either moves onto a name that is
free in backing at that point or replaces what was there before the object;
backing ends up as without compaction.

All of a compaction is written in one line: the record that stays (the
replacing rename, or a rewritten one) or a `noop` carries the seqs it cancels
(`c`) and the records it rewrites (`x`). A torn line is ignored when the journal
is loaded, so a crash keeps either all of it or none, never a part that could
leave a rename of a missing file or an object in the way of a later
`RENAME_NOREPLACE`. The loader applies `c` and `x` whatever the line's own seq,
as they may name records younger than what is applied.

This happens when appending (at most 20000 records back are searched) and again
when the journal is loaded. A changed record is written as a new line with the
same sequence number; on load the last one wins. On load the journal is
rewritten with only the pending records. `status` shows the number of saved
records (`compacted_ops`).

### Parallel flush

The flusher hands records to up to `--flush-jobs` (default 8) workers. It picks
the oldest record among the first `jobs × 64` pending ones that

* is ready: older than `--flush-delay` and not paused, or covered by a
  `sync`/`flush` (the first record that is not ready stops the search),
* is not waiting for a retry after an error,
* does not touch a path that is the same as, above or below a path in an older
  record that is not done yet,
* is not about the same inode as an older record that is not done (two uploads
  of one file must not overlap, not even under different hard link names),
* for namespace records: does not touch a path that a reader is using right
  now (see below).

So related records run in journal order, independent ones concurrently. Over a
high-latency network that is what makes flushing fast. The journal is still
popped in order: a record is removed from the head when all older ones are
done, and `journal.pos` is updated. A record done out of order is noted in
`journal.done`, so it is not run again after a restart, and the path
translation skips it (it is already in backing). When everything is done,
`journal` and `journal.done` are emptied.

Until one of these files has it that a record is done, the records after it about
the same names or file wait. Else a crash could make the record run again on what
they made: `log` → `log.1` would move the new `log` over `log.1`. `journal.pos`
is replaced by a new file. If the disk has no space or inode for that, it is
written in place (one write of about 20 bytes). If that fails too, it is tried
again, and `sync` is an error after 5 s. `sync` ends with an fsync of
`journal.pos`: a power failure after it makes nothing run again.

A record that fails in backing (e.g. the network is gone) is retried after a
backoff (shared by the workers: doubles from 1 s up to just over a minute,
reset on success). The error is logged and shown in `status`. Records tolerate
being replayed after a crash (EEXIST/ENOENT mean "already done").

### Lock between readers and the flusher

Readers of backing – opening the backing file to fetch blocks, listing and
lookups in directories, the check after remount – translate the path and
register the backing path as in use while they work. The flusher does not start
a namespace record on a related path while a reader holds it, and a reader
waits while the flusher runs a namespace record on a related path. Unrelated
paths run in parallel, and uploads do not block readers. When a record is
done, it is marked and its paths are released under the same lock, so the
translation never lags behind backing.

### Upload

A `data` record uploads the file's dirty blocks to the path the file has at that
point in the journal:

1. If the file has been deleted or replaced since (or it lost its last name
   while open, so an unlink follows in the journal), the record is skipped
   (`skipped_uploads`). If the backing file is missing, that is logged and
   skipped. If the cached data cannot be found by the record's inode and
   generation, the file need not be gone: see *Held uploads*.
2. The backing file is opened, and its inode is compared with the snapshot. If
   it is a different file than the one the cache was fetched from, that is
   logged (`backing_ino_changes`).
3. If the file is larger than `backingSize` (the lowest size since the last
   upload), the backing file is first truncated to `backingSize`: bytes beyond
   it were cut away locally at some point and must not remain. A size that the
   file got while an upload ran counts for the next one. The backing
   file's own size is not asked for – network file systems can answer stale.
4. Each dirty block is read and compared with its checksum before anything of it
   is written; one that has none yet gets it. If it is wrong, the upload stops
   and all changes are held (see *Checksums*).
   Dirty blocks are written in increasing order in pieces of 64 KiB (so
   `status` shows progress, and shutdown is noticed), and *then* the size is
   set. Extending the file first would turn an append into an overwrite, which
   encrypting file systems with a per-block MAC (encfs) serve with
   read-modify-write per block – very slow over a network.
5. During `sync` the backing file is fsynced. The times are set from the cache
   file, and a new snapshot is taken.

Blocks written again during an upload stay dirty (version counter per block),
and the file gets a new `data` record.

#### Held uploads

A record finds its data through `<ino>.d` and the generation. That fails for a
deleted file, but also when `<ino>.d` was lost or cannot be opened. To
tell them apart, the record's path is followed forward through the later
records (renames, links, removals, creates) to the names the file has now:

* No name is left, or none exists in `cache/data`: the file is gone, and the
  record is skipped.
* The name is there, but is another inode with a valid meta file of its own,
  and the meta file of the inode looked for is gone: another file, put there
  by a change whose record was lost in a crash. Logged and skipped.
* Otherwise the change is still in the cache: the record is *held*. It stays in
  the journal, over remounts too, is tried again after 1 s, doubling to 1
  minute (its own backoff, so other failures do not wait longer), and is logged
  and shown in `flush_error` each time. Related records wait behind it,
  independent ones go on, and `sync` does not finish. Deleting the file
  releases it.

`flush_error` shows the last error until the record it was about is done; other
records that succeed do not clear it.

### Backings without `renameat2` flags

Many file systems (NFS, sshfs and other FUSE file systems) reject `renameat2`
flags with EINVAL. The cache has already checked the conditions, so
`RENAME_NOREPLACE` becomes an ordinary rename, and `RENAME_EXCHANGE` is done as
three renames via a temporary name. That the flags do not work is remembered,
so it does not cost a call every time.

### Fewer calls against backing

Each call is a round trip over a network, so the flusher saves where it can:

* `chown` of new entries is skipped when they already belong to us.
* `chmod` after `mkdir` is only done when umask has removed bits (or the
  directory already existed).
* Snapshots of the object and its directories after the flusher's own changes
  are deferred and collected per inode, so a busy directory is only `lstat`ed
  once per round. They are taken when the journal is empty, at least every 30
  seconds, after `sync` and when the flusher stops. Deferred paths follow
  renames. If the path no longer exists, the snapshot is forgotten (a hard link
  can live on under another name), so the next check only compares size and
  mtime.

## Durability

* `fsync` on a file: data and meta file are fsynced, and the journal is
  fsynced. The data is then safe locally – not in backing. `fsync` on a
  directory fsyncs the journal.
* If the cache disk does not take the data (`EIO`, a thin volume that is full), the
  kernel says so once, and calls it written from then on. The checkpoint may be the
  one that is told. So the error stays with the file, and each `fsync` of it is an
  error until backing has all its changes. If the journal is hit, the next `fsync`
  writes it to a new file first.
* Checkpoint every 2 seconds: meta files are written after the corresponding
  data has been `fdatasync`ed, and the journal is fsynced. So a meta file never
  claims a block is cached if its data could be lost.
* Eviction and the check after remount write and fsync the meta file (bits
  `00`) *before* punching a hole.
* `/.cachefs/sync` writes everything to backing, fsyncs the uploaded files and
  calls `syncfs` on backing.
* The meta file is also written when a file gets its first cached data (the
  journal names its generation), and after an upload, before the record leaves
  the journal.
* Checksums are made at the checkpoint, for the blocks that nobody has written to
  since the one before: a block that is written in many small pieces is read
  once, not each time. `fsync` and unmount make all that are missing. A file with
  missing sums stays loaded until they are made.

### Checksums

The checksum of a block is a CRC32C (the CPU does more than 10 GB/s) of the data,
and then the generation of the file, the block number and the length of the block
(64 bits each, little endian). So data that ended up in another block or another
file does not fit either. Bits 0 and 1 are replaced by the state. If the other 30
are 0, bit 2 is set, because 0 means *not made yet*. That is never an error: it is
so for blocks written since the last checkpoint, after a crash, and in caches of
older versions.

A block is compared with its checksum (`sum.go`)

* the first time it is read since the file was loaded, or before a write
  replaces only a part of it. Blocks that were fetched or written since then
  are not compared. If a file is read sequentially, up to 4 MiB ahead are
  compared in the background, so the reader does not wait.
* each time it is uploaded.

If it does not fit:

* **A clean block** is dropped and fetched again. The log says so, and the client
  gets the right data.
* **A changed block** exists nowhere else. Reading it gives EIO, nothing of it is
  written to backing, its record stays in the journal, and all pending changes
  are held (see *Held changes*). `resume` accepts the data as it is: the block
  gets a new checksum, can be read, and is written to backing. If the whole block
  is written anew before that, it is right again, but the changes stay held
  until `resume`.

`checksum_errors` in `status` is the number of wrong blocks found in this mount.
The log has up to 100 of them.

The last block of a file is shorter than the others. When the file grows or
shrinks, the checksum of that block is made anew, after the old one was compared.

### Meta files older than the data

If cachefs is killed between two checkpoints, the data and the journal have a
change that the meta file does not know of. So after an unmount that was not
clean, each file with a pending data record is looked at (`recoverChanged` in
`damage.go`). The meta file is older than the data if it was not written after the
last change of the data file (mtime against ctime), if the data file has another
ctime than the one in the header (after a power failure, or if the clock was
set), or if the words do not fit the checksum in the header (killed while a large
meta file was written). Then all data in the file counts as changed, and is
uploaded. A block that is in backing but has a hole here was being written when
cachefs was killed; it does not count. If the file system does not tell where
holes are, blocks of zeros do not count either.

If the name in the record was removed meanwhile, but the file has another one (a
hard link in backing), it is still looked at.

The checksums of such a file are forgotten, also if the meta file seems to be
new enough. They are made again when the blocks are written or uploaded. Files
without a pending data record keep theirs, because the record is written before
the data. Data in blocks that are not cached (cachefs was killed while it fetched
or evicted them) is removed.

When blocks of a file with a pending data record are evicted, the data gets newer
than the meta file without a change. If cachefs was killed then, the data that it
had not removed yet would count as changed: old data, or data that did not fit its
checksum. So the meta file has a mark meanwhile (`dataCtime` is -1): its words know
all changes, and the data in other blocks is to be removed. The mark is written
durably before the first hole is made, and removed durably before anybody can write
to the file. Older versions see a wrong `dataCtime`, and count all as changed as they
always did.

### Damage

Bits can flip, and blocks can get lost or end up in another place. The checksums
of the data find that when a block is used. These checks at mount keep other
damage from reaching backing (`damage.go`, `seal.go`):

* **The journal.** Each line must be what cachefs writes, byte for byte: known
  fields and operations, paths inside the file system, rising numbers, the right
  checksums (see *Checksums of the journal*). And `journal.pos` must not be beyond
  the last line. Otherwise the mount is refused with *run fsck, or use --force*
  (see *fsck*), and nothing is changed. Half a line, or zeros, at the end is what a crash
  leaves, and is ignored.
* **`manifest`** is written at a clean unmount, just before `clean`: the size and
  CRC32C of `journal`, `journal.pos` and `journal.done`, whether `paused` existed,
  and the session. Only it can tell that the last lines or a whole file are gone.
  If the journal, `journal.pos` or the size of `journal.done` is another, the
  journal is damaged. If only `paused` is gone, writing is paused again, and the
  log says so. It is removed at mount, and it is only believed if both clean
  markers have its session and the cache was not moved (see *Moved cache*).
* **`--force`** saves the journal files in `journal.damaged-<time>/`, uses the
  lines that are sound, and holds the changes (see *Held changes*) until the user
  touches `resume`.
* **Meta files.** One with a wrong checksum in the header is not used. For a file
  without changes that means that it is fetched again. If only the words are
  wrong, those with a checksum are still used, as that tells if they are right.
* **Files and names with pending changes**, after a clean unmount: the names must
  be as the journal says, and the meta file and the `.d` link must fit. What is
  lost is made again from the other parts, with all cached data in the file
  counted as changed, and the changes are held. The same goes for a changed file
  where a block word was changed, as the words no longer tell which blocks are
  changed. The checksums that are left are kept.
* **Files without changes**: if the sizes of the data file, in the meta file and
  in its snapshot differ, the file is fetched again (`compare`). Not with
  `--offline`.
* **`lock`**: a second cachefs on the same cache is refused.

After a crash, a meta file that does not fit the data is no damage, and is
repaired without a hold.

### fsck

`cachefs fsck CACHE` checks a cache that is not mounted (`fsck.go`,
`fsckjournal.go` and `fsckfiles.go` in `internal/cfs`, and `cmd/cachefs/fsck.go`).
Without `--repair` (see *Repair*) it only reads: it opens nothing for writing, makes
no file, and asks for no new atime (`O_NOATIME`, for the owner and root). It does
not know or need BACKING. It takes the lock if `lock` is there. As versions before 20261255
took no lock, it also looks in `/proc/*/fd` for a process that has the journal
open. A cache of a newer format is refused.

`NewFsck` opens the cache and `Run` checks it. Each finding is a `Finding`: the
code, the class, the inode, the name, the blocks, the line and number of the
record, and a text. The phases are:

1. The small files: `identity`, `clean`, `manifest`, `rekey/`, `hold`, `paused`.
2. The journal, with the reader the mount uses (`scanLines`).
3. The names in `data/`, noted as 32 bytes per inode, with no names.
4. Each name that the journal leaves behind must be there, with the right inode.
   The names are found by replaying the journal in a tree of its own (`nsTree`).
5. The files, directory by directory of `meta/`: header, words, holes, the `.d`
   link, and with `--read-data` the data.
6. `lru.snap`.
7. A second walk through `data/` finds the names of the inodes that something was
   found about.

**How strict.** After a clean unmount all must fit. After a crash much does not,
and the next mount puts it right: that is `INFO`. In a cache that was moved the
inode numbers mean nothing until the next mount, so only what does not need them
is checked. The files are not checked (`U-UNCHECKED`) if a rekey was stopped
halfway or the meta files are in the old layout.

**Untrusted sizes.** What is read can have any size and content. Small files are
read up to 1 MiB, a line of the journal up to 64 MiB, the words of a meta file only
as far as the data file has blocks, and the hole of a journal that was extended is
not read. At most 1,048,576 findings wait for a name, and one has at most 1000 runs
of blocks. Symlinks are not followed.

| Code | Class | Crash | What is wrong |
|---|---|---|---|
| M-DECODE | C/D | yes | the meta file cannot be used (too short, bad magic, version or block size); a crash can leave only an empty one |
| M-SUM | C/D | yes | the checksum of the header (never by a crash) or of the words is wrong |
| M-LEN | C/D | yes | the number of words does not fit the size of the file |
| M-BTIME | C/D | | the meta file is that of another file; INFO if that one is gone |
| M-TYPE | CLEAN | | a meta file with blocks or a listing for something that has none |
| M-NAME | CLEAN | | a name in `meta/` that is no inode number, or is in the wrong directory; INFO for temporary files |
| M-ORPHAN | INFO | | the file is gone |
| M-STALE | INFO | yes | the meta file is older than the changed data (see *Meta files older than the data*) |
| M-OLD | INFO | | how many meta files have version 2 |
| B-RESV | C/D | | an impossible word |
| B-BEYOND | C/D | yes | a word for a block after the end of the file |
| B-HOLE | C/D | yes | a cached block is a hole, and its checksum is not that of zeros |
| B-DATA00 | C/D | yes | data in a block that is not cached |
| B-COUNT | CLEAN | | the numbers of blocks in `lru.snap` are not those of the meta files; DIRTY if changed blocks are missing |
| B-NOSUM | INFO | | how many files have blocks without a checksum |
| S-SIZE | CLEAN | yes | the data file and its meta file differ in size; INFO if only the snapshot of backing differs |
| S-BSIZE | C/D | yes | more is said to be in backing than can be |
| S-NOSNAP | INFO | | cached data without a snapshot of backing |
| D-MISSING | C/D | | cached blocks, but no `.d`; INFO for a `.d` without cached blocks |
| D-INO | C/D | | `.d` is another file, or no file |
| D-ORPHAN | C/D | yes | cached data without a name in `data/` |
| E-NOMETA | C/D | | a file in `data/` without a meta file; INFO if it is empty |
| E-NLINK | CLEAN | yes | the number of links does not fit the names |
| L-BINO | CLEAN | yes | the name in `links/` is bad, lost, or another file |
| R-NOREC | DIRTY | | changed blocks, but no `data` record: they are never uploaded |
| R-GEN | DIRTY | yes | the `data` record is of another generation of the data |
| J-PARSE, J-SUM, J-CHAIN, J-PATH, J-SEQ | DIRTY | | a line that is no record, has a wrong checksum, does not follow the one before, has a bad path, or a number that does not rise |
| J-TAIL | DIRTY | yes | half a line at the end; INFO if `manifest` tells that nothing is lost |
| J-POS | DIRTY | | `journal.pos` is damaged, or beyond the last record |
| J-DONE | CLEAN | yes | damaged or unknown lines in `journal.done` |
| J-REPLAY | DIRTY | yes | the names are not as the journal says |
| J-MANIFEST | DIRTY | | the journal is not as at the last unmount; CLEAN if `manifest` itself is damaged or lost |
| C-DATA, C-READ | C/D | yes | the data does not fit its checksum, or cannot be read (never by a crash); only with `--read-data` |
| U-LRU | CLEAN | | `lru.snap` is damaged or lost; INFO if it has data that is not cached |
| U-SIZE, U-IDENT, U-CLEAN | CLEAN | | `blocksize`, `identity` or a clean marker is damaged; INFO if the last unmount was not clean |
| U-MOVED | INFO | | the cache was moved or copied |
| U-REKEY | DIRTY | | the commit of a rekey is damaged; INFO if the rekey just was not finished |
| U-HOLD, U-PAUSED | C/D | | `hold` is damaged, `paused` is lost; INFO if the changes are held or paused |
| U-KEPT, U-EXTRA | INFO | | files kept after damage, or unknown files |
| U-REPAIR | DIRTY | | a repair or an undo was interrupted; INFO for what is left of one that is done |
| U-LOCK | INFO | | it is not sure that the cache is not mounted; FATAL if it was mounted meanwhile |
| U-READ | FATAL | | a file or directory cannot be read |
| U-UNCHECKED | INFO | | the files were not checked, and why |

C/D is DIRTY if the file has changes that are not in backing, otherwise CLEAN.
With *yes* a crash can leave it, and it is INFO if the last unmount was not clean.

**What it cannot see:** damage in blocks without a checksum, and in meta files of
version 2 where all is possible; names that were swapped, and attributes, in files
without pending changes (only backing can tell); a `hold` that was removed; a
cache that was put back to an older state as a whole; and whether the data in
backing is right.

### Repair

`cachefs fsck --repair` (`fsckrepair.go` makes the plan, `fsckplan.go` carries it out)
checks the cache, plans all of the repair, does it, and checks again. A cache where
only `INFO` was found is not touched: the next mount does what is needed.

**The rules:**

1. Clean data in doubt is thrown away.
2. What may be the only copy of a change stays, or goes to `lost/`.
3. The journal is right about names, as far as its lines are good. A path in it is
   only corrected in a journal without checksums, if inode and generation are those
   of a file with one name that no other record is about.
4. Names that may be missing are looked up in backing again: the directory is not
   *listed* any more. If lines of the journal are lost, that goes for all
   directories, and new files and directories get records again (a birth without a
   snapshot tells that they are new).
5. If a change was in danger, all pending changes are held (`hold`, final) until the
   user touches `resume`.

A changed block that does not fit its checksum is copied to `lost/`. If backing has
the block, it is fetched from there again, without the change. If not, the data
stays as it is, since that is better than zeros. If it is not known which blocks of a
changed file were changed, all of its cached data counts as changed, as after a
crash.

**The plan.** Everything is in `CACHE/fsck/<id>/` before the cache changes: `new/` has
the new files, `old/` hard links to the ones that are replaced and copies of blocks
that are removed, and `plan` the steps, sealed like the journal. The plan is tried in
memory first. It is written last and after a `syncfs`, so without it nothing was
changed. The steps are done in this order: `hold`; `clean`, `manifest` and `lru.snap`
go away; the small files; the journal; links and names; holes; meta files;
directories that are to be listed again. Then `done` is written.

Each step can be done twice, and so can taking it back. After a kill all steps are
simply done again from the first one, by the next `--repair`. Until then a mount
refuses the cache, also with `--force`, and a check says `U-REPAIR`. If the cache was
mounted all the same (by a version that does not know `fsck/`), or was moved, the
plan is given up, and the cache is checked as it is.

**Undo** (`--undo ID`) takes the steps back, the last one first. It only does so if
`identity` still has the session of the plan, the cache was not moved, and all is
as the repair left it. mtimes are restored too, ctimes cannot be.

**Not repaired:** a moved cache, an unfinished rekey, a cache in the old layout of
`meta/`, one that cannot be read, and too little room. Then nothing is changed.

### Shutdown

`fusermount -u`, Ctrl-C or SIGTERM stops the background work: an upload in
progress is interrupted between two 64 KiB pieces and stays in the journal
until the next mount. A second Ctrl-C exits immediately. If the flusher hangs
in a system call against backing (network or disk gone), it waits at most 15
seconds; the operation is redone at the next mount. Background listings of
the directories above an opened file are waited for too (within the same 15
seconds), as their merge with backing may remove cached files. Finally all
meta files and the journal are written and fsynced, and the LRU snapshot,
`manifest` and `clean` are written (see *LRU snapshot* and *Damage*). If the flusher had to be abandoned,
or a meta file or the journal could not be written, `clean` is not written.

If Ctrl-C or SIGTERM cannot unmount because the mount is busy, cachefs runs
`scripts/list-open-files` (a Perl program, built into the binary) on the mount
point and logs its output: one line per thing that keeps the file system busy,
with its use, pid (0 for the kernel), path relative to the root of the file
system and whether it is deleted:

    # Use   PID     file path       (deleted)
    mount   0       sub/dir/mnt
    swap    0       sub/myswap
    loop    0       sub/disk.img
    write   1234    my/tmp.12       (deleted)
    read    1234    my/tmp.12       (deleted)

The uses are `mount` (a mount inside), `swap`, `loop`, `nfs` (exported),
`socket` (a bound Unix socket and who has it open), `cwd`, `root` (chroot),
`exe`, `mmap`, `read`, `write` and `rw`. It reads only `/proc`, `/sys` and the
NFS export table, never the files: open files are matched by the mount id in
`/proc/PID/fdinfo`, maps by the device. It covers every mount of the file
system (bind mounts too).

Without root only the processes of the user can be read; their number is
logged with the command that lists them all. That runs the control file
`list-open-files` (the same program; without arguments it looks at the file
system it is on, and read from stdin at the mount point cachefs put in it) as
root: `sudo MOUNT/.cachefs/list-open-files`. Root cannot open files in a mount
without `--allow-other`, so then the user's shell reads the program and root's
perl runs it: `sudo perl < MOUNT/.cachefs/list-open-files`. `make install`
installs it as `list-open-files PATH`, for any file system. It exits 1 if
something keeps the file system busy, else 0.

## Check after remount

While the file system is not mounted, others may have changed backing. The meta
file for each regular file therefore stores a snapshot of the backing file
(mtime, ctime, size, inode) and the id of the mount it was taken in. The
snapshot is taken when the placeholder is created, at the first fetch if there
is none, and after upload. After our own operations (rename, chmod, chown,
utimes, xattrs), which change the backing file's ctime, it is updated too
(deferred, see above).

The first time a file is opened in a mount, one `lstat` is done on the backing
file. If it differs from the snapshot, the clean cached blocks are thrown away:
the meta file is fsynced with bits `00`, a hole is punched, and size, times and
`st_blocks` are taken from backing. The kernel's cache of the file is
invalidated. The log says which fields differ (e.g. `mtime ... -> ..., size 10
-> 12`). Files with local changes that are not written out (pending `data`
record, upload in progress or dirty blocks) are not touched (local changes
win); this is checked both before and after the `lstat`. If the difference is
our own change whose snapshot has not been taken yet, the snapshot is updated
instead. Opening with `O_TRUNC` skips the check, as the old contents are thrown
away anyway. A file without a snapshot (older cache) is compared on size and
mtime with the cached copy.

Directories also get a snapshot when they are listed. It is updated when the
flusher itself creates, deletes or renames something in them. The first
`readdir` of a listed directory in a mount (or the background listing at
`open`) does one `lstat` on the backing directory. If it differs, the directory
is merged with backing. Names that have appeared in backing get placeholders,
unless a pending local change deletes or moves them. Names that have
disappeared from backing are removed from the cache, unless they were created
or moved here locally or contain unwritten changes. Names of files with several
names are compared with backing (see *Hard link index*). The kernel's cached
listing and the removed names are invalidated. `stat` and lookups without
`readdir` are not checked (except further names of a hard link that is in use),
so it only costs one call per directory and file that is actually used.

Some backings renumber inodes at every mount (sshfs without `-o use_ino`, and
encfs on top of it). Inode numbers are therefore only compared within one
mount. Across mounts, size, mtime and ctime decide (ctime cannot be set back).
An unchanged file or directory gets a new snapshot with this mount's inode
number at the check, which the flusher's inode check then uses. (An earlier
version tried to detect the renumbering with a `backing-probe` file, but sshfs
gave it the same number again. The file is now deleted at start.)

sshfs also numbers an inode anew within one mount once the kernel has
forgotten it (many entries, or a renamed directory). The flusher therefore
checks the inode only when it uploads to a file, and a new number counts as
"replaced behind our back" (`backing_ino_changes`) only when the size, mtime
or ctime also differ from the snapshot. A new number with the same size and
times is logged once as renumbering.

Backings with 1-second timestamps (sshfs) cannot see a change made in the same
second as the cache last saw the file or directory, if the size is the same.

`--offline` turns the check off, so the cache is used without asking backing.

### Wrong backing

Mounting a cache on another directory would empty it, and could write pending
changes over files of the same name. On file systems without birth times (sshfs)
nothing in backing tells which directory it is, and nothing is written there to
mark it. So the cache itself is the witness (`here.go`). Before a mount changes
anything in the cache, except to finish a rekey that was cut off, it looks up a
sample of `cache/data` in backing:

* The sample is up to 64 entries, from the first 20,000 found from the root down,
  in random order and spread over the directories. Files with content and symlinks
  come first. Paths go through `ToBacking`; what is only in the cache yet is left
  out. The first 16 are mostly enough, so it costs few round trips.
* At least half must be there, and at least one file or symlink must be unchanged:
  same size and mtime (whole seconds), as in the cache file or as in its snapshot,
  or the same target. Inode numbers, ctime and the path of backing do not count.
* Empty files and directories only count as being there. If there is nothing else,
  that is enough. The same goes for files with pending changes that are neither as
  before nor as now (an upload may have been cut off); then the changes are held
  (*Held changes*) until they are compared.
* If backing has nothing the cache knows of, because it was empty, but there are
  pending changes, it is refused when it now has only unknown names.
* An error other than a missing file refuses the mount.

With `--force` a backing that fails counts as another one (*Restored backing*), so
the pending changes are held.

While mounted, `bpath`, which makes every path in backing, asks for the mount
number and device of backing first (`statx` with `AT_STATX_DONT_SYNC`, so no
server is asked). If they differ from those at the check, the check is made
again. If it fails, `bpath` returns a path that gives `ENAMETOOLONG`: a path below
the wrong directory would give `ENOENT`, which means that a file was deleted. A
failed check is repeated after 5 s at the earliest. An unmount between `bpath` and
the system call is not seen, except that an upload to a missing file looks again.

Not noticed: a copy with the same times, and another directory where at least half
of the names are the same and one file is.

### Near-line

`--nearline` puts cachefs in front of disks that spin down. Backing counts as
*awake* for `--nearline-awake` (default 1 minute) after it was last touched,
else as *asleep*. While asleep, nothing that can wait touches backing:

* the flusher starts no record (as if paused), and deferred snapshots wait,
* the check after remount of files and directories is skipped, and not marked
  as done, so it comes at the first open or `readdir` while awake,
* the background listing of the directories above an opened file and the
  prefetch of streams wait.

What a client needs and the cache does not have – a block that is not cached
(also a partly overwritten block), a lookup in a directory that is not
listed, a listing – touches backing. Just before, backing is marked awake and,
unless paused, every record in the journal is made due at once (as by
`flush`), so all changes are written while the disks spin. While awake,
records follow `--flush-delay` as usual, and each record the flusher finishes
keeps backing awake. `sync` writes at once, as always. Not avoided: the
check at mount (*Wrong backing*) and `statfs` (at most every 30 s), which
normally need no disk access. `status` shows `nearline` (asleep, or how long
it is still awake) and `nearline_wakes`.

## Moved cache

The meta files, the `.d` links, `lru.snap` and the journal name files by their
inode numbers in `cache/data`. In a copy of the cache (rsync, a restored backup)
the files have other numbers. The first thing a mount does is to see if that has
happened (`identity.go`, `findPlace`). Then the cache is rekeyed (see *Rekey*).
A mount never refuses a cache because it was moved.

`CACHE/identity` (JSON) is written anew at every mount: temporary file, fsync,
rename, fsync of the directory. It holds

* `session`: random, new at every mount. `clean` repeats it, so a marker that a
  backup or an incremental copy brought from another session is not believed.
* `self`, `data`, `meta`: inode number and birth time of the file itself and of
  the two directories.
* `backing`, `backing_id`, `index_dev`: see below.

The cache was moved if one of these is true:

* An inode number or birth time does not fit. A restore over the same cache
  directory keeps the directories, but gives `identity` a new inode number.
* The ctime of `identity` is more than 2 seconds later than its mtime. cachefs
  sets the mtime to the time now; a program that writes the file in place (`cp
  -a`, `rsync --inplace`) sets the old one. A `chmod` or `chown` of the file
  counts too.
* The file system has no birth times, and one of the first 100 `.d` links does
  not fit its name.
* There is no usable `identity` (a cache of an older version), and a `.d` link
  has another inode number than its name, or (the first 100) another birth time
  than its meta file. An older version may have used the copy, so that some
  links fit. Therefore all links are looked at, once, at the first mount after
  the upgrade. In a cache without `.d` links, `data/` must have its meta file.
  An empty `clean` is believed here, if nothing has moved.
* There is no usable `identity`, and a file with pending changes has another inode
  number than in the journal, where no meta file with the generation in the
  journal is. In a copy without hard links an older version takes the `.d` files
  for those of deleted files and removes them, so the links tell nothing.

If in doubt the cache is taken for moved: that costs time, while the opposite
mistake could show and upload the wrong data.

rsync skips files with the same size and mtime (in whole seconds). So that
`identity` is not skipped when a backup is restored that was made earlier in the
same mount, the checkpointer gives it a new mtime when meta files or the journal
have been written since the last time (at most one call every 2 seconds, and one
at unmount).

Not detected: a restore over the same directory of a backup made less than 2
seconds before the last change (or, when written in place, less than 2 seconds
before the restore), and a restore of only parts of the cache, without
`identity`.

### Rekey

A moved cache gets new meta files, a new `links/` and a new journal with the
inode numbers that the files have now (`rekey.go`). This takes time once: about
10 s for 100,000 small files with cached data on a local disk with cold caches,
and 8 s more to remove the old files. It logs that it works every 10 seconds, and
what it did in the end; `moved` in `status` tells why it was done, until the
next mount.

**Steps.** Everything new is made in `rekey/`, beside the old files. The data
files are not copied or written: the new `.d` and `links/` entries are further
hard links.

1. build `rekey/meta`, `rekey/links` and `rekey/journal`; `syncfs`
2. write `rekey/commit` (JSON), with the inode numbers and birth times of itself
   and of `data/`, and what is left to do in `data/`; fsync
3. hold the changes if there are pending operations (see *Held changes*)
4. `meta` to `rekey/meta.old`, `rekey/meta` to `meta`; the same with `links`;
   `rekey/journal` to `journal`. The records keep their numbers, so
   `journal.pos` and `journal.done` stay right
5. in `data/`: link files again that lost their hard links in the copy, repeat
   pending changes of xattrs (many copies are made without them), remove
   entries that have no meta file, punch holes where nothing is cached (a copy
   without `--sparse` has zeros there)
6. remove both clean markers and `lru.snap`, write the new `identity`, remove
   `rekey/commit` and then the rest of `rekey/`

Without a commit, the next mount removes `rekey/` and starts over: nothing old
was changed. With one, it does steps 3–6 again; all of them can be repeated. If
the cache was copied in the middle, the commit is not from the place where it
is now: then step 4 is finished, and a full rekey follows. A mount by an older version in the middle of a rekey is not
handled.

**Which file is it?** The random generation in a meta file, its `.d` link and
the data record in the journal belong together, whatever the inode numbers are.
Other records are about names. The journal is replayed on a tree of names, which
gives the names that each object has now, and `lstat` its inode number. An
object that is gone gets a random number with the high bit set, the same in all
its records, as compaction and the order of the flusher go by that. (Its old
number may be that of another file now.) If only names of it are gone, and no
record is about the others, its old meta file tells which file it is. If one
file has several meta files, an
older version has used the copy without noticing: the latest birth time is that
of the newest one, and what only the older ones know (dirty blocks above all) is
added to it.

**What is kept.** Files with cached data, and files with pending changes. All
other entries in `data/` are placeholders and are removed. No directory is
listed any more: meta files of directories have no `.d` link, so it is not known
which was which, and backing may have changed. So the entries come back from
backing when they are looked up or listed, with the attributes, hard links and
names that backing has now, and names that are gone from backing disappear.

In a directory that is not listed, names that pending records have made,
removed or moved are left to the cache, both in lookups and in listings
(`Journal.ChangedNames`): otherwise a deleted name would come back. Names in the
cache that backing does not have, and that no record explains, are removed by
the merge at the first `readdir`, as described in *Check after remount*.

**Which blocks are believed.** A dirty block always is. A clean one can be
fetched again, so in doubt it is dropped:

* Not at all in a copy that was made while the cache was mounted, or after a
  crash. The sign is that `clean` or `tmp/clean` does not hold the session in
  `identity`. rsync copies files before directories, and directories in the
  order of their names, so `clean` comes first and `tmp/clean` last: a mount
  that begins while the copy is made removes the last one. (An older version
  left an empty `clean`. It is believed if there is no `identity`.)
* Not if it is a hole or all zero. cachefs sets the mtime back after fetching a
  block, so an incremental rsync takes the new meta file, but skips the data
  file. If all blocks that are not cached are holes, no copy has filled holes
  with zeros, and looking for holes is enough. Otherwise (`rsync` without
  `--sparse`) the first 4 KiB of every cached block are read, and the rest if
  they are zero. That can take as long as reading the whole cache.
* Not if backing changed (ctime in the snapshot) after the data file was born.

**Pending changes.** Changed files without a data record get one (and records
that create the file, and the directories above it, if it was never in
backing): in a live copy the journal may be older than the meta files. In a copy
made without hard links (`rsync -a`) the `.d` file is a file of its own. It is
linked to the names that the journal gives it. A changed file whose name nothing tells is saved
as `unplaced/<generation>`. If the meta file of a file with a data record is
lost, all data in the file that is not zero counts as changed.

**Checksums** are kept where the generation, state and length of the block stay
the same. The first read or upload compares them, so a copy where data and meta
file do not fit each other shows. Sums from a meta file with another generation
are dropped. A file with a block word that cannot be is one whose changes may be
incomplete (see below).

**Unchanged files in a copy without hard links** (`placeLone`, only if clean data
can be trusted) are found by comparing: the file in `data/` has the same size and
mtime as its `.d` file, and the same data in the cached blocks. The first 4 KiB
of each block are compared, or all of it if several files have that size and
mtime. If two files are the same in all this, or more than 16 are to be compared,
their data is dropped and fetched again: a name is never guessed. The copy in
`data/` is then replaced by a link to the `.d` file, which frees its space.

Backing may have changed since the copy was made, so nothing is written to it
until the changes were compared with it (see *Held changes*). The rekey notes the
number of files whose changes may be incomplete (dirty blocks that are zero, lost
data or meta files) and one of them, and then the hold stays.

Without root, the mode and owner of a directory are in its meta file only. For
directories above files that are kept, they are taken from backing. If backing
cannot be asked, they show those of the directory in `cache/data`.

### Restored backing

`identity` also has the inode number and birth time of the backing directory,
and a random `backing_id`, which each snapshot in the meta files repeats. When
the birth time is another one, backing was restored to a new directory, or is
another disk: it gets a new `backing_id`. Every ctime in a restored copy is new,
so files and directories whose snapshot is of the earlier backing are compared
on size and mtime only. The new snapshot has the new id, so from then on ctime
counts again.

If a birth time is unknown (sshfs and other FUSE file systems, or a snapshot of
an older version), nothing is relaxed: the inode number does not tell, as such
file systems number their root anew at each mount. The same goes for a backup
restored into the same backing directory.

### Held changes

After a move, or when backing is another directory than before, the pending
changes may be old: a backup of the cache can have changes that the cache itself
wrote to backing long ago, and that others have built on since. Writing them
again would overwrite newer files. So they are *held* (`hold.go`): the flusher
starts no record, whoever asks for it (the delay, `sync`, `flush`, a near-line
wake), until the changes were compared with backing. If all fit, the hold ends
and they are written as usual, without the user doing anything. If one does not
fit, or it cannot be known, the hold stays. The log and the line `held` in
`status` tell the number of changes that do not fit, why, and one of the files;
the log lists up to 100. `sync` and `flush` answer with the same text.

`resume` releases the hold: everything is written, also over what is in backing
now. A file with changed data that is not as in its snapshot is then uploaded
with all its cached blocks, not only the changed ones, or backing would get a mix
of two versions. Blocks that are not cached stay as they are in backing, and the
log says so. The hold is apart from the user's own pause. If both are there, the first `resume`
ends the pause and tells about the hold, and the second one releases it. The
option `--resume` only ends a pause.

The changes are also held when damage is found, at mount or when a block is read or
uploaded (`"damaged"` in `hold`). Then comparing with backing does not help, and
only `resume` releases them.

`CACHE/hold` keeps the hold across mounts, and moves with the cache. It is
written (with fsync) before the new `identity`, which no longer shows that
something was moved. An older version of cachefs does not know the file, and
writes the changes. A hold with a change that did not fit is not looked at again
in later mounts: a file that was opened meanwhile has a new snapshot, so it would
seem to fit. One where nothing was compared yet (see below) is, and if a file
with a pending change is found changed in backing before that, the hold stays.

**The comparison** runs in the background, with up to 32 calls at a time, one or
a few for each file and name. The mount works meanwhile, and the log tells every
10 seconds how far it is. The records are replayed on the tree of names that the
rekey uses, which tells what each object is called in backing before all of them.

| Pending | must be in backing |
|---|---|
| change of a file (data, mode, owner, times, xattrs), or a rename or link of it | a file as in its snapshot: size, mtime and ctime (not ctime if the snapshot is of another backing directory). Without a snapshot: empty, if it was made here |
| change of a symlink | a symlink with the same target |
| change of a directory, new names in it | a directory. Its times do not count: they change with every flush |
| a new name (create, link, rename) | nothing; for a new directory also a directory, for a new file also an empty file |
| removal, or replacement by a rename | nothing, or what was there: size and mtime in the record (`rs`, `rm`), the target of a symlink (`n`), a directory with nothing in it but what earlier records remove |

A file with the size and mtime that the cache has is fine in all cases, as are a
new symlink with the same target and a link that is there already: then the
original of the copy has written the change, and it is just written again. If it
has renamed or replaced something, the old name is gone or is another file, and
the changes are held, although nothing would be lost. If data was written and the
old mtime set back, that size and mtime say nothing, and only the snapshot counts.

`rs` and `rm` are the size and mtime in the snapshot of the file at the time of
the removal (`rs` is the size in the cache if there is none). An upload may come
between the removal and its record's turn, so what is there may also have the
mtime that the file had in the cache then (`mt`), be like in another removal of a
name of the same file, or be as in the snapshot now if the file has other names
left. Compaction moves these fields along when it turns a rename into a removal
or merges two renames. Older versions ignore them. Removals in a journal of an
older version do not have them: they are held, unless the file is gone or empty,
or the snapshot tells.

So the snapshots must follow what the flusher itself does. An upload that stops
halfway (unmount) leaves a file that is neither old nor new; it gets a new
snapshot, so that the rest is written after a move. A file that loses one of its
names in backing gets a new ctime by that, which goes into the snapshot too
(`losesName`).

If backing cannot be asked (an I/O error), or is another directory than before and
empty (not mounted?), the changes stay held, and it is tried again every minute
and at a `sync`. While changes are held, reading a file that has no snapshot
does not give it one. With `--offline` nothing is compared, so
they stay held; the next mount without `--offline` does it, or `resume` writes
them as they are. With `--nearline` it waits until backing is awake, or until a
`sync` or `flush`.

## Eviction

The cache is kept below `--cache-size`. That is a size (`1M`, `0.1G`, `0.01T`)
or a percentage (default `50%`) of the free space in CACHE, without what is kept
free (see *Space on the disk of the cache*), plus what is already cached. So an empty cache gets half the free space, and on a full disk
the cache shrinks to half of what it holds. A percentage is recomputed every
minute; when it falls, the evicter runs at once. It is checked every half second, and at
once when a fetch takes the cache over the limit; then data is removed until
the cache is down to 95 % (1 − (1 − `cold_insert`)/2, kept within 90–99 %).
LRU over extents (16 blocks). Clean blocks are removed with
`FALLOC_FL_PUNCH_HOLE`, but only blocks that lie entirely below `backingSize`
and can therefore be fetched again, and not while they are being fetched;
dirty blocks are never touched.

Data that a client reads or writes, and blocks fetched because a client asked
for them, go to the front of the LRU. Data that cachefs fetched on its own (the
prefetch of streams and the ordinary read-ahead) is *cold*: it enters at the
insertion point, a marker node with 10 % (1 − `cold_insert`) of the hot
extents behind it, right after the marker, so newer prefetch lies in front of
older. When a client reads it, it goes to the front like any data read: a film
that was watched stays in the cache like any file that was read. Prefetch that
is never read (a seek away, a film given up) is evicted after the oldest 10 %
of the hot data, before everything else that was read. The marker moves one
extent at a time as the number of hot extents changes (like InnoDB's
`LRU_old`), so this is O(1) amortized.

A stream's unread window is not protected. Instead the window cap keeps the
unread prefetch of all streams within half of the hot extents behind the
marker, and one round of the evicter takes about half of them (the 95 %), so a
stream reads its prefetch before it would be evicted. Prefetched blocks evicted
unread are counted in `prefetch_wasted_bytes` and halve the window cap of their
stream.

## Space on the disk of the cache

Without space on its disk cachefs cannot write the journal, `journal.pos` and the
meta files. Then no change gets safely to backing, so no block becomes clean, and
nothing can be evicted. Therefore some space is kept free, the reserve R
(`--keep-free`, `space.go`). A percentage p of what is cached gives

    R = min(max(p × cached, 64 MiB), 1 GiB, size of the disk / 16)

and a size is taken as it is given. Others may fill the disk as well, so the limits
are about the space that is free now (`statfs`), not about what cachefs uses:

| Free | |
|---|---|
| less than 2R (R + 1 GiB if R is larger) | prefetch stops. The evicter removes clean blocks, whatever `--cache-size` says, until there is 1/16 more than that |
| less than R | what is read is not stored: the client gets it from backing. A write to blocks that are not cached waits for space, or fails with `ENOSPC` |
| less than R/2, or fewer than 100 inodes | names cannot be made (create, mkdir, mknod, symlink, link), and xattrs not set |

Removing, renaming, truncating, listing, fsync, the flusher and all that cachefs
writes for itself may use the rest. Writes to cached blocks need no space and go on.
On a file system that copies on write (btrfs, xfs with reflinks) they may need
some, and then the error of the write counts.

Nothing is allocated for the reserve, so others can use it. An `ENOSPC` or
`EDQUOT` that is seen counts as less than R/2 for 5 s, or until space was made: quotas
are not in what `statfs` says. It also makes the evicter remove R, or at least one
extent. That is all that happens with `--keep-free 0`.

`statfs` is asked again when its answer is older than 100 times what the call took
(1 ms to 1 s), and always before something fails. What was written since then, and
what is being written, is taken from it, so many clients at the same time do not
pass R together.

**Waiting** (`waitSpace`). The client holds no locks of cachefs. It waits for the
evicter, and has the flusher write all changes at once, without the flush delay and
also in near-line mode: when they are in backing, their blocks are clean and can go.
It gets `ENOSPC` at once if nothing can help: no clean blocks, and no changes that
may be written (none, paused, held, or something else mounted on backing). It gets it
after 10 s in which no space was made, or 10 min in all; the kernel holds the lock of
the directory while a name is made, so there it is 10 s in all. When one client has
waited in vain, the others do not wait for the next 5 s unless space is made. A
signal ends the wait.

**Another program fills the disk.** All clean data can go, but no changes, and then
the evicter stops until there are new clean blocks. If 256 MiB (and four times what
is missing) are evicted and no more is free than before (a snapshot has the blocks,
or the other program is as fast), it stops for a minute, and says so in the log.

**On a full disk** nothing that was accepted is lost (see also *Writing and
write-behind* and *Durability*):

* The space for the record of an operation is allocated before the cache is changed,
  and the space for data before it is written. If there is none, the operation fails.
* A new meta file that cannot be written is removed. An empty one (from a power
  failure or an older version) counts as one that was not written, not as damage.
* A mount needs no space: if there is none for new files, the identity is written in
  place, and the journal is continued as it is.

## The control directory `/.cachefs`

Hidden in listings (the name can be changed with `--ctl-name`). Reading a
file never changes anything. `sync`, `flush`, `pause` and `resume` are action
files, which act when they are changed (`touch FILE`, `> FILE`, `echo 1 > FILE`);
reading one tells what it does, and when it was last run and with what answer:

| File | Effect |
|---|---|
| `sync` | Blocks until everything is written to backing; also works while paused. Fails if the changes are held (see *Held changes*) |
| `flush` | Starts writing everything journalled so far, in the background; returns at once. Fails if the changes are held |
| `pause` | Pauses writing to backing (kept across unmount/mount) |
| `resume` | Resumes. Without a pause it releases held changes |
| `status` | Version, pause, why changes are held (only if they are), why the cache was rekeyed at this mount (only if it was), flushing, pending operations and files, age, dirty/cached/fetched/uploaded bytes, the free space, the reserve and whether space is `ok`, `low` (less than 2R) or `full` (no block fits above R), reads that were not stored, clients that got `ENOSPC`, prefetch counters, backing bandwidth and latency, active streams (one line each), evicted blocks, errors, blocks that did not fit their checksum, operation in progress with duration and upload progress, done/running/compacted operations, skipped uploads, inode changes in backing, operations per second |
| `prefetch` | Prefetch settings, `key=value`; writable (see *Streaming and prefetch*) |
| `version` | Version of the running cachefs |
| `stacks` | Goroutine dump (for bug reports) |
| `lru` | The cached data in LRU order, next to be evicted first: `Start` (MiB into the file), `Size` (MiB cached) and `Name`. Extents of one file that follow each other in the LRU and in the file are one line |
| `full/` | A directory with the files that are completely in the cache (see below) |
| `list-open-files` | `scripts/list-open-files`: without arguments lists what keeps the mount busy (see *Shutdown*) |

`full/` (`full.go`) shows the tree of the mount with all directories, but only the
full files. Nothing of it is stored. A stored
tree would have to follow every fetch, eviction, truncation and rename, and a
rename of a directory would be two renames that a crash can separate; hard links
to the data files would keep the space of deleted files. A file is full if a block
of it is cached and no block below the size in backing is missing. That is read
from its words, in memory or in the meta file, at each `lookup` and `readdir`. The
kernel may keep names and attributes for one clock tick only. `readdir` reads only
that directory of `data/`, and passes over files without an extent in the LRU by
their inode number. Directories without full files are not left out, because to
find them would take a walk of all that is below.

The files in `full/` are read through the same file state as those in the mount: a
block that is evicted meanwhile is fetched again, checksums are checked, and the
first open compares the file with backing. They have the attributes of the file
without the write permissions, and another inode number, so that the kernel and
tools take them for other files.

`cachefs ls --full CACHE` lists the same files of a cache that is not mounted. It
takes the lock as fsck does, and refuses a cache that was moved, because its meta
files have the inode numbers of the old place.

The contents of the files are made at `open` and read with direct I/O. Some kernels and
tools still trust the size, so all files show their real size.
`tail` takes the size from `fstat` or `lseek(SEEK_END)` after `open` and reads
only up to it, so the size must be that of the open file's content, not of an
older one: the kernel may keep the attributes of a control file for one clock
tick only (not `--ttl`), and `open` drops them, so `stat` of an open control
file shows the size of its content.

An action file is run by the `setattr` that sets its size (`>`) or its times
(`touch`), and not by `open`: `touch` of busybox does not open the file, and that
of coreutils opens it and then sets the times, which must not run it twice. A
second `resume` would release a hold that the first one only told of. For the
same reason the data written after `>` does nothing more; the first write to a
file that was not truncated (`>>`) runs it. If the action fails, the caller gets
`EIO`, and the reason is in the log and in the file. The time comes before the
answer, on a line of its own, so a script that still reads `sync` and looks for
`ok` at the start fails instead of taking an old `ok` for a new one. Everybody
who can use the mount can use the action files (mode 0666).

Pause only applies to writing. Reading blocks that are not cached still fetches
from backing, and prefetch goes on; `echo enabled=0 > /.cachefs/prefetch` turns
prefetch off, `rate=` caps it.

## Logging and version

Log lines have ISO 8601 timestamps. During a flush, progress is logged every 30
seconds (operations, uploaded MB, number left). If there is no progress and an
operation has run for more than 30 seconds, the longest-running one is logged
with a warning that backing is slow or hanging. If no operation is running
while some are waiting, and readers hold paths in backing, those are logged.
SIGUSR1 writes a goroutine dump to the log.

The version is the number in `VERSION` (YYYYMMDD of the day, or the next free
number), which `make bump` sets and the Makefile builds into the binary.
Without it the git revision is used. It is shown by `cachefs --version`, in
`/.cachefs/version`, in `status` and in the log at mount.

## Running without root

* Cache files always have at least `u+rw` (directories `u+rwx`), so the daemon
  itself can write. The real mode and owner are stored in the meta header
  (override) and shown in `stat`; the kernel enforces them via
  `default_permissions`.
* Fifos, sockets and devices that cannot be created are represented by an
  empty file with the right type in the override.
* `chown`, `mknod` and `setxattr` against backing that fail with EPERM (or
  ENOTSUP for xattrs) are logged and skipped.

## Requirements on the file systems

**Backing:** ordinary POSIX. Hard links, xattrs, `chown`, `mknod` and
`RENAME_EXCHANGE` are only used if they exist; otherwise the frontend gets the
same limitation. Stable inode numbers are not required (see *Check after
remount*).

**Cache:** hard links (for `<ino>.d`). Desirable: sparse files, hole punching
and btime (`statx`). cachefs uses `/proc/self/fd` to find an open file's
current path and to make `<ino>.d`, so it requires Linux.

## Tested

The test suite (`go test ./internal/cfs/`) mounts real FUSE file systems and
compares, among other things, thousands of random operations (write, read,
truncate, create, unlink, mkdir, rename of files and directories, rename over
existing files, rmdir, hard links, append, sync, remount, eviction) with an
ordinary reference directory – both frontend and backing after sync. Other
tests cover, among other things, many nested renames while paused (compaction,
with and without restart), checking files and directories after remount,
append after a change in backing, that a deleted open file is not uploaded,
that a replaced backing file is detected at upload, that hard links stay apart
when backing was made anew with the same inode numbers and together after our own
changes, that an upload whose data cannot be found is held, and background listing of
the directories above an opened file. The LRU snapshot tests write and read
random LRUs (cold extents, marker anywhere), refuse every truncation and every
changed byte, check that a clean unmount and mount give the same LRU, cold
segment and counters without the scan, that a crash or a stale, broken or
foreign `lru.snap` leads to the scan with the counters of the meta files, and
that `clean` is gone before the journal is opened. The rekey tests copy a cache that
has pending changes of every kind in several ways (rsync and `cp` with and
without hard links and holes, in Go, over an older copy, back over the same
directory, while mounted, between two new ext4 file systems that reuse the inode
numbers), and compare the mount and backing with how the mount was. They stop
the rekey before each step, and mount there or in another copy. The hold tests
move a cache with changes of every kind, also after stopping the flusher
anywhere, and check that all is written without help; let the original of a copy
write its changes and then change the same files again, and check that nothing of
backing is touched by the copy, not even a time, until `resume`; and compare
random compacted and partly flushed journals with the model of backing. A copy of
100,000 files is timed by hand (`CFS_TEST_REKEY_FILES`). The compaction tests replay
journals (random ones made from a model of the cache, and a real `.vidlist`
updater's) in a model of backing, with and without compaction, with a flusher
taking records out of order and restarts in between, and cut the journal at
every line as a crash would: backing must end up the same. `make test-long`
runs the random tests with 40 seeds.

The checksum tests (`sum_test.go`, `seal_test.go`) unmount, damage the cache, and
mount again: each bit of a block word in files with and without changes, each byte
of a meta header and of a journal, data swapped within and between files, with and
without the words, lost, swapped and changed lines and files. A clean file must
then read as in backing, and a damaged change must never get there before
`resume`. After every clean unmount in every test, all blocks written in the mount
must have a checksum, and all checksums must fit the data; the random tests also
compare them while they run. Meta files of more than one page are written up to
each page, as if cachefs was killed there. `cmd/cachefs/kill_test.go` changes files
at random and kills the real program at random times: afterwards nothing may be
called damaged, and nothing that was fsynced may be missing.
`TestCacheOfOlderVersion` there makes a cache with pending changes with an older
binary, given in `CFS_TEST_OLD_BINARY`, and mounts it with this one.

The tests of fsck (`fsck_test.go`) go both ways. No false alarms: after every
clean unmount in every test of `internal/cfs`, and after every `kill -9` in
`kill_test.go`, fsck may find nothing but `INFO`; a test that spoils the cache says
which codes it causes. Detection: a table of faults (lost, swapped, cut, extended
and old files, names, lines and blocks) with the code each must give, and each byte
of each small file, the journal, the meta files and the data changed in turn. The
bytes where a change is not seen are listed in the test. Random damage must not
make it stop, hang or use much memory. All files, with their times and inodes, are
compared before and after each run.

The tests of a full disk (`enospc_test.go`, `space_test.go`) have the cache on a small
tmpfs, or ext4 on a loop device, so they need root. They fill it, in the random test
again and again, also with a file system that writes only a part or leaves zeros, and
compare the mount, backing and what is there after a kill with a model. Others make
the writes of the journal, `journal.pos` or the data fail. With a reserve they read and
write more than the disk holds, check that what must be free always was, let another
program fill it, and check that what cannot work fails at once.

The prefetch tests replace the reads and opens of backing with a throttled
version (a latency per call and one token bucket shared by all calls, so
reading in parallel does not cheat). Unit tests feed the stream detection
synthetic patterns with a clock of their own (sequential, reordered, gaps, the
`moov` pattern, seeks, random seeks, two interleaved streams, pauses, a jump
into the middle, rates, bursts, bulk), and simulate the LRU with streams. FUSE
tests check that a reader at a steady tempo never waits after a warm-up and
the prefetch does not run away, that a copy gets at least 80 % of the backing
bandwidth, a seek, scrubbing, several streams (no waits when backing suffices,
fair slowdown when not), closing mid-stream (no goroutines left, quick
unmount, reopen without a new backing open), a stream through a 32 MiB cache
with nothing evicted unread, that abandoned read-ahead is evicted before a file
read earlier, writes ahead of a stream, the rate cap and the control file.

| Backing | Root | Non-root |
|---|---|---|
| ext4 | green (40 random seeds) | green |
| sshfs | green without hard links (see below) | – |
| ext4, 40 × 400 random operations | green | – |
| cachefs on top of cachefs | green | – |
| NFS | not tested: the container's kernel has no NFS client | – |

`CFS_TEST_BACKING=/path` puts backing on another file system.

## Known limitations and next steps

* **`cachefs fsck --repair`** cannot repair a cache that was moved (a mount must rekey
  it first), and cannot compare the cache with backing. Lost symbolic links that
  were made here are only told of, since nothing but the journal knows them.
* **`lru.snap` after damage:** if damaged words were made again at mount, the numbers
  of cached and changed blocks can be wrong until a mount reads all meta files. fsck
  says so (`B-COUNT`).
* **Damage that the checksums do not find:** memory that goes wrong before the
  checksum is made (up to 4 seconds after a write), blocks without a checksum
  (after a crash, or from an older version, until they are written, uploaded or
  fetched again), attributes and names in `data/` of files without pending
  changes, and a file that is read after it was compared in the same mount. Of
  30 bits, one wrong block in 1,000,000,000 gets through.
* **The first read of a block** reads all of it to compare it. So small reads at
  random in a large file are slower the first time: with 1 MiB blocks and a cold
  page cache 500 reads of 4 KiB took 0.5 s, not 0.07 s. A file that is closed and
  opened again is compared anew.
* **Damaged words in a file with changes** make all its cached data count as
  changed, also clean blocks. After `resume` they are written to backing, where
  they already are.
* **After a power failure** that loses the last writes of `journal.pos` and
  `journal.done`, operations since the last `sync` are done again. If a file was removed and made anew
  under the same name meanwhile, blocks that were uploaded before the failure can
  be zeros in backing.
* **sshfs and hard links:** sshfs shows each name as its own inode with its own
  page cache. Data written via one name can look stale via another. Backing
  ends up correct, but hard links should be avoided on sshfs.
* **Hard links separated in backing** between mounts: a name that was looked up
  (`stat`) but not opened or listed in a mount, before another name of the same
  cache file was used, is not compared until it is looked up again. A linked
  file whose contents were changed in place between mounts gets a second cache
  file when a new name of it is looked up before an old one is opened.
* **Backing with unstable inode numbers** (sshfs): here the inode is not
  compared in the check after remount, so a file replaced by one with the same
  size, mtime and ctime is not detected.
* **The first change in a large, unlisted directory** lists the whole directory
  from backing.
* **Compaction** only merges renames and utimes and drops objects created and
  removed (or replaced by a rename) before flush (not when a hard link or a swap
  is in between, or the create has been sent); other sequences are still
  replayed against backing. A journal with cancellations (`c`, `x`) must not be
  loaded by a version older than 20261243, which would replay what they
  cancel.
* **Moved cache:** `rsync --inplace`, or a restore of only some files, over a
  cache that was used may not be detected, or give data files that do not fit
  their meta files. rsync also skips a data file whose size and mtime are the
  same as in the last copy, also if its contents changed and the mtime was set
  back. That is seen by the birth time of the data file, but not if that copy
  was copied once more (a backup that is restored). Use `rsync -aHS --delete` (`-X` for xattrs in cached
  files) on an unmounted cache. Two copies of one cache that are used at the same
  time cannot know of each other: only the pending changes that a copy had when
  it was made are compared with backing, at its first mount.
* **Held changes** are not told apart further: `resume` writes all of them. A file
  that was removed or renamed in backing gets its pending data written nowhere
  (logged; the data stays in the cache). What was made in the copy and removed
  again in backing comes back, as nothing shows that it was there.
* **Metadata is not evicted** – only file data. Placeholders for very large
  trees stay.
* **Without hole punching** eviction cannot free space (logged). A fallback
  that throws out whole files is missing.
* **The disk of the cache is completely full** (others have used the reserve too): a
  directory that is not in the cache yet cannot be listed. A file can be removed until
  the 128 KiB that the journal has allocated are used. The meta file of a file larger
  than about 1 GiB is sometimes replaced as a whole, which needs space for a second
  one; until there is, an upload of the file is not noted, and is done again.
* **Namespace operations** are durable after the journal's fsync (at `fsync`
  and every 2 seconds), just as POSIX promises no more without fsync of the
  directory.
* **Passthrough** (the kernel reads directly from the cache file) is not done.
  It requires CAP_SYS_ADMIN and can only be used for reading fully cached
  files.
* **FUSE writeback cache** is not enabled (go-fuse does not expose it).
* **Prefetch heuristics** (thresholds, tolerances, idle times, 4 streams per
  file) are internal constants, guesses until measured with real players.
* **The LRU counts extents, not bytes.** Prefetched blocks in an extent that a
  client has read from are hot with it, and `prefetch_used_bytes` counts them
  as used.
* **Prefetch that is never read, more than the cold segment** (unusual: the
  window cap, cancel on seek and the waste measurement keep it small) keeps
  pushing out the oldest hot data, though slower than plain LRU would.
* **Mount after a crash** reads every meta file (one seek per cached file).
  Only a clean unmount leaves an LRU snapshot that avoids it.
* **Data is in RAM twice** while streaming: in the frontend's page cache and in
  the cache file's.
