# Segno: requirements

This document states what Segno must do, as testable requirements. Where a requirement needs detailed server behaviour,
[api/behaviour-rules.md](api/behaviour-rules.md) holds the rules (BP ids). The wire contract is
[api/api-v1.md](api/api-v1.md), which the apps are built against. It has no endpoints to manage users or to change the
library or the config (contract §3.5).

Scale assumed everywhere: a few users sharing one library, a few devices each, ~30 000 songs (~3 000 albums), one Linux box, a VPN.

## 1. High-level requirements

| Id | Requirement | Affects |
|---|---|---|
| REQ-FS-01 | The one library root belongs to Segno. With an `inbox` configured (required), Segno moves album folders from the inbox into the library, renames, creates folders and deletes its trash, but **never opens an existing file for writing** (no tag or content change), so hardlinked originals stay as they are; a changed file is always a new file renamed into place. Everything the server produces (database, covers, fetched artwork, transcodes) lives in its own data directory. | all; BP-COV-03, artwork, RG |
| REQ-TAG-01 | Tag overrides come from **one JSON file per directory** that describes the album in that directory (the sidecar, REQ-TAG-04). | BP-TAG-01/02 |
| REQ-TAG-02 | The sidecar MAY carry a unique album id (`album.id`, see REQ-ID-01). | BP-ID-02 |
| REQ-TAG-03 | An invalid sidecar is ignored as a whole and reported as a scan error; the album falls back to its embedded tags. Invalid = not UTF-8 JSON, not an object, larger than 1 MB, or `version` missing or not `1`. A known field with a value of the wrong type is dropped with a scan warning (numbers and booleans are accepted as strings). Field names are matched exactly (no case folding); a field Segno does not know is ignored with a scan warning, so a typo shows up; nothing inside `extra` is looked at. | BP-TAG-02, BP-SEC-02 |
| REQ-TAG-04 | **Sidecar file:** `segno.json` in the album directory (or a disc subdirectory, §1.2); other file names are ignored like any file. It describes the **album only**; songs (titles, track and disc numbers, credits) come from the file tags alone. Format: `{"version": 1, "album": {"id", "releaseType", "year", "name", "credits": {"artists": [{id, name}], "with": [{id, name}], "composers", "conductor", "dj", "producer", "remixedBy"}, "tags": [..], "edition": {"confirmed", "title", "catalogueNumber", "recordLabel", "media", "year"}}, "extra": {…}}`. Template: `docs/templates/segno.json`. Mapping in REQ-TAG-06. Stale per-file entries do not exist in this format; a removed file simply leaves the library, and the album's track count follows the files present. `segno check-sidecars <dir>…` checks every sidecar read-only. | BP-TAG-02 |
| REQ-TAG-06 | **Sidecar mapping.** `id` → album id (album match rule 1; numbers as decimal strings); `name` → album name; `credits.artists` → album artists, matched by their `id` first (so every spelling with the same id is one artist, named as in the file), else by name (BP-ID-03); `credits.with` → guest artists: the album is listed on their artist pages with `appearsOn: true`, they are not album artists; the other credit roles and `edition.confirmed` are read by no one; `year` → album year (the original release; drives year, releaseDate and originalReleaseDate); `releaseType` (a number) → `releaseTypes`: 1 Album, 3 Soundtrack, 5 EP, 6 Anthology, 7 Compilation, 9 Single, 11 Live, 13 Remix, 14 Bootleg, 15 Interview, 17 Demo, 18 Concert Recording, 19 DJ Mix (the tracker's numbering); another value is stored as `Unknown` (served `unknown`) with a scan warning; Compilation and Soundtrack also set `isCompilation` and make the album artist Various Artists, over `credits.artists` (songs keep their track artists); `tags` → `genres` (dots become spaces, each word capitalised: `kawaii.metal` → `Kawaii Metal`); `edition.title`, `edition.year` → `edition`; `edition.recordLabel`, `edition.catalogueNumber` → `recordLabel`, `catalogNumber`; `edition.media` → `media`. `extra` is space for the user's own scripts: Segno never reads it. Empty or missing values leave the tags in charge. **The description wins over the tags for the album**: album artist display and links come from it; songs keep their own titles and track numbers from the tags; on a compilation they also keep their credited `artistName`, on any other album a song's `artistName` is the album's. | contract §4.5 |
| REQ-TAG-07 | **Disc numbers**. The server assigns every song of an album a disc number, stored in its database only (never written to files, REQ-FS-01). The first rule that yields a **consistent** numbering wins. Consistent = every file has a number ≥ 1, no two files share disc + track number (files without a track number never clash), and when the album's files are in more than one directory, each directory maps to one disc and the directories' discs are exactly 1..N. Rules: (1) the `DISCNUMBER` tag: its leading number, else a disc marker in it (`1/2` → 1, `Disc 2` → 2); (2) files in more than one directory: the disc marker in the directory name (`CD 2`, `Disc2`, `disk-3`); (3) all files in one directory and no track number used twice: all disc 1; (4) the disc marker in the `ALBUM` tag (`Album CD2` → 2); (5) last resort: group by directory (relative path, the album directory itself included) or, in one directory, by `ALBUM` tag, and number the groups 1..N in case-insensitive alphabetical order, with a scan warning. If rule 5 has nothing to group by (one directory, no `ALBUM` tags), or disc + track still clash after it, the files keep the numbers they have (else disc 1) with a scan warning; the server still plays such albums. Disc marker: `CD`, `Disc` or `Disk` followed by a number, case-insensitive, anywhere in the text, optionally separated by space, `_`, `.` or `-` (`\b(cd\|dis[ck])[\s_.-]*(\d+)`). `discTotal` is the number of discs found. A track number is the leading number of `TRACKNUMBER` (`02/10` → 2). | §1.2 scan unit; contract `discs` |
| REQ-TAG-05 | Tag mapping: embedded tags map to the object fields as in the table in §1.1. | BP-TAG-03, contract §4.5 |
| REQ-SCAN-01 | The server runs on **Debian 13 (trixie)** with the music on local file systems. | BP-SCAN-01, BP-OPS |
| REQ-SCAN-02 | The library is **fully managed by Segno**: only Segno puts albums into it (the inbox), replaces, restores and deletes them, and every such change requests a quick scan of the folders it touched. Nothing else changes the library; there is no file-system watcher. A folder or file that is missing or changed without Segno having done it is **data corruption** (a failing drive) **or a Segno bug**: the scan that finds it writes nothing, the library is **halted** (no imports, no deletes or restores), and every admin page, the Overview first, shows the problems until they are fixed or the admin accepts them (BP-SCAN-05). To find such problems, Segno runs a quick scan of everything at start and once a day (`daily_at`, with the backup): every folder is listed and compared, unchanged folders are not read again. | BP-SCAN-01, BP-SCAN-05 |
| REQ-SCAN-03 | A full scan can be started manually (admin API `POST /admin/scans` and the admin page). Every scan, including change-triggered and scheduled ones, is recorded as a `Scan` with its errors and warnings (contract §3.5); the last 200 scans are kept. | BP-SCAN-01, contract §3.5 |
| REQ-ID-01 | **Album identity** survives file changes: replacing, re-tagging (via sidecar or embedded tags) or re-encoding the files of an album keeps its album id. Detail in §1.2. | BP-ID-02, ADR-04 |
| REQ-ID-02 | **Song ids** survive replacing, moving or re-ripping an album's files where possible, so playlists, queues, ratings, play counts and resume points carry over. Detail in §1.2. | BP-ID-01, BP-PL-01 |
| REQ-RG-01 | The server computes track and album gain (and peaks) itself, without writing them to the files (REQ-FS-01). The album's gain is computed over the tracks the apps see (hidden tracks left out). | BP-TAG-04, §4.5 `replayGain` |
| REQ-RG-02 | Gain precedence: **computed > embedded tags**. The sidecar carries no gain. The server computes gain for every album; tag values are used only until the computation has run (or if it fails, or rsgain is missing). | BP-TAG-04 |
| REQ-UI-01 | The web pages manage the library; music plays in the web player (REQ-UI-02). A simple admin page: scan status, errors and warnings, start quick/full scan, the inbox and trash, hidden tracks, artwork (upload, "Find artwork…", re-fetch), album and artist pages, search by `media:`, `label:`, `genre:`, `year:` and statistics, and a **read-only** view of the settings (settings are edited in the config file, REQ-OPS-01). | contract §3.5 |
| REQ-UI-02 | **Web player.** Every user can browse and play the library in a browser at `/player/`: Home, artists, albums, playlists, search, album ratings, the live queue with its edits (several songs at once too), DJ stations and Play On. Acceptance: a signed-in browser plays an album; another device sees it, controls it and takes the music over, and the other way round; the plays count. No gapless playback. | contract §7.9.14 |
| REQ-OPS-01 | All settings live in **one place**: the TOML config file (environment variables only for the first admin, the config path and secrets such as the tracker key). The admin page shows them read-only. A settings change takes effect at restart. Only what differs per installation is a setting: the library root (with its id), inbox and its settle time, data directory, listen address, server name, artwork providers, transcode cache size, daily scan time, the resume window (`resume_window_minutes`, default 10), and `gain = false` to turn computed gain off (test servers that rescan often). Everything else (lease timings, ignored articles, worker counts) is a constant in code. | BP-OPS-04, contract §3.5 |
| REQ-OPS-02 | Backup = the config file plus a consistent copy of the database made with `VACUUM INTO` (an admin command, `segno backup <file>`, also run daily); the data directory's caches (covers, transcodes, artwork) can be rebuilt. Everything that must survive a restore (server id, ids, user data, artwork results, uploaded playlist covers) is inside the database. At start the server reconciles the database with the data directory: a missing album or artist artwork file (provider result or upload) in `artwork/albums/` resets that item's result to "not fetched", and a missing `artwork/albums/` directory stops the start. A forgotten password is reset with `segno passwd`. Migrations are on: every schema change is a new numbered file, an applied file is never edited, a copy of the database is made before each migration, and a newer database is refused (ADR-03). | BP-OPS-03, ADR-03 |
| REQ-TOOL-01 | Use proven Linux tools where they fit (ffmpeg for decoding and transcoding, ImageMagick 7 for images, rsgain for loudness); prefer a good native Go library where one exists. Tools are found on `PATH`, their versions are logged at start and shown on the admin page. Minimum versions = what Debian 13 ships: ffmpeg 7.1 with libopus 1.5, ImageMagick 7.1.1 (`magick`; cover renditions, accents and window colours need IM 7, only generated playlist pictures fall back to IM 6 `convert`), rsgain 3.6 (`custom` mode with `-O`), all checked at start. Install: `apt install ffmpeg imagemagick rsgain`. Missing ffmpeg: the server refuses to start. Missing rsgain: gain from tags only (REQ-RG-02). Missing ImageMagick: covers are served as `original` only, no renditions, no accents, no window colours. Each degraded mode is shown on the admin page. | BP-TAG-07, BP-TX-01, BP-COV-04, ADR-10 |
| REQ-ART-01 | **Artwork is external to the scan.** The scan reads only music: no `cover.*`, embedded art or `artist.*`. Every album cover and artist image comes from an artwork provider; providers are built into Segno (`local`, `deezer`, `itunes`, `tracker`) and listed per kind in the config file (`[[artwork.album.provider]]`, `[[artwork.artist.provider]]`, role `main` or `fallback`). Every main provider is asked, Segno scores the candidates and keeps the best; placeholders count as nothing; fallbacks are asked only when no main delivered. The winning provider, score and scan detection are stored and shown in the picture menu. Providers and their rules: [artwork-providers.md](artwork-providers.md). Without a configured provider nothing has artwork; the start log and the admin page's "Degraded" line say so. | BP-COV-01, BP-COV-02, BP-COV-06 |
| REQ-ART-02 | **What a provider gets and when Segno asks.** A provider gets everything Segno knows (names, year, sidecar ids both ways, the album folder read-only, an artist's other spellings as `aliases`). Segno asks an album once, when it is new (a changed album keeps its artwork), and an album artist once (never Various Artists, never track or guest artists). "None" and errors are final until a re-fetch; "Re-fetch" (one item, or all in a state) on the admin page asks again. Each provider pauses after each request (2 s; none for `local`); the pauses are constants in code. A new or replaced image in an album folder, or new embedded art, is not noticed without a re-fetch. | BP-COV-02 |
| REQ-ART-03 | **Artist images never come from the music folders and never from an album cover**; an artist without a provider image has none. | BP-COV-02 |
| REQ-ART-04 | **An image uploaded on the admin page wins over every source**, for albums, artists and playlists, until it is removed. "Find artwork…" on the album and artist pages asks every provider and the admin picks; the pick counts as an upload. | BP-COV-03 |
| REQ-FMT-01 | FLAC is the required format. Other formats are supported when go-taglib and ffmpeg handle them at no extra cost (MP3, M4A, Ogg Vorbis/Opus, WAV, AIFF, WavPack; the scanner also takes `.mp4`, `.aac`, `.alac`, `.oga`, `.ape`, `.mpc`, `.dsf` and `.wma`). | BP-LIB-01 |
| REQ-Q-01 | Each user has **one live queue**, which every device shows and controls (REQ-CONN-01). Only Segno creates queues: playing an album, playlist, artist or songs makes a new queue live, Clear / New Queue makes an empty one live, and the previous queue stays in the Queues list, where `switch` makes it live again (the only undo). Each station keeps one hidden queue per user, which choosing the station continues at its place. | contract §7, §7.9; BP-Q-02, BP-CONN-05, BP-CONN-34 |
| REQ-CONN-01 | **One live queue, shown live.** Every app always shows the user's live queue, live: the list, the current song, the position, play/pause, the playing device and ratings. Nobody picks a queue per device. Acceptance: a change on one device (an edit, a track change, a pause) shows on the other without a reload; two devices never play different music at the same time. | contract §7.9.3; REQ-Q-01 |
| REQ-CONN-02 | **Every control acts on the playing device.** Play, pause, next, previous, seek, tapping a track, playing an album, playlist or DJ station, adding or removing tracks: from any device, they change the live queue and the device that plays it follows. Acceptance: a control pressed on the device that is not playing changes what the playing device plays, and never moves playback. | contract §7.9.5, §7.9.6; BP-CONN-15 |
| REQ-CONN-03 | **Playback moves only on purpose:** through the output menu, or by an explicit "play here" (Android Auto: a play started in the car means the car). Acceptance: no other control, app launch or app coming to the front moves playback to another device. | contract §7.9.7; BP-CONN-02, BP-CONN-03 |
| REQ-CONN-04 | **Play goes where the music last was.** Segno decides: while the device that played last is online and playing, or paused less than 10 minutes ago, Play resumes it there; otherwise Play plays on the device where it is pressed. Acceptance: every app shows where Play will go, and Segno tells them when that changes. | contract §7.9.7; BP-CONN-01 |
| REQ-CONN-05 | **DJ stations from any device.** Stations are started, skipped and disliked from any device and play on the playing device. Segno does all station work: picking albums, refilling, skip, dislike. Acceptance: no app picks, appends or refills station albums itself. | contract §7.9.5; REQ-DJ-01, BP-CONN-11 |
| REQ-CONN-06 | **Album ratings are live.** Acceptance: an album rating change on one device shows on the other at once. | contract §7.9.10 |
| REQ-CONN-07 | **Segno moves leases; clients only play.** Segno grants, moves and revokes leases; a client gets its lease in a command answer or in `queue.command`. Acceptance: a Connect client never creates a queue for Play, never writes queue items and never asks for a lease. | contract §7.9.4; BP-LEASE-01…03 |
| REQ-CONN-08 | **The apps can show what follows.** The live view says which station Segno switches to when the live queue ends, or that nothing follows. Acceptance: with "Continue with Liked" set, every device sees `endOfQueue` Liked on a plain queue without repeat, `null` on a DJ queue, with repeat, after Stop is set (sent at once), and on a finished queue. | contract §7.9.3, §7.9.12 |
| REQ-CONN-09 | **The apps can tell a paused device from a lost one.** The live view keeps the last player while it is offline and says whether it plays, paused on purpose or dropped while playing, and since when; it goes once another device plays or the queue is finished or cleared. Acceptance: a phone that stops heartbeating while playing shows `dropped` after its lease expires and stays shown; one that paused shows `paused`; the Play outcomes of every case are the same (REQ-CONN-04). | contract §7.9.3, §7.9.4 |
| REQ-DJ-01 | **Auto-DJ:** the server feeds the apps one album at a time from built-in stations ("Unrated" unrated, "Liked" rated 3 stars or more, "Calm" and "Energy", REQ-DJ-02), remembering what it served and what was skipped. Segno starts, refills, prunes and skips stations (REQ-CONN-05, BP-CONN-11); stations report their `albumCount`. **A station never runs dry:** an empty station falls back to Liked, an empty Liked plays a random album. What follows a plain queue is the user's end-of-queue setting (Stop or a station, BP-CONN-04). **Dislike per station:** the user can take an album off one station for good (undo-able, via the API and `segno autodj-dislike`; the web album page shows no Auto-DJ controls); other stations may still pick it. | BP-DJ-01, contract §10.1 |
| REQ-DJ-02 | **Calm and Energy stations, judged by dislikes.** The user's per-station dislikes are the only judgement; there is no album mood. An album the user has disliked on neither Calm nor Energy is **not judged yet** and its tags decide; once it has a dislike on either, only the dislikes decide. **Calm** (id `calm`): rating ≥ 3, not disliked on Calm, and judged or (not judged and no *harsh* tag on the album and none on any non-removed album of its album artists, Various Artists aside). **Energy** (id `energy`; normal rock and metal too): rating ≥ 4, not disliked on Energy, and judged or (not judged and no *calm* tag on the album). So a not-judged plain rock album plays on both, an album with only an Energy dislike plays on Calm whatever its tags, one with only a Calm dislike plays on Energy (if 4 stars or more), one with both on neither; 3 stars is never on Energy. Harsh tag: contains death, black, grind, thrash, sludge, punk, extreme or groove metal, or ends in "core" except score/slowcore; `-`, `.` and `/` read as spaces. Calm tag: a tag without "metal" that contains jazz, fusion, ambient, post rock, progressive rock, art rock, space rock, psychedelic, krautrock, shoegaze, slowcore, folk, acoustic, blues, soul, country, bluegrass, singer songwriter, classical, neoclassical, piano, soundtrack, score, trip hop, downtempo, new age, lounge or chillout (same normalisation). An existing library is judged in bulk with `segno autodj-dislike` for both stations (install.md). | BP-DJ-01, contract §10.1 |
| REQ-PL-01 | Playlists, with editing through the clients (API); no playlist editing on the admin page. One exception: there a user can set (JPEG/PNG, at most 10 MB) or remove the picture of a playlist of their own. | contract §5.3 |
| REQ-SEC-01 | The server runs on the local network and is reachable from outside only through a VPN. It serves **plain HTTP**; no built-in TLS. HTTPS, if wanted, is a reverse proxy in front. Login over HTTP is always allowed. Security stays proportionate: bearer device tokens, hashed passwords and a sign-in rate limit per address (cheap); media tickets are not built. | contract §2.9, §14; BP-AUTH-03, BP-AUTH-05, BP-AUTH-13, BP-OPS-01, BP-TKT-01 |
| REQ-ACC-01 | Accent colours are computed by the server and are the same for every client; Segno's code is the reference. ImageMagick decodes the cover's original at full size to sRGB (ICC profiles honoured), Go premultiplies and downsamples to 32×32, and the sampler and selector pick the colour. Acceptance: the golden vectors (contract Appendix A), and through the whole pipeline the same accent for **at least 90 %** of the fixture covers. Why server-side: every client gets the same colour, and clients can theme instantly without waiting for the picture download. | contract §6.7, Appendix A; BP-ACC-01 |
| REQ-ACC-02 | For an app that paints its whole window in a cover's colours, the server computes a ground, an ink and an accent that fit each other, the same for every client and separate from the accent colour of REQ-ACC-01. | contract §6.9; BP-ACC-04 |
| REQ-LIB-01 | Exactly one library root, set in the config file with an explicit `id` key (so a moved root keeps its library id). Every user sees all of it; there is no per-user library filtering. User data (ratings, stars, plays, album listens and starts) is per user over the shared library (BP-AUTH-06). A root removed from the config makes Segno refuse to start (BP-SCAN-05). Symbolic links inside a root are not followed (scan warning). | BP-LIB-03, BP-AUTH-06 |
| REQ-NEW-01 | `createdAt` ("Recently Added") of an album and its songs: the oldest audio-file mtime in the album's unit directory, capped at the scan time (the managed library has no "first import", and hardlinks keep the originals' times). A resurrected album or song (§1.2) keeps its stored `createdAt`. | contract §4.5 |
| REQ-LIB-02 | **Hidden tracks.** On the admin page the admin hides tracks of an album from the apps; the files stay. Stored in the database only (`songs.hidden_at`, REQ-FS-01). For the apps a hidden song is a removed song (feed `delete`, left out of the album's counts and discs, lists, search, playlists, queues as a missing item); unlike a removed song it is never forgotten. Showing it again is a feed `upsert` with the same id and user data. It stays hidden across rescans, re-encodes and inbox replacements while it keeps its id; a hidden song whose file goes becomes an ordinary tombstone. At least one track of an album stays visible. The admin picks the tracks by hand ("Choose tracks…"; on an album with several discs one box per disc ticks or unticks all of its tracks); Segno suggests nothing. | contract §4.4, §7.2 |
| REQ-LIB-03 | **An artist's mean rating in the API.** The apps can show the mean rating the web artist page shows. Acceptance: for the same artist, `GET /artists/{id}` `meanRating`/`ratedCount` equal the web artist page's "mean rating (n rated)"; only its own albums rated above 0 count. | BP-RATE-01, contract §4.5 |

### 1.1 Tag mapping (REQ-TAG-05)

Embedded-tag names are case-insensitive. The sidecar (REQ-TAG-04/06) does not override single tags; its album description
wins over these fields for the album only.

| Field | Tags read (Vorbis / ID3v2 / MP4) | Notes |
|---|---|---|
| `title`, `titleSort` | TITLE, TITLESORT / TIT2, TSOT / ©nam, sonm | Missing: the file name without extension. |
| `artist`, `artists`, `artistSort` | ARTIST, ARTISTS (multi-value), ARTISTSORT | `artists` wins over `artist` when present; a single `artist` value is not split. |
| `albumArtist`, `albumArtists`, `albumArtistSort` | ALBUMARTIST, ALBUMARTISTS, ALBUMARTISTSORT | Resolved once per album (§1.2): the tag if any file has it, else the shared track artist, else "Various Artists". |
| `album`, `albumSort` | ALBUM, ALBUMSORT | Missing: `[Unknown Album]` (§1.2). |
| `track`, `trackTotal`, `disc`, `discTotal`, `discSubtitle` | TRACKNUMBER, TRACKTOTAL, DISCNUMBER, DISCTOTAL, DISCSUBTITLE | `n/m` forms split. Missing disc = 1. |
| `date`, `originalDate`, `releaseDate` | DATE / TDRC, ORIGINALDATE / TDOR, RELEASEDATE | `YYYY`, `YYYY-MM`, `YYYY-MM-DD`. Album `releaseDate` falls back to `date`; album `year` = year of `releaseDate`, else `date`. |
| `genre` | GENRE | Multi-value, split on `;` (BP-TAG-08). Album genres only when the sidecar has no `tags` (REQ-TAG-06): the values of all its files, each once (BP-TAG-06); songs carry their album's genres. |
| `compilation` | COMPILATION / TCMP / cpil | `1` = true. |
| `releaseType` | RELEASETYPE / MusicBrainz Album Type | Multi-value, split on `;` (BP-TAG-08). |
| `mbAlbumId`, `mbTrackId`, `mbArtistId`, `mbAlbumArtistId` | MUSICBRAINZ_ALBUMID, MUSICBRAINZ_TRACKID, MUSICBRAINZ_ARTISTID, MUSICBRAINZ_ALBUMARTISTID | |
| `replayGain` | REPLAYGAIN_TRACK_GAIN, REPLAYGAIN_TRACK_PEAK, REPLAYGAIN_ALBUM_GAIN, REPLAYGAIN_ALBUM_PEAK; R128_TRACK_GAIN / R128_ALBUM_GAIN (Opus, Q7.8 dB relative to −23 LUFS, converted to RG dB by +5 dB) | Embedded only, and only until computed gain exists (REQ-RG-02). |

Technical properties (duration, sample rate, bit depth, channels, bitrate, codec, exact sample count) come from the audio
stream, never from tags or the sidecar (BP-TAG-05).

### 1.2 Identity (REQ-ID-01, REQ-ID-02)

**Stored ids.** Every id (artist, album, song) is assigned **once**, at first sight, as a random prefixed id (`ar_`, `al_`,
`so_`), and stored. Ids are never recomputed from tags. (Consequence: ids survive any re-tagging, but not a database loss;
REQ-OPS-02 covers that with backups.)

**Scan unit and album grouping.** The scan unit is an **album directory**: a directory that directly contains audio
files, together with every subdirectory below it that contains audio files (any name: `CD2`, `Bonus`, `Live`). Also an
album directory of its subdirectories is:

- a directory without audio files of its own whose subdirectories with audio files all carry a **disc marker** (`CD n`,
  `Disc n`, `Disk n` anywhere in the name, case-insensitive, as in REQ-TAG-07);
- one whose audio subdirectories have no disc markers but are all leaves whose tags say one album: the same `ALBUM` tag
  (disc marker removed) and a different `DISCNUMBER` in each (the first file of each subdirectory is read to decide);
- one that holds a sidecar (`segno.json`) whose audio subdirectories are all leaves, whatever their names and tags (one
  sidecar per album, so a bonus disc without disc marker or disc tags, or discs with their own `ALBUM` names, still join it).

Any other directory with audio files is its own unit. One unit = one transaction = **one album**.

The album name is the sidecar's (REQ-TAG-04/06), else the most common `album` tag of its files with any disc marker
removed together with its brackets and separators (`Album CD1`, `Album (CD 1)`, `Album - Disc 1` → `Album`; on a tie the
longest common prefix of the tied names, trimmed of separators, else the alphabetically first); disc numbers follow
REQ-TAG-07. The album artist is resolved once per album: the `albumArtist(s)` tag if any file of the album has it; else
the track artist if all files share it; else "Various Artists". Missing `album` tag on every file: `[Unknown Album]`;
missing `title`: the file name without extension. The sidecar that applies to an audio file is the one in its own
directory (`segno.json`); for subdirectories, the album directory's file applies to every disc and a subdirectory's own
file wins for its files.

Limit: a directory without audio files whose subdirectories have no disc markers, such as `Album/Studio` + `Album/Live`,
cannot be told apart from `Artist/2001 A` + `Artist/2003 B` unless their tags carry one album and different disc numbers
or the directory holds a sidecar, so each subdirectory is its own album. Give them disc markers, disc numbers or a
sidecar, or move the files.

**Album match.** The library is Segno's own: only Segno moves folders, and it keeps a folder named by its album id. An
album found in a unit keeps:

1. the album with the same `album.id` from the sidecar, if exactly one has it (a free string, not a
   server id; also matches live albums, so two directories may share one album, and a replacement keeps its album);
2. else the album stored for this folder, live or a tombstone (newest first), whatever its name or tracks now: a folder
   keeps its album however much its tracks change (re-rip, remaster, bonus tracks, a different disc layout).

No match = a new album. MusicBrainz album ids and "album artist + name" do not match across folders, and a "live but
gone" album or song is never taken over: a folder moved by hand is a new album (and Segno halts first, BP-SCAN-05, unless
the change was accepted). A second copy of an album in another folder is another album; a duplicate file gets a
`duplicate_of` warning. A second edition kept alongside gets its edition in brackets in the album name, so for Segno it
is another album. After a match the stored match keys are updated to the new values (so a later rename or re-tag matches
again).

**Title key** (song matching only, never shown): the normalised song title (BP-ID-04) with every bracketed group
(`(…)`, `[…]`), a trailing ` - …` part and a trailing `feat.`/`ft.`/`featuring …` part removed. So `My Song (feat. Other
Artist)`, `My Song - 2011 Remaster` and `My Song` share one key. Album names are never shortened this way.

**Song tombstones** (REQ-ID-02). A song whose file disappears is not forgotten: it becomes a **tombstone** for 30 days,
keeping its id, album id, disc, track, title, duration, path, `contentHash`, user data (rating, star, plays), its playlist
entries and resume points. The change feed emits the `delete` at once; clients never see tombstones. An album whose last
song becomes a tombstone becomes an album tombstone the same way (keeping its rating, plays, `createdAt` and resume
point); an artist left without albums or songs becomes an artist tombstone (keeping its rating and artwork result).
Deleted playlists leave a tombstone too, for the feed.

**Song match.** A file the scanner has not seen before takes over the id of a candidate song: a song of its own album or
folder that is a tombstone or lies in the folder being scanned (never one of another album). In order, the first rule
with exactly one candidate wins:

1. the same MusicBrainz track id;
2. the same path, ignoring the extension (file replaced in place, or re-encoded `.flac` → `.opus`), and the same title key
   or a duration within ±3 s;
3. the same `contentHash` (a file renamed within its album);
4. the same album id + disc + track (re-rip, re-encode or remaster of the album), and the same title key or a duration
   within ±3 s;
5. last resort, per album: if exactly one old song and one new file of the album are left unmatched at the same disc +
   track, they match whatever their title and duration.

A rule with several candidates is skipped. A match revives the song: user data, playlist entries and resume points come
back, and the feed emits an `upsert` (plus `userdata` and playlist upserts). After 30 days a tombstone is pruned with its
user data; then its id is removed from playlists and queues (contract §7.2, §8).

This makes a replacement safe: the new version takes the old folder's name, keeps the album, and its files take the old
songs' ids by these rules (the inbox, ADR-13). An inbox import whose sidecar id is already in the library replaces that
album: the old folder goes to `<library>/.trash/` (deleted after 30 days), the album keeps its id, and its songs keep
theirs (matched by disc and track) with plays and ratings.

## 2. Behaviour behind the requirements

[api/behaviour-rules.md](api/behaviour-rules.md) states the server behaviour per area, each rule under
a BP id that names the requirement it implements. Choices that shape several of them:

- Segno serves plain HTTP with HTTP/1.1 keep-alive; no `insecure_transport`, no media tickets (REQ-SEC-01);
  `insecure_transport` stays in the contract's error table but is never sent. Failed sign-ins are rate-limited per
  address (BP-AUTH-03).
- An uncached transcode is streamed to the first requester while it is written to the cache (BP-TX-04).
- Hashed tokens and passwords, path confinement, parser limits and log redaction stay (BP-AUTH-01/02, BP-SEC-01…04).
- Playlist pictures are stored in the database, never in a library root (REQ-FS-01, BP-COV-03, BP-CONN-08).

## 3. Rules in force

Product rules that no requirement above states.

- **Metadata editing stays outside Segno.** A separate tool writes `segno.json`; Segno has no editor.
- **Artist names.** A song shows its album's artists, spelled as the album (the sidecar) says, not the tagged credit text;
  only compilations (Various Artists or the compilation flag) show their track artists. A song links to its album's
  artists and keeps the credit as text; track artists are artists only on compilations. Artist views show album artists;
  `role=all` shows everyone. Artists are matched by `mbArtistId` or the sidecar id, else by the normalised artist key
  (BP-ID-03). An artist with several spellings (one sidecar id) is named by the spelling most of its albums use, the
  newest album's on a tie, each album keeping its own spelling; with the tracker configured, the tracker's name for that
  id is used instead (artwork-providers.md). Artist image requests carry the other spellings as `aliases`. Aliases across
  projects and guests use the sidecar's `credits`; there is no alias table.
- **Playlist objects** in lists and search responses carry no `songIds` (the feed, `GET /playlists/{id}` and playlist writes do);
  `songCount` and `durationMs` stay. Search matches playlist names only.
- **Album plays** are worked out by Segno from song plays (BP-CONN-31); clients send only song plays.
- **Data directory.** What cannot be rebuilt is `segno.db` (with its daily `backups/`) and `artwork/`; `cache/` holds
  renditions and transcodes, made on first request and never in advance. The transcode cache defaults to 2 GiB. Everything
  is on the SSD.
- **Cover renditions** are WebP only, in sizes 192, 472, 960 and 1440 (BP-COV-04, BP-COV-07); `original` is the stored file
  untouched. The album download puts the original into the zip as `folder.<ext>`. After a renderer change, delete
  `cache/covers`.
- **Queues time out instead of being limited** (BP-Q-03): a queue without a lease is deleted when untouched for 2 days if
  finished, else 14 days; the live queue and a leased queue are exempt. A safety cap keeps at most 200 other queues
  (BP-Q-02).
- **One queue per DJ** (contract §10.1, BP-CONN-34). Each station keeps its own hidden queue per user; choosing the
  station continues it where it was (after 12 hours away its current song starts again, stale albums are dropped), so
  the apps show no Resume for a DJ. `GET /queues` leaves DJ queues out unless `station=all`; like any queue a DJ queue
  untouched for 14 days is deleted and its next start is fresh. An album is continued from its resume point, not from a
  queue.
- **Library management.** Album folders (each with a `segno.json`) go into the `inbox`; an album unchanged for the settle
  time (60 s by default) is moved (one rename, same filesystem) to `<library>/<album id>/`, keeping its files, names and
  disc folders. Folder names do not matter; browsing is the web page. A broken sidecar or loose files stay in the inbox,
  logged. A disc folder inside a top-level inbox folder named by a torrent id that has no sidecar first gets the tracker's
  `segno.json` written into that folder, and the discs wait one look, so they group as one album; a tracker failure keeps
  every disc in the inbox. The web page offers browse, album page, zip download (tags from the database written into the
  copy), inbox log and trash restore. Sidecars are not exported.
- **Web page search** supports tags `media:`, `label:`, `genre:` and `year:`; album facts show edition, format, size and
  the date a replaced copy arrived (the first "added" date stays).
- **Genres** are capitalised in the library ("Heavy Metal").
- **Segno Connect has no optional parts.** There is no feature flag and no fallback in the apps for an older Segno.
  Server and apps are released separately; `apiVersions` tells an app whether the two fit (contract §2.6).
