# Changelog

What changes in each version, what an upgrade needs, and what an app has to do.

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
