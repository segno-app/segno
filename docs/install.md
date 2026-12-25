# Installing Segno

Segno runs [with Docker](#docker) or as a [package for Debian 13](#debian-13-package), on x86-64 (`amd64`) and on ARM with
a 64-bit system (`arm64`).

A Raspberry Pi 3 with 1 GB of memory is enough: Segno and its tools take up to about 350 MB while they measure new albums,
which takes about a minute per album, and 50 MB otherwise. It converts to Opus at about ten times playing speed.

## Docker

The image `ghcr.io/segno-app/segno` holds Segno, ffmpeg, ImageMagick 7 and rsgain on Debian 13. Its tags are `latest`,
a version such as `1.2.3`, and `1.2` for the newest `1.2.x`.

### First start

Create a folder for Segno, with one folder for its data and one for the music, and start it there:

```sh
mkdir segno && cd segno
mkdir -p music/library music/inbox
mkdir -m 700 data

docker run -d --name segno --restart unless-stopped --stop-timeout 30 \
  --user "$(id -u):$(id -g)" -p 7440:7440 \
  -v "$PWD/data:/data" -v "$PWD/music:/music" \
  ghcr.io/segno-app/segno
```

Open `http://<host>:7440/` and create the admin. Whoever opens the page first sets the admin, so do the first start on a
trusted network. `docker logs segno` shows what Segno does.

| In the container | On the host | What |
|---|---|---|
| `/data` | `./data` | database, daily backups, artwork, caches |
| `/music/library` | `./music/library` | the library, which Segno alone manages |
| `/music/inbox` | `./music/inbox` | new albums go here |

- **`/music` is one mount.** Segno moves albums from the inbox to the library with a rename, and that fails between two
  mounts, even when both are on the same disk. It cannot be read-only either: Segno never changes a music file, but it
  moves the folders.
- **The user.** Segno runs as the user given with `--user` (1000:1000 without it), here you. That user must be able to
  write the folders and read the music. Create the folders yourself before the first start: Docker makes missing ones as
  root, and Segno then stops with "unable to open database file".
- **SELinux** (Fedora, Red Hat): add `:Z` to both mounts, as in `-v "$PWD/data:/data:Z"`, or the container may not use them.
- **Time zone.** The daily backup is made at 04:00 UTC. Add `-e TZ=Europe/Berlin` for your own time.

### Adding albums

Copy an album folder into the inbox; Segno imports it once nothing in it has changed for a minute, and the folder is gone
from the inbox then. Hard links take no extra space and leave your originals where they are, if they are on the same disk:

```sh
cp -rl "/path/to/originals/Artist/2024 Album" music/inbox/
```

Covers come from the album, else from Deezer and Apple, which receive artist names and album titles for that. How to turn
this off, and how to get album details from a tracker, is in [artwork-providers.md](artwork-providers.md).

When an album's tags are wrong, you can [describe it in a file](#album-details-in-segnojson-optional) instead.

### Docker Compose

[compose.yaml](../packaging/docker/compose.yaml) does the same as the `docker run` command. Create the folders as above
and get the file into the folder that holds them:

```sh
curl -fO https://raw.githubusercontent.com/segno-app/segno/main/packaging/docker/compose.yaml
```

Enter your user and time zone in it, then start Segno with `docker compose up -d`.

### Settings

The defaults suit most installs. To change them, copy the config out of the running container and edit the copy, in which
every key is explained:

```sh
docker cp segno:/etc/segno/segno.toml .
```

Leave `data_dir`, `inbox` and the library's `path` as they are and change the mounts instead. The file `/etc/segno/env`
that the config mentions belongs to the Debian package; with Docker its values are environment variables:

| Variable | What |
|---|---|
| `SEGNO_LOG_LEVEL` | `debug`, `info` (the default), `warn` or `error` |
| `SEGNO_TRACKER_API_KEY` | the key for `[tracker]` in the config |
| `SEGNO_ADMIN_USER` with `SEGNO_ADMIN_PASSWORD_FILE` (a mounted file) or `SEGNO_ADMIN_PASSWORD` | the first admin, for scripted installs; read only while no user exists |

`docker inspect` shows the values of variables, so prefer the file for the password.

- **With Compose,** remove the `#` before the lines you need in `compose.yaml`: the mount of `segno.toml`, and
  variables under `environment`, where you can add the others from the table. Then run `docker compose up -d`.
- **With `docker run`,** remove the container (`docker stop segno && docker rm segno`) and run the command again with
  `-v "$PWD/segno.toml:/etc/segno/segno.toml:ro"` and `-e NAME=value` for each variable.

Copy the config out before you add its mount: Docker makes a folder in place of a missing file, and the container then does
not start. Segno reads the config once at its start, so after a later edit run `docker compose restart` or
`docker restart segno`. A changed variable or mount needs `docker compose up -d`, or a new container.

### Commands

The commands in the rest of this guide work with `docker exec` in place of `sudo -u segno`; those that read a password
need `-i`:

```sh
echo 'new password' | docker exec -i segno segno passwd alex
docker exec segno segno backup /data/now.db
```

### Upgrade

```sh
docker pull ghcr.io/segno-app/segno
docker stop segno && docker rm segno
```

Then run the `docker run` command again; everything Segno knows is in `data`. With Compose, `docker compose pull` and
`docker compose up -d` do it. When the new version changes the database, Segno first copies it to
`data/backups/pre-migrate-<from>-to-<to>-<UTC>.db`. To go back, start the older version's tag. If it refuses the database,
stop it, move `data/segno.db`, `data/segno.db-wal` and `data/segno.db-shm` to another folder, copy the newest of the
`pre-migrate` files to `data/segno.db` and start it again. [Downgrade](#downgrade) says what is lost by that.

Back up `data/backups`, `data/artwork`, your `segno.toml` and the library, as described under [Backups](#backups-restic).

## Debian 13 package

The packages are on the project's releases page. `scripts/build-deb.sh` builds one from the source (plain `dpkg-deb` in
the Debian 13 CI container; local Docker, or a remote host's over ssh) into `dist/segno_<version>_<arch>.deb`. The version
comes from `git describe`
(`v0.11.0` → `0.11.0`, three commits later `0.11.0+3.gabc1234`); `segno version` prints it.

### What it installs

| Path | What |
|---|---|
| `/usr/bin/segno` | the server and its commands (`serve`, `backup`, `passwd`, `useradd`, `userdel`, `token`, `tools`, `check-sidecars`, `autodj-dislike`, `version`) |
| `/etc/segno/segno.toml` | the config, a conffile (your edits survive upgrades), `root:segno 0640`; every key is documented in it |
| `/usr/lib/systemd/system/segno.service` | the service: user `segno`, waits for the data dir, inbox and library mounts (`RequiresMountsFor=`), hardened |
| `/usr/share/doc/segno/` | this file, `providers.md` (artwork providers, tracker; the repo file is [artwork-providers.md](artwork-providers.md)) |

Dependencies: `ffmpeg`, `imagemagick`, `adduser`; recommended (`Recommends:`) `rsgain` (computed gain). The artwork
providers are built in (local, Deezer, iTunes, the tracker).

### First install

```sh
sudo apt install ./segno_<version>_<arch>.deb
```

This creates the system user and group `segno` (home `/opt/segno`), the data dir `/opt/segno` (0750; on an upgrade the
`data_dir` of your config), enables the service
but does **not** start it: the config needs editing first. Segno runs as that user `segno`, not as you or root, so every
folder in the config must be accessible to it.

1. **Library and inbox.** Edit `sudoedit /etc/segno/segno.toml`: `[[library]] path` (default `/srv/segno/music`)
   and `inbox` (default `/srv/segno/inbox`). Both must be on the **same filesystem** (Segno moves albums with a rename),
   and Segno must be able to write both. Create them once (Segno does not create the library, so it never lands on the
   system disk while the music disk is not mounted):

   ```sh
   sudo install -d -o segno -g segno -m 2775 /srv/segno/music /srv/segno/inbox
   sudo adduser "$USER" segno     # so you can put albums into the inbox (log in again)
   ```

   Group `segno` with setgid (`2775`) keeps new folders in the group, so you can add albums to the inbox. What Segno
   itself writes (`UMask=0027`: the database, backups, artwork, its own folders such as the library's `.trash`) is
   readable but not writable by the group. Note that membership in `segno` therefore lets your login read the
   database and the config. Put albums into the inbox as **hardlinks** so your originals and their file dates
   stay (Segno never changes file contents, it only moves the links):

   ```sh
   (umask 002; cp -rl --no-preserve=mode "/path/to/originals/Artist/2024 Album" /srv/segno/inbox/)
   ```

   Not `cp -al`: that copies the originals' folder owner group and mode, and Segno cannot move a folder it cannot
   write. With `-rl --no-preserve=mode` the new folders are `2775`, group `segno`; the files are the originals (same
   inode, same dates, same owner and mode). So the **segno user must be able to read your original files**: either
   they are world-readable (`0644`), or give the service the originals' group in a drop-in
   (`sudo systemctl edit segno`: `[Service]` `SupplementaryGroups=<that group>`). An album Segno cannot read stays in
   the inbox and the inbox page says why ("Not imported: … permission denied").

   Hardlinks need the originals on that filesystem too. The unit's hardening (`ProtectSystem=full`, `ProtectHome=yes`)
   lets Segno write anywhere except `/usr`, `/boot`, `/etc` and the home directories; a library under `/home` needs a
   drop-in (`sudo systemctl edit segno`, `[Service]` `ProtectHome=no`). The unit's comments show how to lock it down to
   the library and inbox with `ProtectSystem=strict` and `ReadWritePaths=`. If the music is on a disk of its own,
   see [Music on its own disk](#music-on-its-own-disk). A `data_dir` other than `/opt/segno` must exist, owner `segno`, 0750.

2. **First admin.** After the first start (step 4), open `http://<host>:7440/` (the install prints the address): while no user
   exists, the page asks for the admin's name and password, creates the admin and signs you in. The form is gone
   once the admin exists. Whoever opens the page first sets the admin, so do the first start on a trusted network.
   Scripted installs can set the admin in `/etc/segno/env` instead (read by the unit; root only):
   `SEGNO_ADMIN_USER=alex` with `SEGNO_ADMIN_PASSWORD=at-least-8-characters`, or `SEGNO_ADMIN_PASSWORD_FILE=` a file
   holding the password (readable by user `segno`, unlike `/etc/segno/env`). They are read only while no user exists;
   remove them after the first start. The file stays
   when it holds `SEGNO_TRACKER_API_KEY` (the built-in tracker artwork source, see
   `/usr/share/doc/segno/providers.md`). A second admin account: `echo 'its password' | sudo -u segno segno useradd
   --admin <name>`. Ten failed sign-ins from one address within 15 minutes block that address for the rest of the 15
   minutes (web page and apps alike; [behind a reverse proxy](#behind-a-reverse-proxy) set `trusted_proxies`; restarting Segno clears
   the count). A forgotten
   password is reset with `echo 'new password' | sudo -u segno segno passwd alex` (this signs out every device).
   More users share the one library, each with their own ratings, plays, queues and playlists. An admin adds them on
   the web page's Users page, or on the shell: `echo 'its password' | sudo -u segno segno useradd sam` creates one, not
   admin unless `--admin` is given; a name already taken is refused. `sudo -u segno segno userdel sam` deletes a user
   with everything that is theirs (the music stays); the last admin cannot be deleted. Every user signs in to the apps
   and the web page; the library management parts of the web page are for admins.
   A device token without the app's login (for an app build that has the server address and token built in):
   `sudo -u segno segno token create "Pixel 8 (built-in)"` prints the token once on stdout (the
   device id on stderr); `--user <name>` picks the user (default: the admin). `sudo -u segno segno token list` shows every
   device with its user, created and last used; `sudo -u segno segno token revoke <device-id>` deletes the device and its
   token (a password change revokes every token). The web page does the
   same under Manage → Devices: create (the token is shown once), every device with its state, Revoke. The app fills in
   its platform and version with its first request (`Segno-Device`). An app build can read the URL and
   token from a git-ignored `segno.properties` in the app repository's root: `segno.url=…` and `segno.token=…`, optionally
   `segno.debug.url` / `segno.debug.token` for debug builds (which fall back to the main keys); the device id comes from
   `GET /api/v1/me`.
   Auto-DJ dislikes can be added in bulk from a file of album ids (one per line, `#` comments; the id is the last part
   of an album page's URL): `sudo -u segno segno autodj-dislike --user alex --station calm ids.txt`. It may run
   while the service runs (it writes only the dislikes; a parked DJ queue drops the albums at its next start), is
   idempotent and prints how many were added, already present and unknown.
   Calm and Energy (REQ-DJ-02) are judged by these dislikes alone: an album with no Calm or Energy dislike is placed by
   its tags; once it has one, only the dislikes decide. To judge an existing library once, run the command for both
   stations, `--station calm` with the albums that must not be calm and `--station energy` with those that must not be
   energetic (an album in both files plays on neither).

3. **Artwork** needs nothing installed: the default config uses the built-in providers. For the tracker see
   `/usr/share/doc/segno/providers.md` (`[tracker]` in the config, its API key in `/etc/segno/env`, the torrent id at the
   end of the inbox folder's name). The same file says what Deezer and Apple receive and how to turn them off.

4. **Start:**

   ```sh
   sudo systemctl start segno
   sudo journalctl -u segno -f
   sudo -u segno segno tools      # ffmpeg, ffprobe, magick, rsgain found?
   ```

   The web page is at `http://<host>:7440/` (the port from `listen`); sign in with the admin account. The Queues page
   (Library → Queues) is the live remote: it controls the device that plays, and sets what happens at the end of a
   queue. Library → Player (`http://<host>:7440/player/`) plays music in the browser.

   `systemctl start` and `restart` report no error when Segno stops again right away; the log does.

### When Segno does not start

```sh
systemctl status segno               # "activating (auto-restart)": it failed and will try again
sudo journalctl -u segno -n 30       # the line with "level":"ERROR" says why
```

Fix the cause, then run `sudo systemctl restart segno`. Without that, Segno tries again by itself, 5 seconds to a minute
after each failure.

"Permission denied" and "unable to open database file" mean that the user `segno` has no access to a folder in the config:

| Folder | What `segno` needs | Set it with |
|---|---|---|
| `data_dir` | owner, 0750 | `sudo chown -R segno:segno /opt/segno && sudo chmod 0750 /opt/segno` |
| `inbox`, `[[library]] path` | write | `sudo install -d -o segno -g segno -m 2775 /srv/segno/music /srv/segno/inbox` |
| the music files | read | see step 1 of [First install](#first-install) |
| every folder above them | pass through (`x`) | `sudo chmod o+x <folder>` |

`sudo -u segno test -w /srv/segno/music && echo ok` tests the access as that user. A folder under `/home` stays closed to
the service even when this works, until `ProtectHome=no` is set (step 1); the log then says "no such file or directory". When
Segno finds the inbox and the library but may not write there, it starts and imports nothing; the inbox page says why.

### Music on its own disk

With the default folders, or with the music on the system disk, there is nothing to do: the service waits for a disk
mounted at `/srv/segno` by itself. When the inbox and library are elsewhere on a disk or network share of their own, tell
the service to wait for it, with your paths:

```sh
sudo mkdir -p /etc/systemd/system/segno.service.d
printf '[Unit]\nRequiresMountsFor=/mnt/music/inbox /mnt/music/library\n' | sudo tee /etc/systemd/system/segno.service.d/music-disk.conf
sudo systemctl daemon-reload
```

It adds to the paths the service already waits for, and it needs the disk in `/etc/fstab`. Segno then starts after the disk
is mounted, and not without it.

Without this setting nothing is lost either. While the library folder is missing, Segno does not start. While it is
empty, Segno starts, reports the failed scan and removes nothing (BP-SCAN-05), but no song plays, and new albums wait in
the inbox. Once the disk is mounted they are imported; restart Segno to scan at once.

### Backups (restic)

Back up these; everything else is rebuilt (the cache):

- `/etc/segno` (the config; `env` only while it exists),
- `/opt/segno/backups` (a `VACUUM INTO` copy of the database every day at `daily_at`, 7 kept, plus the
  `pre-upgrade-*` and `pre-migrate-*` copies, which are never pruned: delete old ones by hand),
- `/opt/segno/artwork` (every cover and artist image, including your uploads),
- the library itself (`/srv/segno/music`), unless your originals are backed up anyway: its files are hardlinks of
  them, only the folder names (Segno's album ids) are Segno's, and a rescan of the restored originals through the
  inbox gives new album ids.

Never back up the live `segno.db` directly (WAL); the copies in `backups/` are consistent. `sudo -u segno segno backup
/opt/segno/backups/now.db` makes one on demand. Restore: stop the service, copy the backup to
`/opt/segno/segno.db` (owner `segno`), delete `segno.db-wal` and `segno.db-shm`, start.

### Upgrade

```sh
sudo apt install ./segno_<version>_<arch>.deb
```

Before unpacking, the package copies the database with the installed version to
`/opt/segno/backups/pre-upgrade-<old version>-<UTC>.db` (skipped while there is no database yet; a failing copy
prints a warning and does not stop the upgrade).
After unpacking, a running server is restarted; a stopped one stays stopped. If the new version has schema
migrations, Segno copies the database to `backups/pre-migrate-<from>-to-<to>-<UTC>.db` before running them. The
server logs one `migrated` line per step (`from`, `to`, the file, that copy) and then `schema` with the
version it runs on (`sudo journalctl -u segno | grep -E '"msg":"(migrated|schema)"'`). Your
`segno.toml` is kept; when the package's skeleton changed too, dpkg asks: keep yours (the new one is then
`/etc/segno/segno.toml.dpkg-dist`).

Segno starts from the baseline schema 42 and refuses an older database untouched ("database schema N is older than
this binary's baseline 42 and cannot be upgraded"; `sudo journalctl -u segno`). With the `sqlite3` package,
`sudo -u segno sqlite3 /opt/segno/segno.db 'PRAGMA user_version'` shows where a database is.

The default paths are `/opt/segno`, `/srv/segno/inbox` and `/srv/segno/music`. A kept `segno.toml` with
other paths keeps working: the package and the server read `data_dir`, `inbox` and `[[library]] path` from it, and the
unit has no `StateDirectory=`. If your inbox and library are on a disk of their own, see
[Music on its own disk](#music-on-its-own-disk). To move to the default paths, stop the service, move the data dir and the music (`mv` within one disk keeps the hardlinks), edit `data_dir`,
`inbox` and `[[library]] path`, start.

### Downgrade

Install the old package; most versions have no schema change and simply run on the same database:

```sh
sudo apt install --allow-downgrades ./segno_<older-version>_<arch>.deb   # also copies the current database to pre-upgrade-<installed-version>-<UTC>.db
sudo journalctl -u segno -n 20
```

Only if the old binary refuses the database ("database schema N, this binary knows M: install a newer segno or
restore a backup"), restore the copy taken just before the newer version migrated it, the **newest**
`pre-migrate-*-to-<N>-*.db` (`ls -t /opt/segno/backups | head`):

```sh
sudo systemctl stop segno
sudo -u segno cp /opt/segno/backups/pre-migrate-<from>-to-<N>-<UTC>.db /opt/segno/segno.db
sudo rm -f /opt/segno/segno.db-wal /opt/segno/segno.db-shm
sudo systemctl start segno
```

Whatever changed after that copy (plays, ratings, imported albums) is lost; albums the inbox moved meanwhile are
still in the library and come back from the start scan (with their folder names as ids). Devices whose token is newer than the copy
sign in again.

### Uninstall

```sh
sudo apt remove segno    # stops the service, keeps the config
sudo apt purge segno     # also removes /etc/segno
```

Neither ever deletes `/opt/segno` (database, backups, artwork) or the library, nor the `segno` user. Remove them
by hand if you really want to: `sudo rm -r /opt/segno`, `sudo deluser --system segno`.

## Album details in segno.json (optional)

Segno takes everything it needs from the tags in your music files. When the tags of an album are wrong or say too little,
you can describe the album in a file `segno.json` in its folder instead of changing the music files. Put it there before
the album goes into the inbox. Every field but `version` may be left out:

```json
{
  "version": 1,
  "album": {
    "name": "Green River",
    "year": 1969,
    "releaseType": 1,
    "credits": { "artists": [{ "name": "Creedence Clearwater Revival" }] },
    "tags": ["rock", "swamp.rock"],
    "edition": { "title": "West German Edition", "year": 1987, "media": "CD" }
  }
}
```

What the file says about the album wins over the tags; song titles and track numbers always come from the tags. The
[template](templates/segno.json) has all fields, and [the requirements](requirements.md) (REQ-TAG-03, -04 and -06) say what
each one does, with the numbers for `releaseType`. `segno check-sidecars <folder>…` checks the files and changes nothing. An
album whose `segno.json` cannot be read (broken JSON, no `version`) stays in the inbox, and the inbox page says why. A field
that Segno does not know or cannot use is skipped and named in the scan's warnings.

## Behind a reverse proxy

Segno speaks plain HTTP. A reverse proxy in front of it adds HTTPS. Read [SECURITY.md](../SECURITY.md) before you make Segno
reachable from the internet; a VPN is safer and needs none of this.

1. Give the proxy a host name of its own for Segno. A path below another site (`example.com/segno`) does not work.
2. The proxy must pass on the `Host` header and WebSocket connections, and it must not buffer the music. Caddy does
   all of that by itself:

   ```
   music.example.com {
       reverse_proxy 127.0.0.1:7440
   }
   ```

   nginx needs it spelled out:

   ```nginx
   server {
       listen 443 ssl;
       server_name music.example.com;
       # ssl_certificate and ssl_certificate_key

       client_max_body_size 12m;
       location / {
           proxy_pass http://127.0.0.1:7440;
           proxy_http_version 1.1;
           proxy_set_header Host $http_host;
           proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
           proxy_set_header X-Forwarded-Proto $scheme;
           proxy_set_header Upgrade $http_upgrade;
           proxy_set_header Connection $http_connection;
           proxy_buffering off;
           proxy_read_timeout 1h;
       }
   }
   ```

3. Tell Segno the address the proxy connects from, in `segno.toml`, and restart Segno:

   ```toml
   trusted_proxies = ["127.0.0.1"]
   ```

   It may be a network, such as `"172.16.0.0/12"` for a proxy that reaches Segno through Docker. Without this
   setting all clients share one address: ten wrong passwords from anyone block the sign-in for everyone for 15 minutes, and
   the sign-in cookies are not limited to HTTPS. Name only the proxy, because Segno believes what these addresses say about
   the client.
4. Let only the proxy reach Segno's own port: with the proxy on the same machine, `listen = "127.0.0.1:7440"`, or in Docker
   `-p 127.0.0.1:7440:7440`.
