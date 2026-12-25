# Changelog

What changes in each version, what an upgrade needs, and what an app has to do.

## 0.43.0 (2026-12-25)

Colours for a whole window from each cover, a transfer that cannot leave two devices playing, and a package that starts
again as soon as the cause of a failed start is fixed.

### What changes

- **Window colours.** Segno works out a ground, a text colour and an accent from each cover, for apps that paint a whole
  window in them. They stand beside the accent colour, which stays as it is (REQ-ACC-02, BP-ACC-04).
- **Transfers.** A device that does not confirm in time that it took over the music is told to stop, so that it does not
  play next to the old one (BP-CONN-02).
- **Versions.** `GET /health` names the contract versions the server speaks, so an app can tell before the sign-in whether
  the two fit (BP-OPS-05).
- **Debian package.** After failed starts, `sudo systemctl restart segno` works at once; systemd no longer refuses it for
  minutes. The config and the install guide explain which access the user `segno` needs and how to see why a start failed.
- **Docker.** The install guide shows Docker Compose from the download to the settings.

### Upgrade

- Migration 0043 adds the window colours (schema 42 to 43). Segno copies the database to `backups/` in its data folder
  before it migrates.
- Segno then computes the colours in the background, and every album, artist and playlist with a cover comes once more in
  the change feed.
- To go back, install 0.42.0 and restore that copy, as [the install guide](docs/install.md) describes. 0.42.0 does not open
  a database of schema 43.

### For the apps

Nothing is required, and `apiVersions` stays `[1]`. New to use:

- `windowColors` on every object that carries `accent`, `GET /covers/{coverId}/window-colors`, and `windowColors` in
  `GET /server` with the colours for windows without a cover (contract §3.6, §6.9).
- `apiVersions` in `GET /health`, and what its numbers mean (contract §2.6, §3.6).
- A `stop` with the reason `transfer_cancelled` can now also come after a transfer that was not confirmed in time
  (contract §7.9.7, §12.1).

## 0.42.0 (2026-12-25)

The first public version: a music server for one home, with a shared library, a player in the browser and one live queue on
all devices.

### What changes

- **Library.** Albums go into an inbox folder and Segno files them. It reads FLAC, MP3, AAC, ALAC, Ogg Vorbis, Opus, WAV,
  AIFF, WavPack and more, and never changes a music file (REQ-FS-01, REQ-FMT-01).
- **Segno Connect.** Each user has one live queue that every device shows and controls. Playback moves between devices only
  when someone moves it (REQ-CONN-01 to REQ-CONN-09).
- **Albums first.** Continue Listening, Recently Played and album play counts, loudness measured per album, and a DJ that
  plays whole albums by your ratings and dislikes (BP-CONN-28, BP-CONN-31, REQ-RG-01, REQ-DJ-01).
- **Users.** Everyone has their own ratings, plays, queues and playlists over the shared library (REQ-LIB-01, BP-AUTH-06).
- **Web pages and web player.** Manage the library, control the music and play it in the browser (REQ-UI-01, REQ-UI-02).
- **Covers and artist pictures** come from the album's folder or its files, from Deezer and Apple, or from an upload
  (REQ-ART-01).
- **Streaming and offline.** Original files or Opus, with complete downloads for the apps (contract §6).
- **Packages.** A Docker image and a Debian 13 package, both for x86-64 and ARM64 (ADR-10).

### Upgrade

Nothing to upgrade from: a new install starts with a finished database (schema 42). [The install guide](docs/install.md)
shows the first start.

### For the apps

[`docs/api/api-v1.md`](docs/api/api-v1.md) is the whole contract, and [the client guide](docs/writing-a-client.md) is the way
into it.
