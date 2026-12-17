<!--
SPDX-FileCopyrightText: 2026 Ole Tange

SPDX-License-Identifier: GPL-3.0-or-later
-->

# cachefs

Et FUSE-filsystem der cacher en langsom mappe (NFS, sshfs, USB-disk, ...) i en
hurtig lokal mappe. Det henter kun de blokke der læses, skriver tilbage i
baggrunden (write-behind), og kan sættes på pause, f.eks. på en dyr forbindelse.

Se [DESIGN.md](DESIGN.md) for hvordan det virker.

## Byg

```
make            # bygger ./cachefs
make test       # kører testsuiten (kræver FUSE)
sudo make install
```

Kræver Linux med FUSE (`/dev/fuse`, og `fusermount3` når det ikke køres som root).

## Brug

```
cachefs [flag] BACKING CACHE MOUNTPOINT
```

| Flag | Standard | Betydning |
|---|---|---|
| `-block-size` | `1M` | blokstørrelse (kan ikke ændres for en eksisterende cache) |
| `-cache-size` | `0` | max cachede data; 0 = 50 % af fri plads i CACHE |
| `-read-ahead` | `2` | ekstra blokke ved sekventiel læsning |
| `-flush-delay` | `5s` | hvor længe ændringer venter, før de skrives til BACKING |
| `-flush-jobs` | `8` | hvor mange uafhængige operationer der skrives til BACKING samtidig |
| `-debug-slow-flush` | `false` | debug: sov 1/30 s før hver operation, så flusheren halter bagud |
| `-paused` / `-resume` | | start med pause / fjern en gemt pause |
| `-offline` | `false` | tjek ikke cachede filer mod BACKING efter mount |
| `-ttl` | `1h` | kernens cachetid for navne og attributter |
| `-allow-other` | `false` | lad andre brugere tilgå mountet |
| `-copy-xattrs` | `true` | kopier xattrs fra BACKING |
| `-ctl-name` | `.cachefs` | navn på kontrolmappen |

Stop med `fusermount3 -u MOUNTPOINT` (eller Ctrl-C). Uskrevne ændringer bliver
liggende i CACHE og skrives ud ved næste mount.

## Kontrol

```
cat MOUNTPOINT/.cachefs/status   # status
cat MOUNTPOINT/.cachefs/sync     # skriv alt til BACKING og vent
cat MOUNTPOINT/.cachefs/flush    # skriv alt i baggrunden
cat MOUNTPOINT/.cachefs/pause    # stop skrivning til BACKING
cat MOUNTPOINT/.cachefs/resume   # genoptag
cat MOUNTPOINT/.cachefs/version  # version af den kørende cachefs
cachefs -version                 # version af binæren (YYYYMMDD)
make bump                        # næste versionsnummer i VERSION (YYYYMMDD, ellers +1)
cat MOUNTPOINT/.cachefs/stacks   # goroutine-dump, hvis flush hænger (til fejlrapporter)
kill -USR1 PID                   # samme dump i loggen, uden at stoppe cachefs
scripts/cachefs-ino CACHE INO -m MOUNTPOINT -b BACKING
                                 # eller: scripts/cachefs-ino CACHE/meta/xxx/INO
                                 # fil bag et inode-nummer fra loggen
                                 # (decimal, 0xhex, hex som i meta/, eller meta-sti)
```

Under flush logges fremgangen hvert 30. sekund. Hænger en enkelt operation mod
backing i over 30 sekunder, logges det også. `fusermount -u` eller Ctrl-C
afbryder en igangværende upload, og den fortsætter ved næste mount. Et
ekstra Ctrl-C afslutter med det samme. Journalen er crash-sikker.

## Test

```
sudo make test                                     # backing på samme fs
sudo CFS_TEST_BACKING=/mnt/sshfs go test ./internal/cfs/
CFS_TEST_SEEDS=40 sudo go test -run TestRandomOps ./internal/cfs/
```

Stresstest af flusheren (kræver desuden GNU parallel og shuf). Den er en
del af `make test` (`go test ./test/`, ca. 25 sekunder, springes over med
`-short` eller hvis værktøjerne mangler) og kan også køres alene:

```
sudo make test-stress                              # kun stresstesten
test/stress-race.sh                                # ca. 15 sekunder
FLUSH_JOBS=32 BLOCK_SIZE=4K PLAIN_RENAME=1 RESTART_EVERY=3 test/stress-race.sh
```

Scriptet bygger cachefs, monterer med `-debug-slow-flush` og kører i flere
runder mange `mv` af mapper og `>>` til filer parallelt, flere kopier ad
gangen. Efter `.cachefs/sync` skal mountet og BACKING være ens (navne, typer,
rettigheder, størrelser, indhold og mtime), også efter umount og nyt mount, og
ingen tilføjede linjer må mangle. Indstillingerne (`ROUNDS`, `COPIES`,
`FLUSH_JOBS`, ...) står øverst i scriptet. Ved forskelle vises de, exit-status
er 1, og arbejdsmappen med log bevares.

## Licens

GPL-3.0-or-later; se `LICENSES/GPL-3.0-or-later.txt`.
