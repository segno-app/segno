# Segno API v1 (`/api/v1`): implementer contract

Status: **normative contract**.
Audience: implementers of the Segno server and of its clients. MUST, SHOULD and MAY are used as in RFC 2119.

This file is the wire contract: endpoints, objects, errors, headers, push events and media formats. Clients depend on
it; the server MUST implement it as written. Server-side retention times and capacity limits (how long idempotency keys,
old cover ids and events are kept, idle timeouts, connections per user) are current values: they may change without a
new contract, and a client MUST NOT rely on the exact number. `<server>` in an example is the server's origin as the
user typed it.

## 1. Overview

### 1.1 What this is

A custom music server, JSON over plain HTTP on a private network (VPN) with a bearer token. The **Segno apps** talk only
to this server. There is **no OpenSubsonic compatibility, no Subsonic auth and no fallback**: the server does not serve
`/rest/*`. It is designed for what the apps do.

### 1.2 Goals

- G1. One live queue per user shown on every device, with Segno applying all edits and deciding who plays (Segno-made
  leases, never hard locks; Segno Connect, §7.9).
- G2. Handoff and take-over between devices within about 3 s, without polling.
- G3. A local library index that stays current through a change feed; no manual sync and no full re-download.
- G4. One round trip where a client would otherwise need N (`include=`, the change feed, waveform batches).
- G5. Media data computed once on the server: waveforms in the v2 format of §6.6, accent and window colours, cover
  sizes, exact stream metadata.
- G6. Correct play history across devices, including offline batches, with a defined meaning of "a play".
- G7. Offline support: exact sizes and resumable downloads of originals and transcodes.

### 1.3 Non-goals (v1)

Subsonic/OpenSubsonic endpoints or auth; sharing queues between users; server-side playback or casting; tag editing;
podcasts, audiobooks, lyrics, internet radio; metadata lookups other than artwork; web pages beyond administration, the
web remote and the web player (§7.9.14); per-device transcode policy on the server (the client chooses, §6.1).

## 2. Conventions

### 2.1 Authentication

- `POST /api/v1/auth/login` (§3.1) exchanges username + password + device for a **device token**: opaque, ≥ 256 bits of
  randomness, base64url, bound to one user and one device. It stays valid while it is used (a device unused for a year is
  signed out, §3.4); revoked by logout, device revocation (the Devices
  page or `segno token revoke`) or a password change (`segno passwd`). The server stores only a hash of it.
- The same kind of token can be issued on the server without a login (`segno token create`): a new device of the user,
  listed and revoked like any other (§3.4).
- Every endpoint except `GET /api/v1/health` and `POST /api/v1/auth/login` requires `Authorization: Bearer <token>`.
  Missing or invalid → `401 unauthorized` with `WWW-Authenticate: Bearer`.
- The web player (§7.9.14) sends its device token in the `HttpOnly` cookie `segno_player` instead, because a browser can
  put no header on audio, images and a WebSocket. The cookie counts only without an `Authorization` header, and a request
  other than `GET` or `HEAD` that uses it must carry this server's own `Origin`, else `403 forbidden`. Apps
  use the header. (The web pages have their own cookie, which the API does not read, §14.)
- No credential appears in a URL.

### 2.2 Headers

| Request header | Use |
|---|---|
| `Authorization: Bearer <token>` | §2.1. |
| `Accept-Encoding: gzip` | JSON compression (§2.9). |
| `If-None-Match` | Conditional GET (§2.7). |
| `If-Match: "<version>"` | Optimistic concurrency on queues and playlists (§7.4). |
| `If-Range`, `Range` | Media (§6). |
| `Idempotency-Key: <uuid>` | Safe retry of `POST` creates and of a playlist append (§2.8). |
| `Segno-Lease: <leaseId>` | The lease holder's playback writes (§7.5). |
| `Segno-Device: installId=…; name=…; platform=…; model=…; app=…; appName=…; appVersion=…; kind=…; player=…` | The calling device, on every authenticated request and on sign-in (§7.9.17). Every device fact comes only from this header. |
| `Segno-Command`, `Segno-Command-Error` | A target's confirmation or refusal of a routed command (§7.9.9). |

| Response header | Use |
|---|---|
| `ETag` | On every `200` GET except `no-store` answers, and on writes that return a queue or a playlist. Other write responses carry none. |
| `Segno-Server-Time` | Server time, ms since the Unix epoch, on every response (§2.10). |
| `Cache-Control` | `private, no-cache` on JSON; media as in §6. |
| `Retry-After` | With a media `202` (§6.4), a sign-in `429` (§3.1) and `503`. |

### 2.3 Errors

All errors are `application/problem+json` (RFC 9457) with a stable `code`:

```json
{
  "type": "urn:segno:problem:version_conflict",
  "title": "The queue changed since you read it",
  "status": 409,
  "code": "version_conflict",
  "detail": "If-Match \"41\" does not match the current version 43.",
  "instance": "/api/v1/queues/q_7Hk2",
  "currentKind": "queue",
  "current": { "...": "the current Queue" }
}
```

`title`/`detail` are for logs, never for UI text; the client maps `code` to its own strings.

| code | status | Meaning, extension members |
|---|---|---|
| `invalid_request` | 400 | Malformed body or parameter. `errors: [{field, reason}]`. |
| `unauthorized` | 401 | No, bad or revoked token; wrong credentials at login. |
| `forbidden` | 403 | Authenticated but not allowed (admin-only, another user's resource). |
| `insecure_transport` | 403 | Reserved; never sent by this server (HTTP login is always allowed, §14). |
| `not_found` | 404 | Unknown id or path. Also a live command, edit or transfer while the user has no queue yet (§7.9.5). |
| `nothing_to_play` | 404 | Auto-DJ station with no album to play even after its fallbacks, i.e. every album is in `exclude` (§10.1). |
| `version_conflict` | 409 | `If-Match` mismatch. `current`: the full current resource; `currentKind` names its type: `"queue"` or `"playlist"`. Clients MUST treat `412` the same. |
| `index_mismatch` | 409 | `409`: a playback write or live command names a song that is not at its index (§7.6, §7.9.5, §7.9.6), with `current`. |
| `lease_lost` | 409 | The caller's lease expired or was taken over. `lease` (current, or null). |
| `no_player` | 409 | A play, load or switch from a device that cannot play, while the last player is offline, cannot play any more or none has played yet (§7.9.7). `devices`. |
| `device_offline` | 409 | `POST /live/transfer` to a device without a connection (§7.9.7). `devices`. |
| `single_release` | 409 | `load` or edit with `order` `newest`/`best` for an artist with fewer than two own albums (§7.9.15). |
| `cursor_expired` | 410 | Change-feed cursor older than the log (§5.1). |
| `payload_too_large` | 413 | Over a limit in `/server` `limits`, or over the 2 MiB request body. `limit`. |
| `range_not_satisfiable` | 416 | Media Range outside the resource. |
| `unknown_items` | 422 | Ids that do not exist. `ids: [...]`. |
| `precondition_required` | 428 | A write that needs `If-Match` or `Segno-Lease` came without it. |
| `rate_limited` | 429 | `Retry-After`. Too many failed sign-ins from this address (§3.1). |
| `unavailable` | 503 | A transcode that is still being produced (§6.3), or a song file that changed on disk and is being scanned again (§6.1). `Retry-After`. |
| `internal` | 500 | An error in the server; its log has the details. |

Live commands add four `400` codes: `empty_queue` (nothing to play or load, also `next`, `previous`, `seek`, `jump`,
`transfer`, `skipAlbum` and `dislike` on an empty live queue), `end_of_queue` (`next` at the last item, unless repeat is `all`),
`not_station` (`skipAlbum` or `dislike` when the live queue is not a DJ queue) and `cannot_play` (a transfer to a device
that cannot play, §7.9.17).

Per-item codes inside a `200` response (`unknown_song`, `too_old`, `invalid`, `below_threshold` in §9.2) are not problem
codes and do not appear in this table.

### 2.4 Resources and paths

All paths are under `/api/v1`. Collections are plural nouns; ids are opaque. Reads are `GET`; whole replacement `PUT`;
partial update `PATCH` (JSON merge patch semantics unless stated); create `POST` on the collection; `DELETE`.

### 2.5 Pagination

- **Offset lists** (library lists; search has its own shape, §5.6): `offset` (default 0), `limit` (default 100, max
  `limits.pageSize` = 500, more is a `400`).
  Response `{ "items": [...], "offset": 0, "limit": 100, "total": 1234, "generation": "g_…" }`. Order is stable for one
  `generation` (§5.1) for content sorts (sorts by user data such as `played` or `rating` can move between pages); if it
  changes between pages the client restarts or relies on the change feed. Derived data (gain, cover renditions, accents,
  window colours, waveforms) arriving in the background never changes `generation`.
- **Cursor lists** (change feed, `GET /albums?sort=recent`): `cursor` (absent on the first call),
  `limit`. Response `{ "items" | "changes": [...], "cursor": "…", "hasMore": bool }`. Cursors are opaque.

### 2.6 Versioning

- `GET /server` (§3.6) lists in `apiVersions` the version numbers of this contract that the server speaks. The current
  number is 1. It is not the `v1` in the path: every path starts with `/api/v1`, whatever the numbers are.
- Segno adds a number when apps can come to depend on something new. It removes a number when apps built for that number
  no longer work. The numbers in the list are consecutive, and the list is never empty.
- Segno and its apps are released separately. An app knows the one number it was built for and looks for it in the list.
  If it is there, the two fit. If the list has only higher numbers, the app is too old; if it has only lower ones, the
  server is too old. The app then shows a message that says which of the two needs an update. It blocks nothing: the user
  can go on, and what still works keeps working.
- `GET /health` (§3.6) carries the same `apiVersions` without a token. Both requests stay at their paths and keep answering
  with the list, `GET /health` to everyone and `GET /server` to every request that has a valid token, whatever the app's
  number is. So an app that Segno refuses, also at sign-in, can ask whether the two still fit, even when the app is much
  too old. Some servers that speak version 1 send no `apiVersions` in `GET /health`. The app then knows nothing about the
  versions from it, shows no message about them, and treats a failed sign-in like any other.
- Clients MUST ignore unknown members and unknown enum values (an unknown event type is ignored, an unknown queue
  `state` is read as `paused`). Servers MUST ignore unknown request members.
- `GET /server` (§3.6) lists in `features` only what depends on the tools Segno found at start (`transcode`,
  `accents`, `windowColors`); everything else is always there.

### 2.7 ETags and conditional requests

- Every `200` GET except `no-store` answers (`/health`, `/autodj/stations`) carries a strong `ETag` that changes
  whenever the representation changes (for JSON: a hash of the body). A `fields=` variant has its own ETag.
- `If-None-Match` match → `304`, no body, same `ETag`.
- Queues and playlists use `"<version>"` as ETag (§7.4). `GET /playlists/{id}` is never answered `304`: its picture
  (Segno's, §4.5) and its songs change without a version step. Media ETags are content hashes (§6).
- The ETag of an album list (`GET /albums`, every sort) is a **weak** ETag (`W/"…"`), the hash of the page **without the
  albums' `resume` members**, so a point that moves with every track leaves cached pages valid; a `304` page may carry an
  older `resume`. Everything else on the page, `progress` included, is in the ETag. A client that shows points from a list
  keeps them current from `resume.updated` (the full point) or the feed's resume items (§5.1), and after `resync` or a cold
  start reloads them (the feed) or asks without `If-None-Match`. `If-None-Match` compares weakly (a `W/`
  prefix on either side is ignored).

### 2.8 Idempotency

- `GET`, `PUT`, `DELETE` are idempotent. A replayed `PUT` with an already-consumed `If-Match` returns `version_conflict`
  whose `current` is the caller's own result; the client recognises it by `updatedBy.deviceId` and `version` and treats it
  as success.
- `POST` creates and `POST /playlists/{id}/songs` accept `Idempotency-Key`; the server keeps `(userId, key) → response`
  for 24 hours and replays it. Same key with a different body → `invalid_request`.
- `POST /live/command`, `/live/edit` and `/live/transfer` are idempotent per `commandId` for 30 s (§7.9.5).
- `POST /plays` is idempotent per `(deviceId, playId)` (§9).

### 2.9 Transport and efficiency

- Plain HTTP on a private network (VPN); TLS, if wanted, is terminated by a reverse proxy (§14). HTTP/1.1
  keep-alive MUST work; an idle connection is closed after 120 s.
- JSON responses over 1 KB are compressed with `gzip` when `Accept-Encoding` allows it; clients MUST accept
  `gzip` (and SHOULD keep accepting `br`). Audio, images and waveform blobs are never compressed.
- `fields=a,b,c` on library GETs (objects, lists, search) selects top-level members; `id` is always present; unknown
  names are ignored. The change feed always sends whole objects. One exception: on the queue reads, `fields=` adds instead
  of selecting: `fields=items` adds `items` to the summaries of `GET /queues`, `fields=runs` adds `runs` to
  `GET /queues` and `GET /queues/{id}` (§7.1, §7.2).
- `include=` embeds related objects (`include=songs` on an album) to save round trips.

### 2.10 Time, ids, units

- Timestamps: RFC 3339 UTC with milliseconds, e.g. `2026-11-08T10:15:30.123Z`, always server time unless named `client…`.
- Durations and positions: integer milliseconds, names end in `Ms`. Sizes in bytes, names end in `Bytes`. Bitrates in
  bit/s.
- Clients MUST NOT order server state by comparing their own clock with server timestamps. Queue ordering uses `version`
  only. Clients MAY estimate `offset = Segno-Server-Time − localNow` for display and to extrapolate a playing position.
- Ids are opaque strings with a type prefix: `ar_` artist, `al_` album, `so_` song, `pl_` playlist, `q_` queue, `u_` user,
  `cv_` cover. A library's id is the one in the config file. Device ids are UUIDs, made by the client at sign-in (§3.1) or by Segno for a token
  issued on the server. Library ids are stable across rescans (§4.4).

## 3. Users, auth, devices

### 3.1 Login

`POST /api/v1/auth/login` (no auth)

```json
{
  "username": "alice",
  "password": "…",
  "device": { "id": "0d3c…uuid" }
}
```

- `device.id`: a UUID the client generates once per install and account and keeps until app data is cleared. A second
  account signing in on the same install uses an id of its own, since an id that belongs to another account is refused;
  the same account signing in again reuses its id. Two phones of the same model have distinct ids; the name is display
  only and may repeat. Debug and release builds are distinct installs.
- The request carries `Segno-Device` (§7.9.17) like every other: name, platform, app, kind and whether the device plays
  come from that header, stored before the answer is written. The body has the id only.
- `200`:

```json
{ "token": "…", "user": { "id": "u_1", "name": "alice", "isAdmin": true },
  "device": { "id": "0d3c…", "name": "Pixel 8 (kitchen)", "platform": "android", "kind": "phone", "app": "segno-android",
              "appName": "Segno for Android", "appVersion": "1.3.0", "canPlay": true, "createdAt": "…", "lastSeenAt": "…",
              "online": false },
  "server": { "id": "6f0c2c8e-…", "name": "Living room" } }
```

- **One entry per installation**: when the user has no device `device.id` but has one whose stored
  `installId` is the header's, the sign-in goes to that device, and the answer's `device.id` is its id, not the one sent.
  Clients take their device id from the answer (or `GET /me`). The user's other devices with the same `installId` are
  deleted, their tokens with them; another user's devices are never touched.
- A login for an existing `(user, device.id)` revokes that device's old token, issues a new one and stores the header's
  report. The device keeps its queues, leases are released, and an open push connection of the old token is closed
  (`1008` "signed out"): the device is offline until it connects with the new token (§7.9.7), so the answer's
  `online` is `false`.
- `400 invalid_request` on `device.id`: an id with characters outside printable ASCII or one of space `" ' < > & \`, or
  over 128 bytes; an id already used by another account; `admin-web` or any id starting with
  `admin-web-`, which are reserved for the web page's sessions. UUIDs and the clients' own ids are unaffected.
- `401 unauthorized` for bad credentials (identical for unknown user and wrong password).
- `429 rate_limited` with `Retry-After` (seconds) after 10 failed sign-ins from one address within 15 minutes; the
  request is not checked. A client shows it as "try again later" and does not retry on its own.

`POST /api/v1/auth/logout` → `204`. Revokes the calling token, releases the device's leases and closes its push
connection (`1008` "signed out"); the device is offline at once (§7.9.7). The device record stays (it is revoked on the
Devices page, §3.4).

### 3.2 The current user

- `GET /api/v1/me` → `{ "id", "name", "isAdmin", "libraries": [{id, name}], "createdAt", "device" }`. `device` is the
  calling device, `{ "id", "name" }`, so an app with a built-in token (§2.1, `segno token create`) learns its device id;
  `null` when the request is not a device's (a web page session).

### 3.3 Passwords

The server never needs the clear password after login. It is stored as a hash. The password is set on the server
(`segno passwd` or an admin on the web Users page, which revokes every token of the user; §11.1 says what that does to
open push connections); there is no password endpoint.

### 3.4 Devices

**Device**: `{ id, name, platform, kind, app, appName, appVersion, canPlay, createdAt, lastSeenAt, online }` (the
reported fields: §7.9.17); `online` = present (the presence rule, §7.9.7). The sign-in answer carries it (§3.1). Devices
are listed, revoked and given tokens on the admin page's Devices page (§7.9.14); there is no device endpoint.

**Retention** (the daily job at `daily_at`): a device unused for a year is signed out (its token revoked); a
signed-out device (logout, `segno passwd`, revoke by retention) is deleted 30 days after its sign-out. The web page's
own device follows its own rule (30 days unused).

Device names appear in "Playing on <device>" and in `updatedBy`. Queue ownership is per user, not per device.

### 3.5 Admin minimum

Admin endpoints need `isAdmin`; otherwise `403`. Several users share **one library**: the library, its
root and settings are the server's (config file), and each user has their own user data (§4.5), plays,
queues, playlists and devices. Users are managed on the server (`segno useradd`, `segno userdel`, `segno passwd`, and
the admin's web Users page), so there are no user, library or config mutations in the API: such
a request is `404 not_found` like any unknown endpoint.

| Method, path | Purpose |
|---|---|
| `POST /api/v1/admin/scans` | `{libraryId?, full: bool}` → `202 Scan`. While a scan runs, a second request → `200` with the running one. |
| `GET /api/v1/admin/scans?limit=` | `{items: [Scan]}`, newest first (manual, change, startup and daily); `limit` default 50, max 200. |
| `GET /api/v1/admin/scans/{id}` | `Scan` progress. |

**Scan**: `{ id, libraryId|null, trigger: manual|change|startup|daily, full, state: queued|running|done|failed,
startedAt, finishedAt, filesSeen, added, updated, removed, revived, errors: [{path, reason}] (first 100), warnings:
[{path, reason}] (first 100) }`. `change` means Segno changed the folders itself; `daily` is the daily integrity check.
The last 200 scans are kept. Paths are relative to the root. Errors are files or override files that could not be used;
warnings are things that were ignored, such as an unknown field in a sidecar (`segno.json`).

The first admin is created on the web page's one-time "create admin" form, or from the environment for scripted
installs. Until the admin exists, `POST /auth/login` answers `401`.

### 3.6 Server identity and health

`GET /api/v1/health` (no auth, `Cache-Control: no-store`, never blocked by a scan):

```json
{ "status": "ok", "serverTime": "2026-11-08T10:15:30.123Z", "apiVersions": [1] }
```

`status`: `ok` | `starting` | `shuttingDown`. Always `200` so the time is readable. `apiVersions`: the contract versions
the server speaks (§2.6). The answer reveals no identity (see §14). One success is enough for "reachable"; with an open
push connection (§11) the client needs no health polling.

`GET /api/v1/server` (auth):

```json
{
  "id": "6f0c2c8e-6c4b-4d0e-9b8a-2d1f3a9c7e11",
  "name": "Living room",
  "software": { "name": "segno", "version": "0.1.0" },
  "apiVersions": [1],
  "features": { "transcode": 1, "accents": 1, "windowColors": 1 },
  "push": { "heartbeatMs": 25000 },
  "connect": { "resultTimeoutMs": 6000 },
  "transcode": { "formats": ["opus"] },
  "covers": { "sizes": [192, 472, 960, 1440], "version": "rend0001" },
  "accents": { "fallback": { "algorithm": "segno-artwork-accent", "version": 2, "kind": "brand", "color": "#2B7A82", "raw": "#47949C", "…": "…" } },
  "windowColors": { "fallback": { "algorithm": "segno-window-colors", "version": 1, "scheme": "dark", "ground": "#16171A", "ink": "#F2F2F5", "accent": "#68BEC7" } },
  "limits": { "pageSize": 500, "playsPerUpload": 1000, "waveformBatch": 200 }
}
```

- `apiVersions`: the contract versions the server speaks (§2.6).
- `features` lists only what depends on the tools Segno found at start: `transcode` when its Opus encoder works (§6.1;
  without it `format=opus` answers `404 not_found` and `transcode.formats` is `[]`), `accents` and `windowColors` when
  ImageMagick is there (§6.7, §6.9; without it the members `accents` and `windowColors` are `null`). Everything else in
  this contract is always there and has no entry.
- `covers.sizes` is the list of rendition sizes offered (§6.5): 192, 472, 960 and 1440, WebP only. Clients SHOULD pick
  from this list rather than assume a fixed one; any other size is served as the next size in the list (§6.5).
  `covers.version` is the renderer version (§6.5). Without ImageMagick `covers.sizes` is `[]`, there is no `version`,
  and only `size=original` is served.
- `push.heartbeatMs` is the push ping interval (§11.1); `connect.resultTimeoutMs` is how long Segno waits for a target's
  command result (§7.9.9).
- `accents.fallback` is the brand colour's Accent object for objects without a cover (§6.7), and
  `windowColors.fallback` the WindowColors object for them (§6.9).
- `limits`: `pageSize` is the largest `limit` of offset lists and the change feed (§2.5), `playsPerUpload` the most
  plays per `POST /plays` (§9.2), `waveformBatch` the most songs per `POST /batch/waveforms` (§6.6).
- `id`: a UUID created once per installation and stored in the database, so it also survives a database restore. It MUST
  NOT change across restarts, upgrades or address changes. The values in `push`, `connect`, `transcode`, `covers` and
  `limits` are server-chosen; clients MUST use the published values and not hard-code the examples. A client keys its
  account by `(server.id, user.id)`, so a LAN and a VPN address are the same server; a different `id` at a known address
  is a different server (the client drops that account's local state).

## 4. Library model

### 4.1 Libraries (roots)

**Library**: `{ id, name }`, as `GET /me` and `GET /library` list it; `GET /library` also carries `lastScanAt` and
`scanning`. The one root comes from the config file.

Indexed files: FLAC, MP3, AAC and ALAC, Ogg Vorbis and Opus, WAV, AIFF, WavPack, APE, Musepack, DSF and WMA. Hidden files
and directories (leading `.`) and everything else are skipped.

### 4.2 Scanning

The contract does not say when or how Segno scans. Clients can rely on this:

- A client never sees a partially scanned album: an album and its songs appear, change and disappear together in the
  change feed.
- Derived data (computed gain, cover renditions, accents, window colours, waveforms) never blocks library reads; until
  computed, the fields are `null` (gain: tag values) or the endpoints answer `202` (§6). It arrives in the change feed as upserts,
  usually one of the album and its songs per album (a waveform requested on demand MAY arrive alone); it never changes
  `generation` (§5.1).

### 4.3 Tag sources

Segno reads the embedded tags and, per album directory, an optional album description, the sidecar `segno.json`. The
sidecar wins for the album's fields it states; song fields come from the tags alone. Segno computes the gain. Technical
properties (`durationMs`, `sampleCount`, `file.*`) describe the audio stream, not tags.

### 4.4 Identity

- Ids are opaque (§2.10). Library ids (song, album, artist) are assigned once and **stable across rescans, re-tagging
  and replacement of files**: an album keeps its id when its files are replaced, re-tagged or re-encoded; a song keeps
  its id when its file is replaced in place or re-ripped at the same album, disc and track. The library is the server's
  own (only it moves folders), so ids do not follow a folder moved by hand: that is a new album.
- A second copy of an album at another path is a separate album (with its own ids).
- A song or album removed by a scan is `delete`d in the feed at once. If a matching file appears within 30 days it comes
  back with the **same id** and its user data (a feed `upsert`); clients treat that like any new entity.
- Ids never change because of user data (plays, ratings) or derived data (covers, waveforms).
- A song the admin **hides** (the file stays) is, for
  clients, a removed song: `delete`d in the feed, left out of its album's `songCount`, `durationMs` and `discs`, of lists,
  search and playlists. Unlike a removed song it is not forgotten after 30 days. When the admin shows it again it comes
  back with the same id and its user data (a feed `upsert`), like a song whose file returned.

### 4.5 Objects

**Album**

| Field | Type | Notes |
|---|---|---|
| `id`, `name`, `sortName` | string | `sortName` with ignored articles removed (§5.4). |
| `sortKey`, `letter` | string | The server's `sort=name` position and letter section (§5.4). `letter` is `#` or `A`–`Z`. `sortKey` is opaque: `letter` followed by the root collation key of the folded `sortName` in lower-case hex. Sorting by `sortKey` bytewise (codepoint order), then `id` bytewise, gives exactly the `sort=name` order. |
| `releaseKey` | string | The album's `sort=highlights` position (§5.2), whatever its rating, in the feed, lists and single reads. Opaque, lower-case hex digits (ASCII), length varies. Sorting by `releaseKey` bytewise **ascending**, then `id` bytewise, gives exactly the default (newest first) `sort=highlights` order; the albums with `userRating >= 4` in that order are the `sort=highlights` list. Compare it only with other `releaseKey` values of the same server; it changes only with the release date or `sortName` (a content change: the album comes again in the feed). |
| `libraryId` | string | |
| `artistName`, `artists` | string, `[{id, name}]` | Display album artist and the album-artist list. |
| `credit` | `[{text, artistId?}]` | The artist credit to display (see below). |
| `isCompilation` | bool | True when the album is by Various Artists: `COMPILATION=1` tag, Various Artists as album artist, or a sidecar (`segno.json`) with `releaseType` 7 (compilation) or 3 (soundtrack). Such a described album's `artistName`, `artists` and `credit` are Various Artists, its songs' `albumArtistName` too; songs keep their track `artistName`. Clients show `artistName`; `releaseTypes` says compilation or soundtrack. |
| `year` | int\|null | |
| `releaseDate`, `originalReleaseDate` | `{year, month?, day?}`\|null | "Recent Releases" sorts by `releaseDate`. |
| `genres`, `releaseTypes` | string[] | `genres`: the album's genre tags from its description (segno.json), else from its files' GENRE tags; the same list as `tags`. `releaseTypes` in lower case, each once; from a sidecar one of `album`, `soundtrack`, `ep`, `anthology`, `compilation`, `single`, `live`, `remix`, `bootleg`, `interview`, `demo`, `concert recording`, `dj mix` or `unknown`, from tags any `RELEASETYPE` value (a joined `album;demo` is two values). |
| `tags` | string[] | The album's genre tags from its description (segno.json), else from its files' GENRE tags, for browsing ("American", "1990s"). |
| `recordLabel`, `catalogNumber` | string\|null | From the album description, else the `LABEL` / `CATALOGNUMBER` tags. |
| `media` | string\|null | The copy's media from the sidecar (`edition.media`), e.g. "CD", "Vinyl", "WEB". |
| `edition` | `{title, year}`\|null | The edition this copy is, from the sidecar's `edition.title`/`edition.year`; `recordLabel` and `catalogNumber` are already the edition's. |
| `songCount` | int | **Always present**: the number of the album's songs that clients see, so hidden songs (§4.4) are not counted. |
| `durationMs` | int | Sum of song durations. |
| `discs` | `[{disc, title\|null, songCount, durationMs}]` | Ordered. |
| `replayGain` | `{albumGainDb, albumPeak}`\|null | Computed by the server; until then from embedded tags; null when neither exists. |
| `cover` | Cover\|null | **null = no art** (no placeholder). |
| `accent` | Accent\|null | §6.7; null until computed or without cover. |
| `windowColors` | WindowColors\|null | §6.9; null until computed or without cover. |
| `waveformsReady` | int | How many songs have a waveform. |
| `sizeBytes` | int | Sum of original file sizes ("Music storage" estimates). |
| `audioFormat` | string\|null | The songs' format for display: lossless as codec, bit depth and sample rate in kHz (`"FLAC 16/44.1"`, `"FLAC 24/96"`, `"ALAC 24/48"`, `"WAV 16/44.1"`), lossy as codec and kbit/s (`"MP3 320"`, `"AAC 256"`; file size over duration, so approximate for VBR). A mixed album shows the most common format by song count followed by `", mixed"` (`"FLAC 24/96, mixed"`). Hidden songs do not count; `null` without songs. |
| `createdAt` | timestamp | When the album first appeared ("Recently Added"); on the first import the oldest file mtime. |
| `updatedAt` | timestamp | Last content change. |
| `userRating` | int 0–5 | 0 = unrated. |
| `starredAt` | timestamp\|null | |
| `playCount`, `lastPlayedAt` | int, timestamp\|null | §9. On an Album, `playCount` is its **album plays**: passes over its tracks (visible songs) worked out from the dated play history. 1–3 tracks: all played; 4 or more: all but one, and together at least 2/3 of its length; within 14 days, each track counted once per pass (on a one-track album every play). The one track a pass left out still belongs to it when it plays within 24 h before any other track. Counts never go down; plays imported without dates add a starting value. `lastPlayedAt` is the album's last song play. |
| `lastListenedAt` | timestamp\|null | The time of the album's last album play. |
| `lastStartedAt` | timestamp\|null | When the album was last **started as an album**: the whole album in the live queue and a song of it heard for 30 s (a song of 30 s or less: once it counts as a play); every further song of the visit that reaches 30 s moves it again, and so does its album play. Live plays only (offline plays, `POST /plays`, do not set it). Per album, like `lastListenedAt`. `sort=recent` is "Recently Played". |
| `progress` | string\|null | Live REST answers only, not the feed. For the caller: `playing` (the now-playing album, §8), `unfinished` (an open album point, or a start without an album play after it whose point expired after 14 days or went with its songs), `finished` (no point and an album play at or after the last start, which needs a start: an album played only by scattered plays is `null`), `null` (never started). Clients read it instead of inferring it from a missing point. |
| `resume` | ResumePoint\|null | Live REST answers only. The caller's album point (§8, with `target`), or `null`. Left out of album list ETags (§2.7). |

**Song**

| Field | Type | Notes |
|---|---|---|
| `id`, `title`, `sortTitle` | string | |
| `albumId`, `albumName` | string | |
| `artistName`, `artists` | string, `[{id, name}]` | Track artists (see below). |
| `albumArtistName`, `albumArtists` | string, `[{id, name}]` | |
| `credit` | `[{text, artistId?}]` | The artist credit to display (see below). |
| `track`, `disc` | int\|null | |
| `discSubtitle` | string\|null | |
| `durationMs` | int | Exact, from the stream. |
| `sampleCount` | int\|null | Exact PCM frames of the original when known (gapless checks). |
| `year`, `genres`, `tags` | int\|null, string[], string[] | `genres` and `tags` are the album's. |
| `file` | `{suffix, contentType, codec, bitRate, bitDepth, sampleRate, channels, sizeBytes, contentHash}` | The original. `contentHash` = SHA-256 of the file bytes (hex), also its download ETag. |
| `replayGain` | `{trackGainDb, trackPeak, albumGainDb, albumPeak}` | Computed, else embedded tags; members null when unknown; never omitted. |
| `cover` | Cover\|null | Always the album's cover. |
| `waveform` | `{etag}`\|null | Null until computed. |
| `createdAt`, `updatedAt` | timestamp | Content only. |
| `userRating`, `starredAt`, `playCount`, `lastPlayedAt` | | User data. |

**Artist**: `id`, `name`, `sortName`, `sortKey`, `letter` (as on Album), `genres`, `albumCount`, `songCount`,
`releaseCount`, `accent` (§6.7), `windowColors` (§6.9), `cover` (Cover\|null: an admin upload, else the artist provider's image, else null;
never an album cover; §6.5), `userRating`, `starredAt`, `playCount`, `lastPlayedAt`, `meanRating`, `ratedCount`,
`lastStartedAt`, `updatedAt`.

- `genres` are the most common genres of the artist's own albums.
- `releaseCount` is the number of the artist's own albums; it tells an app whether the artist menu entries "Play newest"
  and "Play best" apply (§7.9.15).
- `lastStartedAt` (timestamp\|null) is the newest `lastStartedAt` of the artist's own albums (album artist),
  compilations skipped; `GET /artists?sort=recent` lists by it. User data in the feed.
- `meanRating` (number\|null) is the mean `userRating` of the artist's own albums (album artist, not "appears on"; live
  albums only) that are rated above 0, rounded half up to one decimal (13/4 = 3.25 → `3.3`; a whole mean is a plain
  number, `4` = 4.0); `null` when none is rated. `ratedCount` (int) is how many albums that mean is over (0 with
  `null`). They are the numbers the web artist page shows, and are on every Artist: `GET /artists/{id}`, `GET /artists`,
  search and the change feed. The artist's own `userRating` is separate and not part of the mean. In the feed they
  are user data (§5.1).
- Artists come from album artists, sidecar guests (`credits.with`) and the track artists of compilations only: elsewhere
  a song's `artists` are its album's artists, so no client links to an artist that does not exist. `GET /artists` and
  artist search show artists with albums of their own (album artists); `role=all` adds
  guests and compilation track artists. A song's `artistName` and `credit` show its album's artists, spelled as the album
  says, whatever the track tag says ("BABYMETAL", not "Babymetal & Electric Callboy"); only compilations show their
  track artists. Sidecar guests (`credits.with`) belong to the album, not to its songs.

**`credit`** on Song and Album is the artist credit to display, as pieces in order:
`[{"text": "BABYMETAL", "artistId": "ar_…"}, {"text": " & "}, {"text": "Electric Callboy", "artistId": "ar_…"}]`. A piece
with `artistId` is a link, the others are plain text, so clients never parse names. Album: the album artists joined with
" & ". Song: its `artists` joined with " & ", each a link (the album's artists, or a compilation's track artists);
`artistName` is the same text.

**Playlist**: `id`, `name`, `comment`, `owner {id, name}`, `public`, `readOnly` (true when not owned), `songCount`,
`durationMs`, `cover` (Cover\|null, §6.5), `accent`, `windowColors`, `version`, `createdAt`, `updatedAt`, `updatedBy` (`{deviceId,
deviceName}`\|null, the device of the last client write, for the replayed `PUT` of §2.8), `mosaic` (§7.9.15), and
`songIds` (not in lists or search; in the feed, in `GET /playlists/{id}` and in every playlist write response).

**Cover**: `{ "id": "cv_<hash>", "etag": "\"…\"", "sizes": [192, 472, 960, 1440], "original": {"width": 1400, "height":
1400} }`. `id` is derived from the source image bytes, so the same image always has the same id and URL. `generated:
true` marks a playlist picture Segno made (Shelf/Fan, transparent PNG, §7.9.15); it is absent for uploads and album
covers, also when a one-album playlist uses its album's cover. Clients key on this flag, never on the id's form, e.g. to
draw a generated picture without a tile behind it.

**User data is per user**: `userRating`, `starredAt`, `playCount`, `lastPlayedAt`, `lastListenedAt`,
`lastStartedAt`, `meanRating` and `ratedCount` on every object, list, sort, filter, station and feed are the calling
user's own; another user's ratings and plays never show. An item the user has no user data for reads as unrated, not
starred, never played.

**Userdata record** (feed only): `{ rating, starredAt, playCount, lastPlayedAt }`. An album's also has `lastListenedAt` and
`lastStartedAt` (an album play bumps the album's user data; a start bumps the album's and
its own artists' user data). An artist's also has `lastStartedAt`, `meanRating` and `ratedCount`.

## 5. Library API

### 5.1 Change feed

`GET /api/v1/library` → `{ "generation": "g_…", "counts": {artists, albums, songs, playlists}, "lastScanAt", "scanning",
"libraries": [{id, name}] }`. `generation` changes with every content change the user can see; not with user data and
not with derived data (gain, renditions, accents, window colours, waveforms), which still appear in the feed as upserts.

`GET /api/v1/library/changes?cursor=<c>&limit=500&types=artist,album,song,playlist,userdata,resume`

```json
{
  "phase": "snapshot",
  "changes": [
    { "op": "upsert", "type": "album", "id": "al_1", "data": { "...": "Album" } },
    { "op": "delete", "type": "song", "id": "so_99" },
    { "op": "upsert", "type": "userdata", "id": "album:al_1", "data": { "rating": 4, "starredAt": null, "playCount": 12, "lastPlayedAt": "…" } }
  ],
  "cursor": "c_…",
  "hasMore": true
}
```

- **First call without `cursor`**: a paged snapshot of everything the user can see: artists, albums, songs, playlists,
  then userdata and resume items, each in id order; `phase: "snapshot"` until the last snapshot page, then the same cursor
  continues with `phase: "changes"`.
- **Consistency**: the snapshot records the change-log position at its start and, after its last page, replays every
  change since. Entities may appear twice; `upsert` is idempotent, `delete` of an unknown id is ignored. The client index
  is exact when `phase == "changes"` and `hasMore == false`.
- **Incremental**: changes in commit order; the server MAY coalesce several changes of one entity within a page.
  `hasMore: false` = caught up.
- **Empty**: no news → `200 changes: []`, same cursor. The response ETag is the head cursor; `If-None-Match` with it →
  `304`.
- **Expiry**: deletions (of songs, albums, artists and playlists) are remembered for 30 days. A cursor older
  than the oldest deletion the server still remembers → `410 cursor_expired`: the client starts a new snapshot and keeps
  its old index visible until it completes. The same check applies to snapshot cursors, which have no time limit of their
  own: a snapshot page answers `410` only once a deletion made after the snapshot started has been forgotten, so only a
  snapshot left unfinished for about 30 days expires (pruning runs once a day, with the daily scan). A client that gets
  `410` mid-snapshot discards the partial snapshot and starts again without `cursor`.
- **Reset**: `{ "op": "reset" }` (e.g. the database was restored from a backup or an upgrade changed the feed): drop the
  index and snapshot again.
- **Best New offline**: albums carry `releaseKey` (§4.5). Best New (`sort=highlights`) from the index are the albums with
  `userRating >= 4` sorted by `releaseKey`, then `id`, bytewise; rating changes come as user data, the key with the album.
- `userdata` ids are `song:<id>`, `album:<id>`, `artist:<id>`; user data is never a content change. The feed carries
  the calling user's user data only (§4.5); the snapshot has an item for each live item the user has user data for.
- An artist's userdata carries `meanRating` and `ratedCount` (§4.5). Rating an album sends, besides `album:<id>`, an
  `artist:<id>` userdata upsert for each of the album's own artists (not guests), as a play does for `playCount`; the
  artist object itself does not come again. A scan that removes, brings back or re-credits an album usually changes the
  artist's counts, so the artist comes again as content with the new values; a change that leaves its counts alike (a
  rated album replaced by a new one in the same scan) shows at the next rating of one of its albums or a new snapshot.
- **Resume items**: the caller's album resume points (§8), type `resume`, id `album:<albumId>`, so a client can keep
  Continue and every album's progress in its local index (offline, in the car). `upsert` carries the point without
  `target` (`kind`, `targetId`, `songId`, `index`, `positionMs`, `songDurationMs`, `updatedAt`, `updatedBy`);
  `delete` when the point goes (an album play, its songs forgotten, 14 days unwritten, §8). They come after the userdata
  in a snapshot and in commit order among the changes; `types=resume` selects them. A point moves with every track
  change, pause and stop, so `library.changed` follows those too.
- Playlist upserts carry `songIds`. No `fields=` on the feed.

### 5.2 Lists

`GET /api/v1/albums`, `/artists`, `/playlists`: offset pagination, `fields=`, filters:

| Parameter | Values |
|---|---|
| `sort` | albums: `name` (default), `artist`, `added`, `released`, `played`, `playCount`, `year`, `rating`, `random`, `highlights`, `recent` (a cursor list, below); artists: `name`, `albumCount`, `played`, `recent`, `random`; playlists: `name`, `updated` |
| `order` | `asc` (default; `desc` default for `added`, `released`, `played`, `playCount`, `rating`, `highlights`, `recent`; albums' `recent` is `desc` only) |
| `progress` | `unfinished` / `finished`: albums' `sort=recent` only |
| `letter` | `A`–`Z` or `#` (§5.4), with `sort=name` only |
| `genre`, `tag`, `year`, `fromYear`, `toYear`, `artistId`, `albumId`, `libraryId` | filters; `genre` matches `genres`, `tag` matches `tags` (the same list) (albums) |
| `role` | artists: `albumArtist` (default) / `all` (§4.5) |
| `rated` | `true` / `false` (unrated) |
| `minRating` | 1–5 |
| `starred` | `true` |
| `addedSince`, `playedSince` | timestamp |
| `seed` | with `random`: same seed, same order (stable paging) |

Ties break by `sortName`, then `id`.

- `played` lists only items with `lastPlayedAt != null`.
- `highlights` (albums, shown as Best New on Home; `GET /albums?sort=highlights&limit=24`) lists only albums
  with `userRating` 4 or 5, newest release first: by release year (`releaseDate`, else `originalReleaseDate`, else
  `year`), and within a year albums with a full release date by that date, albums with only the year by the day they
  were added (`createdAt`, UTC) counted inside that year (added in a later year = 31 December of the release year, added
  before it = 1 January; year and month without a day: clamped into that month the same way); ties by `createdAt`, newest
  first; undated albums last. A row shows the month and year when `releaseDate.month` is set, else the year. Every
  Album's `releaseKey` (§4.5) is its place in this order, so a client gets the same list offline: albums with
  `userRating >= 4`, sorted by `releaseKey` then `id` bytewise (ties as above, then by `sortName`, then `id`).
  `order=asc` is not that key reversed (undated albums still come last, and ties stay by `sortName` ascending);
  `sort=released` keeps its own order (the release date without the year clamp).
- `recent` (albums, Home's Recently Played) is **every album started as an album** (`lastStartedAt`, §4.5),
  newest first, whatever became of it: finished, abandoned, skipped or still playing. Single songs from a playlist never
  put an album in it. The **now-playing album** (§8) comes first on the first page with `progress: "playing"`, also
  before its 30 s are heard (a client may skip it; Home shows it as the big cover). Each item is the Album with `progress`
  and `resume` (§4.5). `progress=unfinished` or `progress=finished` filters by progress (the now-playing album is in
  neither); album filters (`genre`, `artistId`, …) apply as usual. It is a **cursor list** (§2.5), unlike the other
  sorts: `limit` (default 20, max 500) and `cursor` (opaque: the last entry's `lastStartedAt` and album id), answer
  `{ "items": [...], "cursor": "…", "hasMore": bool }` (`cursor` is `""` when the list is empty), no `total` or
  `generation`; `offset`, `letter` and `order=asc` are `400`. Pages neither repeat nor skip an entry while the list
  stands still; an album that is started again moves to the top, which a client picks up by reloading the first page on
  `userdata.updated`, `resume.*`, `live.updated` and `library.changed`. `fields=` selects as usual. Example:
  `GET /albums?sort=recent&limit=24` → `{ "items": [ { "id": "al_7", "name": "…", …, "lastStartedAt":
  "2026-12-03T21:04:11.000Z", "progress": "unfinished", "resume": { "kind": "album", "targetId": "al_7", "songId":
  "so_3", "index": 2, "positionMs": 61000, … } }, … ], "cursor": "…", "hasMore": true }`.
- `recent` (artists) lists the artists of started albums by their `lastStartedAt`, newest first, each once, compilations
  skipped; an offset list like the other artist sorts. Artists' `played` stays "any play".

Objects:

- `GET /api/v1/albums/{id}?include=songs` → `{ "album": Album, "songs": [Song] }` (disc, track, then title order). The
  answer also carries `dislikedStations: ["calm"]`, the station ids the caller disliked the album on (§10.1), in
  station order; absent when none.
- `GET /api/v1/artists/{id}?include=albums` → `{ "artist": Artist, "albums": [Album] }` (albums where the artist is an
  album artist first, then albums where they only appear on tracks, each group by `originalReleaseDate` else
  `releaseDate` else `year`, then `sortName`; `appearsOn: bool` per album).
- `GET /api/v1/playlists/{id}?include=songs` → `{ "playlist": Playlist, "songs": [Song] }`.
- `GET /api/v1/songs?ids=so_1,so_2` → `{ "items": [Song] }`: the songs with those ids, in the order asked, each once;
  `fields=` selects as usual. An unknown, removed or hidden id is left out, as in a queue's `include=songs`. For a
  client that keeps no copy of the library and meets a song id it does not know (a queue event carries ids only). No
  `ids`: `400`; more than `limits.pageSize` ids: `413 payload_too_large`.

### 5.3 Playlists (write)

Whole-list writes, like queues: save queue as playlist, add to playlist, remove, rename, delete.
Edit rights come from `readOnly`.

- `POST /api/v1/playlists` `{name, comment?, public?, songIds}` → `201 Playlist` (`version: 1`). `Idempotency-Key`. A
  playlist holds at most 10 000 songs, more is a `400`.
- `PUT /api/v1/playlists/{id}` `If-Match: "<version>"`, `{name, comment, public, songIds}` → `200`.
  `409 version_conflict`, `428`, `422 unknown_items`, `403` when not owned.
- `POST /api/v1/playlists/{id}/songs` `{ "songIds": [...] }` → `200 Playlist`: append, no `If-Match` (append commutes;
  "Add to playlist" needs no read first). Order and duplicates are kept. `Idempotency-Key`: without one, a request sent
  twice adds the songs twice.
- `PATCH /api/v1/playlists/{id}` `{name?, comment?, public?}` with `If-Match` → `200`: rename without sending the list.
- Removing songs is a `PUT` of the whole list with `If-Match`; a `409` tells the client to re-read first.
- `DELETE /api/v1/playlists/{id}` with `If-Match` → `204`.
- When a scan removes songs, they disappear from `songIds` (a playlist upsert in the feed, `version` +1, `updatedBy`
  unchanged). If such a song comes back within 30 days (§4.4) it reappears at its old position (another upsert,
  `version` +1). A `PUT` of the list while a song is gone drops it for good.
- Playlist files in the library (`.m3u`) are not imported.

### 5.4 Letters and sort keys

- Rule (one function, used for `letter`, `sortKey`, `sort=name` and `letter=`): take `sortName` (tag sort name, else
  name, with the ignored articles removed; default `The El La Los Las Le Les Die Der Das`), Unicode NFKD, drop combining
  marks, spell out the letters NFKD does not split (ø→o, æ→ae, ß→ss, þ→th, …), upper-case, first character; `A`–`Z` is
  its own letter, anything else is `#`; `#` sorts first. Within a letter, collation is the Unicode root collation of the
  folded `sortName` (NFKD, marks dropped, case-folded; the spelled-out letters only pick the section), then `id`.
- Every Album and Artist carries its section as `letter` and its position as `sortKey` (§4.5), in the change feed, lists
  and single reads alike, so a client orders and sections its own index: sort by `sortKey` bytewise, ties by `id`
  bytewise; `order=desc` reverses `sortKey` but keeps ties by `id` ascending (§5.2). The sections are the runs of equal
  `letter` (= the first character of `sortKey`). Compare
  `sortKey` only with other `sortKey` values of the same server: it is not meant to be shown or parsed, and its length
  varies.
- `sortKey` changes only with `sortName`, which is a content change: the object comes again in the feed. The ignored
  articles and the folding are constants in code, not settings; if a server update ever changed them, the stored keys
  (and the server's own order) would change only as each album or artist is rewritten by a scan, and each such change
  goes through the feed as well.

### 5.5 Ratings

- `PUT /api/v1/albums/{id}/rating` `{ "rating": 0..5 }` → `200 { "rating": 4 }`. 0 clears. Idempotent. The rating is the
  calling user's (§4.5). Album ratings are first-class (not derived from songs) and drive the Auto-DJ stations (§10.1).
  Songs and artists are not rated through the API; their `userRating` and every `starredAt` are kept as stored (an
  artist's `meanRating` follows its albums, §4.5).
- Each write emits a `userdata` change for the user and a `library.changed` push event.

### 5.6 Search

`GET /api/v1/search?q=<text>&types=album,artist,song,playlist&limit=20&offset=0&fields=`

```json
{ "albums": { "items": [Album], "total": 3 }, "artists": { "items": [Artist], "total": 1 },
  "songs": { "items": [Song], "total": 40 }, "playlists": { "items": [Playlist], "total": 0 } }
```

- `types` defaults to all four; `limit` (max 100) and `offset` apply per type; `limits=album:24,artist:16,song:40`
  overrides per type.
- Matching: case- and diacritic-insensitive; every query word must prefix-match a word of the name, sort
  name, or an artist name (albums and songs also match their artists, so "radiohead ok" finds the album; songs also match
  their album name).
- Ranking: exact name, then name prefix, then all words in the name, then artist matches; ties by the
  plays of all users together desc, then `sortName`.
- Playlists match by name only: those the user can see. Empty `q` → `400`.
- `role` (`albumArtist` default, `all`) picks the artists as in §5.2.

## 6. Media

All media endpoints accept the bearer token and answer `HEAD`. Streams, downloads and
covers send `Accept-Ranges: bytes` (except a `partial` transcode, §6.3).

### 6.1 Stream and transcode policy

`GET /api/v1/songs/{id}/stream?format=original|opus&maxBitrate=<bit/s>&offsetMs=<ms>`

- **The client decides**, for example: unmetered network → `format=original`; metered →
  `format=opus`, `maxBitrate=128000`. A track keeps the format it started in.
- `format=original` (default): the file as stored. `maxBitrate` is ignored for `original`.
- `format=opus`: Ogg Opus at the given bitrate rounded down to the nearest of 64 000, 96 000, 128 000, 160 000 and 192
  000 (default 128 000). The server MAY send the original instead when it already is Opus at ≤ the requested bitrate,
  and then says so with `Segno-Transcode-State: original`.
- A file that changed on disk since the last scan answers `503 unavailable` with `Retry-After`, also for originals and
  downloads; Segno scans its folder again meanwhile.
- **No gain applied**: Opus output gain is 0; the client applies ReplayGain from metadata. The encoder settings (48 kHz,
  stereo at most, VBR) and the versions of the encoder tools are part of the transcode key, so a settings change or a
  tool upgrade yields new keys.
- **Gapless**: the Ogg Opus stream MUST carry the correct pre-skip and a final granule position such that the decoded
  length equals `ceil(sampleCount × 48000 / sampleRate)` of the original (exactly, for lossless sources).
  Sample-exact gapless playback depends on it.
- `offsetMs`: start a transcode at a millisecond position. A non-zero offset is its own transcode key, served
  `Cache-Control: no-store`. Seeking inside a complete transcode uses `Range` instead.

### 6.2 Stream metadata

Headers on every successful stream, download or `HEAD`:

| Header | Meaning |
|---|---|
| `Content-Type` | E.g. `audio/flac`, `audio/ogg; codecs=opus`. |
| `Content-Length` | Exact bytes of this response (full or range). Absent only for a `partial` transcode without known size. |
| `Segno-Audio-Codec` | `flac`, `opus`, `mp3`, `aac`, `alac`, `vorbis`, `pcm`, … of the bytes sent. |
| `Segno-Audio-Bitrate` | Real average bit/s of the bytes sent (not the requested maximum). |
| `Segno-Audio-Sample-Rate`, `Segno-Audio-Channels` | Of the bytes sent. |
| `Segno-Duration-Ms` | Exact audio duration of the whole resource. |
| `Segno-Total-Length` | Exact byte length of the whole resource (when known). |
| `Segno-Transcode-State` | `original` \| `complete` \| `partial`. |
| `Segno-Transcode-Key` | Transcodes only (not originals). Hash of (file `contentHash`, title, artist and album name, format, bitrate, offsetMs, encoder settings version incl. ffmpeg and libopus versions). Same key = same bytes. |
| `ETag` | `"<contentHash>"` for originals, `"<transcode key>"` for transcodes. |
| `Cache-Control` | `private, no-cache` (revalidate with the `ETag`: a song id keeps its id when its file is replaced, §4.4); `no-store` for `offsetMs > 0`. Clients key cached originals by `(songId, contentHash)` and cached transcodes by the transcode key. |

### 6.3 Range on transcodes

- A **complete** transcode (`Segno-Transcode-State: complete`) is served like a static file: exact `Content-Length`,
  `206` for `Range`, `If-Range` honoured.
- An **uncached** transcode is produced on the first request and streamed to the client as it is produced (the server
  writes it to its cache at full speed and sends from there): `Segno-Transcode-State: partial`, `200`, chunked, without
  `Content-Length`/`Segno-Total-Length`, without `Accept-Ranges`, but with `Segno-Duration-Ms` and `Segno-Transcode-Key`.
  The same bytes are cached; the next request gets `complete`.
- While that transcode is being produced, a second request without `Range` gets the same `partial` stream from the
  start; a `Range` request → `503 unavailable` + `Retry-After` (seconds until it is expected to be complete). When the
  server is busy with other transcodes, a stream request waits up to about 10 s, then `503` + `Retry-After`. `HEAD` never
  starts a transcode. A client that needs to seek before then uses `offsetMs` (§6.1).

### 6.4 Downloads (offline)

`GET /api/v1/songs/{id}/download?format=original|opus&maxBitrate=…`

Same formats and keys as §6.1, but the response is always **complete and exact**:

- If the transcode is cached: `200`/`206` with exact `Content-Length`, `Segno-Total-Length`, strong `ETag`; `Range` and
  `If-Range` resume an interrupted download. `Content-Disposition: attachment`.
- If not: `202` with `Retry-After` and `{ "state": "preparing", "progress": 0.4 }`; the server prepares it in the
  background. The client retries.
- `HEAD` gives the exact size of an original and of a transcode that is ready (Music storage estimates; "Keep free space").
  For any other transcode it answers `202` and prepares nothing: only a `GET` starts the work.
- A completed download is verified by the client against `ETag` (originals: SHA-256 = `contentHash`).
- A client's playback cache (prefetch) uses this endpoint too; streaming playback uses §6.1.

### 6.5 Cover art

- A playlist's cover is its uploaded image, else the picture Segno makes (§7.9.15). Albums and artists get external
  artwork (below). No image → `cover: null` (never a placeholder).
- **Playlist cover upload**: on the admin page (§7.9.14), `image/jpeg` or `image/png`, ≤ 10 MB.
- `GET /api/v1/covers/{coverId}?size=192|472|960|1440|original` → image. Renditions are always `image/webp` (no `Accept`
  negotiation). Any other positive size is served as the next larger size in the list, a size above 1440 as 1440 (64 and
  128 → 192, 288 → 472, 600 → 960, 1024 → 1440); a size that is not a positive integer → `400`. `original` (or no
  `size`) returns the source bytes as found, with their own type (JPEG, PNG or WebP). The sizes offered are those in
  `GET /server` `covers.sizes`; renditions are square-fitted (longest side = size, no upscaling) in sRGB. A source with
  transparency keeps it in its renditions (WebP with alpha; Segno's playlist pictures and transparent uploads); an
  opaque source gives an opaque rendition. They are rendered on first request.
- **Rendition caching**: `GET /server` `covers.version` is the renderer version; it changes when Segno renders
  differently (other arguments or ImageMagick build). A rendition's ETag includes it. A client appends
  `&v=<covers.version>` to rendition URLs: such a URL is served `private, max-age=31536000, immutable`, and a new renderer
  gives new URLs. Without `v` (or with an old one) a rendition is served `private, max-age=86400` and revalidated with its
  ETag. `size=original` is content-addressed by the cover id and stays immutable.
- `coverId` is derived from the source image bytes, so the same image always has the same id and URL. `ETag` =
  hash(source bytes, size, format, renderer version).
- A new image for an album gives a new `coverId`; old ids stay valid for 30 days, then `404`.
- Artwork is external: an album's cover is an admin's upload (web page), else the best image of the configured album
  artwork providers (the folder's cover.* or embedded art, and web sources such as Deezer and iTunes); an artist's cover
  is the upload, else the artist providers' best image, else `null`. Both carry `accent` and `windowColors`.

### 6.6 Waveforms

`POST /api/v1/batch/waveforms` `{ "songIds": [...] }` (max `limits.waveformBatch`) →
`{ "items": { "<songId>": { "etag": "…", "data": "<base64>" } }, "pending": [...], "missing": [...] }`. `data` is the
waveform blob (`application/vnd.segno.waveform.v2`), exactly **808 bytes**:

| Offset | Size | Content |
|---|---|---|
| 0 | 4 | int32 big-endian, format version = `2` |
| 4 | 4 | int32 big-endian, bar count = `200` |
| 8 | 800 | 200 × IEEE-754 float32 big-endian, each finite and in [0, 1] |

A client rejects any other size, version or count, or a value outside [0, 1].

The values are computed so:

1. Decode the **original** file (never a transcode) to interleaved PCM at its native rate and channel count. Integer
   16-bit samples are `s / 32768`; float samples are used as is; other integer widths `s / 2^(bits−1)`.
2. `F = max(1, floor(durationUs × sampleRate / 1 000 000))`, where `durationUs` is the container's declared duration.
3. Frame `i` (0-based, counting every decoded frame) goes to bucket `b = min(floor(i × 200 / F), 199)` (integer
   arithmetic).
4. For each sample of the frame, `v` = the sample clamped to [−1, 1] (non-finite → 0); `energy[b] += v²` (double),
   `count[b] += 1`; all channels contribute to the same bucket.
5. `rms[b] = sqrt(energy[b] / count[b])` as float32, 0 when `count[b] == 0`.
6. `max = max(rms)`; if `max > 0`, every value becomes `min(max(rms[b] / max, 0), 1)`. Linear: no curve, no floor (the
   client draws the v³ curve).

Rules:

- `etag` = hash(`contentHash`, algorithm version); it is also the Song's `waveform.etag`.
- Not computed yet → in `pending`, computed soon (requested songs first), with `media.ready` to the asking device (§11.2).
  Unknown, removed or undecodable songs → in `missing`.
- Equivalence: decoders differ in priming and end trimming by a few frames, so an implementation in a client may differ
  slightly. Identical PCM input MUST give identical bytes; with different decoders each bar may differ by at most 0.001.

### 6.7 Accent colours

Every object with a cover carries `accent` (Album, Playlist, Artist, and the `target` of a resume point, §8):

```json
{ "algorithm": "segno-artwork-accent", "version": 2, "coverId": "cv_…", "kind": "chromatic",
  "color": "#C74A47", "rgb": [0.7803921568627451, 0.2901960784313726, 0.2784313725490196],
  "raw": "#C8635E", "text": "#EC928B", "onAccent": "#FFFFFF", "washOpacity": 0.16,
  "backdrop": { "color": "#B25350", "strength": 1.0 } }
```

**Palette** (version 2): Segno computes every colour a client paints from the cover, so all apps look the same. `raw` is
the fill (▶ glyphs, stars, seek bar), `text` any text in the accent, `onAccent` a glyph on a `raw` fill, `washOpacity`
the opacity of a `raw` wash behind text, `backdrop` the backdrop glow's colour and strength factor (the client's own
opacities are multiplied by it). Opacities, blur and layout stay on the client. Clients use the values as served; Segno
derives them from `color` and `kind`, a `brand` accent like a chromatic one. `onAccent` goes by the luminance of `color`
(white on most coloured covers), and `neutral` and `tintedNeutral` accents have a near-white `raw` with a dark
`onAccent`. `text` has at least 7 : 1 contrast on `#090B0D`. `GET /server` `accents.fallback` is the brand colour's
object (`kind: "brand"`, no `coverId`) for objects without a cover, whose `accent` stays `null`. A server upgrade that
raises the accent `version` rewrites existing objects in the background (each object comes again in the feed), so for a
short while after such an upgrade some objects still carry the older `version` without the newer members.

- **Algorithm** `segno-artwork-accent`: the cover is reduced to 32 × 32 pixels, and a selector picks one colour and its
  `kind` from them. The reference is Segno's own code (`internal/media/accent.go` in the Segno repository); Appendix A
  describes its test vectors. An implementation elsewhere can differ completely on covers with two equally strong colours;
  one accent from the server keeps all clients consistent and lets them theme before the image has loaded.
- **Input pipeline**:
  1. Source = the cover's **original** bytes (§6.5), not a rendition.
  2. Full-size decode, with ICC profiles honoured and EXIF orientation ignored, capped at 2048 px on the longest side (box
     filter).
  3. Convert to sRGB, **premultiplied** RGBA8.
  4. Box downsample → 32 × 32 premultiplied RGBA8, 4096 bytes in row order from the top left.
  5. Un-premultiply → 1024 pixels (channel/255/alpha, clamped to 1, alpha kept).
  6. Select → `kind` ∈ `chromatic` | `tintedNeutral` | `neutral` | `brand`, and an sRGB colour.
- **Output**: `rgb` = the selector's doubles (unrounded); `color` = the same rounded to 8-bit hex. The fill, text and
  backdrop colours come from Segno (palette above); `brand` objects carry the brand colour's palette.
- `coverId` ties the accent to its image; a new algorithm version is a new `version` and a client with its own
  implementation recomputes only for a version it does not know.
- `GET /api/v1/covers/{coverId}/accent` → the same object, `ETag`, for covers outside a payload.
- Without ImageMagick `features.accents` is not listed and `GET /server` `accents` is `null`.
- Test vectors: Appendix A.

### 6.8 Media tickets

Not offered.

### 6.9 Window colours

Colours for a whole window painted from the cover, for a client that offers one. Every object that carries `accent`
carries `windowColors` too (Album, Playlist, Artist, and the `target` of a resume point, §8):

```json
{ "algorithm": "segno-window-colors", "version": 1, "coverId": "cv_…",
  "scheme": "light", "ground": "#F3E600", "ink": "#191800", "accent": "#D51675" }
```

| Field | Use |
|---|---|
| `scheme` | `dark` or `light`: whether the ground counts as dark, for the title bar and the system's own controls |
| `ground` | the whole window, one flat colour |
| `ink` | titles, text and the Play button; nearly white on a dark ground, nearly black on a light one |
| `accent` | stars, the played part of the waveform, the playing song, switched-on buttons |

- They are independent of `accent` (§6.7), which is made for nearly black windows: each has its own `version`, and a
  change to one leaves the other as it is. The `accent` in here is another colour than `accent.color`. Do not mix the two
  sets in one window.
- Other tones come from these: second lines are `ink` at 75 % opacity, the rest of the waveform is `ink` at 24 %, the glyph
  on the Play button has the colour of `ground`.
- **Contrast** (WCAG 2): `accent` is meant for signs and large text. It aims at 3 : 1 on `ground`, often has no more and can
  stay slightly below, so a client that uses it for small text decides whether that is enough. `ink` has more than 4.5 : 1
  on nearly every cover and about 4 : 1 on the worst. A cover with no other telling colour has `accent` = `ink`.
- `null` until computed and without a cover. `GET /server` `windowColors.fallback` is the object for windows without a cover
  (no `coverId`).
- A server upgrade that brings the colours or raises their `version` computes them in the background, and each object comes
  again in the feed. `coverId` ties them to their image.
- `GET /api/v1/covers/{coverId}/window-colors` → the same object, `ETag`, for covers outside a payload.
- Without ImageMagick `features.windowColors` is not listed and `GET /server` `windowColors` is `null`. A server that does
  not know window colours sends none of these members, so a client treats a missing `windowColors` like `null`.

**Algorithm** `segno-window-colors`. The reference is Segno's own code (`internal/media/windowcolors.go` in the Segno
repository). A small difference in the picture can change the result, so clients use the served colours and do not compute
their own. Channels are sRGB values from 0 to 1, *contrast* is that of WCAG 2, and "mix a with b by t" is `a + (b − a) × t`
per channel.

1. Picture: the cover's **original** bytes, ICC profiles honoured, EXIF orientation ignored, converted to sRGB, fitted into
   192 × 192 px (Lanczos filter, never enlarged), of that the middle square. Pixels with an alpha under 128 of 255 do not
   count; the others count with their un-premultiplied colour.
2. Sort the pixels into 4096 boxes, 16 steps for each channel. A box's colour is the average of its pixels; the fullest box
   gives `main`.
3. `scheme` is `dark` if white has more contrast to `main` than black has, else `light`.
4. `ground`: dark: `main` mixed with white by 0.02, or by 0.035 if its luminance is under 0.02. Light: `main` mixed with
   black by 0.045.
5. `ink`: dark: white mixed with `main` by 0.05. Light: black mixed with `main` by 0.1.
6. `accent`: of the boxes with at least 1/70 of the counted pixels (rounded down) and a contrast of at least 1.7 to `ground`, the one with
   the highest `n^0.35 × min(contrast, 4) × (0.15 + max(r, g, b) − min(r, g, b))`, `n` being its pixels; `ink` if there is
   none. While its contrast to `ground` is under 3, mix it with `ink` by 0.12, at most 12 times.
7. Round to 8 bits per channel.

## 7. Queues, leases, playback state

### 7.1 Queue object

| Field | Type | Notes |
|---|---|---|
| `id` | string | `q_…`. |
| `name` | string | 1–100 chars; need not be unique. Without `name`, `load` takes the name of the album, playlist or artist, cut to 100. |
| `items` | string[] | Song ids in order; duplicates allowed; max 10 000. Omitted in summaries. |
| `albumIds` | (string\|null)[] | With `items`: parallel to `items`, each item's album id or `null` for a missing song (§7.9.15). |
| `runs` | QueueRun[] | Only with `fields=runs`: `items` as album blocks and single songs, see below. |
| `itemCount` | int | Always present. |
| `currentIndex` | int | 0-based; 0 for an empty queue. |
| `currentSongId` | string\|null | `items[currentIndex]`. |
| `positionMs` | int | Position in the current item at `positionAt`. |
| `positionAt` | timestamp | Server time when `positionMs` was recorded. |
| `positionMsAt` | int | `positionMs` extrapolated to when the object was rendered (§7.9.2). |
| `state` | enum | `playing` \| `paused` \| `stopped`. |
| `finished` | bool | Playback ran past the last item (§7.7). |
| `shuffle`, `repeat` | bool, enum | The live queue's modes (§7.9.15). |
| `station` | string | The station id when a station feeds the queue (§10.1); absent on a plain queue. |
| `playlistId` | string | The playlist the queue was loaded from (`load {playlistId}`, §7.9.5); absent on any other queue. Kept through edits, and when the playlist is deleted later (it then names a playlist that no longer exists). Clients show such a queue as that playlist as a whole (its name is the queue's `name`), whatever album runs it holds. |
| `now` | object\|null | The current song's display block (§7.9.3). |
| `version` | int | From 1; +1 on every change except heartbeats and lease renewals (§7.3). |
| `updatedAt`, `updatedBy` | timestamp, `{deviceId, deviceName}` | Last write by a device. |
| `playedAt`, `playedBy` | timestamp\|null, `{deviceId, deviceName, kind}`\|null | Last playback write by the lease holder, see below. Both `null` until the queue is first played. `kind` is the device's kind as on `lastPlayer` (§7.9.17), from what Segno last stored for that id, also offline or signed out; `null` when Segno has no device row for the id (after `segno token revoke`, revoke or delete on the Devices page; `lastPlayer.kind` is never null and shows `"other"` then). |
| `lease` | Lease\|null | The current player. |
| `createdAt`, `createdBy` | timestamp, `{deviceId, deviceName}` | |

**playedAt / playedBy** answer "where did I last listen": `updatedAt` cannot, since it also moves when
another device edits the queue (the Mac appends to the phone's queue). They are set, to the server time and the playing
device, only by a `play_here` grant (§7.9.7) and by the holder's writes of kind `track`, `seek` and `state` (§7.6), a
pause or a release included. Never by edits (`/live/edit`, station refill), a routed grant before the target writes,
revokes or expiry. Heartbeats do not move them, except that the first heartbeat of a new holder sets them when it is not
already the queue's player; like any heartbeat it steps no version and sends no event, so a queue list shows
it with the next real write. `GET /queues?station=all` lists DJ queues too (§10.1), all by `playedAt`, so the first one is
the one played last.

```json
"playedAt": "2026-11-21T18:42:07.311Z",
"playedBy": { "deviceId": "0d3c0000-…", "deviceName": "Pixel", "kind": "phone" }
```

**QueueRun** (with `fields=runs`): the queue's items in play order as **album blocks**
(the album block rule, §7.9.15: at least 3 consecutive songs of one album, in any track order) and **single
songs**, so a client can show "First · Alpha · 3 songs" without reading every song. An album run
with `count` ≥ 3 is an album block; every song outside a block is a run of its own with `count` 1 and its `title`, also
when its neighbours are from the same album. Together the runs cover `items` exactly: the first starts at 0 and each
starts where the previous one ended.

| Field | Type | Notes |
|---|---|---|
| `albumId` | string\|null | The songs' album; `null` for a run of missing songs. |
| `albumName`, `artistName` | string | The album's name and its album artists' name (the songs' `albumName`, `albumArtistName`). Absent on missing runs. |
| `cover` | Cover\|null | The album's cover (§4.5); `null` = no art. Absent on missing runs. |
| `start` | int | Index in `items` of the run's first song. |
| `count` | int | Number of songs in the run: ≥ 3 for an album block, 1 for a single song, ≥ 1 for missing songs. |
| `title` | string | The song's title on a single song (an album run with `count` 1); otherwise absent. |

The same album twice with something in between makes two blocks. **Missing songs** (removed by a scan or hidden, §7.2) keep
their place: consecutive missing items form one run `{"albumId": null, "start": …, "count": …}`. An empty queue has
`runs: []`.

```json
"runs": [
  { "albumId": "al_qZwXvbbSe6pc", "albumName": "First", "artistName": "Alpha",
    "cover": { "id": "cv_4098…", "etag": "\"…\"", "sizes": [192, 472, 960, 1440], "original": {"width": 1400, "height": 1400} },
    "start": 0, "count": 3 },
  { "albumId": "al_PSC2LN7SeyCo", "albumName": "Double", "artistName": "Beta", "cover": null, "start": 3, "count": 1, "title": "B" },
  { "albumId": "al_PSC2LN7SeyCo", "albumName": "Double", "artistName": "Beta", "cover": null, "start": 4, "count": 1, "title": "C" },
  { "albumId": null, "start": 5, "count": 2 }
]
```

**Lease**: `{ "leaseId": "ls_…", "deviceId": "…", "deviceName": "…", "grantedAt": "…", "expiresAt": "…", "renewMs":
30000 }`. `leaseId` is returned only to its holder; others see `null`. `renewMs` is the holder's heartbeat interval
(§7.9.4).

**Live position**: while `playing`, position = `positionMs + (serverNow − positionAt)`, capped at the song's duration.
Clients extrapolate; the holder corrects with heartbeats.

### 7.2 Endpoints

Only Segno creates queues (`live/command load`, `new`); edits go through `/live/edit`, the station through
`load {stationId}` (§7.9). There is no `POST`, `PUT` or `PATCH /queues`.

| Method, path | Purpose |
|---|---|
| `GET /api/v1/queues` | Summaries (no `items`), last played first: by `playedAt` desc, a queue never played by its `updatedAt`. `ETag` = hash of all `(id, version)`. `fields=items` adds items, `fields=runs` adds `runs` (§7.1); both may be given (`fields=items,runs`). On queue endpoints `fields=` only adds, the one exception to §2.9's selecting rule. With `runs` the ETag also covers the runs (album names and covers change without a new queue version). DJ queues (§10.1) are left out; `station=all` includes them (any other `station` value is `400`). |
| `GET /api/v1/queues/{id}` | One queue; `include=songs` adds `songs: {songId: Song}`, a map unlike the arrays of albums and playlists, because a queue may hold the same song twice. `fields=runs` adds `runs` (§7.1). The `ETag` stays the version; with `include=songs` or `fields=runs` the answer is never `304`. |
| `PATCH /api/v1/queues/{id}/playback` | The holder's small position/state updates (§7.6). |

Queue contents change only through Segno: `/live/edit`, `live/command` (`load`, `new`, `skipAlbum`, `dislike`, `shuffle`)
and the station refill (§7.9). A client never hits a queue limit; Segno deletes old queues itself (the daily retention and
a safety cap, §7.8).

**Removed songs in queues.** A song removed by a scan stays in `items`; `include=songs` omits it, and the client skips
it when it comes up. The server never moves `currentIndex` because of it. If the song comes back within 30 days (§4.4)
it plays again. When the server forgets it (after 30 days) it removes the id from every queue in one version step per
queue (`currentIndex` stays on the same item, or the next one if the current item was removed) and emits
`queue.updated`. Such a server write leaves `updatedBy` unchanged (like expiry, §7.3). A song the admin hides (§4.4)
stays in `items` as missing until it is shown again; it is never removed from queues.

### 7.3 Version rules

`version` increments on create (Segno's `load`, `new`), every change Segno makes to the queue (`/live/edit`, the
`live/command` writes, station refill, removing forgotten songs), playback writes of kind `seek`, `track`, `state`, lease
grant, move, release, revoke and expiry. It does **not** increment on renewals or `heartbeat`, which only move
`positionMs`, `positionAt` and `lease.expiresAt`; a `304` stays valid while only those move.

`updatedBy` changes only on writes by a device, `updatedAt` on those and when Segno appends or prunes station albums. Expiry is a server action: it bumps `version` without touching
`updatedBy`, so a client can tell "another device changed it" from "the server noticed I vanished" (§12.2).

### 7.4 Optimistic concurrency

- The queue ETag is `"<version>"`; `If-Match` names the version the write is based on.
- One check per write; mismatch → `409 version_conflict` with `current`. No server-side merge.
- Two writes with the same `If-Match` MUST NOT both succeed.

### 7.5 Leases (no hard locks)

A lease says "this device plays this queue now"; it is not a lock. Segno grants, moves and revokes every lease; clients
never acquire, renew or release one with a call of their own, and there are no `lease.*` events. Timing (the 70 s TTL
and each lease's `renewMs`), heartbeats, the paused holder, expiry and release: §7.9.4; transfer and play here: §7.9.7.

### 7.6 Playback writes (small updates)

`PATCH /api/v1/queues/{id}/playback`

```json
{ "kind": "track", "cause": "next", "currentIndex": 4, "songId": "so_5", "positionMs": 0, "state": "playing", "release": false, "finished": false }
```

| `kind` | Who | Effect |
|---|---|---|
| `heartbeat` | holder | Sets `positionMs`, `positionAt = now`, renews. No version bump, no event. Every `renewMs` while playing. |
| `seek` | holder | Position jump. Version +1. |
| `track` | holder | New `currentIndex` + `songId` (+ `positionMs`) and the required `cause` (below). Version +1. |
| `state` | holder | `playing` / `paused` / `stopped`; optional `release`; `finished: true` only with `stopped`. `paused` ends the lease (§7.9.4). Version +1. |

- Only the lease holder writes playback (§7.9.4). Every write carries `Segno-Lease` (else `428`); `409 lease_lost` if the
  lease is not theirs (a holder back after its lease ran out: §7.9.4). `If-Match` is optional: with it, a write based on
  an older version gets `409 version_conflict` with `current`. A write may carry `Segno-Command` and
  `Segno-Command-Error` (§7.9.9).
- Required: `positionMs` for `heartbeat` and `seek`, `state` for `state`, `currentIndex` and `cause` for `track`; without
  them the write is `400 invalid_request` and a `Segno-Command` on it is not taken.
- Only `track` moves the current item: `currentIndex` on another kind may be left out, and one that is not the queue's is
  `400`. To guard such a write, send `songId` alone: it is compared with the current item.
- `songId` with `currentIndex` MUST equal `items[currentIndex]`, else `409 index_mismatch` with `current` (catches a skip
  on a list another device just replaced), also when `currentIndex` lies past the end of the list. Without
  `songId` such an index is `400`.
- `positionMs` is clamped to `[0, durationMs]`.
- `cause` says why the track changed: `auto` (the song ended and the player went on, repeat all included), `next`,
  `previous` or `jump` (the user, by hand, here or by a routed command), `repeat` (repeat one started the same song
  again), `resume` (the player re-reports the current item after a takeover or play here, also at 0:00). Missing or
  another value: `400 invalid_request` on `cause`. Segno reads it for the station skip rule (§7.9.5) and play counts
  (§7.9.13); it never guesses the cause from positions.
- Response `200` + `ETag` + Queue. Event `queue.updated` (not for heartbeats).

Client guidance: `state` on play/pause/stop, `track` on each track change, `seek` on a user seek, `heartbeat` every 30 s
while playing.

### 7.7 Finished queues

- When playback runs past the last item, the holder writes `kind: state, state: stopped, finished: true, release: true`.
- **A queue finished on one device is never replayed on another**: other devices show it as finished and never offer it
  as a handoff. It plays again only by explicit user action: a `live/command` that starts it again (`jump`, `switch` with
  an `index`, a `play` answered `play_here`), an edit that changes its items, or a holder `track` write; each resets
  `finished`.
- Finished queues are deleted after 2 days untouched (§7.8), except the user's live queue.

### 7.8 Queue retention

The server manages how long queues live: by age, below. Play of an album or playlist switches to the queue
it already has instead of adding one (the `load` row of §7.9.5), so the Queues list holds about one row per
album or playlist visit. There is no queue limit a client can hit (no `413`); a safety cap keeps the user's
200 newest other queues (by `playedAt`, else `updatedAt`) right after each queue Segno creates (`load`, `new`) and
deletes older ones. It guards against a client that loads in a loop and does not act in normal use. DJ queues (§10.1)
do not count toward the 200 and are never deleted by the cap; nor are the live queue and a leased queue.

Once a day (with the backup) the server also deletes every queue that no device holds a lease on and that has not been
touched for:

| Queue | Deleted after |
|---|---|
| finished (§7.7) | 2 days |
| any other | 14 days |

- **Touched** = the later of `updatedAt` and `positionAt`, so heartbeats count.
- A DJ queue (§10.1) ages like any other: untouched for 14 days it is deleted, and the next start of its station is
  fresh. The user's live queue (§7.9.4) is never deleted; once another queue is live it ages as usual.
- A queue with a lease is never deleted. A lease expires 70 s after the holder's last write and a pause ends it (§7.9.4),
  so this only protects a queue that is playing right now.
- Each deletion emits `queue.deleted` to the user's devices. A client holding a stale id gets `404` and drops the queue.
  Clients do not need to delete queues to keep the list short, and should not warn about a queue limit.

### 7.9 Segno Connect

**One live queue per user; Segno decides where playback happens.** Segno Connect owns queue creation, edits, leases,
resume points (§8), play recording (§9) and Auto-DJ start and refill (§10.1); those sections say so where they are
affected.

#### 7.9.1 Availability

Connect is part of API v1 and always there. `GET /server` carries
`connect: {resultTimeoutMs}` (§7.9.9).

#### 7.9.2 Time and position

- Every event envelope carries `serverTime`, the time the frame was written to the socket, next to `at`
  (`{id, type, at, serverTime, data}`; §11.2).
- Every Queue (and QueueSummary) carries `positionMsAt`: `positionMs` extrapolated to when the object was rendered
  (`positionMs + (render time − positionAt)` while `state` is `playing`, capped at the song's duration). A client draws
  the progress bar from `positionMsAt` at `serverTime` and advances it locally while playing.

#### 7.9.3 The live view: `GET /live` and `live.updated`

`GET /api/v1/live` → `200`. The event `live.updated` (to all the user's devices) has the same object as `data`.

```json
{
  "liveQueueId": "q_1",
  "queue": {
    "id": "q_1", "name": "Kind of Blue", "items": ["so_1", "so_2"], "albumIds": ["al_1", "al_1"], "itemCount": 2,
    "currentIndex": 0, "positionMs": 61000, "positionAt": "2026-11-23T17:40:00.000Z", "positionMsAt": 64200,
    "state": "playing", "version": 7,
    "lease": { "leaseId": null, "deviceId": "d_phone", "deviceName": "Pixel", "grantedAt": "…", "expiresAt": "…",
               "renewMs": 30000 },
    "now": {
      "songId": "so_1", "title": "So What", "artistName": "Miles Davis", "artistId": "ar_1", "year": 1959,
      "albumId": "al_1", "albumName": "Kind of Blue",
      "cover": { "id": "cv_1", "etag": "…", "sizes": [192, 472, 960, 1440], "original": { "width": 1400, "height": 1400 } },
      "durationMs": 562000, "albumRating": 4, "albumStarredAt": null, "songRating": 0, "songStarredAt": null
    }
  },
  "devices": [
    { "deviceId": "d_phone", "deviceName": "Pixel", "platform": "android", "app": "segno-android",
      "appName": "Segno for Android", "kind": "phone", "online": true, "isHolder": true, "canPlay": true,
      "lastSeenAt": "2026-11-23T18:01:00.000Z" },
    { "deviceId": "d_mac", "deviceName": "Mac", "platform": "macos", "app": "segno-macos", "appName": "Segno for Mac",
      "kind": "laptop", "online": true, "isHolder": false, "canPlay": true, "lastSeenAt": "2026-11-23T18:02:10.000Z" }
  ],
  "playTarget": { "deviceId": "d_phone", "deviceName": "Pixel", "reason": "lastPlayer" },
  "resumeWindowEndsAt": null,
  "lastPlayer": { "deviceId": "d_phone", "deviceName": "Pixel", "platform": "android", "kind": "phone", "online": true,
    "state": "playing", "since": "2026-11-23T17:39:58.000Z" },
  "endOfQueue": { "stationId": "liked", "name": "Liked" },
  "nowPlayingAlbumId": "al_1"
}
```

- `queue`: a full Queue (with `items`, `now`, `positionMsAt`, `lease`), or `null` when the user has none yet. `leaseId`
  is null in `live.updated` (one object for all devices); in `GET /live` the holder sees its own `leaseId`, everyone else
  null. Segno grants it in a command answer or `queue.command` (§7.9.4).
- `now`: the song at `items[currentIndex]`, or null for an empty queue. User data is read at render time.
- `station`: the station id when the live queue is a DJ queue (§10.1); absent on a plain queue, never `null`.
- `devices`: the user's signed-in devices, most recently seen first, without the web session (`admin-web-<user id>`).
  `online` = present (§7.9.7). `isHolder` = holds the live queue's lease. `app`, `appName`, `kind` and `canPlay`: the
  device info (§7.9.17).
- `lastPlayer`: the device that played the live queue last, also when it is offline, with what it is doing now. Display
  only: the Play rule (§7.9.7) does not read it.
  - `state`: `playing` (it holds the lease and the queue plays; `online` false = Segno has not heard from it for 5 s, it
    may still be playing), `paused` (playback stopped on purpose: a pause, a stop or release, from the device or routed
    to it), or `dropped` (Segno ended its lease while the queue was playing: no write within the lease TTL, or a routed
    start it never answered; the device may come back, §7.9.4).
  - `since`: when it entered that state (for `dropped` the expiry, not the moment the connection went).
  - Kept after its lease expires and while it is offline, until another device plays, or the live queue is finished,
    cleared (no items, e.g. after `new`) or deleted; then `null` until a device plays. Also `null` before anyone played
    and when there is no live queue. It never says `playing` unless that device holds a playing lease now.
- `endOfQueue`: the station Segno switches to when this queue runs out (§7.9.12), `{stationId, name}`, or `null` when
  nothing follows: the setting is Stop, the live queue is a DJ queue, repeat is on, or the queue is already
  finished. One exception: a queue that just finished keeps it while the end-of-queue switch is under way, and gets
  `null` when that switch fails or is reverted (§7.9.12, event order). Read-only; it changes with the setting (web) and
  with the live queue, each sending `live.updated`.
- `nowPlayingAlbumId`: the album of the live queue's current whole-album run while it plays or is paused inside the
  resume window, else `null`. The album Continue Listening leaves out and Recently Played marks as playing;
  clients read it and keep no rule of their own.
- `playTarget`: where Play goes now (§7.9.7). `reason: "lastPlayer"` names a device (it may no longer hold the lease).
  `reason: "here"` (ids null) means whoever presses Play. `resumeWindowEndsAt` is set while the play target is paused
  inside its window.

**Sent:**
- right after `hello` on every connection, including after `resync`;
- after every write to the live queue (edits, playback writes except heartbeats, lease grant, move, release, revoke,
  expiry);
- when the live queue changes;
- when a device connects or disconnects;
- when a resume window ends;
- when an album rating changes the `now` block.

Heartbeats and renewals do not send it.

A client renders the live view from `live.updated` alone, plus `userdata.updated` for ratings shown elsewhere.
`queue.created`/`queue.updated`/`queue.deleted` stay only where other screens need them (the Queues list). The holder's
stop signal is `queue.command {action: "stop", reason}` (§7.9.8). `now` stays on the Queue object because it is cheap.

#### 7.9.4 Live queue, leases and the last player

- **The live queue** is:
  1. the queue whose lease is held;
  2. else the queue Segno last made live (`load`, `new`, `switch`, a grant);
  3. else the user's most recently written queue.

  Segno stores it.
- **Only Segno creates queues** (`load`, `new`), and it always makes the new queue live in the same step. Clients never
  create queues.
  - The previous queue stays in the Queues list; `switch` back to it is the only undo.
  - **One DJ queue per station:** `load {stationId}` continues the station's queue and creates one only when the
    station has none (§10.1). An album, playlist or song `load` never writes into it.
- **Segno grants every lease**, either to the caller in a command answer (`outcome: play_here`, with `lease.leaseId`) or
  to the target in `queue.command` (with `lease`, sent only to that device).
  - Every grant revokes any other holder of that queue at once. The old holder gets `queue.command {action: "stop",
    reason: resumed_elsewhere | transferred}`. That includes a DJ queue on `load {stationId}`/`switch`: no second
    device can keep holding it.
  - When the live queue changes (`load`, `switch`), Segno moves the holder's lease to the new queue and sends the new
    `leaseId`.
  - There are no client lease endpoints. Renewal is the holder's heartbeat; a `paused` write or
    `PATCH …/playback {release: true}` ends it.
- **The holder writes only playback**: `PATCH …/playback` with `Segno-Lease` (track, seek, state, heartbeat). Clients
  never write queue items: edits go through `/live/edit`, Play-something through `load`, and the station refill is
  Segno's.
- **Lease TTL is explicit.**
  - Every lease Segno grants (in a `play_here` answer or in `queue.command`) carries `expiresAt` and `renewMs`; the TTL
    is 70 s after the holder's last write: two heartbeat intervals plus 10 s, so one lost heartbeat
    never ends it.
  - A playing holder sends a heartbeat every `renewMs`, whatever the track length.
  - Segno expires a lease at its `expiresAt`, on a timer, not lazily on the next read or write. It logs each expiry and
    sends `live.updated` at once, so viewers deliberately show the device as "last seen" and not as still playing. An
    expiry never sends `stop`, to an online or an offline holder (below).
- **A pause ends the lease** (one rule for all apps):
  - While playing, the holder sends a heartbeat every `renewMs` (above).
  - To pause, it writes `{kind: state, state: paused}`. That write ends its lease (as `release` does); the answer has
    `lease: null`. The queue stays paused, and Segno keeps the device as **last player** (`lastPlayer.state: paused`)
    for the resume window. `playTarget` stays that device. A `pause` command that Segno applies itself (the holder is
    not present) ends the lease the same way.
  - While paused the device holds no lease and writes nothing: its own Next, seek or edit is a `live/command`, as from
    any controller.
  - To resume (its own Play button, or a routed `play`), the device sends `live/command {play}` or receives
    `queue.command play`. Either way it gets a fresh lease from Segno (`play_here` in the answer, or `lease` in the
    command). A device sends its own Play only after its paused write is answered, so the late pause cannot end the
    lease the Play got. Only a write that says `paused` ends the lease: a seek or a track write on the paused queue
    after a routed `play` keeps it.
  - `release` is for end of queue (stopped, finished), app quit and sign-out. On quit the app then closes its push
    connection with `4000` "quit", so it is offline at once (§7.9.7).
- **A holder that comes back after its lease ran out**: a device whose lease ran out (no write for more than the
  lease TTL, online or not) keeps playing locally. Segno expires the lease, pauses the queue at its
  extrapolated place, marks `lastPlayer.state: dropped` if the holder was playing, and does **not** send `stop`, to any
  holder. On the device's next playback write with that same `leaseId`, Segno **gives the lease back** (the same
  `leaseId`, renewed, the queue `playing` again if it was) and applies the write as usual. That write is a grant: it
  steps the version and is published (`queue.updated`, `live.updated`), also when it is a heartbeat, which otherwise
  moves no version and sends no event (§7.6). `If-Match` is checked as in §7.6 except that the expiry's own version step
  does not count (anything else written since, such as another device's `pause`, `next` or edit, gives
  `409 version_conflict` with `current`, and the lease comes back on the write based on it). Conditions: the queue is
  still the live queue, nobody holds a lease on any of the user's queues, and nobody else played this queue since (its
  `playedBy` is still the device). Otherwise the write is `409 lease_lost`. While a transfer waits on the queue (§7.9.7)
  there is no lease return either: the returning device gets `409 lease_lost` and the transfer wins. The memory of the
  expired lease is per server run (a Segno restart forgets it).
  **Grant elsewhere**: while a device plays without a lease, Segno may grant a lease to another device (play here, a
  routed start to another device, a transfer, `load` from another device). Every online device other than the grantee
  whose expired lease is still remembered gets `stop` with `leaseId` = that expired lease and the grant's reason
  (`resumed_elsewhere`, `transferred`; `new_queue` when the grant is on another queue), so two devices never play at once.
  The grant forgets every remembered expired lease of the user, the grantee's own and offline devices' too: an offline
  device gets nothing and `409 lease_lost` on return, with no later stray stop, and a device's own old lease cannot come
  back after it got a new one.
  **Other ends**: wherever Segno stops the holder of a lease, it also ends a remembered expired lease that the action
  makes impossible to restore: the online device gets the same `stop` with `leaseId` = the expired lease, and the memory
  is forgotten. `new`, a `switch` to an empty queue and a `load` nobody plays: `new_queue`; sign-out, device revoke or
  login again: `signed_out`; deleting the queue: `queue_deleted`.
  **Counting across an expiry**: if the lease comes back, the returning write credits the time as if there had been no
  expiry (the usual bounds: forward progress, at most the elapsed time plus slack; a track change at most the rest of the
  song), for play counts (§7.9.13). A lease that expires and never comes back credits nothing.
- **Last player** (persisted): two things are kept apart. The **Play rule** reads the stored last player and when the
  live queue stopped playing (the resume window's start, set the same way for a pause and for an expiry, kept until
  another device plays). The **display**, `lastPlayer` in the live view, adds `state` (`playing`, `paused`, `dropped`)
  and `since`, and is shown until another device plays or the live queue is finished or cleared.
- **Conflicts name their type.** `409 version_conflict` carries `current` (the full Queue, with `items`) and
  `currentKind: "queue"`; playlist conflicts carry `currentKind: "playlist"` (§2.3). A
  client never re-sends its own list on a conflict.

#### 7.9.5 Commands: `POST /api/v1/live/command`

Body `{ "action": "…", …, "target"?: "here", "commandId"?: "c_42" }`. All commands act on the live queue. `commandId` is
the client's id (Segno makes one if missing, longer than 64 bytes, not `[A-Za-z0-9_-]`, or already pending for another
command; the answer's `commandId` is the one to match `command.done`/`command.failed` against).

**A repeat is answered, not carried out again**. HTTP stacks send a request again when the connection drops
before the answer. The same device, `commandId` and body within 30 s of the first answer, or while the first request
still runs, get the first one's answer, with `queue` and `lease` as they are now: `next` moves on once, `append` adds
once. A repeat of a `play_here` whose lease has ended meanwhile (another device plays, or the queue was paused) is
answered `applied` without a lease, so the caller does not start. This holds for `/live/command`, `/live/edit` and
`/live/transfer`. So every press takes a new `commandId`, and only a retry of that press reuses it. A refused request is
not remembered, except `409 no_player`, after which a `load` or `switch` has made its queue live (§7.9.7). Segno keeps
this in memory: a restart in between forgets it.

Answer `202`:

```json
{ "commandId": "c_42", "queueId": "q_1", "outcome": "play_here",
  "target": { "deviceId": "d_car", "deviceName": "Pixel (Android Auto)" },
  "lease": { "leaseId": "ls_…", "deviceId": "d_car", "deviceName": "…", "grantedAt": "…", "expiresAt": "…",
             "renewMs": 30000 },
  "queue": { "…": "full Queue" } }
```

`outcome`:
- `sent`: delivered to the target as `queue.command`; wait for `live.updated`. The answer carries `queue` only for a
  sent `load`, `switch`, transfer, `skipAlbum` or `dislike` (a new or changed queue); a sent `next`, `previous`, `seek`,
  `jump`, `pause` or `play` answers without it (the live queue is unchanged until the holder writes);
- `play_here`: you got the lease (in `lease`); play `queue.now` now, from `queue.positionMs`: the place Segno wrote down
  with this grant, so nothing of the song is left out. `queue.positionMsAt` is allowed too; it leaves out the time since
  the grant, which was not heard;
- `applied`: Segno wrote the queue and nobody needs to act;
- `ignored`: reserved, never sent.

**`target: "here"`** (optional on `play`, `load`, `switch`) forces `play_here`: an explicit "play on this device", one
call, not routed (Android Auto and other car starts). Without it, the Play rule (§7.9.7) decides, and so it does for a
device with `canPlay: false`: it never gets `play_here`, so its `target` is ignored.

| action | body | What Segno does |
|---|---|---|
| `play` | `target?` | Play rule: `sent` to the play target (with a fresh lease if it has none), else `play_here`. Empty live queue: `400 empty_queue`. A user who has no queue at all yet: `404 not_found`, as for every command except `load`, `new` and `switch` |
| `pause` | | holder present: `sent`; a present device that plays on after its lease expired (§7.9.4): `sent` to it, and its paused write with the old lease ends the lease; otherwise Segno writes paused at the live position, ends the lease and forgets an expired one (`applied`); nothing plays: `applied` |
| `next`, `previous` | | holder online: `sent`; else Segno moves the index, position 0 (`applied`). `next` at the end: `400 end_of_queue` (with repeat `all`: to the first item). **Previous rule** (routed and Segno-applied alike): restart the song if more than 3 s have played or it is the first item, else go to the previous item |
| `seek` | `positionMs` | as `next` |
| `jump` | `index`, `songId?`, `positionMs?` | as `next`; `songId` not at `index` (also `index` past the end): `409 index_mismatch`; `index` past the end without `songId`: `400` |
| `load` | one of `albumId`, `playlistId`, `artistId`, `songIds`, `stationId`; with `artistId`: `order` (`discography` \| `newest` \| `best`) and `shuffle?`; `index?`, `positionMs?`, `name?`, `target?` | `artistId`: the artist menu (Play / Play newest / Play best), built by Segno (§7.9.15). `albumId`/`playlistId`: when the user has a **plain queue** of that album or playlist (its items are the album's or playlist's songs now, in order; not shuffled; not leased by another device; finished or not), Segno switches to the newest such queue at `index`/`positionMs` (default the first song at 0:00), exactly as `switch` does: the same queue id, no `queue.created`. Otherwise, and for `songIds`, Segno **creates a new queue** with that list (a playlist's carries its `playlistId`, §7.1) and makes it live in the same step (the previous one stays in the Queues list); `stationId`: Segno switches to the station's DJ queue at its place as `switch` does (stale albums dropped, a long break restarts the song, refilled; created with two albums when the station has none; §10.1). The playing device's lease moves to it; then the Play rule: `sent` (`switch`, or `load` when that DJ queue is live already) or `play_here`; the live DJ queue while it plays, or with nothing to change, is `play`. Nothing to put in it (an empty album or playlist, a song list without playable songs): `400 empty_queue`; an artist without own albums to play: `404 not_found` (§7.9.15); nothing changes |
| `new` | `name?` | Segno creates an empty queue and makes it live (Clear / New Queue); the previous one stays in the Queues list. The playing device gets `stop {reason: "new_queue"}` but stays last player for the window. `applied` |
| `switch` | `queueId`, `index?`, `positionMs?`, `target?` | that queue (Queues list) becomes live and Segno moves the lease to it; then the Play rule: `sent` (`switch`) or `play_here`. To the queue that is live already, without `index`/`positionMs`, it is `play` (the holder keeps its place). To an empty queue: it becomes live like `new` (the playing device gets `stop {reason: "new_queue"}` and stays last player for the window), `applied` |
| `skipAlbum` | | live queue is a DJ queue (else `400 not_station`): drop the current album from the queue, its played tracks too (every item of it, also parts split off by an edit), jump to the first item after the current run at 0:00, append one album (`skipped`); `sent` (`load`) or `applied` |
| `dislike` | `albumId?` | the dislike on the live station, then every item of that album leaves the queue (played ones too, also an album named in `albumId` that is not playing); the cursor moves to the first item after the current album's run at 0:00 when that album was the current one, else stays on the same item; one album is appended, without `skipped` |
| `shuffle` | `on` | shuffle mode of the live queue (§7.9.15): Segno reorders the items after the current one; `off` restores the original order. The current song stays current. `applied`; the holder gets `items` |
| `repeat` | `mode`: `off` \| `all` \| `one` | repeat mode of the live queue (§7.9.15). `applied`; shown in `live.updated`; an online holder (also the sender) gets `queue.command {action: "items", version}` |

**Station refill is Segno's** (§10.1). When the current item enters the last queued album (a holder track write, Segno's
own `next`/`jump`), and in a station start's own write when it continues on the last album, Segno picks with `exclude` =
the queue's albums (and leaves out the albums parked in the user's other DJ queues, §10.1) and appends the album.
Clients never append station albums themselves. The same write also applies the other station rules (all Segno's,
decided from playback):
- **Prune:** albums already played are removed. The current album (with its earlier parts split off by an edit, and
  what lies between) and the next one stay. The holder gets `items`.
- **Left early = skipped:** an album the user leaves by hand inside the DJ queue (a `track` write with `cause` `next`,
  `previous` or `jump`, §7.6) before its last track, with fewer than half its tracks heard ("heard" = counted as a
  play, §7.9.13), is recorded as `skipped` on that station, which doubles its cooldown (§10.1). A track change with
  `cause` `auto`, `repeat` or `resume`, and leaving the DJ queue for another queue, are no skip. `dislike` never records
  a skip. Only a whole album is recorded: one split by an edit (its items in the queue not all in this run) or queued
  in part (fewer items than the station queues of it) never is.
- **Edits:** a DJ queue is edited with `/live/edit` like any other (§7.9.6); it stays the station's queue and the DJ
  stays on. When an edit leaves the current item in the last album run, the same write appends the station's next
  album (not one the list held before the edit); an edit that leaves the queue empty leaves it empty (the next start
  of the station begins fresh, §10.1). An edit never prunes. Songs added by hand count as their album for the rules above.

#### 7.9.6 Edits: `POST /api/v1/live/edit`

No `If-Match`. Segno applies the edits in order, each on the newest list. The current song stays current: its index moves
with it. If the current song is removed, the item now at that index becomes current, at position 0. Answer
`200 {commandId, queueId, outcome, target, queue}`. The holder, if present (also when it made the
edit), gets `queue.command {action: "items"}`. The edit is done when the answer comes: `items` is a notice, not a command
to confirm (§7.9.9).

| `op` | body | effect |
|---|---|---|
| `append` | `songIds`, or `artistId` with `order?`, `shuffle?` | at the end |
| `playNext` | `songIds`, or `artistId` with `order?`, `shuffle?` | after the current item |
| `insert` | `songIds`, or `artistId` with `order?`, `shuffle?`; and `at`, `songId?` | before index `at` (0…itemCount) |
| `remove` | `from`, `count?`, `songIds?`; or `indices`, `songIds?` | `indices` refer to the list before the edit |
| `move` | `from`, `at`, `songId?`; or `indices`, `at`, `songIds?` | the item ends up at index `at`; with `indices`, the items there move as one block in their list order, the first of them ending up at index `at` |

**Group move**: `move` with `indices` (entries of the list before the edit, any order, each once; e.g. a
whole album or a selection) moves them as one block, kept in their list order, so that the first of them ends up at index
`at` (0 … itemCount − count) and the others follow it. It is one change: one `version` step, one `queue.updated`, one
`queue.command {action: "items"}` to the holder. The current song stays current with its position, also when it is in
the block. `from` is the same as `indices: [from]` (with `songId` as its guard). `400` for `from` together with
`indices`, `songIds` with `from` or `songId` with `indices`, a negative index or one given twice, `songIds` not one
per index, and `at` below 0; an index past the end or `at` above itemCount − count is `400` without a guard and
`409 index_mismatch` with one (index guards below); `409 index_mismatch` when `songIds` (in the order of `indices`) do
not match the list. Example, the album at 4–5 to the front:
`{ "op": "move", "indices": [4, 5], "at": 0, "songIds": ["so_5", "so_6"] }`.

**Index guards**: `songIds` on `remove` (in the same order as `from…from+count−1` or `indices`) and on `move` with
`indices`, `songId` on `move` (the song at `from`), and `songId` on `insert` (the song now at index `at`, the one the
new songs go in front of, or `""` for `at` = itemCount, the end) are optional. If they don't match the list, the answer
is `409 index_mismatch` with `current`, as for `jump`. An index past the end of the list (also `from` + `count`, and
`at` of that edit) with a guard is the same `409`: the guarded song is not there. Without a guard it is `400`, as is a
negative index for every list. `422 unknown_items` for unknown songs. Example, two drops sent within one round trip, the
second written against the list before the first: `{ "op": "insert", "at": 3, "songId": "so_8", "songIds": ["so_20"] }`
lands only while `so_8` is still at index 3; otherwise `409 index_mismatch`, and the client places the drop again on
`current`.

**Add an artist**: `append`, `playNext` and `insert` take exactly one of `songIds` or `artistId`. With
`artistId`, Segno adds the songs that `load {artistId, order, shuffle}` would put in its new queue, in the same order,
from the same code (§7.9.15: the artist as album artist, `order` `discography` (default) \| `newest` \| `best`,
`shuffle: true` = those songs shuffled flat). Only the songs: the queue's name and its shuffle and repeat modes stay as
they are (with shuffle mode on, the added songs get the next ranks, as any added songs; so a shuffled add stays in its
shuffled order when shuffle mode is later turned off, unlike `load`). `order` and `shuffle` without `artistId` are
ignored. Errors are `load`'s, checked in its order: `404 not_found` for an unknown artist; `409 single_release` for
`newest`/`best` when the artist has fewer than two own albums (also for an unknown `order` then); `400` for an unknown
`order`; `404 not_found` for an artist without own albums (one who is never an album artist). `400` for `artistId`
together with `songIds` (even `[]`) and for `artistId` on `remove` or `move`. Example:

```json
POST /api/v1/live/edit
{ "op": "append", "artistId": "ar_7", "order": "newest", "commandId": "c_add" }

200 { "commandId": "c_add", "queueId": "q_2", "outcome": "applied", "target": null,
      "queue": { "…": "full Queue, the artist's songs at the end of items" } }
```

#### 7.9.7 Play rule and output menu

**Play target** = the last player while it is online, has `canPlay: true` and either holds the lease (in any state), or
is paused less than the resume window (default 10 minutes, `resume_window_minutes` in the config file;
`resumeWindowEndsAt` in the live view). **Presence** is one rule for everything Segno decides: a device is present
(`online`) while it has an open push connection or one that ended less than 5 s ago. The Play rule, routing of commands
and transfers, `online` in the live view and the Device object all use it: a reconnect does not move the target to
"here" and back, and the device going offline is sent in `live.updated` only once the 5 s have passed. A command sent to
a device inside those 5 s waits in the event window (§11.1) and reaches it when it reconnects, or the sender gets
`no_answer` (§7.9.9). Two ends have no 5 s: a push connection the client closes with code `4000` (the app quits, §11.1),
and a sign-out (logout, a new login for the device, device revoke on the Devices page; Segno closes the connection with
`1008` "signed out"). Then the device is offline at once, also when its connection had already ended, and `live.updated`
goes out right away. Otherwise Play plays on the presser. A presser that cannot play (the web or any `canPlay: false`
device, §7.9.17) never gets `play_here`: its Play goes to the last player when online, else `409 no_player`. A `load`,
`switch` or station start answered `409 no_player` has still made its queue live (nobody plays it); a device that held
the lease on the previous live queue loses it and gets `stop {reason: "new_queue"}`, so the live queue and the lease
never split.

**The one play-here path**: playing on *this* device is always a `202` with `outcome: play_here` and the lease in the
answer. That covers:
- Play when the rule says "here";
- any command with `target: "here"`;
- the output menu's "this device";
- a paused last player's own resume.

Any other holder loses the lease in the same call and gets `queue.command {action: "stop", reason: "resumed_elsewhere"}`
(`transferred` when it came from the output menu).

**Output menu:** `POST /api/v1/live/transfer {toDeviceId, commandId?}`.
- **Yourself:** `202 {outcome: play_here, lease, queue}`, the same as `play {target: "here"}`. The old holder is dropped
  without waiting for it to pause: it gets `queue.command {action: "stop", reason: "transferred"}` and stops.
- **Another online device that can play** (the music never stops because a target did not start): Segno sends it
  `queue.command {action: "takeover", lease, playback}` with a **new** lease and the current extrapolated place →
  `202 {outcome: sent}`. The old holder **keeps its lease and plays on** until the target confirms: its first write with
  the new lease (`PATCH …/playback` with `Segno-Lease`; `If-Match` is not checked on that write), or `Segno-Command` for
  the takeover. Then the lease moves, the old holder gets `queue.command {action: "stop", reason: "transferred"}`, its
  writes get `lease_lost`, and the sender gets `command.done`. Without a confirmation within `resultTimeoutMs` (6 s)
  the new lease is dropped, the old holder keeps playing, the target gets `stop {reason: "transfer_cancelled"}` with that
  lease (it may have started without managing to confirm; not when it holds a lease by then), and the sender gets
  `command.failed {reason: "no_answer"}`. A newer transfer replaces a pending one (its sender gets
  `command.failed {reason: "superseded"}` at once, its target `stop {reason: "transfer_cancelled"}` unless the new
  transfer goes to it too). `pause`, `load`, `new`, `switch`, a play here, "this device", a routed grant to another
  device, or the holder's own `paused` write (`state` or `track`) on a queue that was playing, while a transfer waits,
  cancel it, after the command's own checks: the target gets `stop {reason: "transfer_cancelled"}` (not when it sent
  the command itself), the sender `command.failed {reason: "superseded"}`, and a late confirmation gets
  `lease_lost`. A play here, "this device" or a routed grant **to the target itself** completes the transfer instead: no
  `stop` to the target, the sender gets `command.done`, the target plays with the lease of that grant, and a write with
  the takeover's lease gets `lease_lost`. To the device that already holds the lease: `applied`.
- **A device that is not present:** `409 device_offline {devices}`. A device that cannot play (§7.9.17): `400
  cannot_play`. Not one of the user's devices: `400 invalid_request`.

#### 7.9.8 `queue.command` (to the target's sockets only)

```json
{ "type": "queue.command", "data": { "commandId": "c_42", "queueId": "q_1", "action": "load", "version": 31,
  "args": { "index": 0, "positionMs": 0 }, "lease": { "leaseId": "ls_…", "…": "…" }, "playback": null,
  "from": { "deviceId": "d_mac", "deviceName": "Mac" }, "expiresAt": "2026-11-23T18:02:20.000Z" } }
```

- `version`: the queue version Segno wrote for the command, when it wrote one. Read at least that version.
- `lease`: present when Segno granted or moved the target's lease. Use that `leaseId` from now on.
- The target ignores a command whose `expiresAt` is before the envelope's `serverTime` (a replay after a reconnect;
  5 s, 1 s less than `resultTimeoutMs`, so a target never acts on a command already reported `no_answer`).

| action | the target does |
|---|---|
| `stop {reason, leaseId}` | stop playing at once; the lease is gone. `reason`: `resumed_elsewhere`, `transferred`, `expired` (only the end-of-queue revert's, §7.9.12), `signed_out`, `new_queue`, `transfer_cancelled`, `queue_deleted`; the same reasons stop a device whose remembered expired lease the action ends (§7.9.4). `leaseId`: the lease taken away, or null; a device that holds a different lease by now ignores the stop |
| `play` | play (with `lease`) |
| `pause` | pause: a paused write, which ends its lease (§7.9.4) |
| `next`, `previous`, `seek {positionMs}`, `jump {index, songId?, positionMs?}` | like a local press, then the usual `PATCH …/playback`. `jump` carries `songId` when the sender gave one (§7.9.5): when the target's own list has another song at `index` (an edit it has not read yet), it reads the queue first and plays the item Segno has there |
| `load {index, positionMs}` | read the queue, play `index` at `positionMs` |
| `items` | read the queue, keep playing the current song (its index may have moved); nothing to confirm |
| `switch {index, positionMs}` | read the new queue (`queueId`, with `lease`), play `index` at `positionMs` |
| `takeover {playback}` | play `playback` (`currentIndex`, `songId`, `positionMs`) with `lease` |

Every action except `pause` means "keep or start playing". A target never pauses or releases while it carries out `load`,
`switch`, `items` or `takeover`.

#### 7.9.9 Command result

The target confirms each command with the header **`Segno-Command: <commandId>`** on the write that carries it out: the
`PATCH …/playback` it makes, or a heartbeat if nothing else changes. Segno then sends `command.done {commandId, by}` to
the sender and logs it. The `live.updated` of the write that carries out a command goes out before its `command.done`. A
confirmation by a heartbeat sends no `live.updated`, unless it confirms a takeover, and `command.failed` can come before
the `live.updated` that follows it. On a connection without `since`, or after `resync`, `command.done` can arrive before
the first `live.updated`. A target that cannot carry it out sends the header on a `PATCH …/playback {kind: heartbeat, positionMs}`
together with `Segno-Command-Error: <reason>` (e.g. `song_unavailable`); Segno sends `command.failed {commandId, reason,
by}`. With no confirmation within `resultTimeoutMs` (6 s), Segno sends `command.failed {reason: "no_answer"}`.
There is no retry. `items` and `stop` need no confirmation: Segno does not wait for them, and a holder sends no write
just to answer one. A routed **play, load or switch** that granted the target a lease and got no answer also takes that
lease back and leaves the queue paused, as for `cannot_play` below; a target that wrote with the lease meanwhile keeps
it. The sender shows "Pixel did not respond"; the live view stays truthful from `live.updated`.

**`cannot_play`**: a device that cannot start playback (e.g. asleep) refuses a routed start with
`Segno-Command: <id>` and `Segno-Command-Error: cannot_play` on a heartbeat with the lease it was given, then stops its
player:
- a **takeover** (transfer): that write does not confirm it. Segno drops the new lease, the old holder keeps its lease
  and plays on (no `stop`), the sender gets `command.failed {reason: "cannot_play"}`, everyone `live.updated`; the write
  is answered `409 lease_lost`.
- a routed **play, load or switch**: Segno takes the lease back from that device and leaves the queue paused at its
  place, sends `command.failed {reason: "cannot_play"}` and `live.updated`. Any other `Segno-Command-Error` on a routed
  start that granted a lease (e.g. `song_unavailable`) is handled the same way, with that reason.

"Sent" is not "done": the header rides on a write the target makes anyway, so there is no extra call in the normal case,
and success and failure with a reason are covered without a separate result call.

#### 7.9.10 `userdata.updated`

After each album rating write, not debounced, to the writing user's devices (user data is per user, §4.5):
`{kind: "album", id, rating, starredAt, updatedBy: {deviceId, deviceName}}`. The `userdata` change and the
debounced `library.changed` stay. A change to the album in `now` also sends `live.updated`.

After each live play Segno records (§7.9.13) it sends one too, for the song, to the user who played it:
`{kind: "song", id, rating, starredAt, playCount, lastPlayedAt, updatedBy: null}`. `playCount` and `lastPlayedAt` are the
song's values after the play; `updatedBy` is `null` because Segno, not a device, wrote it, so a client must accept a null
`updatedBy` (it is not its own write). Rating writes carry no `playCount`/`lastPlayedAt`.

After an album start and after an album play (§4.5) Segno sends one for the album: `{kind: "album", id,
rating, starredAt, lastStartedAt, lastListenedAt, playCount, lastPlayedAt, updatedBy: null}`, the album's
values after the write, so a client updates the album's plays and dates without reloading it. An album play also sends
`resume.deleted` when it deleted the album's point. After an upload (`POST /plays`) that adds album plays the same event
goes out; `lastStartedAt` may be null there.

#### 7.9.11 Not offered

The API has no endpoints to create, replace or pause a queue directly (use `load`, `new`, `/live/edit` and `pause`), no
lease endpoints and no `lease.*` events. A station is started with `load {stationId}`. The apps have
no end-of-queue setting of their own (§7.9.12) and upload no online plays (§7.9.13).

#### 7.9.12 End of queue (Segno setting)

What happens when a plain queue runs out is a per-user Segno setting, set **only in the Segno web interface**. On the
admin page it reads "At the end of a queue: Stop / Continue with [station]".
- It is not part of the client API: the apps have no UI for it and don't read it. The admin page uses an internal admin
  route.
- Values: `stop` (default) or a station id from the stations list. An unknown station is refused on the admin page.
- **`stop`:** the holder plays the last song to its end, then writes `{state: stopped, finished: true, release: true}`.
- **`station`:** the holder plays the last song to its end and writes `{state: stopped, finished: true, release: true}`
  as with `stop`. When a **plain live** queue becomes finished this way (repeat off), Segno **switches to the station**:
  the same as `load {stationId}` (that station's DJ queue continued at its place by the rules of §10.1, refilled, made
  live), routed by the Play rule to the device that was playing. That device gets the usual `queue.command` (`switch`)
  with a new lease and plays it; a short gap between the albums is accepted. A DJ queue left more than 12 hours ago
  starts its current song from 0:00.
  - It is Segno's own command: the device confirms it with `Segno-Command` as usual. If it answers any
    `Segno-Command-Error`, or nothing within `resultTimeoutMs` (6 s), the DJ queue gives its lease back
    (the device gets `stop {reason: "expired"}`, the one use of `expired`) and the finished album queue is the live
    queue again (nothing plays). This revert happens only while the DJ queue is still live with that lease at the
    switch's version; anything the user did meanwhile (a transfer included) wins.
  - Album queues are never changed: nothing is appended to them, they never become DJ queues. The DJ queue stays
    hidden (left out of `GET /queues`).
  - The DJ queue's `updatedBy` (and `createdBy` when it is new) is the device that was playing.
  - Logged as "end of queue" (queue, station, device, commandId), and "end of queue reverted" on a failure.
- No app starts a station at queue end.
- **Announced in the live view**: `endOfQueue {stationId, name} | null` (§7.9.3) says which station follows the live
  queue, so an app can show it before the switch. It mirrors the switch's own condition: a station is set, the live queue
  is a plain queue (not a DJ queue), repeat is off, and it is not finished yet. While the switch is under way the
  finished queue keeps it (below).
- **Event order**: the finished queue keeps `endOfQueue` set until the switch resolves, so a client can tell
  "the station is coming" from "nothing follows" at every step. Each step is one `live.updated` to every device unless it
  says otherwise; the holder's own `PATCH` answer is the Queue and carries no `endOfQueue`.
  1. **The finishing write** (`{state: stopped, finished: true, release: true}`) commits: `live.updated` with the
     finished album queue live, `lastPlayer: null`, and still `endOfQueue {stationId, name}`.
  2. Then one of:
     - **Switch** (the station start commits): the device gets `queue.command` (`switch`) with a new lease, then
       `live.updated` with the DJ queue live, `endOfQueue: null` (the DJ queue refills itself), `playTarget` the device.
       Its confirming write sends the usual `live.updated` (`lastPlayer.state: playing`). Nothing more about the album
       queue.
     - **Failure before the switch commits** (`nothing_to_play`, or any other error before the station start's write):
       nothing is sent to the device; `live.updated` with the finished album queue still live and `endOfQueue: null`.
       Logged "end of queue reverted" with the reason.
     - **Nobody to play it** (the device went offline: the start is answered `no_player` after its write): the DJ
       queue was made live without a lease, so `live.updated` with the DJ queue live, then at once `live.updated`
       with the finished album queue live again and `endOfQueue: null`.
     - **Revert** (the switch committed, then the device answered any `Segno-Command-Error` or nothing within 6 s): as
       Switch first; then, on no answer, the device (if still online) gets `stop {reason: "expired", leaseId}`; after a
       `Segno-Command-Error` it has already given the lease back with that write. `live.updated` follows with the
       finished album queue live again and `endOfQueue: null`. If the user did something meanwhile, that action stands;
       the revert still sends one `live.updated`, which shows that state.
  - When the user acts before step 2 (another `load`, `switch`, a play here), the switch is skipped ("end of queue
    skipped"); the user's command sends its own `live.updated`, and the finished queue, if it is ever live again, shows
    `endOfQueue: null`.

#### 7.9.13 Play counts

Segno records every play it can see itself, from the Connect state, without external services. The apps do not upload
online plays, so nothing is counted twice. A play updates the song's counts, the album plays (§4.5) and the counts of the
song's track artists and album artists.

**What counts as a play:**
- once per song start;
- when the position advanced while playing reaches half the song or 4 minutes, whichever comes first;
- songs of 30 s or less count once they played to the end or nearly: 90 % of their length; a song without a known length
  (0) never counts;
- seeking back adds nothing.

Played time comes from the holder's writes (track, heartbeats, seek, pause/resume), not wall clock: the forward progress
while `state` is playing, without seek jumps. There is no timer: the play counts at the first holder write whose played
time reaches the threshold (usually a heartbeat, or the `track` write that leaves the song). A repeat of the song, or a
jump back to its start, is a new start. A pause and resume, or another device taking over mid-song (play here,
transfer), goes on with the same start: the new holder's first write is a `track` with `cause: resume` to the item
already current. Any other `cause` to the same item (`repeat`, `previous` restarting the song) is a new
start. When Segno itself ends or pauses the
playing while the holder is alive (a load or play here elsewhere, its own pause), it credits the time since the holder's
last write, at most `renewMs` + 2 s; a lease that expired credits nothing, unless it comes back: then the
returning write credits the outage as a normal write would. Partial plays of 50 % or more count.

**Recording is Segno's.** When the threshold is reached, Segno records the play for the holder, updates
`playCount`/`lastPlayedAt` and sends `userdata.updated` and `library.changed`.

**Offline = any play Segno could not see:** an app in offline mode, and also a holder that lost its
connection while playing.
- Late playback writes do not reconstruct plays: after a reconnect a holder's write carries only its current index and
  position, not the songs in between. Segno keeps no per-song trail of a holder's writes.
- So the apps keep a small offline outbox. A play that ended while the app had no working connection to Segno (its
  playback writes were not getting through) is uploaded on reconnect via `POST /api/v1/plays` (§9.2).
  - The body is kept: `clientNow`, `playId`, `clientPlayedAt`, `playedMs`, `queueId`, plus optional `startedAt` (default
    `clientPlayedAt − playedMs`).
  - The app applies the same rule; Segno checks `playedMs` against the song's duration (`rejected: below_threshold`).
  - Dedupe, both ways: the same song from the same device with a start within 30 s of a recorded play is one play.
    An upload of a play Segno counted live is answered as a duplicate; a live play of a song the device uploaded
    already is not counted again. Segno's start of a live play is its first write's time minus that
    write's position, so a song that started while the connection was down has its real start.
- A lost events socket alone does not count as offline: while the HTTP writes still arrive, Segno sees the play, and the
  app must not upload it.

#### 7.9.14 Web UI: at `/`, with a Connect remote, and the web player at `/player/`

The web UI lives at `/`:
- The session cookie path is `/`. The API never reads this cookie. SameSite=Strict and the same-origin
  POST check apply.
- Unknown non-API paths get an HTML 404. `/api/…` keeps the JSON 404.

The album page highlights the playing row from the live state (the live
queue's `now.songId` while `state` is `playing`, read when the page renders).

- **The remote is a live-queue card at the top of the Queues page** (`/queues`). It shows the current song (`now`), the
  playing device, `playTarget` and the position, with:
  - a seek bar;
  - previous / play-pause / next;
  - a **device chip** that opens the **output menu**: the devices that can play, with the holder marked; picking one
    sends `live/transfer`. On `409 no_player` the menu opens with the reason ("Nothing is playing; pick a device").
  - **The chip and the menu's check come from one field, the lease holder**, and both are rebuilt from every
    `live.updated`. A holder is never shown "Offline": without its push connection it is "Playing · Reconnecting…" (or
    "Paused · …"). `devices[].online` stays "has a push connection" and does not count playback writes: it says whether
    Segno can reach the device with a command, and a holder without a socket cannot get pause or next until it
    reconnects.
- **Rows**: every queue uses one list (# · title · artist · album · length), its album blocks (§7.9.15) under
  an album header and every other item a plain row. On the live queue a whole row is a button
  (`jump {index, songId}`) and the playing row has the shared playing-row marker. Other queues: rows are not clickable;
  played rows are dimmed everywhere. Queue actions are icon buttons: Make live (`switch {queueId}`) and Delete; the header
  row of a queue folds its items, and the live card's list folds under a "9 tracks · 1 h 6 min" line.
- **Card states**: *playing* (gold kicker, eq glyph, the current row marked), *paused* (muted kicker, the current row with
  a neutral marker), *finished* (`queue.finished`: kicker "LIVE QUEUE · <queue title> · FINISHED", the queue title (the
  album at the cursor) as the title, "n tracks · length · finished <ago> on <device>", no seek bar or previous/next, one
  "Play again" button (the web's `restart` form action: `jump {index: 0, positionMs: 0}`, then `play` by the Play rule),
  the chip names only the device Play goes to, every row played and the list shut). A finished queue that continues with
  a station never shows this: the station's DJ queue becomes live.
- **Other queues**: a vertical list of folding cards. The header has the queue's title, a strip of album covers (one per
  album run in queue order, the album at the cursor ringed) and "23 songs · <kind icon> device · 31 min ago" (the queue's
  last player); a finished queue is dimmed with "9 songs · finished on <device>". The header folds the tracks open
  (`?open=<id>` keeps one open across reloads and without JavaScript).
- **Playlists page**: one folding card per playlist like the queue cards (picture, "16 tracks · 1 h 17 min · updated
  Nov 22", the description clamped to one line, a Private chip), icon buttons Play (`load {playlistId}`), Picture (upload;
  with an uploaded picture a menu: Set picture…, Remove picture) and Delete. The picture
  is the upload, else Segno's.
- **End of queue on the web**: the live card's fold line carries "After every queue" and a chip with the current choice
  (Stop, or Continue with each station of `GET /autodj/stations`). Its menu ("Applies to all queues, now and later") posts
  `end=<stop|stationId>` to `POST /settings/end-of-queue` (303 back). Without a live queue the label and chip sit under
  the page header. The setting is per user.
- **Navigation:** Queues is in the **Library** nav group at `/queues`. While something plays (the live queue's `state` is
  `playing`), the nav shows a small green equalizer glyph; every page renders it from the live state and the Queues page
  updates it live.
- **Queue titles and dates:** a queue's title is the item at its cursor (album name inside an album run, else the song
  title). Dates are relative ("6 days ago"), like the apps.
- **DJ queues** show only as the live-queue card while live, never in the list of other queues (as in `GET /queues`).

**Live updates and auth:** the API does not read the web session's cookie. So the web pages have routes of their own
that read the cookie. They use the same session check as every web page, and the same-origin check for POSTs. They call
the same services as the API, as the signed-in user's web session device `admin-web-<user id>`. No token goes to the
page.
- `GET /live/events`: a WebSocket (the push channel for the user as their web session device). The Queues page's one
  small JS file uses it to follow `live.updated` (the card, the rows, the glyph).
- `POST /live/command` and `POST /live/transfer`: each route answers in two ways, chosen by the request's `Content-Type`.
  - **JSON** (`application/json`, sent by the JS) gets the same answer as the API (`202 {outcome, …}`,
    `409 no_player {devices}`, …).
  - **A plain form post** (`application/x-www-form-urlencoded`, no JS) gets a **`303 See Other`** back to `/queues`. Form
    fields mirror the JSON body: `action`, `index`, `songId`, `positionMs`, `queueId`, `commandId`; for transfer,
    `toDeviceId`. A result needing attention goes into the redirect's query:
    - `?output=no_player` renders the output menu's `<details>` **open**, with the message on top, exactly like the JS
      `409 no_player` case;
    - `?error=<code>&device=<deviceId>` shows a banner **above the live card** as a plain sentence, never the code (table
      below). The page looks up the device name from `devices`.
  - A form post that was `sent` to another device waits up to `resultTimeoutMs` (6 s) for that device's
    `command.done`/`command.failed` before it redirects, because without JS the page cannot get the result later. A
    failure becomes `?error=no_answer` or `?error=<reason>`. A JSON request does not wait.
  - Without JS the page shows the state as of its render (reload to refresh). The no-JS seek is a position input and a
    "Go" button under the seek bar, inside `<noscript>`.

  | `error` code | When | Sentence shown |
  |---|---|---|
  | `no_answer` | the target sent no result within `resultTimeoutMs` (6 s) | "{device} didn't respond. Try again or pick another device." |
  | `song_unavailable` | the target couldn't play the song (`command.failed`) | "{device} couldn't play that song. Try another one." |
  | `cannot_play` | the target couldn't start playback (`command.failed`, §7.9.9) | "{device} couldn't start playback." |
  | `device_offline` | `transfer` to a device without a connection | "{device} is offline. Pick another device." |
  | `index_mismatch` | the queue changed under "Play from here" | "The queue changed in the meantime. Try again." |
  | `end_of_queue` | `next` at the last item (repeat off; the API's `400`) | "That's the end of the queue." |
  | `empty_queue` | `play` on an empty live queue | "The queue is empty. Play something first." |
  | `not_found` | the queue for "Make live" no longer exists | "That queue no longer exists." |
  | any other | anything else (`invalid_request`, …) | "That didn't work. Try again." |

  `{device}` is the target's name, or "The device" when it is not known.
- The web session device (`admin-web-<user id>`) is never listed in `devices` (nor on the Devices page), and its socket
  is not presence for the output menu.

**The web pages at `/` never play audio, so the web session is never a play target or a lease holder.** A `play` from a
device that cannot play (a web session, or any device with `canPlay: false`) never gets `play_here`.
- It goes to the last player when that device is online, **even after the resume window**.
- If the last player is offline, cannot play any more or none has played yet, the answer is `409 no_player {devices}`,
  and the web shows the output menu (`transfer` to an online device).
- `load`/`switch` from the web follow the same rule.

This keeps "here" meaningful only on devices that can play.

**The web player** at `/player/` is a client of this API like the apps, not a part of the remote. Each browser is a
device of its own (`web-<hex>`, `kind: web`, `platform: web`, `app: segno-web`, `player=1`), so it is in `devices[]` with
`canPlay: true`, takes transfers and routed commands, holds leases and writes its playback like any player.
- **Sign-in:** the page gives a browser with a web session its device and the cookie of §2.1. One sign-in
  serves the web pages and the player; Sign out in either ends both in that browser.
- **Sound needs a click.** A browser plays nothing in a page nobody has clicked or typed in yet. A routed start or
  takeover then gets `Segno-Command-Error: cannot_play` (§7.9.9), so a transfer leaves the music where it is.
- **One tab per browser** connects and plays; a second tab offers to take over.
- **Closing or reloading the page while it plays** writes `paused` at the position. A page never starts music by itself.
- It plays the stored file when the browser can decode it, else Opus (§6.1), with ReplayGain (§7.9.15). Songs are not
  joined gaplessly.

#### 7.9.15 Segno-owned extras

**Shuffle and repeat are modes of the live queue.** Queue fields `shuffle` (bool) and `repeat` (`off` | `all` | `one`)
appear in `live.updated`.
- Shuffle on: Segno shuffles the items after the current one; the current song stays current. It remembers the original
  order as a rank per item (stored with the queue), so shuffle off sorts back by rank and the current song stays current.
  - Edits while shuffled: added songs get the next rank (they end up at the end of the original order), removed songs
    drop their rank, and `move` keeps the ranks.
  - `load` and `new` start with shuffle off, except `load {artistId, shuffle: true}`.
- Repeat is applied by Segno wherever Segno moves the index (Segno-applied `next`, the end of the queue). It is applied
  **before** the end-of-queue setting (§7.9.12): with `all` the queue wraps to the first item, and a queue
  that finishes reaches the end-of-queue rule only with `off`. `one` is the holder's: its player restarts the song at the end,
  while a `next` by hand goes to the next item as with `off`. The holder's player follows the same mode locally, because a
  gapless player must queue the next item itself. Segno does not check `repeat` on the holder's track writes: any
  in-range `currentIndex` on `kind: "track"` is accepted.

**Artist menu (Play / Play newest / Play best):** `load {artistId, order: "discography" | "newest" | "best", shuffle?}`,
built by Segno.
- **Albums** = the artist's own albums only (the artist is an album artist). "Appears on" albums are excluded, and
  compilations count only when the artist is their album artist.
- **Base order** = Segno's `include=albums` order: `originalReleaseDate`, else `releaseDate`, else `year`, then
  `sortName`.
- **`discography`:** all own albums, oldest first, no filter and no limit. With `shuffle: true` the same albums are used,
  and all their songs are shuffled flat (the queue's shuffle mode is then on).
- **`newest`:** one album, the newest release (dated albums newest first, undated ones last).
- **`best`:** from the newest-first list, keep the albums rated 3–5. If there are none, keep the unrated ones (0 or
  null). Albums rated 1–2 are always excluded. Sort by rating desc, then playCount desc, then release year desc
  (stable). No limit, and starred is not used.
- Each album expands in disc, track (nulls last), sortTitle, id order. The queue is named after the artist.
- An artist with only one release: `newest` and `best` answer `409 single_release`. The Artist object carries
  `releaseCount`, so the apps can hide those two entries.

**Album grouping and ReplayGain: the apps apply them; these are the shared rules.** Every client must
do exactly this. The album run rule decides ReplayGain, queue titles and the web's cover strip; the album block rule
decides how a queue's songs are listed.

*Album run rule:*
- A run is a maximal stretch of **consecutive** queue items whose songs have the **same `albumId`**. Album ids are
  compared after trimming whitespace; a blank id counts as no album. Nothing else is compared: not the disc (all discs of
  an album are one run), not the artists (multi-artist albums are one run), not the track order.
- The same album twice with something in between is **two runs**. Items are never reordered to form runs.
- The queue's ends are **never joined**, not even with repeat `all`: the last and the first item are separate.
- An item without an album id (a missing song: removed, hidden) never continues a run.
- Stations are not special: the same rule applies.
- An item **is in an album run** when its previous or its next item has the same album id. A single song between other
  albums is not in a run.
- The gain rule below uses runs of **2 or more**; display uses the album block rule.

*Album block rule* (display of a queue's songs: the queue sheet, the web Queues page, `fields=runs`):
- An **album block** is an album run (rule above) of **at least 3** items: consecutive items with the same `albumId`,
  in any track order. Disc and track numbers are not compared. A missing song never belongs to a block.
- A block shows as the album (header with cover, name, album artist; disc headers when it spans discs); **every other
  item is a plain row**, also in a run of 1 or 2 songs of one album.
- Everything needed is `albumIds` (§7.1), so a client computes blocks offline too; `fields=runs` gives the same
  blocks.
- Examples (one album, tracks in queue order): 1, 2, 3 is a block; 2, 3, 4 is a block; 3, 1, 2 is a block; 1, 2 is
  plain; 1, 2, another album's song, 3 is four plain rows; the album twice with something in between is two blocks.

*ReplayGain rule* (per item, at playback):
1. Album mode when the item is in an album run **and** the song has a finite `albumGainDb`. Then gain = `albumGainDb`,
   peak = `albumPeak`. Otherwise gain = `trackGainDb`, peak = `trackPeak`.
2. No finite gain for the chosen mode: the **fallback −9.0 dB**, with no peak limit.
3. **Peak limit:** if the peak is finite and > 0, gain = min(gain, −20·log10(peak)), so the peak never exceeds 0 dBFS.
4. **Clamp** to −150…+150 dB (the player's range; real tags are far inside it).
5. **Pre-amp 0 dB.** The player's own ReplayGain is off (`replaygain=no`, `replaygain-preamp=0`); the result is applied
   as a constant per-item gain. Segno's transcodes carry no gain (Opus output gain 0, §6.1), so the same rule applies to
   originals and transcodes.

*What Segno gives each queue item, and how:*
- **Gain values and peaks** are on the Song (`replayGain {trackGainDb, trackPeak, albumGainDb, albumPeak}`, §4.5:
  computed by Segno, else from tags; members null when unknown). The apps read the songs with the queue
  (`include=songs`) or from their index.
- **Album per item:** `albumIds` on every Queue (with `items`): an array parallel to `items`, holding each item's album
  id or `null` for a missing song. It is part of the Queue object itself, so a cached queue (Android offline) keeps it.
  It is in `GET /live`, `live.updated`, `GET /queues/{id}` and every command/edit answer that carries a full queue. The
  apps compute the runs (rule above) and the gain (Song `replayGain`) locally from it, without extra reads.
- `GET /queues/{id}?fields=runs` gives `runs: [{albumId, start, count, albumName, artistName, cover, title?}]`, computed
  with the album block rule (blocks and single songs, §7.1), for other screens; consecutive missing items form one run
  with `albumId: null`. There is no `runs` in `GET /live` or `live.updated`: they would add a few KB per update, carry
  no disc sections, and the apps recompute anyway.

**Continue Listening (album bookmarks) is Segno's.** Segno writes album resume points itself from the holder's writes, as
with play counts. An album counts when **every live track of it is somewhere in the queue**, in any order, other songs
allowed in between (an album of two or more tracks); a playlist or mix with only a few of an album's songs leaves that
album's point alone. Its **last track is the last in album order** (disc, track), wherever it sits in the queue. For such
an album:
- on a track change, the point moves to the album's next track in the queue, with the time heard so far;
- on a pause or stop, the point is the current track and position;
- an album play (§4.5) deletes it; leaving the last track without an album play keeps the point there
  while that track has not counted as a play, and deletes it once it has; a point not written for 14 days
  is deleted.

Clients do not write resume points (§8). Continue Listening is the albums with a point, newest first (each Album's
`resume`, the feed's resume items, `GET /albums?sort=recent&progress=unfinished`). Points are deleted on completion (an
album play, or the album left after its last track counted as a play) or after 14 days, so every album with a point
has something left to play. `resume.updated`/`resume.deleted` carry
the changes.

**Save queue as playlist:** `POST /api/v1/live/save-as-playlist {name, queueId?}`. It creates a playlist (owner = caller)
from the queue's items, in order, through the existing playlist create. The default is the live queue. Answer `201` with
the Playlist.

**Queues have no picture and no Segno-made display name.** A queue with `playlistId` (§7.1) is shown by the apps as
that playlist under the queue's `name`, whatever album runs it holds. Any other queue is shown by the item at
the cursor as its title: the album name when the current item is in an album run (run rule above), else the song title;
its `name` (a `load` may pass one) is not displayed. There is no queue mosaic or caption.

##### Playlist pictures

A playlist without an uploaded cover gets a **picture made by Segno**: **Shelf** for album lists, **Fan** for track
lists. The apps just show the playlist's `cover`. DJ queues never get a picture.

- **Kind:** an album list is one where at least 80 % of the songs sit in runs that hold the whole album (every live track
  of it), with the album-run rule above. Otherwise it is a track list.
- **Canvas (both):** 600×600, **transparent** (`-size 600x600 xc:none`), shadows kept; PNG with alpha. Every surface puts
  the picture on its **own neutral tile** (the client's standard neutral artwork tile), with
  the same corner radius as album covers. The cover renditions of a generated picture (`pg_…`) keep the alpha (WebP with
  alpha); `size=original` serves the PNG as `image/png`.
- **Shelf:** the first three albums in playlist order, 330×330, no rotation, vertically centred, overlapping with left
  edges at x = 0 / 135 / 270: album 1 in the middle and on top, album 2 left, album 3 right (drawn left, right, then
  middle). Shadow per cover: `( +clone -background black -shadow 75x16+0+12 ) +swap -background none -layers merge +repage`.
  With 2 albums album 2 left at x = 67 and album 1 on top at x = 202 (centred). With 1 album the playlist uses that
  album's cover as is.
- **Fan:** the first four distinct albums by first appearance, 340×340, around the centre. Drawn back to front, gravity
  center, all at y +11: album 4 rotated −14° at x −80, album 3 +12° at x +80, album 2 −5° at x −28, album 1 +4° at
  x +24. The covers span about 566 px (x 15–581), the shadow may reach the edge. Shadow `70x14+0+10`, applied after the
  rotation (`-background none -rotate r`). With 2 or 3 albums those are drawn, album 1 in front. With 1 album its cover
  as is. The picture key includes the style version (`v4-fill`).
- **Storage:** like an uploaded cover, marked generated, served with the normal cover
  sizes as the playlist's `cover`, whose Cover object carries `generated: true` (in Playlist objects wherever they are
  sent, the change feed included; absent for uploads and for a one-album playlist's album cover). Clients key on the
  flag, not on the `pg_` id prefix; the web draws a generated picture straight on the card. An upload always wins;
  clearing the upload goes back to the generated picture.
- **Rebuild:** cache key = hash of the style version, the style and the cover ids used. Rebuilt only when the key changes
  after a playlist write, in the background (the old picture stays until the new one is ready). The cover id, and so its
  ETag, changes with the key. A new picture reaches the apps through the change feed, without a playlist version step.
- **Without ImageMagick** (IM7 `magick` or IM6 `convert`): no generated picture, `cover` stays `null`, and `mosaic` (up
  to 4 album Cover objects of the first distinct albums) is the fallback. `mosaic` is sent whenever `cover` is null.

#### 7.9.16 Client recipe

1. **Connect** to `/events`. The first `live.updated` after `hello` is the whole view. Render only from `live.updated`
   (plus `userdata.updated`). Progress from `queue.positionMsAt` at `serverTime`. Label Play from `playTarget`.
2. **Play**: `live/command {play}`; in the car `{play, target: "here"}`.
3. **Pause, next, previous, seek, jump**: as holder, act locally and write it (the paused write ends the lease, §7.9.4).
   Else, also while you are the last player and paused, send the command.
4. **Play something** (album, playlist, artist, songs, station): `live/command {load, …}` (`target: "here"` in the car).
   Artist menu: `{load, artistId, order, shuffle?}`. **Shuffle / repeat buttons**: `{shuffle, on}`, `{repeat, mode}`.
   **Save as playlist**: `live/save-as-playlist {name}`. **Clear / New Queue**: `live/command {new}`.
5. **Edit**: `live/edit`, with `songId(s)` guards.
6. **Output menu**: `live/transfer {toDeviceId}`, yourself included. **Queues list**: `live/command {switch, queueId}`.
   **DJ controls**: `skipAlbum`, `dislike`.
7. **Every `202`**: `play_here` → play now with `lease.leaseId`. `sent` → wait for `live.updated`. `applied` → nothing.
8. **As target**: carry out `queue.command` (§7.9.8), adopt `lease` when given, send `Segno-Command` on the write.
9. **As holder**: renew while playing. After a pause you hold no lease: resume through `live/command {play}`, which
   gives a fresh one. `release` only at the end, on quit or on sign-out. On quit, close the push connection with `4000`
   "quit" (a holder releases first); never use `4000` for a reconnect or when going to the background. On `queue.command
   stop`, stop at once, if its `leaseId` is one you hold (or null). Segno sends no `stop` when your lease expires: after
   a short outage keep playing and send the next heartbeat with the old `leaseId`; on `409 lease_lost` stop.
10. **Never** create a queue, write items, lease, or start playback by yourself on launch or when coming to the front.

**Who does what**

| Case | Play | Pause | next / seek / jump | load / station / switch |
|---|---|---|---|---|
| holder online, playing | holder (`sent`) | holder pauses, its lease ends | holder | Segno writes; holder plays (`sent`) |
| last player online, paused < window (no lease) | it resumes (`sent`, fresh lease) | nothing | Segno writes (`applied`) | Segno writes; it plays (`sent`) |
| last player paused ≥ window, or offline | presser (`play_here`) | holder offline: Segno writes paused | Segno writes | Segno writes; presser plays (`play_here`) |
| nobody ever played | presser (`play_here`) | nothing | Segno writes | Segno writes; presser plays |
| `target: "here"` (car) | presser (`play_here`); any holder gets `stop` | — | — | presser plays |
| caller is the holder, playing | `play_here` (same lease) | local, its lease ends | local | Segno writes; `play_here` |
| caller is the last player, paused | `play_here` (fresh lease) | nothing | Segno writes (`applied`) | Segno writes; `play_here` |

#### 7.9.17 Device info on every request

Every client sends **`Segno-Device`** on every authenticated request (REST and the push socket's upgrade request) and on
sign-in (§3.1). The value is `key=value` pairs separated by `; `; every value is percent-encoded (RFC 3986, UTF-8), so a
name may hold any character:

```
Segno-Device: installId=6f1c2a0e-3b7d-4c55-9a1e-2f0b8d4c7e91; name=Alice%E2%80%99s%20MacBook%20Pro; platform=macos; model=MacBookPro18%2C3; app=segno-macos; appName=Segno%20for%20Mac; appVersion=2.4.0; kind=laptop; player=1
```

| key | | value |
|---|---|---|
| `installId` | required | a UUID the app makes once per installation and keeps across launches and updates (not the device id) |
| `name` | required | the device's own user-visible name: the Mac's computer name, Android's user-set device name (`Settings.Global.DEVICE_NAME`), else the model. Never the app's name ("Segno on …") |
| `platform` | required | lower case, e.g. `macos`, `android`, `windows`, `script`: for logs and the Devices page only; Segno decides nothing from it |
| `model` | optional | e.g. `MacBookPro18,3`, `Pixel 8` |
| `app`, `appVersion` | required | the app's id and version, e.g. `segno-macos` `2.4.0`, `segno-android` `1.3.0` |
| `appName` | required | the app's display name, e.g. `Segno for Mac`: the Devices page's and the web output menu's sub line ("Segno for Mac 2.4.0") |
| `kind` | required | `phone`, `tablet`, `laptop`, `desktop`, `car`, `web` or `other`: what the device is, for its icon. Only the app knows MacBook vs Mac mini or phone vs tablet: Android sends `tablet` when the screen's shortest side is at least 600 dp (`smallestScreenWidthDp >= 600`), else `phone`, and `car` while Android Auto projects (its own kind again after); macOS sends `laptop` when `model` starts with "MacBook", else `desktop` |
| `player` | required | `1` when the app plays music and carries out routed commands (Segno for Mac, Segno for Android), `0` for a remote or a script |

Unknown keys are ignored; a value over 128 bytes is dropped. Segno's `deviceId` is the token's device row
(its id is set at sign-in, §3.1, or at token creation). One exception: the first `installId` a device reports, when
another device of the same user already has that `installId` (a new token from the Devices page for an app that had
one), joins that device: it takes over the new token and the admin's label, keeps its id, name and history, and the new
row and the user's other devices with that `installId` are deleted. That request and every later one is the joined
device, which `GET /me` names; the old token stops working.

- Segno stores the reported fields on the device row, writing only when one changed, and sends `live.updated` when the
  name, the platform, the kind, `appName` or `player` changed.
- **`deviceName` everywhere is the reported name**: `devices[]`, `lease.deviceName`, `playTarget.deviceName`,
  `queue.command from`, `updatedBy`, queue summaries, the Devices page and the web UI. Apps show it as is.
- **`canPlay`** (live view `devices[]`, the Device object) is the last reported `player`; a header without `player`
  reports `0`, and a device that never sent the header is no player. Segno never routes Play, transfers or answers
  `play_here` to a device with `canPlay: false`. Such devices stay in `devices[]` with `canPlay: false` and on the
  Devices page (marked "Not a player"); the web output menu leaves them out. The web session (`admin-web-<user id>`) is
  left out of `devices[]` altogether.
- **`kind`**: every device object Segno sends carries the last reported `kind` (`devices[]` in `GET /live` and
  `live.updated`, `lastPlayer`, `playedBy`, sign-in); a device that never reported one, or an unknown value, is `other`.
  Segno derives nothing from the platform or the model. Clients map `kind` to their own icon and show `other` for a value
  they don't know.
- **An app's own row**: an app never titles itself with its reported name. It calls itself "This" plus the word for the
  kind it reports: "This phone", "This tablet", and "This Mac" on macOS (whether `laptop` or `desktop`); during `car` it
  keeps its own word. The same label is used everywhere the app names itself: Play on, queue and resume captions ("This
  tablet · yesterday"), toasts. Its icon is the kind it reports itself, since Segno may not list it yet. In Play on the
  own row comes first, then the others in Segno's order; its second line may show the reported name.
- **The token label** (`segno token create <label>`, the Devices page's "Label") is the admin's note of whose token it
  is, shown only on the Devices page. A device that has never reported a name shows the label until it does.
- A different `installId` on the same token: Segno logs a warning and the Devices page says "Token used on another
  install"; the request is not refused.
- Missing header: the request is accepted and changes nothing stored; Segno logs it once per device and run (with the
  path and the stored report). Media requests (`/songs/{id}/stream`, `/download`, `/covers/{id}`) may come without it,
  since a player's media stack (mpv, ExoPlayer, an image cache) sends only the bearer; they are not logged.

## 8. Resume points

Resume points are written by Segno from playback (Continue Listening, §7.9.15); there is no resume endpoint. A client
reads them as an Album's `resume` (§4.5), as the feed's resume items (§5.1) and from `resume.updated` /
`resume.deleted` (§11.2).

A resume point remembers where the user left an album: **a track and a position in it**. Queues carry their own position
(§7) and have no resume point.

**ResumePoint**

| Field | Type | Notes |
|---|---|---|
| `kind` | enum | `album`. |
| `targetId` | string | Album id. |
| `songId` | string | The track to resume. |
| `index` | int | That track's position in the album's order. |
| `positionMs` | int | Position inside the track. |
| `songDurationMs` | int | Copied from the song. |
| `updatedAt`, `updatedBy` | timestamp, `{deviceId, deviceName, kind}` | `kind` as on `playedBy` (§7.1), `null` when Segno has no device row for the id. |
| `target` | object | `{name, artistName, cover, accent, windowColors, songCount, userRating}` for the Continue Listening card. `userRating` is the album's rating (0–5) for the card's badge. A rating change sends no `resume.*`: it arrives as the album's user data (§5.1, `library.changed`), which a client overlays on the card. `target` is `null` while the album is removed but still remembered. |

**The client decides** whether to resume mid-track or at the track start (the client's rule, using `positionMs` and
`songDurationMs`); the server stores and returns, never interprets. A resume point whose song was removed by a scan stays
while the song is remembered (§4.4) and is deleted (`resume.deleted`) when the server forgets the song.

- **Retention**: no cap. A point is deleted when the album is played (an album play,
  §4.5; a live one always, an uploaded one when the point was written at or before it), the album is deleted, the server
  forgets its song, or it was not written for 14 days, by the daily prune; each with
  `resume.deleted`. The album then stays in `sort=recent` with `progress: unfinished`. The now-playing album's point does
  not expire.
- The **now-playing album** is the album of the live queue's current whole-album run while it plays or is paused inside
  the resume window (`resumeWindowEndsAt`, §7.9). It is not part of Continue Listening; `sort=recent` lists it first with
  `progress: "playing"` (§5.2). Segno sends `resume.updated` for its point (unchanged) when it starts playing and when its
  resume window ends. The now-playing album also changes when the live queue moves to another album or finishes, which
  sends only `live.updated`: a client refreshes Continue Listening on `resume.*` **and** on `live.updated`.
- A visit opens its album point once a song of the album has **30 s heard** (a song of 30 s or less: once it counts as a
  play); that is also the album's start (`lastStartedAt`, §4.5). The station skip rule, Skip Album and Dislike keep the
  album's point, and so does leaving the album at its last track without an album play while that track has not counted
  as a play (the point stays at the last track, `positionMs` 0); once the last track counted, leaving it deletes the
  point (`resume.deleted`). `resume.updated` carries the **full point** (`kind`, `targetId`, `songId`, `index`,
  `positionMs`, `songDurationMs`, `updatedAt`, `updatedBy`; no `target`), so apps update it in place; album
  points are also feed items (§5.1). A point cannot be removed by hand.

## 9. Plays and history

### 9.1 What a play is

Segno records every play it sees itself, with the play rule of §7.9.13 (half the song or 4 min; songs of 30 s or less at
90 %). `POST /plays` is only for plays Segno could not see (offline), with optional `startedAt`, `below_threshold` and
the 30 s dedupe (§7.9.13). Skips, stops and seeks past the end do not produce a play; a track repeated twice is two
plays. The client reports `playedMs` (audible time); Segno checks it against the song's duration.

### 9.2 Upload

`POST /api/v1/plays`

```json
{
  "clientNow": "2026-11-08T10:15:30.000Z",
  "plays": [
    { "playId": "8c1e…uuid", "songId": "so_1", "clientPlayedAt": "2026-11-07T18:02:11.000Z", "playedMs": 214000, "queueId": "q_7Hk2" }
  ]
}
```

- `clientNow` is required: without it the whole upload is `400`.
- `clientPlayedAt` = the moment the track ended, by the device clock.
- `(deviceId, playId)` unique: a repeat is a no-op counted as `duplicate`, so an offline outbox can be re-sent after a
  lost response.
- **Clock correction**: the server converts `clientPlayedAt` to server time using `clientNow`, so a device whose clock is
  off still records plays at the right server time; plays that are too old (365 days) are rejected `too_old`.
- Effects per play: `playCount + 1`, `lastPlayedAt = max(lastPlayedAt, playedAt)` on the song and on its track artists
  and album artists (each once). Out-of-order uploads are fine. After all rows of an upload are in, each album they
  belong to is checked once: the album plays they add count (`playCount`, `lastListenedAt`, §4.5), album points written
  at or before the newest pass are deleted (`resume.deleted`), and `userdata.updated` goes out for the album. An upload
  never sets `lastStartedAt`.
- `200 { "accepted": 1, "duplicates": 0, "rejected": [ { "playId": "…", "code": "unknown_song" | "too_old" |
  "below_threshold" | "invalid" } ] }`. `invalid` is an entry without `playId` or with an unreadable `clientPlayedAt`;
  an empty `songId` is `unknown_song`. Max `limits.playsPerUpload`.
- Emits `userdata` changes and one `library.changed` per upload.
- The apps batch plays and send them at the next boundary request or within their batch window; offline they wait in the
  outbox (14 days, 500 entries) and go in one call.

### 9.3 History

Not offered.

### 9.4 Now playing

Not a separate endpoint: other devices learn what plays from `live.updated` (§7.9.3, §11).

## 10. Stations

### 10.1 Auto-DJ

A station plays **one album at a time**. Segno runs it: a client starts or continues a
station with `live/command load {stationId}`, and Segno appends the next album when the last queued album starts and
applies Skip Album and Thumbs-down (§7.9.5).

`GET /api/v1/autodj/stations`

```json
{ "stations": [
  { "id": "unlistened", "name": "Unrated", "summary": "Albums you have not rated yet", "description": "Plays albums you have not rated yet, one whole album at a time, …", "icon": "sparkle", "albumCount": 1870 },
  { "id": "liked", "name": "Liked", "summary": "Rated 3 to 5 stars, the best more often", "description": "…", "icon": "heart", "albumCount": 672 },
  { "id": "calm", "name": "Calm", "summary": "Rated 3 to 5 stars, without the harsh ones", "description": "…", "icon": "leaf", "albumCount": 540 },
  { "id": "energy", "name": "Energy", "summary": "Rated 4 or 5 stars, the loud ones", "description": "…", "icon": "bolt", "albumCount": 130 }
] }
```

`summary` and `description`: Segno's own words for what the station plays, from its rules, so every client
shows the same text. `summary` is one line of at most 45 characters (the DJ popover's row); `description` is two or three
sentences (a tooltip, Android's station sheet). Both are plain English text, not keys; they may change with the station
rules (values, not shape).

Built-in presets: Unrated = rating 0; Liked = rating ≥ 3; Calm = rating ≥ 3; Energy = rating ≥ 4. Calm and Energy are
judged by the caller's dislikes: an album the caller has disliked on either of them plays on the other one only; an album
with no dislike on either is placed by its tags and may be on both. So a Calm or Energy dislike
can make the album appear on the other station; `albumCount` is per user. Any other station id
answers `404 not_found` on every station endpoint. A client shows the stations it is
given, in order; new ids may appear. `albumCount` = the albums the station draws from (cooldowns aside), so a client can
grey out an empty station; `Cache-Control: no-store`.

`icon`: a semantic keyword, not a platform symbol name or an image. Vocabulary: `radio` (the generic default), `sparkle`
(Unrated), `heart` (Liked), `leaf` (Calm), `bolt` (Energy). The client maps each keyword to its own native icon set; a
missing or unknown value (new keywords may appear) shows as `radio`.

**The pick.** Segno picks each album (station start and refill, §7.9.5) with the rules below, using these inputs:

- `exclude`: the albums already in the queue; never picked, and their album artists are avoided.
- The albums still to play (the current one and those after it) in the user's other DJ queues are never picked either
  (their artists are not avoided), so no album is parked in two DJs; only the random last resort may take one, when
  nothing else is left.
- `skipped`: the album the user skipped (the station's last serve of it is marked skipped, which doubles its cooldown):
  `skipAlbum`, or an album the holder left early (before its last track, fewer than half its tracks heard, whole, §7.9.5).
  `dislike` never records one.
- The album's songs are appended in disc/track order, hidden tracks left out.
- The pick is the server's: every pick is recorded as served for the user; an album counts as listened once at
  least half of its songs have plays. Station logic may change without a contract change.
- A station never runs dry: when a station has no album left (after its filter, the user's dislikes there,
  `exclude` and the albums still to play in the user's other DJ queues), the pick falls back to Liked; when Liked has
  none either, a random album of the library, one still to play in another DJ queue only when nothing else is left.
  The album is recorded on the station asked for.
- `load {stationId}` with an unknown station → `404 not_found`; `404 nothing_to_play` only when every album of the
  library is in `exclude`.

**Dislikes per station.** A user can take an album off one station for good; the other stations may still
pick it.

```
PUT    /api/v1/autodj/calm/dislikes/al_01HZY3…   → 204
DELETE /api/v1/autodj/calm/dislikes/al_01HZY3…   → 204   (undo)
```

- Per user. No body either way; both are idempotent (a second `PUT` or a `DELETE` of nothing is still `204`).
- A disliked album is never picked on that station and is left out of that station's `albumCount` for the caller.
- A dislike is not a skip: it never changes the album's rotation on any other station. The user's earlier serves of the
  album on that station are forgotten (not pending, not skipped, not abandoned), and a later pick whose `skipped` is an
  album the user disliked on that station ignores the skip.
- `GET /albums/{id}` lists `dislikedStations` (§5.2) so the app can show the toggle's state.
- Unknown station → `404 not_found`. `PUT` with an unknown or removed album → `404 not_found`; `DELETE` needs no album,
  so a removed album's dislike can still be undone.

**DJ queues.** A Queue carries `station` (a station id) when a station feeds it; the field is absent on a plain
queue. Only Segno sets it, by `live/command load {stationId}`. It travels with the queue in
`queue.created`/`queue.updated`/`live.updated`.

**One queue per DJ**. Each user has at most one queue per station, the station's *DJ queue*.
Every DJ keeps its place: choosing a DJ continues where it was, and Segno decides how, so a client shows no "Resume" of
its own and has no resume logic; it always sends `load {stationId}`.

- **First start:** without a DJ queue for the station Segno creates one with two albums (`queue.created`) and makes it
  live. A new station gets its queue the same way.
- **Choosing a DJ** (`load {stationId}`) switches to its queue as `switch` does (§7.9.5): same `id`, no
  `queue.created`, items and place kept, the song playing until then settled first, the Play rule as for `switch`, the
  lease moved. A DJ queue another device plays is taken over at its place, never copied. Choosing the live DJ while it
  plays, or with nothing to change, is `play` (a playing holder keeps its place). When the current album is the queue's
  last, the switch appends the next one in the same step (the refill, §7.9.5).
- **Long breaks:** a DJ queue untouched (the later of `updatedAt`, `positionAt` and `playedAt`) for up to 12 hours
  continues at the exact song and position. After longer, it continues on the same item with its song from 0:00 (a new
  start of the song, §7.9.13).
- **No stale albums:** on the switch Segno drops every album that was disliked on that station, removed from the
  library, or counted an album play in another queue since the DJ queue was last touched; a dropped current album
  moves the cursor to the first item after it at 0:00 (`queue.updated {itemsChanged: true}`, `version` +1, `updatedBy`
  = the caller). A dislike on a station also drops the album from that station's parked queue at once (`version` +1,
  `updatedAt` kept; emptied when nothing follows). A finished DJ queue, or one with nothing left to play, starts with
  two fresh albums in the same queue.
- **Parking is not skipping:** leaving a DJ for another queue (`load`, `new`, `switch`) records no skip; only Skip Album
  and the left-early rule inside the DJ queue do (§7.9.5; Thumbs-down is no skip). Skip Album is the way to a new album
  instead of the parked one.
- `GET /queues` leaves DJ queues out; `GET /queues?station=all` includes them. The other queue endpoints
  (`GET /queues/{id}`, the holder's `PATCH …/playback`) work on them by `id`, and their events stay `queue.*`,
  recognisable by `station`. No plain queue gets a `station`. A station needs no stop: playing anything else
  makes another queue live, and the DJ queue waits for the next start of its station.
- Retention (§7.8): a DJ queue untouched for 14 days is deleted (`queue.deleted`) like any queue; the next start of its
  station is fresh. The live queue and a leased queue are kept.
- The end-of-queue switch (§7.9.12) continues the set station's DJ queue by the same rules.
- Polling without push (§11.3): `GET /queues?station=all` with `If-None-Match`.

## 11. Push channel

### 11.1 Connection

`GET /api/v1/events` with `Authorization`:

- **WebSocket** (`Upgrade: websocket`, required): server sends JSON text frames; the client sends only pings/pongs.
  Server ping every `heartbeatMs` (25 s).
- SSE is not offered.

One connection per device; a new one closes the old (WebSocket close `4001` "replaced"). At most 10 devices per user are
connected; a further one is closed with `1013` "too many connections" and retries only with the backoff below. Slow
consumer → close `1013` too; the client reconnects with `since`. Sign-out, a new login for the device and
device revoke on the Devices page, and a password set or a user deleted on the web Users page → close `1008` "signed
out"; the client connects again only with a newer token (its own new login). A data message from the client → `1008`
"unexpected data message" (the 5 s grace stays). Server shutdown → `1001`. `segno token revoke`, `segno passwd` and
`segno userdel` run outside the server: the token is refused from the next request, an open push connection stays until
it ends, and presence then follows the 5 s rule.

**Closing**: an app that quits closes with `4000` "quit": the device is offline at once (§7.9.7). Any other close by
the client (`1000` on a reconnect, for example) or a dropped connection keeps the 5 s presence grace. Segno logs how
each connection ended: closed by Segno (code, reason), by the client (its code and reason) or dropped.

**Resume**: each event has a per-user increasing `id`; reconnect with `?since=<id>`. The server keeps a bounded window
of recent events (the last 1000, at most 10 minutes); a gap not covered, or an id from before a server restart (ids do
not restart from 1), → first event `resync`. Ids increase on a connection: `hello` carries the latest id, or on a resume
the `since` it resumes from, so the client keeps the highest id it has seen.

**Health signal**: open connection with a ping or event within `2 × heartbeatMs` = reachable. On drop: reconnect with
backoff 1 s doubling to 60 s with jitter, immediate on a network-change callback; meanwhile poll (§11.3).

### 11.2 Events

Envelope `{ "id": 1042, "type": "queue.updated", "at": "…", "serverTime": "…", "data": { … } }`; `serverTime` is when the
frame was written to the socket (§7.9.2).

Segno Connect events (§7.9): `live.updated` (user's devices, the `GET /live` object; also right after `hello`),
`queue.command` (one device: `{commandId, queueId, action, version?, args, lease?, playback?, from, expiresAt}`),
`command.done` / `command.failed` (the sender: `{commandId, by, reason?}`), `userdata.updated` (the user's devices:
`{kind, id, rating, starredAt, updatedBy}` after an album rating; after a live play also `playCount`, `lastPlayedAt` and
`updatedBy: null`, §7.9.10; for `kind: "album"` after a start and after an album play also `lastStartedAt`,
`lastListenedAt`, `playCount`, `lastPlayedAt` and `updatedBy: null`, live or uploaded). There are no `lease.*` events.

| type | To | data |
|---|---|---|
| `hello` | new connection | `{serverId, serverTime, deviceId, heartbeatMs, resumed}` |
| `resync` | new connection | `{reason: gap \| restart}`: re-read queues and leases; poll `changes` (resume points included). |
| `queue.created` | user's devices | QueueSummary |
| `queue.updated` | user's devices | QueueSummary + `{itemsChanged}`; fetch the queue when `itemsChanged` |
| `queue.deleted` | user's devices | `{queueId}` |
| `library.changed` | all devices of all users | `{cursor, types, generation}`: call `changes` from the stored cursor. At most one per 2 s; the latest cursor wins. |
| `resume.updated` | user's devices | the full point without `target`: `{kind, targetId, songId, index, positionMs, songDurationMs, updatedAt, updatedBy}`; `updatedBy` carries `kind` |
| `resume.deleted` | user's devices | `{kind, targetId}` |
| `media.ready` | the requesting device only | `{kind: waveform \| download, ids: [...]}` for items that device asked for that were not ready (a waveform in `pending`, a download `202`) |
| `server.shutdown` | all | `{reason: stop}`, also before a restart or an upgrade |

A device receives events about its own writes too and ignores them by `updatedBy.deviceId` + `version`. **QueueSummary**
= all Queue fields except `items` (and without `runs`: events never carry them; read them with `fields=runs`).

### 11.3 Polling when push is down

- `GET /queues?station=all` with `If-None-Match` every 60 s while in the foreground or paused (DJ queues included,
  §10.1);
- `GET /library/changes?cursor=` with `If-None-Match` at app start and every 5 min in the foreground (resume points
  included).

A holder without push still learns of a take-over at its next heartbeat (≤ 30 s): `409 lease_lost`.

## 12. Sequences

Informative: these show how the contract is used. Client-side decisions in them (for example the reconnect rule in
§12.2) are the clients' business.

### 12.1 Hand-off (output menu)

```
Phone (holder ls_A, playing Q1)       Segno                                  Mac
  | POST /live/transfer               |                                      |
  |   {toDeviceId: d_mac} ----------->| new lease ls_B for the Mac, pending; |
  |<-- 202 {outcome: sent} -----------|   the phone keeps ls_A, plays on     |
  |                                   |-- queue.command takeover ----------->|
  |                                   |   {lease ls_B, playback}             |
  |                                   |<-- PATCH Q1/playback state=playing --|  plays from the place sent
  |                                   |    Segno-Lease: ls_B,                |
  |                                   |    Segno-Command: c_1                |
  |                                   | lease moves to the Mac               |
  |<-- queue.command stop             |                                      |
  |    {reason: transferred}          |                                      |
  |<-- live.updated ------------------|-- live.updated --------------------->|
  |<-- command.done {c_1, by: Mac} ---|                                      |

No answer within resultTimeoutMs (6 s), or any Segno-Command-Error on ls_B: ls_B is dropped, the phone plays on,
the phone gets command.failed {reason}; a late write with ls_B -> 409 lease_lost. Without an answer the Mac also gets
stop {reason: transfer_cancelled, leaseId: ls_B}.
"This device" in the output menu (POST /live/transfer to yourself) is 202 {outcome: play_here, lease} at once, and
the old holder gets stop {reason: transferred}.
```

Watching: every device shows the live queue from `live.updated` and advances `positionMsAt` locally (§7.9.2). Finished on
the phone: `state=stopped, finished=true, release=true`; the end of queue follows the user's setting (§7.9.12).

### 12.2 Offline phone reconnects; the server queue is newer

**The server wins.** A client never writes queue items, so it has no
offline queue changes to keep: back online it reads the missed events or `resync`, then follows `live.updated`. Its
playback writes follow §7.9.4 (a holder back after its lease ran out gets it back, else `409 lease_lost`; an older
`If-Match` gets `409 version_conflict` with `current`, and the holder adopts it). Plays it could not report go out from
its offline outbox (§9.2, §7.9.13).

### 12.3 First and incremental sync

```
Client                                     Server
  | POST /auth/login ---------------------->|  token (secure storage, keyed by server.id + user.id)
  | GET /server --------------------------->|  id, features, limits
  | GET /events (WebSocket) --------------->|  hello
  | GET /library/changes (no cursor) ------>|
  |<-- phase=snapshot, 500 artists, c1 -----|
  | ... albums, songs, playlists, userdata  |
  |<-- phase=changes, hasMore=false, c9 ----|  index complete; store c9
  | POST /batch/waveforms (queue songs) --->|  optional warm-up
  |
  | <-- library.changed {cursor c12}
  | GET /library/changes?cursor=c9 -------->|
  |<-- 3 changes, hasMore=false, c12 -------|  apply, store c12
  |
  | (app start, push not yet open)
  | GET /library/changes?cursor=c12, If-None-Match "c12" -> 304
  |
  | (back after 45 days)
  | GET /library/changes?cursor=c12 -> 410 cursor_expired -> keep old index, new snapshot
```

The client applies each page and stores its cursor in one local transaction; a crash resumes from the last applied page. A
30 000-song library is about 70 pages of 500.

### 12.4 Resume

```
Phone (holder)                            Segno                          Mac
  | plays album A, track 7 of 12            |                              |
  | PATCH playback track idx 6 ------------>|  album point A: so_7, 0      |
  | PATCH playback state paused 95000 ----->|  album point A: so_7, 95000  |
  |                                         |-- resume.updated A --------->|
  |                                         |   (Mac: Continue Listening)  |
  |                                         |<-- live/command {load,       |  tap A
  |                                         |    albumId A, index 6,       |
  |                                         |    positionMs 95000}         |
  |                                         |  ... after the album play:   |
  |<-- resume.deleted A --------------------|-- resume.deleted A --------->|
```

## 13. (Not used)

## 14. Security

Contract (observable by clients):

- **Transport**: plain HTTP, meant for a local network or a VPN. HTTPS, if needed, comes from a reverse
  proxy. Login over HTTP is allowed; `insecure_transport` is reserved and not sent.
- **Tokens**: per device, listed and revoked on the Devices page and with `segno token`; a password change revokes all
  of the user's tokens. Never in a URL.
- **Passwords**: minimum length 8; no password in any response.
- **Login abuse**: identical errors for unknown user and wrong password; failed sign-ins are rate-limited per address.
- **Isolation**: queues, leases, resume points, plays, ratings and events are scoped to the token's user. Only
  `library.changed` goes to everyone; it says which kinds of things changed, never which.
  Admin paths require `isAdmin`.
- **Unauthenticated surface**: only `GET /health` (status, time and the contract versions; no id, no software version, no
  name), `POST /auth/login`, the web page's login form, the static files of the web pages and the web player (no user
  data), and, while no user exists, its first-run form. The web pages and the web player use `HttpOnly` cookies,
  `SameSite=Strict` for the pages and `SameSite=Lax` for the player, and Segno rejects requests that change something
  from another origin.
- **File paths** are never returned to non-admins.
- **Limits**: request body ≤ 2 MiB; `413` beyond.
- **CORS**: off. The web player is served by Segno itself.
- **Privacy**: device names are user text; plays carry no location.

## Appendix A. Accent test vectors

Segno's accent code (§6.7) is tested against the vectors in `testdata/accent-golden/` of the Segno repository; a client
with its own implementation can use them too. They contain only synthetic artwork (arithmetic patterns and built-in
glyphs): `manifest.json`, `covers/`, `raw/`, `factor-table.json` and `SHA256SUMS` (digest of the whole tree).

**Manifest**: `fixtures: [Fixture]`. A fixture:

```json
{
  "id": "01-vivid-red",
  "category": "red",
  "source": "covers/01-vivid-red.jpg", "sha256": "…", "sourceBytes": 0, "width": 472, "height": 472,
  "reduceFactor": 8, "reducedWidth": 59, "reducedHeight": 59, "reduced": "covers/01-vivid-red.reduced.png",
  "cg32": "covers/01-vivid-red.cg32.rgba",
  "colorSpace": "sRGB",
  "accent": { "kind": "chromatic", "red": 0.7825243630596291, "green": 0.2899128242310675, "blue": 0.31974984928223327, "hex": "#C84A52" }
}
```

`reduced` is the cover decoded at 1/`reduceFactor` of its size, `cg32` its 32 × 32 premultiplied RGBA8 pixels, `accent`
the expected result. Raw fixtures have only `id`, `cg32` and `accent`: they cover transparent, black, white, a single
visible pixel, hue wrap and cases next to a threshold.

**Checks**:

- **A** (selection): `cg32` (4096 bytes) → steps 5 and 6 of §6.7 give `accent.kind` exactly and each channel within `1e-9`.
- **B** (downsample): `reduced`, decoded in sRGB to premultiplied RGBA8 at native size → step 4 gives `cg32`, with at most 4
  bytes off by 1. For `22-p3`, a cover in another colour space, `covers/22-p3.reduced-srgb.png` is its `reduced`
  already in sRGB.
