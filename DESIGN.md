<!--
SPDX-FileCopyrightText: 2026 Ole Tange

SPDX-License-Identifier: GPL-3.0-or-later
-->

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
| Write-behind | Journal med operationer, der afspilles efter `-flush-delay`. Operationer på relaterede stier udføres i rækkefølge, uafhængige parallelt (`-flush-jobs`) |
| Eneste bruger af backing (v1) | Cachen er autoritativ, mens den er mountet; ingen invalidering undervejs. Ændringer udefra opdages kun ved første adgang efter et remount (se *Tjek efter remount*) |
| Hurtige listings og stat | `readdir` og `stat` svares fra `cache/data` + meta-header; kernen cacher listings (`FOPEN_CACHE_DIR`), navne og attributter (`-ttl`) |
| Må læse lidt for meget | Hele blokke hentes, plus `-read-ahead` blokke ved sekventiel læsning. Åbnes en fil, listes mapperne over den i baggrunden |
| Ikke root | Alt virker uden root; ting der kræver root (chown, mknod) gemmes i meta og vises korrekt |
| Ingen xattrs på cache-filsystemet | Al intern information ligger i `cache/meta` |
| Generisk backing | Backing bruges kun via almindelige POSIX-kald |
| Umount med uskrevne data | Journal og dirty-blokke ligger på disk; næste mount fortsætter |
| Knapper: flush i baggrunden, blokerende flush, pause | `/.cachefs/flush`, `/.cachefs/sync`, `/.cachefs/pause`, `/.cachefs/resume` |
| Tjek af cachen efter remount, kun ved adgang | Første `open` af en fil og første `readdir` af en mappe i et mount sammenligner mtime, ctime, størrelse og inode med backing; `-offline` slår det fra |

## Layout af cache-mappen

```
CACHE/
  data/              spejl af frontend-træet: mapper, sparse filer, symlinks, ...
  meta/xxx/<ino>     meta-fil for data-indgangen med inode <ino> (hex; xxx = ino & 0xfff)
  meta/xxx/<ino>.d   hardlink til datafilen (kun filer med cachede data)
  links/<dev>-<ino>  indeks over hardlinks i backing (hex)
  journal            ventende operationer (JSON-linjer)
  journal.pos        sekvensnummer: denne og alle ældre operationer er udført
  journal.done       operationer udført uden for rækkefølge (se *Parallel flush*)
  blocksize          blokstørrelsen cachen er lavet med
  paused             findes når flushing er sat på pause
```

Ældre caches med 256 meta-mapper (`meta/xx`) flyttes automatisk til det nye
layout med 4096 mapper ved mount.

### cache/data

Hver indgang i frontend findes som en rigtig indgang i `cache/data` med
korrekt type, størrelse, mode, ejer (som root) og tider. Indgange hentet fra
backing kaldes *pladsholdere*: almindelige filer oprettes som sparse filer med
den rigtige størrelse, og indholdet hentes blokvis efter behov.

En mappe er *listet*, når alle dens indgange findes i cachen. Så er cachen
autoritativ for den, og et navn der mangler betyder `ENOENT` uden at spørge
backing. En ulistet mappe indeholder kun de navne, der er slået op; andre navne
slås op i backing, og der oprettes en pladsholder. `readdir` lister mappen
først. Ved listning laves op til 32 `lstat` mod backing ad gangen, fordi det er
den langsomme del over et netværk; pladsholderne oprettes derefter i
rækkefølge. Ændringer i en mappe (create, unlink, rename, ...) kræver at mappen
er listet, så backing aldrig skal spørges om en mappe med ventende ændringer.
`rmdir` og rename over en mappe kræver desuden, at målmappen er listet, så det
kan afgøres, om den er tom.

### Meta-filer

Meta-filen er nøglet på inode-nummeret i `cache/data` og følger derfor filen
gennem renames og deles af hardlinks. Header (256 bytes, little endian,
version 2):

| Offset | Felt |
|---|---|
| 0 | magic `CFSM` |
| 4 | version |
| 8 | blokstørrelse |
| 12 | flag: listet mappe, st_blocks gyldig, override, har data, snapshot gyldig |
| 16 | backing size: blokke i tilstand 00 kan hentes fra backing for bytes `[0, backingSize)`; resten er nuller |
| 24 | sidste adgang (LRU efter genstart) |
| 32 | generation (tilfældigt id for de cachede data) |
| 40 | fødselstid (btime) for indgangen; sammen med inode-nummeret dens identitet |
| 56 | st_blocks fra backing |
| 64–80 | override: mode inkl. type, uid, gid, rdev (når cachen ikke kan bære dem) |
| 88 | bino: navn i `links/` for en hardlink i backing |
| 192 | antal navne på backing-hardlinken, der endnu ikke er i cachen |
| 200–224 | snapshot af backing-filen/-mappen: mtime, ctime, størrelse, inode |
| 232 | mount-id for snapshottet (tilfældigt id for det mount, det blev taget i) |
| 256 | bitmap, 2 bit pr. blok |

Bitmap: `00` ikke cachet, `01` cachet og ren, `11` dirty, `10` reserveret.

Fødselstiden beskytter mod genbrug af inode-numre: en meta-fil med forkert
btime ignoreres. Filer med cachede data har desuden `<ino>.d`, et hardlink til
datafilen. Det lader flusher og eviction åbne filen uden at kende dens sti (og
uden `open_by_handle_at`, som kræver root), og det holder inode-nummeret optaget
så længe data er cachet. Det ekstra link trækkes fra i `st_nlink`.

Meta-headeren caches i hukommelsen (også "har ingen meta-fil"), så `stat` og
opslag ikke læser filer. Ved start gennemløbes `meta/`: cachede blokke tælles,
LRU-listen genopbygges ud fra sidste adgang, og `.d`-links til filer, der ikke
har andre navne tilbage, fjernes sammen med deres meta-fil.

## Læsning

1. Find blokkene i det ønskede interval.
2. Blokke i tilstand `00` under `backingSize` hentes fra backing i ét sammenhængende
   kald, udvidet med `-read-ahead` blokke ved sekventiel læsning. Er
   backing-filen kortere, fyldes resten med nuller.
3. Data skrives i cachefilen, og bitmap sættes til `01` – kun for blokke, der
   stadig er `00` (en samtidig skrivning vinder).
4. Læs fra cachefilen. Blev blokke evicted imens, prøves igen.

Backing-stien findes ved at tage filens nuværende sti og rulle ventende renames
i journalen baglæns. Derfor kan en fil i en omdøbt mappe læses, før omdøbningen
er nået ud til backing. Backing-filen åbnes én gang pr. indlæst fil og
genbruges; efter en upload lukkes den, så næste hentning åbner den igen (nogle
netværksfilsystemer revaliderer kun deres cache ved `open`). Mister en åben fil
sit sidste navn (unlink eller rename over den), åbnes backing-filen først, så
blokke der ikke er cachet, stadig kan læses.

Kernen må beholde filindhold mellem åbninger (`FOPEN_KEEP_CACHE`), undtagen
når tjekket efter remount har smidt cachede data væk. Listings læses helt ved
`opendir` og caches af kernen (`FOPEN_CACHE_DIR`).

### Baggrundslistning af mapperne over en åbnet fil

Den, der åbner `foo/sub/sab/bar`, vil sandsynligvis snart se de andre
indgange der. Derfor startes en listning (og tjek efter remount) af `/`, `foo`,
`foo/sub` og `foo/sub/sab` i baggrunden, oppefra og ned, uden at `open` venter.
Mapper, der allerede er listet og tjekket i dette mount, springes over, og højst
4 sådanne listninger kører ad gangen.

## Skrivning og write-behind

Skrivning går altid til cachefilen. Blokke der kun delvist overskrives, hentes
først. Berørte blokke markeres `11`, og deres versionstæller tælles op. Har
filen ikke allerede en ventende `data`-post, skrives en i journalen med filens
nuværende sti, inode og generation. Stien findes via `/proc/self/fd` for
cachefilen (ellers via FUSE-træet). Skrivning til et `O_APPEND`-håndtag går til
cachens størrelse, ikke kernens offset, da kernens idé om størrelsen kan være
forældet, hvis filen er ændret i backing før `open`.

`truncate` sænker `backingSize`, hvis filen bliver kortere end den, og
meta-filen skrives og fsync'es med det samme, så et nedbrud aldrig kan få
cachen til at hente forældede data ud over den nye størrelse. En delvis sidste
blok bliver dirty (dens nul-hale findes ikke i backing endnu).

Navnerumsoperationer (mkdir, create/mknod, symlink, link, unlink, rmdir, rename,
chmod, chown, utimes, setxattr, removexattr) udføres i `cache/data` og skrives
i journalen under samme lås, så journalens rækkefølge er cachens rækkefølge.

### Komprimering af journalen

En rename (B → C) slås sammen med den post, der satte objektet på B, når ingen
post imellem rører A, B eller C (eller noget over eller under dem), så ingen
kan have set forskellen, og når ingen eksisterende indgang blev erstattet
undervejs (B var et nyt navn ved `A → B`, C et nyt navn efter `create B`):

* `create B` + `B → C` bliver `create C`
* `A → B` + `B → C` bliver `A → C`
* `C → B` + `B → C` annullerer hinanden (den første bliver til `noop`, den
  anden skrives ikke)

Det sker ved tilføjelse (der søges højst 20000 poster tilbage) og igen, når
journalen indlæses. En ændret post skrives som en ny linje med samme
sekvensnummer; ved indlæsning vinder den sidste. Ved indlæsning skrives
journalen om med kun de ventende poster. `status` viser antallet af sparede
poster (`compacted_ops`).

### Parallel flush

Flusheren giver poster til op til `-flush-jobs` (standard 8) workers. Den
vælger den ældste post blandt de første `jobs × 64` ventende, som

* er klar: ældre end `-flush-delay` og ikke på pause, eller omfattet af en
  `sync`/`flush` (den første post, der ikke er klar, stopper søgningen),
* ikke venter på et nyt forsøg efter en fejl,
* ikke rører en sti, der er den samme som, ligger over eller under en sti i en
  ældre post, der endnu ikke er udført,
* ikke handler om samme inode som en ældre post, der ikke er udført (to
  uploads af én fil må ikke overlappe, heller ikke under forskellige
  hardlink-navne),
* for navnerumsposter: ikke rører en sti, som en læser bruger lige nu (se
  nedenfor).

Relaterede poster udføres altså i journalens rækkefølge, uafhængige samtidig.
Over et netværk med høj latens er det det, der gør flush hurtig. Journalen
poppes stadig i rækkefølge: en post fjernes fra hovedet, når alle ældre er
udført, og `journal.pos` opdateres. En post, der udføres uden for rækkefølge,
noteres i `journal.done`, så den ikke udføres igen efter en genstart, og
stioversættelsen springer den over (den er allerede i backing). Når alt er
udført, tømmes `journal` og `journal.done`.

En post med fejl i backing (f.eks. netværket er væk) prøves igen efter backoff
(fælles for workerne: fordobles fra 1 s op til godt et minut, nulstilles ved
succes). Fejlen logges og vises i `status`. Poster tåler at blive afspillet
igen efter et nedbrud (EEXIST/ENOENT betyder "allerede gjort").

### Lås mellem læsere og flusher

Læsere af backing – åbning af backing-filen til hentning af blokke, listning og
opslag i mapper, tjek efter remount – oversætter stien og registrerer
backing-stien som i brug, mens de arbejder. Flusheren starter ikke en
navnerumspost på en relateret sti, mens en læser holder den, og en læser
venter, mens flusheren udfører en navnerumspost på en relateret sti. Stier, der
ikke har med hinanden at gøre, kører parallelt, og uploads blokerer ikke
læsere. Når en post er udført, markeres den og dens stier frigives under samme
lås, så oversættelsen aldrig halter efter backing.

### Upload

En `data`-post uploader filens dirty blokke til stien, filen har på det
tidspunkt i journalen:

1. Er filen slettet siden (eller har den mistet sit sidste navn, mens den var
   åben, så en unlink følger i journalen), springes posten over
   (`skipped_uploads`). Mangler backing-filen, logges det og springes over.
2. Backing-filen åbnes, og dens inode sammenlignes med snapshottet. Er det en
   anden fil end den, cachen blev hentet fra, logges det
   (`backing_ino_changes`).
3. Er filen større end `backingSize` (laveste størrelse siden sidste upload),
   afkortes backing-filen først til `backingSize`: bytes ud over den er skåret
   væk lokalt på et tidspunkt og må ikke blive stående. Backing-filens egen størrelse spørges der ikke om – netværksfilsystemer
   kan svare forældet.
4. Dirty blokke skrives i stigende rækkefølge i stykker på 64 KiB (så `status`
   viser fremdrift, og nedlukning opdages), og *derefter* sættes størrelsen.
   At forlænge filen først ville gøre append til overskrivning, som
   krypterende filsystemer med blok-MAC (encfs) betjener med
   read-modify-write pr. blok – meget langsomt over et netværk.
5. Under `sync` fsync'es backing-filen. Tiderne sættes fra cachefilen, og et
   nyt snapshot tages.

Blokke, der blev skrevet igen under upload, forbliver dirty
(versionstæller pr. blok), og filen får en ny `data`-post.

Mange filsystemer (NFS, sshfs og andre FUSE-filsystemer) afviser
`renameat2`-flag med EINVAL. Cachen har allerede tjekket betingelserne, så
`RENAME_NOREPLACE` bliver til en almindelig rename, og `RENAME_EXCHANGE` laves
som tre renames via et midlertidigt navn. At flagene ikke virker, huskes, så
det ikke koster et kald hver gang.

### Færre kald mod backing

Hvert kald er en rundtur over et netværk, så flusheren sparer, hvor den kan:

* `chown` af nye indgange springes over, når de allerede tilhører os.
* `chmod` efter `mkdir` laves kun, når umask har fjernet bits (eller mappen fandtes).
* Snapshots af objektet og dets mapper efter flusherens egne ændringer
  udskydes og samles pr. inode, så en travl mappe kun `lstat`'es én gang pr.
  omgang. De tages, når journalen er tom, mindst hvert 30. sekund, efter `sync`
  og når flusheren stopper. Udskudte stier følger med ved renames. Findes
  stien ikke længere, glemmes snapshottet (en hardlink kan leve videre under et
  andet navn), så næste tjek kun sammenligner størrelse og mtime.

## Holdbarhed

* `fsync` på en fil: data og meta-fil fsync'es, og journalen fsync'es. Data
  er dermed sikre lokalt – ikke i backing. `fsync` på en mappe fsync'er
  journalen.
* Checkpoint hvert 2. sekund: meta-filer skrives, efter at de tilhørende data er
  `fdatasync`'et, og journalen fsync'es. En meta-fil påstår derfor aldrig, at en
  blok er cachet, hvis dens data kunne gå tabt.
* Eviction og tjek efter remount skriver og fsync'er meta-filen (bits `00`),
  *før* der punches hul.
* `/.cachefs/sync` skriver alt til backing, fsync'er de uploadede filer og
  kalder `syncfs` på backing.

### Nedlukning

`fusermount -u`, Ctrl-C eller SIGTERM stopper baggrundsarbejdet: en upload i
gang afbrydes mellem to stykker af 64 KiB og bliver liggende i journalen til
næste mount. Et ekstra Ctrl-C afslutter med det samme. Hænger flusheren i et
systemkald mod backing (netværk eller disk væk), ventes der højst 15 sekunder;
operationen gøres om ved næste mount. Til sidst skrives og fsync'es alle
meta-filer og journalen.

## Tjek efter remount

Mens filsystemet ikke er mountet, kan andre have ændret backing. Meta-filen for
hver almindelig fil gemmer derfor et snapshot af backing-filen (mtime, ctime,
størrelse, inode) og id'et på det mount, det blev taget i. Snapshottet tages,
når pladsholderen oprettes, ved første hentning hvis der ikke er et, og efter
upload. Efter vores egne operationer (rename, chmod, chown, utimes, xattrs),
som ændrer backing-filens ctime, opdateres det også (udskudt, se ovenfor).

Første gang en fil åbnes i et mount, laves én `lstat` på backing-filen. Afviger
den fra snapshottet, smides de rene cachede blokke væk: meta-filen fsync'es
med bits `00`, der punches hul, og størrelse, tider og `st_blocks` tages fra
backing. Kernens cache af filen invalideres. Loggen siger, hvilke felter der
afviger (f.eks. `mtime ... -> ..., size 10 -> 12`). Filer med lokale
ændringer, der ikke er skrevet ud (ventende `data`-post, upload i gang eller
dirty blokke), røres ikke (lokale ændringer vinder); det tjekkes både før og
efter `lstat`. Er afvigelsen vores egen ændring, hvis snapshot endnu ikke er
taget, opdateres snapshottet i stedet. Åbning med `O_TRUNC` springer tjekket
over, da det gamle indhold alligevel smides væk. En fil uden snapshot (ældre
cache) sammenlignes på størrelse og mtime med cachekopien.

Mapper får også et snapshot, når de listes. Det opdateres, når flusheren selv
opretter, sletter eller omdøber noget i dem. Første `readdir` af en listet mappe
i et mount (eller baggrundslistningen ved `open`) laver én `lstat` på
backing-mappen. Afviger den, flettes mappen med backing. Navne der er kommet
til i backing, får pladsholdere, medmindre en ventende lokal ændring sletter
eller flytter dem. Navne der er forsvundet fra backing, fjernes fra cachen,
medmindre de er oprettet eller flyttet hertil lokalt eller indeholder uskrevne
ændringer. Kernens cachede listing og de fjernede navne invalideres. `stat` og
opslag uden `readdir` tjekkes ikke, så det koster kun ét kald pr. mappe og fil,
der faktisk bruges.

Nogle backings nummererer inoder forfra ved hvert mount (sshfs uden
`-o use_ino`, og encfs ovenpå). Inode-numre sammenlignes derfor kun inden for
ét mount. På tværs af mounts afgør størrelse, mtime og ctime (ctime kan ikke
sættes tilbage). En uændret fil eller mappe får ved tjekket et nyt snapshot med
dette mounts inode-nummer, som flusherens inode-tjek så bruger. (En tidligere
version prøvede at opdage omnummereringen med en `backing-probe`-fil, men sshfs
gav den samme nummer igen. Filen slettes nu ved start.)

Backings med 1-sekunds tidsstempler (sshfs) kan ikke se en ændring, der sker i
samme sekund, som cachen sidst så filen eller mappen, hvis størrelsen er den
samme.

`-offline` slår tjekket fra, så cachen bruges uden at spørge backing.

## Eviction

Cachen holdes under `-cache-size` (standard: halvdelen af den frie plads i
CACHE ved start plus det allerede cachede). Hvert halve sekund tjekkes det;
er grænsen overskredet, fjernes data, til cachen er nede på 90 %. LRU over
extents (16 blokke). Rene blokke fjernes med `FALLOC_FL_PUNCH_HOLE`, men kun
blokke, der helt ligger under `backingSize` og derfor kan hentes igen; dirty
blokke røres aldrig.

## Kontrolmappen `/.cachefs`

Skjult i listings (navnet kan ændres med `-ctl-name`). Læs filerne med `cat`:

| Fil | Virkning |
|---|---|
| `sync` | Blokerer til alt er skrevet til backing; virker også under pause. Svarer `ok` og tiden |
| `flush` | Starter skrivning af alt der er journaliseret indtil nu, i baggrunden; returnerer straks |
| `pause` | Sætter skrivning til backing på pause (bevares over umount/mount) |
| `resume` | Genoptager |
| `status` | Version, pause, flushing, ventende operationer og filer, alder, dirty/cachede/hentede/uploadede bytes, evictede blokke, fejl, igangværende operation med varighed og upload-fremdrift, udførte/kørende/komprimerede operationer, oversprungne uploads, inode-ændringer i backing, operationer pr. sekund |
| `version` | Version af den kørende cachefs |
| `stacks` | Goroutine-dump (til fejlrapporter) |

Indholdet laves ved `open` og læses med direct I/O. Nogle kerner og værktøjer
stoler alligevel på størrelsen, så `status`, `version` og `stacks` viser deres
rigtige størrelse; handlingsfilerne viser 0, så `stat` ikke udløser dem.

Pause gælder kun skrivning. Læsning af ikke-cachede blokke henter stadig fra
backing.

## Logning og version

Loglinjer har ISO 8601-tidsstempler. Under flush logges fremgangen hvert 30.
sekund (operationer, uploadede MB, antal tilbage). Er der ingen fremgang, og
har en operation kørt i over 30 sekunder, logges den længst kørende med en
advarsel om, at backing er langsom eller hænger. Kører ingen operation, mens
der venter nogle, og holder læsere stier i backing, logges hvilke. SIGUSR1
skriver et goroutine-dump i loggen.

Versionen er tallet i `VERSION` (YYYYMMDD for dagen, eller næste ledige tal),
som `make bump` sætter, og som Makefile bygger ind i binæren. Uden det bruges
git-revisionen. Den vises af `cachefs -version`, i `/.cachefs/version`, i
`status` og i loggen ved mount.

## Kørsel uden root

* Cachefiler har altid mindst `u+rw` (mapper `u+rwx`), så dæmonen selv kan
  skrive. Den rigtige mode og ejer gemmes i meta-headeren (override) og vises i
  `stat`; kernen håndhæver dem via `default_permissions`.
* Fifos, sockets og devices, som ikke kan oprettes, repræsenteres af en tom fil
  med den rigtige type i override.
* `chown`, `mknod` og `setxattr` mod backing, der fejler med EPERM (eller
  ENOTSUP for xattrs), logges og springes over.

## Krav til filsystemerne

**Backing:** almindelig POSIX. Hardlinks, xattrs, `chown`, `mknod` og
`RENAME_EXCHANGE` bruges kun hvis de findes; ellers får frontend samme
begrænsning. Stabile inode-numre er ikke et krav (se *Tjek efter remount*).

**Cache:** hardlinks (til `<ino>.d`). Ønskeligt: sparse filer, hole-punch og
btime (`statx`). cachefs bruger `/proc/self/fd` til at finde en åben fils
nuværende sti og til at lave `<ino>.d`, så det kræver Linux.

## Testet

Testsuiten (`go test ./internal/cfs/`) monterer rigtige FUSE-filsystemer og
sammenligner bl.a. tusindvis af tilfældige operationer (skriv, læs, truncate,
create, unlink, mkdir, rename af filer og mapper, rename over eksisterende
filer, rmdir, hardlinks, append, sync, genmount, eviction) med en almindelig
referencemappe – både frontend og backing efter sync. Andre tests dækker bl.a.
mange indlejrede renames under pause (komprimering, med og uden genstart),
tjek af filer og mapper efter remount, append efter ændring i backing, at en
slettet åben fil ikke uploades, at en udskiftet backing-fil opdages ved upload,
og baggrundslistning af mapperne over en åbnet fil. `make test-long` kører de
tilfældige tests med 40 seeds.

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
* **Backing med ustabile inode-numre** (sshfs): her sammenlignes inode ikke ved
  tjekket efter remount, så en fil, der er udskiftet med en med samme
  størrelse, mtime og ctime, opdages ikke.
* **Første ændring i en stor, ulistet mappe** lister hele mappen fra backing.
* **Komprimering** slår kun renames sammen; f.eks. create efterfulgt af unlink
  afspilles stadig mod backing.
* **Metadata evictes ikke** – kun fildata. Pladsholdere for meget store træer
  bliver liggende.
* **Uden hole-punch** kan eviction ikke frigive plads (logges). Fallback, der
  smider hele filer ud, mangler.
* **Navnerumsoperationer** er holdbare efter journalens fsync (ved `fsync` og
  hvert 2. sekund), ligesom POSIX ikke lover mere uden fsync af mappen.
* **Passthrough** (kernen læser direkte fra cachefilen) er ikke lavet. Det kræver
  CAP_SYS_ADMIN og kan kun bruges til læsning af fuldt cachede filer.
* **FUSE writeback-cache** er ikke slået til (go-fuse udstiller det ikke).
