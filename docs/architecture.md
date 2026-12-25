# Segno: architecture

Each section is a short ADR: decision, why, and what would be a reason to revisit it. Requirements:
[requirements.md](requirements.md); server behaviour: [api/behaviour-rules.md](api/behaviour-rules.md);
contract: [api/api-v1.md](api/api-v1.md).

Design goal above all: **small enough for an LLM to hold**, and proportionate: a hobby server, simplest version first
(`AGENTS.md`). One binary, one database file, a handful of packages, few dependencies, external tools for the heavy
media work. Target size: under ~15 000 lines of Go excluding tests.

## ADR-01 Language: Go

- **Decision**: Go, current stable release, modules, no cgo.
- **Why**: one static binary for Linux; HTTP, JSON, concurrency and testing in the standard library; Navidrome (Go) as a
  reference for scanner and Deezer code; LLMs write idiomatic Go reliably.
- **Revisit if**: a required library only exists with cgo and has no tool alternative.

## ADR-02 Process model: one process, external tools

```
            ┌───────────────────────── segno (one Go process) ──────────────────────────┐
 clients ──►│ HTTP API (net/http) ─┬─ library reads ──┐                                  │
 (Android,  │ WebSocket push ◄─────┤  queues/leases ──┼──► SQLite (WAL, one file)        │
  macOS)    │ admin page (html) ───┘  plays/resume ───┘        ▲                         │
            │                                                   │ commit per album (scan) │
            │ inbox / changes ───► scanner ──► tag reader ─────┤ directory               │
            │                                                   │                         │
            │ derived-work workers: gain (2), waveform (1), cover colours (1)           ─┘│
            │ transcoder (on request, single-flight per key, own limit)                   │
            │ artwork fetcher (one lookup at a time)                                      │
            └───────────────────────────────────────────────────────────────────────────┘
                       ffmpeg / ffprobe · ImageMagick 7 (`magick`) · rsgain · artwork sources (Deezer, iTunes, the tracker)

- **Decision**: a single process. Heavy media work runs as child processes with timeouts, under `nice 10`: ffmpeg (decode,
  Opus transcode, PCM for waveforms), ImageMagick (cover renditions with ICC → sRGB, WebP, and the full-size sRGB decode
  for accents and window colours), rsgain (loudness). Artwork providers are built in (ADR-08): HTTP lookups and folder reads in the
  process; `local` runs ffmpeg for embedded pictures.
- **Derived work** (BP-SCAN-04): no job table. Each item records what it was computed for (`rg_for` for album gain,
  `wf_for` for a song waveform, `accent_for` and `window_colors_for` for a cover's colours: content hash plus tool or algorithm version). An item is
  pending when that value differs from the current one, and a failed item (undecodable file, tool error) is stored with
  an empty result and the current value, so it is not retried until a full scan or a version change and a bad file
  cannot starve the rest. The pools are separate and commit independently: 2 gain workers (the fastest setting on
  a hard disk, one album each), 1 waveform worker and 1 cover colour worker. A waveform requested by a client is computed
  alone (one decode) and committed at once. A restart finds the remaining pending items again. ImageMagick renders run
  one per CPU. Cover renditions are rendered on their first request, not as derived work (BP-COV-04).
- **Transcodes** are not derived work: they run on request (ADR-07) in their own pools (2 for streams, 1 for download
  preparation), so a playing client never waits behind the background queue.
- **First-import cost**: the scan reads tags and hashes every file (SHA-256 is needed at
  commit for move detection and the stream ETag), so an album appears in the feed once its files are tagged and hashed
  and the first import fills in over hours (~1 TB of FLAC on a small box), newest directories first. rsgain then reads
  every file once more in the background, and so do the waveforms (every album, newest first; BP-WAV-01).
- **Why**: the tools are better and better tested than any Go reimplementation, crash isolation for free, and the Go code
  stays small. REQ-TOOL-01.
- **Revisit if**: process start-up cost dominates (unlikely at 30 000 songs).

## ADR-03 Storage: SQLite, one data directory

- **Decision**: SQLite in WAL mode via `modernc.org/sqlite` (pure Go). One writer connection used by a single
  goroutine-owned write path; a small pool for reads. Schema as numbered SQL files embedded in the binary, applied in
  order at start (`PRAGMA user_version`).
- **Migrations**: a schema change is a new numbered file, existing files are never edited, and data-directory changes
  need upgrade code. The files start at the baseline `0042_baseline.sql`; the schema is held by
  `internal/store/testdata/schema.golden`. A fresh database runs the baseline and the files after it, a database at
  42 or later runs only the files it has not applied, one at 1–41 is refused ("database schema N is older than this
  binary's baseline 42 and cannot be upgraded"). A database with a higher
  `user_version` than the newest embedded file is refused ("database schema N, this binary knows M: install a newer
  segno or restore a backup"). Before pending migrations run on an existing database, a `VACUUM INTO` copy goes to
  `backups/pre-migrate-<from>-to-<to>-<UTC>.db`.
- **Data directory** (the only place the server writes, REQ-FS-01; all of it on the SSD, what cannot be rebuilt kept
  apart from caches):

  ```
  segno.db          live database (never copied directly: WAL)
  backups/          segno-YYYY-MM-DD.db, written daily at daily_at time with VACUUM INTO, last 7 kept   → back up
                    pre-migrate-*.db (before a schema migration), pre-upgrade-<version>.db (the .deb's preinst): never pruned
  artwork/albums/   <coverId>.<ext>: every cover's source bytes: folder covers, provider and uploaded images, artist images → back up
  cache/covers/     <coverId>/<size>.<renderer>.webp renditions                                          → rebuildable
  cache/transcodes/ Opus, LRU, transcode_cache_mib (default 2 GiB)                                        → rebuildable
  ```

  Uploaded playlist covers live in the database. The server id, all ids, user data, artwork results, waveforms (808
  bytes each), accents and window colours live in the database. There is no server secret and there are no media tickets (BP-TKT-01).
- **Backup** (REQ-OPS-02): `segno backup <file>` runs `VACUUM INTO`, which is safe while the server runs; the server
  also writes one copy a day into `backups/`. A backup of `backups/` + `artwork/` + the config file is complete: config
  file + that copy = everything that cannot be rebuilt. At start the server reconciles the database with the data
  directory (an album or artist artwork file that is missing from `artwork/albums/` is reset to "not fetched"; a missing `artwork/albums/` directory stops the start).
- **List indexes**: one covering partial index per list table (`artists_list`, `albums_list`, `songs_list`) plus
  `songs_id_live_dur`, pinned with `INDEXED BY` in the list, count, library and feed SQL (`internal/catalog`). No
  `ANALYZE`: the plans never depend on statistics. The alternative, per-sort indexes chosen by the planner
  with `ANALYZE` (on migration, at start and after scans), measured faster on the default sorts when the statistics were
  fresh (about 1.7 ms against 4.5 ms for 100 songs), but statistics taken on empty tables (the migration of a new
  install) made album lists take 1 to 10 s and the change-feed catch-up 1.4 s, and its starred and `year=` lists
  stayed slower than with no index. The pinned indexes measure the same in both states and are 3 to 7 times faster
  than no list indexes on every list (synthetic library: 2,200 albums, 23,500 songs; harness
  `internal/catalog/listbench_test.go`, `SEGNO_LISTBENCH=1 go test ./internal/catalog -run TestListBench -v`).
- **Why**: one file to back up, transactions for "commit per album directory", fast enough by orders of magnitude for one
  user.
- **Revisit if**: never, for this scale.

## ADR-04 Library: scanner, tags, identity

- **Tags**: `go-taglib` (TagLib compiled to WebAssembly, run by wazero; no cgo; the library Navidrome uses) for tags and
  audio properties of all formats. FLAC `STREAMINFO` is read directly for the exact sample count. The sidecar
  (`segno.json`; REQ-TAG-04) describes the album only (name, artists, guests, year, release type, tags, edition) and wins
  over the album's tags (REQ-TAG-06); songs come from their file tags alone. Genres are the sidecar's tags, else the files' GENRE tags (BP-TAG-06). A file that is
  gone becomes a tombstone and the album's `songCount`/`discs` count only the files present (never `tracktotal`).
- **No watcher** (REQ-SCAN-02): the library is fully managed by Segno, so every change is Segno's own (an import,
  replacement, restore or delete, or a served file whose size or mtime no longer matches) and requests a quick scan of
  the folders it touched (trigger `change`). Anything else that goes missing or changes is corruption or a bug: the
  startup scan and the daily check at `daily_at` (trigger `daily`, a quick scan of everything) find it, halt the library
  and show it on every admin page (BP-SCAN-05). Full scan: manual only (REQ-SCAN-03).
- **Scan unit** (requirements §1.2): an album directory with all its audio subdirectories (disc folders) = one album =
  one transaction; disc numbers by REQ-TAG-07. The transaction writes songs, albums, artists and tombstones, sets their
  `changed_seq` and bumps the generation. All file I/O (tags, hashing, stat) happens before the write transaction opens,
  so heartbeats never wait on a scan. A missing or empty root aborts without deleting; anything missing that Segno did
  not move itself halts every scan and import until it is back or the admin accepts it on the web page (BP-SCAN-05). The
  root's own loose files are a unit of their own. Every scan (manual, change, startup, daily) writes a `Scan` record with
  errors and warnings (REQ-SCAN-03), visible through the admin API. Streaming stats the file first; on a size/mtime
  mismatch with the database it answers `503` + `Retry-After` and queues a quick scan of the directory.
- **Identity** (REQ-ID-01/02, requirements §1.2): ids are random, prefixed, assigned once and stored. An album keeps
  the sidecar's `album.id`, else the album stored for its folder (live or tombstone, whatever its name); a song is
  matched only among its album's and folder's songs by MB track id, path without extension (+ title/duration),
  `contentHash`, album id + disc + track (+ title/duration), single leftover per disc + track, in that order. There is
  no moved-folder matching: only Segno moves folders; a duplicate copy gets new ids and a warning. A folder keeps its
  album id whatever the album is named now; a sidecar `album.id` that matches another live album wins. A removed song or album becomes a tombstone for 30 days (the feed emits `delete` at once); a match revives it
  with its user data, playlist entries and resume points. Pruning a tombstone (daily) removes its id from playlists,
  queues (one version step each, ADR-06) and resume points.
- **Hidden tracks** (REQ-LIB-02): a hidden song sets `hidden_at` and `removed_at` together, so every client query, the
  feed and the album/artist refresh treat it as a tombstone with no change. The scanner side uses
  `library.FilePresent` (`removed_at IS NULL OR hidden_at IS NOT NULL`) wherever it means "the file is there" (identity
  candidates, unit songs, duplicate check, removal); `writeSong` keeps `removed_at` of a hidden song, and `Prune` skips
  hidden songs. A hidden song whose file goes, or whose album loses all visible songs, drops `hidden_at` and becomes an
  ordinary tombstone. The admin chooses by hand which tracks are hidden.
- **Sorting and letters**: at scan time each artist, album and song gets a `sort_key` blob from `golang.org/x/text/collate`
  (root collation) over its `sortName`, and a `letter` column (BP-LET-01). Lists sort by `sort_key`; Album and
  Artist carry both as `sortKey` and `letter`. Artist `sortName` comes from the name; `ARTISTSORT` tags are not read for artists.
- **`createdAt`** (REQ-NEW-01): the oldest audio-file mtime in the unit directory, capped at now; revived entities keep
  theirs.
- **Gain** (REQ-RG-01/02): computed per album as part of the derived work; until then tag values are served. rsgain in
  scan-only mode, `rsgain custom -a -s s -O -q <files of one album>` (`-s s` = write no tags, `-O` = tab-separated results
  on stdout). The tag-writing modes (`-s i`, `-s d`) are forbidden; a test asserts the files' mtime and hash are unchanged
  after a gain job (REQ-FS-01). Without rsgain the server stays on tag gain (REQ-TOOL-01).

## ADR-05 Change feed, HTTP API and push

- **Change feed** (BP-FEED-01/02): no change-log table. One global counter; every content row, userdata row and tombstone
  carries the `changed_seq` of its last write, set in the same transaction. A cursor is a `changed_seq`. Snapshot: record
  the head, page through all live rows in id order, then replay `changed_seq > head`. Incremental: `WHERE changed_seq >
  cursor ORDER BY changed_seq`. Tombstones exist for songs, albums, artists and playlists; pruning records
  `pruned_through_seq`, and a cursor below it → `410 cursor_expired`. `segno backup` writes a fresh random `feed_epoch`
  into the copy; cursors carry the epoch, and a cursor with another epoch gets `{op: "reset"}`.
- **Generation**: bumped by content commits only (new, changed or removed artists, albums, songs, playlists). Derived data
  (gain, renditions, accents, window colours, waveforms) changes `changed_seq` (so the feed carries the new values, one album unit at a
  time) but **not** `generation`, so paged lists do not restart while the background work runs.
- **HTTP**: `net/http` with the standard router patterns (`GET /api/v1/albums/{id}`), `encoding/json`, no web framework.
  One package per contract area. Problem+JSON errors from one helper. gzip for JSON over 1 KB (BP-OPS-02).
- **ETags** (BP-ETAG-01): one middleware hashes the response body for every JSON `GET` and answers `304` on match.
  Queues and playlists use `"<version>"`, the feed uses the head cursor.
- **Search** (BP-SEARCH-03): an in-memory slice of folded names (~35 000 entries) rebuilt lazily on the next query after a
  scan commit or a playlist write; a query is a linear scan plus the BP-SEARCH-02 ranking. No FTS5.
- **Push**: WebSocket only (`github.com/coder/websocket`); no SSE. One hub goroutine and one ring buffer (1000 events
  / 10 min) for the whole server; each event names its user (or everyone) and device, and a replay sends a connection
  only its own. Event ids are `boot << 32 + n`, with `boot` a persisted
  counter in `meta`, so a `since` from before a restart is never inside the buffer and gets `resync`; `hello` and
  `resync` carry the latest id. `library.changed` comes from a hook after every feed commit, debounced to at most one
  per 2 s, carrying the latest cursor.
- **Plain HTTP** (REQ-SEC-01); TLS only via a reverse proxy.
- **Contract tests**: no hand-written OpenAPI file (it would be a second copy of api-v1.md that drifts). Response types are
  Go structs; golden JSON files under `testdata/contract/`, reviewed against api-v1.md, are compared in handler tests.
- **Plays and resume points**: plays count on tombstoned songs too (`unknown_song` only for ids the server never knew); a
  play's artists are the song's track and album artists. A resume point's ETag is its `updatedAt` in ms (optional
  `If-Match`); the list cursor is an offset (≤ 500 points); a point whose target is removed keeps `target: null` until
  pruning.

## ADR-06 Queues and plays

- **Decision**: queue rows in SQLite with `version`; every write is `UPDATE … WHERE id = ? AND version = ?` inside a
  transaction, so two writes with the same `If-Match` cannot both succeed. Correctness comes from the database check; the
  in-memory part only adds timing. Who may write and who plays is ADR-16.
- **Removed songs in queues** (contract §7.3): items stay while the song is a tombstone (they work again if it is revived);
  when a tombstone is pruned, the server removes that id from every queue in one version step per queue, keeping
  `currentIndex` on the same item (or the next one), and emits `queue.updated`. Queue pruning (forgotten song ids, queue
  retention, §7.8) runs after the daily tombstone pruning.
- Tests: deterministic tests with an injectable clock, plus the race detector.

## ADR-16 Segno Connect

- **Spec**: contract §7.9;
  requirements REQ-Q-01 and REQ-CONN-*; behaviour BP-CONN-*.
- **Why**: if each app created queues, took leases and decided itself where Play goes, two queues could be live at once and
  the rules would differ from app to app. So Segno owns the rules and the apps render and obey.
- **Decision**:
  - **One live queue per user.** `live_state` holds the live queue, the last player and when it paused, written in the
    same transaction as the queue write that changes them. Every device shows it from `GET /live` and the one event
    `live.updated`. Only Segno creates queues (`load`, `new`) and makes them live in the same step; each station has one
    hidden DJ queue per user (BP-CONN-34). The live view carries `endOfQueue` and a `lastPlayer` with `state` (`playing`, `paused`, `dropped`)
    and `since`. What the Play rule reads (`live_state.last_player`, `paused_at`: the resume window) and what is
    displayed (`player_state`, `player_since`) are separate columns, so the display can say "dropped" and outlive the
    window without moving any Play outcome; the display is cleared when the live queue is finished or cleared, the
    rule's fields are not.
  - **Segno makes and holds leases.** A lease is columns on the queue row; only Segno grants, moves and revokes it; a
    grant ends every other lease of the user. It lasts 70 s after the holder's last write (heartbeat every 30 s); expiry
    is applied at the start of every write transaction and by one timer, and never sends `stop`. A pause ends the
    lease; the paused device stays the last player for the resume window (10 min, `resume_window_minutes`) and resumes
    with a fresh lease. The expired lease is remembered, for online and offline holders alike, so a late
    write with the old `leaseId` gets the lease back while the queue is still live, nobody holds a lease and nobody else
    played (BP-CONN-10, BP-CONN-23); else it gets `409 lease_lost`. Because an online holder may play without a lease,
    a grant to another device sends `stop` (`leaseId` = the expired lease, the grant's reason) to an online device that
    still has one remembered, and the memory is then forgotten. A grant forgets every remembered expired lease of the
    user; every action that stops a lease holder (`new`, sign-out, revoke, queue delete) also ends a remembered expired
    lease; plays and album listen time count across an expiry whose lease comes back; a holder's first heartbeat sets
    `playedBy`/`playedAt`. The end-of-queue revert keeps `stop {expired}` (an unanswered start of Segno's).
  - **Play rule** (BP-CONN-01): Play goes to the last player while it is online and holds the lease or paused inside
    the window, else to the device that pressed it (`play_here`, the lease in the answer). A device that cannot play
    (the web pages) never gets `play_here`.
  - **Commands are routed by Segno.** `POST /live/command`, `/live/edit` and `/live/transfer` act on the live queue.
    Segno writes the queue itself (`applied`) or sends `queue.command` over push to the sockets of the device that plays
    (`sent`). The target confirms with the `Segno-Command` header on its playback write, or refuses with
    `Segno-Command-Error`; the sender gets `command.done` or `command.failed`, `no_answer` after 6 s
    (`resultTimeoutMs`), no retry. A routed start that is refused (any `Segno-Command-Error`, BP-CONN-03) or not
    answered gives the lease back.
  - **Hand-off** (BP-CONN-02): a transfer sends `takeover` with a new lease; the old holder keeps its lease and plays
    on until the target's first write with the new lease (or its `Segno-Command`). Only then the lease moves and the
    old holder gets `stop`. Refused or unanswered: the old holder keeps the lease and plays on, and a target
    that did not answer gets `stop`, in case it plays without having managed to confirm. A pause, load, new or
    switch cancels a waiting hand-off. A pause from a device Segno just stopped is routed like any other.
  - **Segno records plays** (BP-CONN-06) from the holder's writes, and does the other work the apps would otherwise do:
    album resume points, station refill, prune and skip rule, the end-of-queue switch to the station's DJ queue
    (BP-CONN-04). The apps upload only plays Segno could not see (offline).
  - **Device facts come from the device** (BP-CONN-07, BP-CONN-35): every request and the sign-in carry `Segno-Device`;
    Segno stores the reported name, `kind`, `player` and app, and serves them to all clients. It derives nothing from
    the platform or the model.
  - **No fallbacks**: no feature flag and no fallback in the apps for an older Segno. Server and apps are released
    separately; `apiVersions` tells an app whether the two fit (contract §2.6). There are no client-made
    queues (`POST /queues`, `PUT` and `PATCH /queues/{id}`), no client lease endpoints, no
    `POST /autodj/{station}/next`, no non-holder playback writes, no client writes of album resume points, and no
    `lease.*` events.
- **Consequences**:
  - The apps hold no rules: they render `live.updated`, send commands, and play when told. A rule changes in one place.
  - An app is built for one version of the contract (contract §2.6).
  - Persisted: the live queue, the last player, the end-of-queue setting. In memory, per server run: pending command
    results and hand-offs (6 s), the expired leases a returning holder may get back, play progress of the current song.
    A restart loses at most those.
  - Correctness still comes from the versioned queue write (ADR-06); the timing rules need deterministic tests with the
    injected clock.
  - The web pages are a remote, not a player: they live at `/` and use cookie routes as the user's web session device
    (`admin-web-<user id>`). The web player at `/player/` is a client like the apps (ADR-17).
- **Code map**: `internal/playback`: `live.go` (live view, `live_state`, play target, presence), `command.go` (commands,
  Play rule), `edit.go`, `transfer.go` (hand-off), `lease.go` (grant, expiry timer, giving an expired lease back, stop
  on a grant elsewhere), `results.go` (`queue.command` and its result), `station.go` and `djqueue.go` (DJ queues, refill, end-of-queue switch),
  `track.go` and `plays.go` (plays and album resume points from the holder's writes). `internal/push`:
  `Hub.Publish(user, device, …)` reaches one device's sockets (`queue.command`) or all of the user's (`live.updated`);
  `serverTime` is added when a frame is written; `ServeShared` gives the web one connection per tab, which is not
  presence. Web remote: `internal/web/live.go` (cookie routes `GET /live/events`, `POST /live/command`,
  `POST /live/transfer`, `POST /settings/end-of-queue`, as the user's web session device), `queueview.go`, `static/live.js`. The API
  side is `internal/httpapi/live.go`; device kinds are `internal/devkind`.
- **Times**: lease 70 s, heartbeat 30 s, command TTL 5 s, result wait 6 s (`ResultWait`, `resultTimeoutMs` on the
  wire), presence grace 5 s (one presence rule, BP-CONN-37), resume window 10 min. The result timeout, the presence grace
  and the resume-window end run on wall-clock timers (`time.AfterFunc`); the rest reads `Service.Now`. Tests shorten
  `ResultWait`, `Service.PresenceGrace` and `Service.ResumeWindow`.
- **Revisit if**: two devices should play different music at the same time (not a use case).

## ADR-07 Media

- **Streaming originals**: `http.ServeContent` (Range, If-Range, HEAD for free).
- **Transcode key**: hash of (file `contentHash`, format, bitrate, offsetMs, encoder-settings version). The settings
  version is the hash of the output of transcoding a small embedded sample with the real BP-TX-01 arguments at start (ffmpeg
  does not print the libopus version; this catches any change in either). ffmpeg runs with
  `-bitexact -map_metadata -1` and explicit title/artist/album, so the same key gives the same bytes. When the settings
  version differs from the one stored in the database, the transcode cache is cleared at start.
- **Transcodes** (BP-TX-04): single-flight per key. The first request for an uncached key starts ffmpeg, which
  writes **only** to `cache/transcodes/<key>.<n>.part`, at full speed; the handler tails the growing file to the client (`200`,
  chunked, `Segno-Transcode-State: partial`, `Segno-Duration-Ms`), so a slow reader never slows the transcode. A second
  non-Range request tails the same file from byte 0; a `Range` request gets `503` + `Retry-After` until it completes. The
  file is renamed to `<key>.opus` when ffmpeg finishes. Pools: 2 stream slots, 1 download-preparation slot (FIFO); when a stream request
  finds both stream slots busy, a running stream transcode with no reader left is cancelled, else the request waits up to
  10 s, then `503`. `HEAD` never starts a transcode. A complete transcode is served by `http.ServeContent` like an
  original. `offsetMs > 0`: streamed from ffmpeg's stdout, not cached.
- **Gapless**: the Opus output has exactly `ceil(sampleCount × 48000 / sampleRate)` samples after pre-skip, forced with
  `apad` + `atrim=end_sample=` in the filter chain; a test checks the decoded sample count. `sampleCount` comes from FLAC
  STREAMINFO; for MP4/M4A sources without one the transcoder reads the length from `iTunSMPB`, else the sound track's
  single edit (ffmpeg 7.1 trims AAC priming but not end padding).
- **ImageMagick**: convert with `-profile` to an embedded sRGB profile (`-colorspace` alone ignores embedded ICC) and
  prefix the sniffed coder (`jpeg:path`). Accent decodes are capped at 2048 px with a box filter so a 100 MP cover does
  not need 400 MB per worker.
- **Covers**: the artwork providers' images and uploads (ADR-08; a song's cover is always its album's) are stored as
  `artwork/albums/<coverId>.<ext>` (ADR-03); renditions are made by ImageMagick on the first request of each size (WebP,
  192/472/960/1440; BP-COV-04, BP-COV-07), kept on disk and served with immutable caching. An unreferenced cover
  whose original is older than 30 days (file mtime) is deleted with its `cache/covers/<id>/` renditions during a full scan.
- **Waveforms**: ffmpeg decodes the original to f32le PCM on a pipe; the bucket/RMS algorithm (§6.6) in Go. Rate and
  channels for the frame count come from ffprobe on the decoded stream (DSD and HE-AAC differ from their tags); the FLAC
  sample count gives F as on Android. One worker: requested songs first, each committed alone and announced with
  `media.ready`, then every album, newest first. Requests are served latest first and interrupt an album pass between
  songs. Undecodable songs keep `wf_for` and answer `waveform_unavailable` until the file changes or a full scan resets
  failures (accents and window colours too). Batch `missing` covers unknown, removed and undecodable songs.
- **Accents** (REQ-ACC-01): `internal/media/accent.go` is the reference for all apps. ImageMagick decodes the stored
  original to sRGB RGBA8 (`-profile sRGB`, ICC profiles honoured, no `-auto-orient` because CG ignores EXIF orientation
  there) to PAM; Go premultiplies with `(c·a + 127) / 255`, runs the box downsampler to 32×32, then the sampler and
  selector. No Go image decoders, no DCT-scaled decode. Golden vectors (Appendix A): check A within 1e-9 with the same
  kind and hex (not bit-exact: Go's libm and FMA differ from Apple's in the last bits), check B with at most 4 bytes off
  by 1, and the fixture covers within 0.05 per channel, same kind, for ≥ 90 % of them. Accents are stored per cover
  (`covers.accent`, `uploaded_covers.accent`) and computed by one background worker for every cover, newest album first;
  `GET /covers/{id}/accent` computes a missing one at once.
- **Window colours** (BP-ACC-04): `internal/media/windowcolors.go`, stored beside the accent (`window_colors`) and computed by
  the same worker. They have a decode of their own (192 px, Lanczos), so neither set depends on the other's arguments.

## ADR-08 Artwork providers

- **Providers**: each kind has a list of providers (main/fallback). The worker asks every main, scores each image with
  one ImageMagick decode (`AssessArt`: effective resolution, halftone peak, placeholder), keeps the best (ties: the
  larger short edge) and asks the fallbacks only when no main delivered a usable image. State: found; none when every
  provider answered none or a placeholder; error when there is no image and one failed. `art_source` records the winner.
  Without ImageMagick every candidate scores alike, so the largest short edge wins and placeholders are not detected.
  The placeholder test applies to artist images only. "Find artwork…" runs every provider in the background into
  `artwork/candidates/<kind>-<id>/` (a manifest plus the images, removed after a pick, cancel or a day); the pick is
  stored with `SetUpload`.
- **Stored quality**: `covers.score` (+ `eff`, `jpeg_q`, `halftone`, `score_for`) keeps the score of every served image: a
  provider's image with the measurement made while choosing it, uploads and older images from a niced background pass
  when the worker is idle. The picture menu of the album and artist pages shows it with its source and reasons (small,
  scan, …). Replacing an image is done from the album or artist page.
- **Artwork is external to the scan.** The scan reads only music. `[[artwork.album.provider]]` and
  `[[artwork.artist.provider]]` list built-in providers (`builtin = "local" | "deezer" | "itunes" | "tracker"`,
  `internal/media/builtins.go`, `tracker.go`), each asked with everything Segno knows and a 30 s timeout. How-to:
  `docs/artwork-providers.md`. Without a configured provider items are "skipped" (asked once one is configured, checked
  at start), and the start log and the admin page's "Degraded" line say so.
- Albums and album artists (not Various Artists) are asked once, when new (`art_state` NULL); "none" and errors are
  final until a re-fetch on the admin page (one item, or all in a state); an error and "skipped" keep the image, "none"
  clears it; a changed album keeps its artwork. One worker, one request at a time, newest first, 2 s after each web
  request (local none). Served cover = upload > provider (`library.AlbumCover`, `ArtistCover`); both live in `artwork/`.
  `Artist.cover` comes from these providers.

## ADR-13 Managed library

- The inbox is required and the one `[[library]] root` is Segno's, so `Root` has no `Managed` flag. `Inbox`
  (`internal/library/inbox.go`) looks every 30 s: it finds album units in the inbox with the scanner's own
  `Walk`/`Units`, waits until a unit's fingerprint has been unchanged for `inbox_settle_seconds` (default 60), then
  renames the unit folder to `<root>/<new album id>/`. The scanner does the rest as for any new folder; a new album in a
  folder named like an album id takes that id. Inbox and root must be on one filesystem (checked at start), so a move is
  a rename and a hardlink stays a hardlink.
- Replacement: a sidecar `album.id` equal to a live album's `ext_id` → the old folder is renamed to
  `<root>/.trash/<dir>-<UTC time>/` and the new one into the old folder's name; the scan of that folder keeps the album
  (rule 1, sidecar id) and its songs (rules 4/5, disc + track). The scan request uses the change trigger, so it
  queues behind a running scan. The sidecar id is read like the scanner reads it (album folder first, else a disc
  folder's). An id moved in but not scanned yet counts as in the library, so a second version replaces it. An id whose
  album is a tombstone gets its old folder name back.
- Segno never opens an existing file in the root for writing. The trash is deleted after 30 days (by the time in the
  entry's name). Failures (broken sidecar, loose files in the inbox root, a target that exists) are logged in
  `imports` and the journal and not tried again until the folder changes. A managed root that is empty while the
  database has no live albums is not a failed scan.
- The daily run at `daily_at` is the backup, the pruning and the integrity check (a quick scan of everything, REQ-SCAN-02);
  the startup scan does the same check. Artwork is asked right after an album's import scan.
- Downloads: an album zip carries Segno's tags including its ReplayGain values and the MusicBrainz ids read from the
  files, written into temporary copies (ffmpeg `-c copy -map 0 -map_metadata -1`, in `cache/downloads`), and the album
  cover as `folder.<ext>`, the stored original as it is.
- Dates: a managed library dates every album by its files' times (hardlinks keep the originals' times), so a fresh
  download is "now" and the bulk first import keeps its files' age.
- Restoring from the trash swaps the version back; the current one goes to the trash.

## ADR-14 Web interface

- Server-rendered `html/template` pages at `/` (package `internal/web`, templates in `internal/web/pages/*.html`, one
  stylesheet and one small script in `internal/web/static/`, embedded in the binary; all routes in one table,
  `web.Pages.Routes`; no SQL of its own, it reads through catalog, library and media). No JavaScript build and no SPA;
  the player is separate (ADR-17). JavaScript only enhances: "/" for search, drag and drop upload, image viewer, confirm, copy, the live remote;
  every other action is a plain form or link without it.
- Pages: Albums (landing, `/`), Artists, Artist, Album, Statistics; Overview (scan status, errors and warnings, artwork
  status and re-fetch, tool versions and degraded modes, read-only settings), Inbox, Trash, Queues, Playlists, Devices;
  delete confirmation and scan detail.
- Colors are CSS custom properties. Fonts Inter, Instrument Serif and JetBrains Mono (OFL 1.1, latin and latin-ext
  subsets, variable weights) are self-hosted in `internal/web/static`, so the page loads nothing from outside.
- **Web queue page**: the Queues page follows the Mac app's queue display with its own sizes: strip covers 40 px with a 4 px radius, 6 px gap, a 2 px ring at a
  2 px offset. Gold marks only the current title, and only while something plays. These pages never play audio, so the
  current row shows the playing device's kind icon. There is no DJ divider and no "Up next" line: the DJ shows as the
  "DJ" caption, the radio glyph on DJ queues and Dislike in DJ mode. Code: `internal/web/queueview.go`,
  `internal/web/pages/queues.html`, `internal/web/static/live.js`.

## ADR-17 Web player

- **Decision**: a player for the browser at `/player/`, served by Segno from files embedded in the binary. It is a client
  of `/api/v1` and a Segno Connect device like the apps (contract §7.9.14); the server has nothing for it but the page,
  the files and the sign-in (`internal/web/player.go`, BP-AUTH-12).
- **Plain JavaScript modules, no framework and no build step**, as for the web pages (ADR-14): the files in
  `internal/web/player/` are what the browser gets. They are revalidated on every load, so an update applies as a whole.
- **Three layers**, so that another shell can use the player with its own sound:
  - `engine.js` makes the sound: one song at a time, position, volume, gain. Only this file knows the audio element.
  - `api.js` and `connect.js` talk to Segno: requests, push, leases, commands, playback writes. They know no page.
  - `main.js`, `pages.js`, `parts.js`, `bar.js`, `colour.js`, `motion.js`, `drag.js`, `select.js`, `util.js` and `player.css` are the
    screens. `colour.js` alone decides and sets the window's colour, `motion.js` leads from page to page with the browser's
    view transitions (without them pages change at once), `drag.js` is all dragging to and in the queue, and
    `select.js` selects songs in every list (REQ-UI-02). A cover's marks come from one function (`markedCover` in `parts.js`), and
    `player.css` alone gives their sizes, by the side of the cover. The entries of a long list are drawn only near the
    window (`late` in `parts.js`), and Albums and Artists show their first 100 entries while they read the rest.
- **Why not the web pages' cookie**: the web session is one device for all of a user's browsers and is not a player. A
  player needs an id, a lease and a push connection per browser. The cookie is `HttpOnly`, so no script sees the token.
- **Limits**: no gapless joins, no offline copy. Chrome on Android takes a paused page's controls off the lock screen after
  about a minute; playing on starts in the page then. On iOS the sound bypasses Web Audio, which stops when the screen locks,
  so there the device's volume applies and ReplayGain does not. Plain HTTP on a home network is normal, so nothing
  depends on browser features that need HTTPS.
- **Revisit if**: the screens outgrow plain modules, or gapless is wanted (Media Source or decoding in Web Audio).

## ADR-09 Login for the web pages

- Login: every user signs in with a form at `/login` posting to the same credential check as `POST /auth/login`, under
  one pseudo-device per user (`admin-web-<user id>`, `devkind.WebDeviceOf`), so browser logins do not pile up; it is not
  listed on the Devices page. `segno passwd` resets a forgotten password from the shell. Cookie
  `HttpOnly; SameSite=Strict; Path=/` (`Secure` over HTTPS, also a trusted proxy's, BP-AUTH-13), remembered for 30 days and renewed on the first use of each
  day (UTC); a web session token unused for 30 days is refused and revoked. Sign
  out, `segno passwd` or a sign-in elsewhere revoke it; every web `POST` checks that `Origin` (or
  `Referer`) is the server's own origin.
- Admin parts: the library pages, Queues, Playlists, Statistics and Devices (a user's own devices) are for every user.
  Overview, Inbox, Trash, scans, the integrity check, artwork, deleting albums, choosing tracks and the Users page are
  for admins (`adminOnly`): the menu and the pages leave them out for other users, and their routes answer `403`. The login page, and while no user exists the first-run form (BP-AUTH-04), are the unauthenticated surface (contract
  §14); both count failed attempts in the shared sign-in limit (BP-AUTH-03).

## ADR-10 Configuration, packaging, operations

- **Config** (REQ-OPS-01): one TOML file, read at start, with only per-installation values: the library root (with an
  `id`), data dir, listen address, tool paths, provider list, server name, transcode cache size, daily backup time, and
  the inbox (required) and the trusted reverse proxies. Lease timings, thresholds, ignored articles and worker counts are constants in code. The
  Overview page shows the effective values read-only; an unknown key or table stops the start with an error naming it.
  Environment variables only for an optional first admin
  (`SEGNO_ADMIN_USER` with `SEGNO_ADMIN_PASSWORD` or `SEGNO_ADMIN_PASSWORD_FILE`; else the web page asks, BP-AUTH-04), the config file path (`SEGNO_CONFIG`), the log level (`SEGNO_LOG_LEVEL`)
  and the tracker's API key (`SEGNO_TRACKER_API_KEY`, in `/etc/segno/env`).
- **Target**: one binary + a systemd unit on **Debian 13 (trixie)**. Packages: `apt install ffmpeg imagemagick rsgain`
  (Debian 13: ffmpeg 7.1.5, libopus 1.5.2, ImageMagick 7.1.1 with `magick`, rsgain 3.6). CI and the end-to-end tests run
  in a `debian:13` container with the same packages. The server checks the tools and their minimum versions at start
  (REQ-TOOL-01): no ffmpeg → refuse to start; no rsgain → tag gain; no ImageMagick → `original` covers only and no
  accents; each shown on the Overview page.
- **Package**: a `.deb` built with plain `dpkg-deb` (`scripts/build-deb.sh`, sources in `packaging/deb/`, version from
  `git describe`): `/usr/bin/segno`, `/etc/segno/segno.toml` (conffile, every key documented), `segno.service` (user
  `segno`, `RequiresMountsFor=` the default data dir, inbox and library; data_dir `/opt/segno` made by the postinst;
  defaults: inbox `/srv/segno/inbox`, library `/srv/segno/music`, `ProtectSystem=full`,
  `ProtectHome=yes`). The preinst copies the database to `backups/pre-upgrade-<old version>.db`; purge never deletes the
  data dir. How-to: `docs/install.md`.
- **Development**: unit tests run on macOS or Linux; the end-to-end tests run in the Linux container.
- **Logging**: `log/slog`, JSON. Paths and titles may appear (scan errors must be debuggable); tokens, passwords,
  `Authorization` are always redacted (BP-SEC-03).

## ADR-11 Code layout

```
cmd/segno/              main, wiring, `segno backup`
internal/config/        config file + env
internal/store/         SQLite, migrations, queries, changed_seq, tombstones
internal/library/       inbox, scanner, tags, sidecars, identity, integrity check
internal/catalog/       feed, lists, objects, search, ratings, playlists
internal/media/         stream, transcode, covers, waveform, accent, window colours, gain, artwork
internal/worker/        the one loop of every background worker (wake, idle, backoff), the inbox's too
internal/playback/      queues, leases, plays, resume, Auto-DJ
internal/push/          WebSocket hub, events
internal/auth/          users, devices, tokens
internal/devkind/       device kinds from the Segno-Device header
internal/app/           the services the API and the web pages share (Services, settings, library paths)
internal/httpapi/       /api/v1: routing, middleware (auth, ETag, gzip), problem errors, handlers per area
internal/web/           the web pages (ADR-14): routes, handlers, templates, CSS/JS; no SQL of its own
internal/synthlib/      synthetic test library (FLACs via ffmpeg, sidecars)
internal/web/player/    the web player (ADR-17): plain JS modules and CSS
docs/                   requirements, architecture, install, artwork providers, contract
testdata/               golden vectors, contract JSON
```

## ADR-12 Testing

- `go test ./...` with the race detector in CI; table tests; an injectable clock everywhere time matters.
- **Synthetic library**: a generator that uses ffmpeg to make short FLAC files with chosen tags and `segno.json`
  files (multi-disc, compilations, re-rips, moves, half-copied files, broken overrides), so tests never need real music.
- **Disc tests** (REQ-TAG-07): table tests over synthetic libraries for folder tags over names, folder numbers over album
  numbers, alphabetical fallback, root + nested tracks and `Album CD2` tags.
- **Identity tests**: replace an album's files in two separate scans, rename a folder (scanned old-first and new-first),
  re-tag via the sidecar, re-encode, a duplicate album in two folders (must stay two albums), a reused folder with a different
  album (keeps the folder's album id), a removed track; ids, ratings and playlist entries must survive or not
  as specified.
- **Golden vectors**: waveform and accent vectors.
- **Contract tests**: golden JSON per endpoint (ADR-05).
- **End to end**: start the binary on a temp data dir and the synthetic library in the Linux container, drive it over HTTP
  and WebSocket.

## ADR-15 Genres and stations

Genres come from the sidecar's tags, else from the files' GENRE tags (BP-TAG-06); there is no audio analysis. The Unrated (`unlistened`), Liked, Calm and Energy stations are judged by ratings, tags and the
user's dislikes (BP-DJ-01, REQ-DJ-02).

## Features

`GET /server` carries only what a client reads (contract §3.6). `features` lists what depends on the tools found at start:

| Feature | When listed |
|---|---|
| `transcode` (incl. `offsetMs`, Opus downloads with `202`) | the Opus encoder check passed |
| `accents`, `windowColors` | ImageMagick is there |

Everything else is always there and has no entry. Without ImageMagick there is no `accents` or `windowColors`, and `covers.sizes` stays
`[]`; without `transcode`, `format=opus` answers `404 not_found`. Not built: a history view (`GET /plays`), media
tickets, pre-transcoding, SSE.
