# Writing a Segno client

This guide is the way into the [API reference](api/api-v1.md) for people and agents who write an app, a script or a
remote for Segno. It says what to build first and which rules matter most. The reference owns the details; the § numbers
here are its sections, and where the two differ, the reference is right.

There are three levels. Each one works without the next:

| Level | Your client | What it needs |
|---|---|---|
| [1. Browse and play](#1-browse-and-play) | shows the library and plays songs by itself, or is a script | plain HTTP requests |
| [2. Keep a local copy](#2-keep-a-local-copy-and-play-offline) | is fast, and works without a connection | the change feed, downloads, uploaded plays |
| [3. Segno Connect](#3-segno-connect) | shares the live queue with all other devices | a WebSocket and the playback rules |

A player that people use next to the Segno apps should reach level 3. At level 1, Segno does not know what your client
plays: no queue is shared, nothing appears in Recently Played or Continue Listening, and plays count only when you
[upload them](#plays-without-a-connection).

## Before you start

- **A server for testing.** [Install Segno](install.md) with a few albums of its own, and don't develop against the
  library you listen to. Ratings, plays and queues are real there. Give the client its own account (`segno useradd`, or
  the Users page).
- **JSON over HTTP.** All paths start with `/api/v1`. Say which Segno version your client is built for and link to the
  reference at that version's tag. Ignore members and enum values you don't know (§2.6).
- **Check the version number.** Your client is built for one number of the contract; the current one is 1. If
  `apiVersions` in `GET /server` has only higher numbers, the client is too old; if it has only lower ones, the server
  is. Show a message and carry on (§2.6). `GET /health` has the same list without a token: look there when a sign-in fails.
  If the list is there and your number is not in it, show the message; if there is no list, show none.
- **Subsonic clients don't work with Segno,** and a Subsonic library is no starting point.
- **No CORS.** A web page from another address cannot call the API. Segno's own web player is in
  [`internal/web/player`](../internal/web/player): plain JavaScript that reaches level 3, and a good example to read.

The examples use `curl` and these variables:

```sh
SEGNO=http://localhost:7440
DEVICE='installId=6f1c2a0e-3b7d-4c55-9a1e-2f0b8d4c7e91; name=My%20laptop; platform=linux; app=my-client; appName=My%20Client; appVersion=0.1.0; kind=laptop; player=0'
```

## 1. Browse and play

### Sign in

```sh
curl -s $SEGNO/api/v1/auth/login -H "Segno-Device: $DEVICE" -H 'Content-Type: application/json' \
  -d '{"username": "alice", "password": "…", "device": {"id": "0d3c7a52-5b0e-4a53-8f0e-3f6f2f1c9a77"}}'
```

The answer has a `token`. Send it with every request, together with `Segno-Device`:

```sh
TOKEN=…
curl -s $SEGNO/api/v1/me -H "Authorization: Bearer $TOKEN" -H "Segno-Device: $DEVICE"
```

- **Two ids, both made once and kept:** `device.id` for each account on this installation, and `installId` for the
  installation. Take your device id from the answer, because Segno may give you the entry this installation already had
  (§3.1).
- **`Segno-Device`** says what the device is called and whether it plays (§7.9.17). `player=1` promises that you carry out
  the commands of level 3. Until you do, send `player=0`.
- The token stays valid while it is used; after a year without use Segno signs the device out (§3.4). Keep it in the system's key store, never put it in a URL, and on `401` ask the user to sign in
  again. On `429` wait as long as `Retry-After` says, and don't retry on your own. To sign out, call `POST /auth/logout`
  and then delete the token (§3.1).
- **A script needs no password:** `segno token create --user <name> "backup script"` on the server prints a token once, and so
  does the Devices page. Revoke it there too.
- Key everything you store by `server.id` and `user.id`, not by the address. The same server may be reached at two addresses
  (§3.6).

### Show the library

```sh
curl -s "$SEGNO/api/v1/albums?sort=added&limit=50" -H "Authorization: Bearer $TOKEN" -H "Segno-Device: $DEVICE"
curl -s "$SEGNO/api/v1/albums/al_…?include=songs"  -H "Authorization: Bearer $TOKEN" -H "Segno-Device: $DEVICE"
curl -s "$SEGNO/api/v1/search?q=blue"              -H "Authorization: Bearer $TOKEN" -H "Segno-Device: $DEVICE"
```

Lists come in pages (§2.5) and sort and filter on the server (§5.2). `fields=` makes them smaller (§2.9). The objects are
described in §4.5. Keep the `ETag` of an answer and send it as `If-None-Match`: when nothing changed you get an empty
`304` (§2.7).

Covers: `GET /covers/{id}?size=472&v=<version>`, with a size and the version from `GET /server` (§6.5). With `v` you can
cache the image for good. An album's `accent` has colours that fit its cover (§6.7), and `windowColors` those for a
whole window painted from it (§6.9).

### Play a song

```sh
curl -s "$SEGNO/api/v1/songs/so_…/stream" -H "Authorization: Bearer $TOKEN" -o song.flac
curl -s "$SEGNO/api/v1/songs/so_…/stream?format=opus&maxBitrate=128000" -H "Authorization: Bearer $TOKEN" -o song.opus
```

- Your client chooses the format. The original supports `Range`. A transcode that is being made for the first time does not:
  to start inside it, use `offsetMs` (§6.1, §6.3). `format=opus` is there only when `GET /server` lists `transcode`.
- **Your client sets the volume.** Segno never changes the audio. Use the song's `replayGain`: the album gain when an album
  plays, the track gain in a mix.
- For playback without gaps, play the samples as they are. A transcode of a lossless file has exactly
  its length (§6.1).

## 2. Keep a local copy and play offline

### The change feed

The feed gives you the whole library once and then only what changed (§5.1).

```
cursor = stored cursor, or none
repeat:
    page = GET /library/changes?limit=500[&cursor=<cursor>]
    410 cursor_expired  → start again without a cursor; show the old copy until the new one is complete
    in ONE local transaction:
        apply page.changes: upsert replaces the object, delete removes it, reset drops the whole copy
        store page.cursor
until page.hasMore is false
```

- The copy is complete once `phase` is `changes` and `hasMore` is `false`. An object may come twice, and a `delete` may
  name one you never had. Both are normal.
- The feed carries artists, albums, songs, playlists, the user's own ratings and plays (`userdata`), and the places in
  unfinished albums (`resume`).
- **Order and sections:** sort by `sortKey` and then `id`, comparing bytes, and start a section where `letter` changes
  (§5.4). Don't write sorting rules of your own.
- Ask again when the push channel says `library.changed`. Without push: at the start, and every 5 minutes while the app is
  in front (§11.3).

### Downloads

`GET /songs/{id}/download` always answers with a complete file whose size is known (§6.4).

- `202` means that Segno is still making the transcode. Try again after `Retry-After`.
- An interrupted download goes on with `Range` and `If-Range`.
- Store files by song id **and** `file.contentHash`. A song keeps its id when its file is replaced, so a new hash means:
  download again. For an original, it is the SHA-256 of the file, so you can check the download.

### Plays without a connection

Keep every play in an outbox and send the outbox when the server is back (§9.2):

```sh
curl -s $SEGNO/api/v1/plays -H "Authorization: Bearer $TOKEN" -H "Segno-Device: $DEVICE" -H 'Content-Type: application/json' \
  -d '{"clientNow": "2026-01-02T10:15:30.000Z",
       "plays": [{"playId": "8c1e6a54-9f0b-4b0e-9a55-6f1f6f0f2b11", "songId": "so_…",
                  "clientPlayedAt": "2026-01-02T08:02:11.000Z", "playedMs": 214000}]}'
```

- A play is half the song or 4 minutes, whichever comes first, and 90 % of a song of 30 s or less (§9.1).
- Make the `playId` when the play happens and keep it for every retry. Then sending twice counts once.
- After a `200`, take every play you sent out of the outbox, also the ones under `rejected`: Segno will never accept those.
  Send at most `limits.playsPerUpload` (`GET /server`) at a time.
- Send `clientNow` from the same clock. Segno corrects a wrong clock with it.
- At level 3, upload only what Segno could not see. It counts the plays of a connected player itself.

**The server wins.** A client has no queue changes to bring back from offline. It takes what the server has (§12.2).

## 3. Segno Connect

Each user has **one live queue**, and every device shows it. **Segno** creates queues, edits them and decides who plays.
One device at a time holds the **lease**: the permission to play and to say where playback is. Every other device is a
remote. §7.9.16 is the whole recipe on one page; this is the order to build it in.

### Step 1: show what plays

Open the WebSocket `GET /api/v1/events` with the usual headers (§11). After `hello` comes `live.updated`, and again after
every change. It is the whole view: the queue, the song, the devices and where Play would go (§7.9.3). Draw from it alone.

- Between events, move the progress bar yourself: `positionMsAt` is the position at the event's `serverTime` (§7.9.2). Never
  compare your clock with a server time.
- The client sends nothing on this socket but pings and pongs. All actions are HTTP requests.
- After a lost connection, reconnect with `?since=<highest id seen>`, waiting 1 s, 2 s, 4 s and so on up to 60 s. On `resync`,
  read the queues and the feed again.
- Don't reconnect after close code `4001` (this device has connected again elsewhere), and after `1008` (signed out) only with
  a new token (§11.1).

### Step 2: be a remote

```sh
curl -s $SEGNO/api/v1/live/command -H "Authorization: Bearer $TOKEN" -H "Segno-Device: $DEVICE" \
  -H 'Content-Type: application/json' -d '{"action": "load", "albumId": "al_…", "commandId": "press-1"}'
```

`load`, `play`, `pause`, `next`, `seek` and the others are in §7.9.5, edits of the queue in §7.9.6, and "play on that
device" in §7.9.7. Use a new `commandId` for every press, and the same one only to retry that press.

The answer's `outcome` says what happens next:

| `outcome` | Do this |
|---|---|
| `sent` | Another device carries it out. Wait for `live.updated`. |
| `applied` | Done. Nothing to do. |
| `play_here` | Play now, with the lease in the answer. Only a client with `player=1` gets this. |

A client with `player=0` stops here and is a complete remote. Without a device that can play it gets `409 no_player`.

### Step 3: be a player

Send `player=1` and build all of the following. A client that does half of it gets in the way of the user's other devices.

**While you hold the lease,** report what happens with `PATCH /queues/{id}/playback` and the header `Segno-Lease`
(§7.6):

| When | Write |
|---|---|
| playback starts or stops | `{"kind": "state", "state": "playing", "positionMs": 0}` |
| the song changes | `{"kind": "track", "cause": "auto", "currentIndex": 4, "songId": "so_…", "positionMs": 0, "state": "playing"}` |
| the user moves within the song | `{"kind": "seek", "positionMs": 61000}` |
| every `renewMs` while playing | `{"kind": "heartbeat", "positionMs": 91000}` |
| the user pauses | `{"kind": "state", "state": "paused", "positionMs": 95000}` |

- **A pause ends your lease.** To go on, send `live/command` `{"action": "play"}` like any remote, and you get a new one.
- `cause` must be true: `auto` when the song ended, `next`, `previous` or `jump` when the user did it (`repeat` and `resume`: §7.6). Segno reads it for the
  DJ and the play counts.
- `409 lease_lost`: another device plays now. Stop at once.
- **A short network failure is no reason to stop.** Play on and send the next heartbeat with the same lease. Segno gives it
  back if nobody else has played (§7.9.4).

**When Segno sends `queue.command`,** carry it out (§7.9.8). Take over the `lease` if it has one, and put
`Segno-Command: <commandId>` on the write that does it, so the sender knows it worked (§7.9.9). Ignore a command whose
`expiresAt` is before the event's `serverTime`.

- `stop`: stop at once, unless you hold a different lease than the one it names. It needs no answer.
- `items`: the list changed. Read the queue and keep playing the same song, whose index may have moved. It needs no answer.
- If you cannot start, send a heartbeat with the lease you were given, `Segno-Command` and
  `Segno-Command-Error: cannot_play`, and stop. After a transfer the other device then keeps playing; otherwise the queue
  stays paused.

**Never:** make a queue, write the queue's items, or start playing by yourself when the app opens or comes to the front.

**When the app quits,** write `{"kind": "state", "state": "stopped", "release": true}` if you hold the lease, and close the
socket with code `4000`. The other devices then know at once that you are gone.

### Try it

Run your client next to the web player (`/player/`), both signed in to the same account:

1. Start an album in your client. The web player shows it, with the same song and position.
2. Move the music to the web player and back. Only one of them plays at any time.
3. Press Pause, Next and an album in the web player while yours plays.
4. Pull your network cable for 30 seconds while yours plays. The music goes on, and nothing jumps afterwards.
5. Pull it for two minutes, and start something in the web player meanwhile. Yours stops when it is back.
6. Listen to a song to the end. Its play count goes up by one, not by two.

The server's log shows every command, lease and connection, and the Devices page shows how Segno sees your client.
