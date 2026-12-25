# Artwork providers

Artwork is external to the scan: every album cover and artist image comes from a provider. Per kind
every **main** provider is asked, Segno scores the images (effective resolution, print-scan detection; placeholders
such as Deezer's grey silhouette count as nothing) and keeps the best; **fallback** providers are asked only when no
main delivered a usable image. The album and artist pages have "Find artwork…": every provider is asked and you pick.

## Providers

Every provider is built in; there are no provider programs:

| `builtin` | kinds | what |
| --- | --- | --- |
| `local` | album | the largest `cover.*`, `folder.*`, `front.*`, `album.*` (jpg, png, webp) in the album folder (disc folders when the audio is only there), else the picture embedded in the first audio file (ffmpeg); no pause |
| `deezer` | album, artist | artists: same normalised name (or an alias), with album names at least one title in common, a tie is "none"; albums: same artist and title (edition notes ignored), `cover_xl` (1000 px) |
| `itunes` | album | Apple's search API, same artist and title, artwork asked at 3000 px |
| `tracker` | album, artist | a Gazelle tracker you have an account on, below |

By default an album gets its own cover (`local`); only when it has none are Deezer and Apple asked. Artist images come from
Deezer. The tracker is off. This is the default config:

```toml
[[artwork.album.provider]]
builtin = "local"
[[artwork.album.provider]]
builtin = "deezer"
role = "fallback"
[[artwork.album.provider]]
builtin = "itunes"
role = "fallback"
[[artwork.artist.provider]]
builtin = "deezer"
```

### What Deezer and Apple receive

To find an image, Segno sends artist names and album titles as search words: to Deezer for every album artist and for albums
without a cover of their own, to Apple only for those albums. "Find artwork…" asks every configured provider. Like any web
server, they also see the server's internet address. Nothing else is sent: no files, no accounts, nothing about what is played.

To turn this off, remove the `deezer` and `itunes` blocks from the config (or put a `#` before their lines) and restart.
Images Segno already has stay. New albums without a cover of their own and new artists then have no image until you upload
one.

## Built-in: tracker

Segno can ask a tracker that runs Gazelle for covers and artist images. It is off until you set it up, which takes
the tracker's address and your API key (images on the tracker's own host also need its `imgauth` action, below):

```toml
[tracker]
url = "https://tracker.example"

[[artwork.album.provider]]
builtin = "tracker"            # role as for the other providers

[[artwork.artist.provider]]
builtin = "tracker"
```

The API key (the tracker's user settings, access/API keys) goes in `/etc/segno/env` as `SEGNO_TRACKER_API_KEY=…`
(root-only file, read by the service at start) and is sent as the `Authorization` header, as is: a tracker that wants
`token …` gets the whole string. Albums: `ajax.php?action=torrentgroup&id=<album.id>`, image `group.wikiImage`;
artists: `action=artist&id=<credits.artists[].id>`, image `image`. No id in the sidecar or no image is "none"; a
refused key or a tracker error is an error (with the tracker's message on the admin page). The key is sent only to
`ajax.php`, redirects are not followed, and requests are at least 2 s apart, whichever job sends them. Without the key the admin page shows it
under "Degraded".

Images on the tracker's own host (e.g. `/i/<id>.jpg`) answer 403 to a plain request and to the API key. For those Segno asks
`ajax.php?action=imgauth` with the key for a short-lived signature (`h`, `e` = expiry, `u`) and appends it to the
image address; nothing else is needed. The signature is kept in memory and asked again a minute before it expires, and
once more when the host refuses it. It is a credential: it is sent only to the tracker's host, never follows a
redirect, and appears in no log line or error. Images on other hosts get no credentials and follow up to 3 redirects.

### Album details from the tracker

With `[tracker]` and the API key set, Segno can fetch an album's `segno.json` (the sidecar with names, credits, year and
edition) from the tracker. It needs the **torrent id** at the end of the album folder's name in the inbox:

```
Artist - Album - 2023 (WEB - FLAC)-12345
```

- The name must end in a hyphen directly followed by the number, with nothing after it. What comes before is up to you.
- Use the id of the torrent (`torrentid=` in the address of its page), not that of the album's group.
- For an album in disc folders, the id goes on the album folder, directly in the inbox, not on `CD1` and `CD2`.
- A folder with its own `segno.json` keeps it, and the number is ignored.
- Any number in that place counts as a torrent id: `Album-2023` asks for torrent 2023. `Album - 2023` and `Album (2023)` are
  safe.

You can set the name while hard-linking the album into the inbox, so your original folder keeps its own (no
folder with the new name may exist there yet):

```sh
(umask 002; cp -rl --no-preserve=mode "/path/to/originals/Album" "/srv/segno/inbox/Artist - Album-12345")
```

Once the folder has settled, Segno asks the tracker (`ajax.php?action=torrent&id=12345`), writes `segno.json` into the
folder in the inbox and imports the album. The torrent's group gives the album (id, release type, year, name, credits,
tags), the torrent the edition (remaster title, catalogue number, label, year; media); the torrent's id, infoHash,
filePath, scene and uploader go in `extra`. The ids in it are also what the tracker's covers and artist images are found
by. If the tracker fails, the album stays in the inbox with the reason (Retry on the inbox page).

### Artist names from the tracker

With `[tracker]` and the API key set, an artist with a tracker id (`credits.artists[].id`) whose albums spell it in
more than one way is shown under the tracker's own name for that id (`ajax.php?action=artist`) instead
of "the spelling most of its albums use". Asked in the background once per set of spellings (a new spelling asks
again); a failed lookup keeps the spelling rule until the next start. Album credits keep their own spelling.

### Seeing every request

`SEGNO_LOG_LEVEL=debug` in `/etc/segno/env` (then restart) logs every artwork lookup ("artwork ask": provider,
kind, id) and every web request Segno makes itself ("web request": method, host, path, query, status, bytes, ms;
never the key; a signed image address shows its parameter names only, `e=…&h=…&u=…`). `sudo journalctl -u segno -f | grep -E 'web request|artwork ask'`.

## What a provider gets

Per album: artist, album, year, the sidecar ids (`albumId`, `artistIds`) and the album folder (read-only, REQ-FS-01).
Per artist: `name` (the display name), `aliases` (the other spellings its albums use), `mbArtistId`, `artistId`,
`albums` and `albumIds`. Each lookup has 30 s.

## When Segno asks

- an album: once, when it is new, right after the scan of its import (the folder has settled in the inbox already),
  and only while its folder exists; a changed album keeps its artwork: a new or replaced image file in its folder, or
  new embedded art, is not noticed (re-fetch or upload on the admin page);
- an artist: once, for album artists only (never "Various Artists"); an artist found "none" is not asked again when
  new albums arrive;
- never again on its own after "none" or an error; "Re-fetch" on the admin page asks again (one item, or all items in
  the state shown, e.g. after fixing a broken provider). An error keeps the image the item had; "none" removes it;
- one request at a time, 2 s apart for web sources (local without a pause); each built-in at most once per kind;
- without a configured provider an item is "skipped" and asked once one is configured (checked at start).

An upload on the admin page wins over the provider's image until it is removed.
