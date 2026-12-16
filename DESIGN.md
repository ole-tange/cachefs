# cachefs – design

cachefs er et FUSE-filsystem, der viser en langsom mappe (*backing*) gennem en
hurtig lokal mappe (*cache*). Resultatet er en *frontend*-mappe (mountpunktet),
hvor læsning kun henter de blokke der faktisk bruges, og hvor skrivning går til
cachen og først senere skrives til backing (write-behind).

```
cachefs [flag] BACKING CACHE MOUNTPOINT
```

## Krav (fra Ole)

| Krav | Løsning |
|---|---|
| Cache dele af filer (`tail -n 10` henter kun halen) | Blokbitmap pr. fil, 1 MiB blokke, sparse cachefiler |
| Omdøbning af mapper bevarer cachen | Cachen spejler navnetræet i `cache/data`; rename er en lokal rename. Meta er nøglet på inode, ikke sti |
| Write-behind | Journal med operationer, afspilles i rækkefølge efter `-flush-delay` |
| Eneste bruger af backing (v1) | Cachen er autoritativ; ingen invalidering |
| Hurtige listings og stat | `readdir` og `stat` svares fra `cache/data` + meta-header |
| Må læse lidt for meget | Hele blokke hentes, plus `-read-ahead` blokke ved sekventiel læsning |
| Ikke root | Alt virker uden root; ting der kræver root (chown, mknod) gemmes i meta og vises korrekt |
| Ingen xattrs på cache-filsystemet | Al intern information ligger i `cache/meta` |
| Generisk backing | Backing bruges kun via almindelige POSIX-kald |
| Umount med uskrevne data | Journal og dirty-blokke ligger på disk; næste mount fortsætter |
| Knapper: flush i baggrunden, blokerende flush, pause | `/.cachefs/flush`, `/.cachefs/sync`, `/.cachefs/pause`, `/.cachefs/resume` |
| Tjek af cachen efter remount, kun ved adgang | Første `open` af en fil og første `readdir` af en mappe i et mount sammenligner mtime, ctime, størrelse og inode med backing; `-offline` slår det fra |

## Layout af cache-mappen

```
CACHE/
  data/          spejl af frontend-træet: mapper, sparse filer, symlinks, ...
  meta/xx/<ino>  meta-fil for data-indgangen med inode <ino> (xx = ino & 0xff)
  meta/xx/<ino>.d  hardlink til datafilen (kun filer med cachede data)
  links/<dev>-<ino>  indeks over hardlinks i backing
  journal        ventende operationer (JSON-linjer)
  journal.pos    sekvensnummer for sidst udførte operation
  blocksize      blokstørrelsen cachen er lavet med
  paused         findes når flushing er sat på pause
```

### cache/data

Hver indgang i frontend findes som en rigtig indgang i `cache/data` med
korrekt type, størrelse, mode, ejer (som root) og tider. Indgange hentet fra
backing kaldes *pladsholdere*: almindelige filer oprettes som sparse filer med
den rigtige størrelse, og indholdet hentes blokvis efter behov.

En mappe er *listet*, når alle dens indgange findes i cachen. Så er cachen
autoritativ for den, og et navn der mangler betyder `ENOENT` uden at spørge
backing. En ulistet mappe indeholder kun de navne, der er slået op; andre navne
slås op i backing, og der oprettes en pladsholder. `readdir` lister mappen
først. Ændringer i en mappe (create, unlink, rename, ...) kræver at mappen er
listet, så backing aldrig skal spørges om en mappe med ventende ændringer.

### Meta-filer

Meta-filen er nøglet på inode-nummeret i `cache/data` og følger derfor filen
gennem renames og deles af hardlinks. Header (256 bytes, little endian):

| Offset | Felt |
|---|---|
| 0 | magic `CFSM` |
| 4 | version |
| 8 | blokstørrelse |
| 12 | flag: listet mappe, st_blocks gyldig, override, har data |
| 16 | backing size: blokke i tilstand 00 kan hentes fra backing for bytes `[0, backingSize)`; resten er nuller |
| 24 | sidste adgang (LRU efter genstart) |
| 32 | generation (tilfældigt id for de cachede data) |
| 40 | fødselstid (btime) for indgangen; sammen med inode-nummeret dens identitet |
| 56 | st_blocks fra backing |
| 64–80 | override: mode inkl. type, uid, gid, rdev (når cachen ikke kan bære dem) |
| 88 | bino: navn i `links/` for en hardlink i backing |
| 192 | antal navne på backing-hardlinken, der endnu ikke er i cachen |
| 200–224 | snapshot af backing-filen/-mappen: mtime, ctime, størrelse, inode |
| 256 | bitmap, 2 bit pr. blok |

Bitmap: `00` ikke cachet, `01` cachet og ren, `11` dirty, `10` reserveret.

Fødselstiden beskytter mod genbrug af inode-numre: en meta-fil med forkert
btime ignoreres. Filer med cachede data har desuden `<ino>.d`, et hardlink til
datafilen. Det lader flusher og eviction åbne filen uden at kende dens sti (og
uden `open_by_handle_at`, som kræver root), og det holder inode-nummeret optaget
så længe data er cachet. Det ekstra link trækkes fra i `st_nlink`.

Meta-headeren caches i hukommelsen, så `stat` og opslag ikke læser filer.

## Læsning

1. Find blokkene i det ønskede interval.
2. Blokke i tilstand `00` under `backingSize` hentes fra backing i ét sammenhængende
   kald, udvidet med `-read-ahead` blokke ved sekventiel læsning.
3. Data skrives i cachefilen, og bitmap sættes til `01` – kun for blokke, der
   stadig er `00` (en samtidig skrivning vinder).
4. Læs fra cachefilen.

Backing-stien findes ved at tage filens nuværende sti og rulle ventende renames
i journalen baglæns. Derfor kan en fil i en omdøbt mappe læses, før omdøbningen
er nået ud til backing.

## Skrivning og write-behind

Skrivning går altid til cachefilen. Blokke der kun delvist overskrives, hentes
først. Berørte blokke markeres `11`. Første gang en fil bliver dirty, skrives en
`data`-post i journalen med filens sti, inode og generation.

Navnerumsoperationer (mkdir, create, symlink, link, unlink, rmdir, rename,
chmod, chown, utimes, setxattr, removexattr) udføres i `cache/data` og skrives
i journalen under samme lås, så journalens rækkefølge er cachens rækkefølge.

Flusheren afspiller journalen i rækkefølge, hver post når den er ældre end
`-flush-delay`. En `data`-post uploader filens dirty blokke til stien, filen
har på det tidspunkt i journalen. Først afkortes backing-filen til
`backingSize` (laveste størrelse siden sidste upload), så forlænges den til den
aktuelle størrelse, og dirty blokke skrives. Blokke, der blev skrevet igen under
upload, forbliver dirty (versionstæller pr. blok). Poster tåler at blive
afspillet igen efter et nedbrud (EEXIST/ENOENT betyder "allerede gjort").

Fejl i backing (f.eks. netværket er væk) giver nye forsøg med backoff;
fejlen vises i `status`.

Mange filsystemer (NFS, sshfs og andre FUSE-filsystemer) afviser
`renameat2`-flag med EINVAL. Cachen har allerede tjekket betingelserne, så
`RENAME_NOREPLACE` bliver til en almindelig rename, og `RENAME_EXCHANGE` laves
som tre renames via et midlertidigt navn.

## Holdbarhed

* `fsync` på en fil: data og meta-fil fsync'es, og journalen fsync'es. Data
  er dermed sikre lokalt – ikke i backing.
* Checkpoint hvert 2. sekund: meta-filer skrives, efter at de tilhørende data er
  `fdatasync`'et. En meta-fil påstår derfor aldrig, at en blok er cachet, hvis
  dens data kunne gå tabt.
* Eviction skriver og fsync'er meta-filen (bits `00`), *før* der punches hul.
* `/.cachefs/sync` skriver alt til backing, fsync'er filerne og kalder
  `syncfs` på backing.

## Tjek efter remount

Mens filsystemet ikke er mountet, kan andre have ændret backing. Meta-filen for
hver almindelig fil gemmer derfor et snapshot af backing-filen (mtime, ctime,
størrelse, inode). Snapshottet tages når pladsholderen oprettes, når blokke
hentes og efter upload. Efter vores egne operationer (rename, chmod, chown,
utimes, xattrs), som ændrer backing-filens ctime, opdateres det også.

Første gang en fil åbnes i et mount, laves én `lstat` på backing-filen. Afviger
den fra snapshottet, smides de rene cachede blokke væk. Størrelse og tider tages
fra backing, og kernens cache af filen invalideres. Filer med lokale ændringer,
der ikke er skrevet ud, røres ikke (lokale ændringer vinder).

Mapper får også et snapshot, når de listes. Det opdateres, når flusheren selv
opretter, sletter eller omdøber noget i dem. Første `readdir` af en listet mappe
i et mount laver én `lstat` på backing-mappen. Afviger den, flettes mappen med
backing. Navne der er kommet til i backing, får pladsholdere, medmindre en
ventende lokal ændring sletter eller flytter dem. Navne der er forsvundet fra
backing, fjernes fra cachen, medmindre de er oprettet eller flyttet hertil
lokalt eller indeholder uskrevne ændringer. `stat` og opslag uden `readdir`
tjekkes ikke, så det koster kun ét kald pr. mappe og fil, der faktisk bruges.

Backings med 1-sekunds tidsstempler (sshfs) kan ikke se en ændring, der sker i
samme sekund, som cachen sidst så filen eller mappen, hvis størrelsen er den
samme.

`-offline` slår tjekket fra, så cachen bruges uden at spørge backing.

## Eviction

Cachen holdes under `-cache-size` (standard: 50 % af den frie plads i CACHE ved
start, plus det allerede cachede). LRU over extents (16 blokke). Rene blokke
fjernes med `FALLOC_FL_PUNCH_HOLE`; dirty blokke røres aldrig.

## Kontrolmappen `/.cachefs`

Skjult i listings. Læs filerne med `cat`:

| Fil | Virkning |
|---|---|
| `sync` | Blokerer til alt er skrevet til backing; virker også under pause |
| `flush` | Starter skrivning af alt der er journaliseret indtil nu, i baggrunden; returnerer straks |
| `pause` | Sætter skrivning til backing på pause (bevares over umount/mount) |
| `resume` | Genoptager |
| `status` | Tællere: pause, flushing, ventende operationer og filer, alder, dirty/cachede/hentede/uploadede bytes, fejl |

Pause gælder kun skrivning. Læsning af ikke-cachede blokke henter stadig fra
backing.

## Kørsel uden root

* Cachefiler har altid mindst `u+rw` (mapper `u+rwx`), så dæmonen selv kan
  skrive. Den rigtige mode og ejer gemmes i meta-headeren (override) og vises i
  `stat`; kernen håndhæver dem via `default_permissions`.
* Fifos, sockets og devices, som ikke kan oprettes, repræsenteres af en tom fil
  med den rigtige type i override.
* `chown` og `mknod` mod backing, der fejler med EPERM, logges og springes over.

## Krav til filsystemerne

**Backing:** almindelig POSIX. Hardlinks, xattrs, `chown`, `mknod` og
`RENAME_EXCHANGE` bruges kun hvis de findes; ellers får frontend samme
begrænsning.

**Cache:** hardlinks (til `<ino>.d`). Ønskeligt: sparse filer, hole-punch og
btime.

## Testet

Testsuiten (`go test ./internal/cfs/`) monterer rigtige FUSE-filsystemer og
sammenligner bl.a. tusindvis af tilfældige operationer (skriv, læs, truncate,
create, unlink, mkdir, rename af filer og mapper, rename over eksisterende
filer, rmdir, hardlinks, append, sync, genmount, eviction) med en almindelig
referencemappe – både frontend og backing efter sync.

| Backing | Root | Ikke-root |
|---|---|---|
| ext4 | grøn (40 tilfældige seeds) | grøn |
| sshfs | grøn uden hardlinks (se nedenfor) | – |
| ext4, 40 × 400 tilfældige operationer | grøn | – |
| cachefs oven på cachefs | grøn | – |
| NFS | ikke testet: containerens kerne har ingen NFS-klient | – |

`CFS_TEST_BACKING=/sti` placerer backing på et andet filsystem.

## Kendte begrænsninger og næste skridt

* **sshfs og hardlinks:** sshfs viser hvert navn som sin egen inode med egen
  sidecache. Data skrevet via ét navn kan ses forældet via et andet. Backing ender
  korrekt, men hardlinks bør undgås på sshfs.
* **Første ændring i en stor, ulistet mappe** lister hele mappen fra backing.
* **Metadata evictes ikke** – kun fildata. Pladsholdere for meget store træer
  bliver liggende.
* **Uden hole-punch** kan eviction ikke frigive plads (logges). Fallback, der
  smider hele filer ud, mangler.
* **Navnerumsoperationer** er holdbare efter journalens fsync (ved `fsync` og
  hvert 2. sekund), ligesom POSIX ikke lover mere uden fsync af mappen.
* **Passthrough** (kernen læser direkte fra cachefilen) er ikke lavet. Det kræver
  CAP_SYS_ADMIN og kan kun bruges til læsning af fuldt cachede filer.
* **FUSE writeback-cache** er ikke slået til (go-fuse udstiller det ikke).
