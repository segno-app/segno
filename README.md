<p align="center"><img src="docs/images/segno.svg" width="120" alt="Segno's icon: an S drawn in the bars of a level meter"></p>

<h1 align="center">Segno</h1>

<p align="center">Your music picks up where you left it.</p>

Segno is a music server you run at home, with its own apps for Android, Mac, Linux, Windows and foobar2000 and a player in the
browser. They share one queue, so the album you start on your phone carries on at your desk.

<p align="center">
  <img src="docs/images/mac.webp" height="380" alt="Segno for Mac shows the album that is playing on the phone">
  &nbsp;
  <img src="docs/images/phone.webp" height="380" alt="Segno for Android plays the same song">
</p>

## What it does

**Start on your phone, finish at your desk.** Segno Connect keeps all your devices on the same song, at the same second.
Every app is a remote for the one that plays, and the music moves when you choose another device, never by itself. Earlier
queues stay around and continue where they stopped.

**Made for whole albums.** Segno remembers your place in the albums you haven't finished. The apps play without gaps
between songs, and Segno measures the loudness of every album, so its quiet and loud moments stay as they were made while a
mix of songs stays level.

**A DJ that knows your library.** When you can't decide, DJ mode plays whole albums of yours, led by your ratings and by
what you'd rather not hear.

**One library, everyone's own taste.** Give everyone at home an account. You share the music, and each of you has your own
ratings, history, queues and playlists.

**Your files stay as they are.** Put an album into the inbox folder and Segno files it into the library. It never writes
into a music file. Covers come from the album's folder, or from Deezer and Apple when there are none; these get only
artist names and album titles, and you can turn them off.

![The web player's album page](docs/images/web-player.webp)

## Install

Segno runs on Linux, on x86-64 and on ARM64 such as a Raspberry Pi 3 or newer with a 64-bit system. Use Docker, or the
package for Debian 13. Both come with everything Segno needs.

### Docker

```sh
mkdir segno && cd segno
mkdir -p music/library music/inbox
mkdir -m 700 data

docker run -d --name segno --restart unless-stopped --stop-timeout 30 \
  --user "$(id -u):$(id -g)" -p 7440:7440 \
  -v "$PWD/data:/data" -v "$PWD/music:/music" \
  ghcr.io/segno-app/segno
```

This keeps everything in the folder `segno`: Segno's data in `data`, your library in `music/library` and the inbox in
`music/inbox`. There is a [compose.yaml](packaging/docker/compose.yaml) too.

### Debian 13

Download the package for your computer (`amd64` for x86-64, `arm64` for ARM) from the [latest release](https://github.com/segno-app/segno/releases/latest), then:

```sh
sudo apt install ./segno_*.deb
sudoedit /etc/segno/segno.toml        # where your library and inbox are
sudo systemctl start segno
```

The library and the inbox are two folders on the same disk that Segno can write to.
[The install guide](docs/install.md#debian-13-package) shows how to create them.

### First steps

1. Open `http://<your server>:7440/` and create your account. The first account is the admin, so do this right after the
   start.
2. Copy an album into the inbox, as a folder with its songs. Segno moves that folder into the library about a minute later.
   Keep your originals, or use hard links, which take no extra space ([how](docs/install.md)).
3. Play it in the browser, at `http://<your server>:7440/player/`, or sign in with an app.

Segno speaks plain HTTP. To listen away from home, use a VPN or put a reverse proxy with HTTPS in front of it. [SECURITY.md](SECURITY.md)
says how to do that safely, and how to report a security problem.

[The install guide](docs/install.md) also covers upgrades, backups, more users and scripted installs.

## Apps

| App | Runs on |
|---|---|
| Web player | any current browser, at `/player/` on your server |
| [Segno for Android](https://github.com/segno-app/segno-android) | Android 16 or newer, with Android Auto and offline albums |
| [Segno for Mac](https://github.com/segno-app/segno-desktop) | macOS 26 on Apple silicon |
| [Segno for Linux](https://github.com/segno-app/segno-desktop) | Ubuntu 26.04 with GNOME |
| [Segno for Windows](https://github.com/segno-app/segno-desktop) | Windows 10 22H2 or Windows 11 |
| [Segno for foobar2000](https://github.com/segno-app/foobar2000-segno) | foobar2000 2.x (x64) on Windows 10 1809 or Windows 11 |

The web player has short gaps between songs; the apps have none.

Segno has an API of its own, because Segno Connect does more than the Subsonic protocol allows. Subsonic apps don't work
with it, but you can [write a client of your own](docs/writing-a-client.md).

## Documentation

- [Installing, upgrading and backing up](docs/install.md)
- [Where covers and artist pictures come from](docs/artwork-providers.md)
- [Writing a Segno client](docs/writing-a-client.md)
- [API reference](docs/api/api-v1.md) and the [behaviour behind it](docs/api/behaviour-rules.md)
- [Requirements](docs/requirements.md) and [architecture](docs/architecture.md)

## Build it yourself

Segno is one Go program with a SQLite database. It needs Go 1.27.5 or newer, and ffmpeg, ImageMagick 7 and rsgain to run.

```sh
go build ./cmd/segno     # the server
scripts/ci.sh            # format check, vet and all tests
docker build -f packaging/docker/Dockerfile -t segno .
```

## Why "Segno"?

In a score, the segno marks a place to return to. *Dal segno* means: play on from the sign.

## Licence

[Apache License 2.0](LICENSE). Copyright 2026 The Segno Authors.
