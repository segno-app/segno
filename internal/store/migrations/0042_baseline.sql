-- Baseline: the schema a fresh database starts with; it ends at user_version 42. A database already at 42 runs
-- nothing; one between 1 and 41 is refused. Never edit this file: a schema change is a new numbered file after it.
-- internal/store/testdata/schema.golden holds the current schema.
-- Change feed (ADR-05): every content row carries changed_seq, every userdata change ud_seq, both from the one counter
-- meta.seq. removed_at IS NOT NULL marks a tombstone (requirements §1.2). Times are Unix milliseconds.

-- Key/value facts about the installation: server_id (contract §3.6), feed_epoch, seq, boot, settings, etc.
CREATE TABLE meta (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
) STRICT;

INSERT INTO meta(key, value) VALUES ('seq', '0'), ('generation', '0'), ('pruned_through_seq', '0');
INSERT INTO meta(key, value) VALUES ('feed_epoch', lower(hex(randomblob(8))));

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    name          TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    is_admin      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL
) STRICT;

CREATE TABLE devices (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id),
    name         TEXT NOT NULL,
    platform     TEXT NOT NULL DEFAULT '',
    app          TEXT NOT NULL DEFAULT '',
    app_version  TEXT NOT NULL DEFAULT '',
    token_hash   BLOB UNIQUE,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    -- Device info: name = what the device reports; label = the admin's note from token creation, the
    -- fallback name until the device reports one. other_install_id: a different installId seen with this token.
    label            TEXT NOT NULL DEFAULT '',
    name_reported    INTEGER NOT NULL DEFAULT 0,
    install_id       TEXT NOT NULL DEFAULT '',
    model            TEXT NOT NULL DEFAULT '',
    other_install_id TEXT NOT NULL DEFAULT '',
    other_install_at INTEGER,
    kind_reported    TEXT NOT NULL DEFAULT '', -- the latest kind the device sent (Segno-Device kind=…)
    -- can_play = the reported player key (Segno-Device player=1), app_name = the app's display name (contract §7.9.17).
    can_play         INTEGER NOT NULL DEFAULT 0,
    app_name         TEXT NOT NULL DEFAULT '',
    signed_out_at    INTEGER -- when the token was revoked; a signed-out device is deleted 30 days later (BP-AUTH-10)
) STRICT;

CREATE TABLE libraries (
    id                  TEXT PRIMARY KEY,
    last_scan_at        INTEGER,
    halted              TEXT -- problems ([{path, reason}]) the last scan found; NULL = consistent
) STRICT;

CREATE TABLE artists (
    id             TEXT PRIMARY KEY,
    name           TEXT NOT NULL,
    sort_name      TEXT NOT NULL,
    sort_key       BLOB NOT NULL,
    letter         TEXT NOT NULL,
    key            TEXT NOT NULL,          -- artist key (BP-ID-03)
    mbid           TEXT NOT NULL DEFAULT '',
    ext_id         TEXT NOT NULL DEFAULT '', -- the artist's id from the sidecar (REQ-TAG-06)
    album_count    INTEGER NOT NULL DEFAULT 0,
    song_count     INTEGER NOT NULL DEFAULT 0,
    genres         TEXT NOT NULL DEFAULT '[]',
    sig            TEXT NOT NULL DEFAULT '', -- hash of the content values, so an unchanged rescan writes nothing
    updated_at     INTEGER NOT NULL,
    removed_at     INTEGER,
    changed_seq    INTEGER NOT NULL,
    -- Artist image from the artist provider: upload_cover_id = the admin's upload (wins); art_cover_id =
    -- the provider's image; art_state NULL = not asked yet, 'found', 'none', 'error' (final until a re-fetch),
    -- 'skipped' (no provider configured: asked once one is).
    upload_cover_id TEXT,
    art_cover_id   TEXT,
    art_state      TEXT,
    art_source     TEXT NOT NULL DEFAULT '', -- the provider whose image won
    -- The tracker's own name for an artist with several spellings ('' = the spelling rule decides); canonical_for =
    -- the spellings it was asked for, so a new spelling asks again.
    canonical_name TEXT NOT NULL DEFAULT '',
    canonical_for  TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX artists_key ON artists(key);
CREATE INDEX artists_seq ON artists(changed_seq);
CREATE INDEX artists_list ON artists(letter, sort_key, id, album_count) WHERE removed_at IS NULL;

CREATE TABLE albums (
    id              TEXT PRIMARY KEY,
    library_id      TEXT NOT NULL,
    dir             TEXT NOT NULL,          -- unit directory, relative to the root ('.' = the root)
    name            TEXT NOT NULL,
    sort_name       TEXT NOT NULL,
    sort_key        BLOB NOT NULL,
    letter          TEXT NOT NULL,
    artist_sort_key BLOB NOT NULL,
    name_key        TEXT NOT NULL,          -- normalised album name (BP-ID-04)
    artist_key      TEXT NOT NULL,          -- normalised album-artist list
    mbid            TEXT NOT NULL DEFAULT '',
    ext_id          TEXT NOT NULL DEFAULT '', -- album.id from the override file (REQ-TAG-02)
    year            INTEGER,
    release_sort    TEXT NOT NULL DEFAULT '', -- YYYY-MM-DD of releaseDate (else originalReleaseDate, year)
    -- Album cover (artwork is external, the scan reads only music): asked once, when the album is new.
    -- art_cover_id = the provider's image; upload_cover_id = the admin's upload, which wins. art_state NULL = not asked
    -- yet, 'found', 'none', 'error' (final until a re-fetch), 'skipped' (no provider configured: asked once one is).
    art_cover_id    TEXT,
    art_state       TEXT,
    art_source      TEXT NOT NULL DEFAULT '', -- the provider whose image won
    upload_cover_id TEXT,
    song_count      INTEGER NOT NULL DEFAULT 0,
    duration_ms     INTEGER NOT NULL DEFAULT 0,
    size_bytes      INTEGER NOT NULL DEFAULT 0,
    discs           TEXT NOT NULL DEFAULT '[]',
    doc             TEXT NOT NULL,
    rg              TEXT,                   -- computed AlbumGain JSON (REQ-RG-01), NULL until computed or failed
    rg_songs        INTEGER NOT NULL DEFAULT 0, -- songs it was computed over
    sig             TEXT NOT NULL DEFAULT '',
    created_at      INTEGER NOT NULL,
    updated_at      INTEGER NOT NULL,
    removed_at      INTEGER,
    changed_seq     INTEGER NOT NULL
) STRICT;
CREATE INDEX albums_dir ON albums(library_id, dir);
CREATE INDEX albums_ext ON albums(ext_id) WHERE ext_id != '';
CREATE INDEX albums_mbid ON albums(mbid) WHERE mbid != '';
CREATE INDEX albums_key ON albums(artist_key, name_key);
CREATE INDEX albums_seq ON albums(changed_seq);
CREATE INDEX albums_list ON albums(letter, sort_key, id, artist_sort_key, created_at, release_sort, year, library_id)
    WHERE removed_at IS NULL;

CREATE TABLE songs (
    id             TEXT PRIMARY KEY,
    album_id       TEXT NOT NULL,
    library_id     TEXT NOT NULL,
    path           TEXT NOT NULL,           -- relative to the root
    path_noext     TEXT NOT NULL,
    title          TEXT NOT NULL,
    sort_key       BLOB NOT NULL,
    title_key      TEXT NOT NULL,           -- requirements §1.2 title key
    disc           INTEGER NOT NULL,
    track          INTEGER,
    duration_ms    INTEGER NOT NULL,
    mb_track_id    TEXT NOT NULL DEFAULT '',
    content_hash   TEXT NOT NULL,
    size_bytes     INTEGER NOT NULL,
    mtime          INTEGER NOT NULL,        -- Unix nanoseconds of the file, for quick change checks
    year           INTEGER,
    doc            TEXT NOT NULL,
    -- Computed gain (ADR-04): rg = SongGain JSON or NULL; rg_for = '<content_hash>/<rsgain version>' of the last attempt,
    -- so a failed attempt is not retried until the file or the tool changes or a full scan resets it.
    rg             TEXT,
    rg_for         TEXT,
    -- Waveform (contract §6.6): wf = the 808-byte v2 blob or NULL; wf_for = '<content_hash>/<version>' of the last
    -- attempt (wf NULL with wf_for set = undecodable); wf_want = when a client asked for it, ms (0 = never; the latest first, BP-WAV-01).
    wf             BLOB,
    wf_for         TEXT,
    wf_want        INTEGER NOT NULL DEFAULT 0,
    sig            TEXT NOT NULL DEFAULT '',
    created_at     INTEGER NOT NULL,
    updated_at     INTEGER NOT NULL,
    removed_at     INTEGER,
    changed_seq    INTEGER NOT NULL,
    hidden_at      INTEGER                  -- the admin hid the song: removed_at = hidden_at, file kept
) STRICT;
CREATE INDEX songs_album ON songs(album_id);
CREATE INDEX songs_path ON songs(library_id, path);
CREATE INDEX songs_noext ON songs(library_id, path_noext);
CREATE INDEX songs_hash ON songs(content_hash);
CREATE INDEX songs_mb ON songs(mb_track_id) WHERE mb_track_id != '';
CREATE INDEX songs_seq ON songs(changed_seq);
CREATE INDEX songs_list ON songs(sort_key, id, created_at, year, library_id, wf_want) WHERE removed_at IS NULL;
CREATE INDEX songs_id_live_dur ON songs(id, removed_at, duration_ms);

-- User data per user over the shared library (REQ-LIB-01, BP-AUTH-06), one table per kind. A row exists once the user has
-- user data for the item; no row reads as rating 0, not starred, no plays. ud_seq comes from meta.seq.
CREATE TABLE user_songs (
    user_id        TEXT NOT NULL,
    song_id        TEXT NOT NULL,
    rating         INTEGER NOT NULL DEFAULT 0,
    starred_at     INTEGER,
    play_count     INTEGER NOT NULL DEFAULT 0,
    last_played_at INTEGER,
    ud_seq         INTEGER NOT NULL,
    PRIMARY KEY (user_id, song_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX user_songs_seq ON user_songs(ud_seq);
CREATE INDEX user_songs_song ON user_songs(song_id);

CREATE TABLE user_albums (
    user_id          TEXT NOT NULL,
    album_id         TEXT NOT NULL,
    rating           INTEGER NOT NULL DEFAULT 0,
    starred_at       INTEGER,
    play_count       INTEGER NOT NULL DEFAULT 0,
    last_played_at   INTEGER,
    last_listened_at INTEGER,  -- the album's last album play (BP-CONN-31)
    last_started_at  INTEGER,  -- when the album was last started as an album (BP-CONN-28)
    ud_seq           INTEGER NOT NULL,
    PRIMARY KEY (user_id, album_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX user_albums_seq ON user_albums(ud_seq);
CREATE INDEX user_albums_album ON user_albums(album_id);
CREATE INDEX user_albums_started ON user_albums(user_id, last_started_at) WHERE last_started_at IS NOT NULL;

CREATE TABLE user_artists (
    user_id         TEXT NOT NULL,
    artist_id       TEXT NOT NULL,
    rating          INTEGER NOT NULL DEFAULT 0,
    starred_at      INTEGER,
    play_count      INTEGER NOT NULL DEFAULT 0,
    last_played_at  INTEGER,
    last_started_at INTEGER,  -- the newest start of its own albums (BP-CONN-28)
    ud_seq          INTEGER NOT NULL,
    PRIMARY KEY (user_id, artist_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX user_artists_seq ON user_artists(ud_seq);
CREATE INDEX user_artists_artist ON user_artists(artist_id);

CREATE TABLE album_artists (
    album_id  TEXT NOT NULL,
    artist_id TEXT NOT NULL,
    role      INTEGER NOT NULL,
    pos       INTEGER NOT NULL,
    name      TEXT NOT NULL,
    PRIMARY KEY (album_id, role, pos)
) STRICT;
CREATE INDEX album_artists_artist ON album_artists(artist_id);

CREATE TABLE song_artists (
    song_id   TEXT NOT NULL,
    artist_id TEXT NOT NULL,
    role      INTEGER NOT NULL,
    pos       INTEGER NOT NULL,
    name      TEXT NOT NULL,
    PRIMARY KEY (song_id, role, pos)
) STRICT;
CREATE INDEX song_artists_artist ON song_artists(artist_id);

CREATE TABLE units (
    library_id  TEXT NOT NULL,
    dir         TEXT NOT NULL,
    fingerprint TEXT NOT NULL,
    PRIMARY KEY (library_id, dir)
) STRICT;

CREATE TABLE covers (
    id         TEXT PRIMARY KEY,
    ext        TEXT NOT NULL,
    mime       TEXT NOT NULL,
    width      INTEGER NOT NULL,
    height     INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    accent     TEXT,                        -- Accent JSON (contract §6.7), NULL until computed or when it failed
    accent_for TEXT,                         -- '<algorithm version>/<renderer version>' of the last attempt
    -- Artwork quality: media.ArtQuality score and parts, NULL when not measured; score_for = the
    -- scoring version, NULL = not scored yet.
    score      REAL,
    eff        REAL,
    jpeg_q     INTEGER,
    halftone   REAL,
    score_for  TEXT
) STRICT;

CREATE TABLE scans (
    id          INTEGER PRIMARY KEY,
    library_id  TEXT,
    trigger     TEXT NOT NULL,
    full        INTEGER NOT NULL,
    state       TEXT NOT NULL,
    started_at  INTEGER,
    finished_at INTEGER,
    files_seen  INTEGER NOT NULL DEFAULT 0,
    added       INTEGER NOT NULL DEFAULT 0,
    updated     INTEGER NOT NULL DEFAULT 0,
    removed     INTEGER NOT NULL DEFAULT 0,
    revived     INTEGER NOT NULL DEFAULT 0,
    errors      TEXT NOT NULL DEFAULT '[]',
    warnings    TEXT NOT NULL DEFAULT '[]'
) STRICT;

CREATE TABLE imports (
    id       INTEGER PRIMARY KEY,
    at       INTEGER NOT NULL,
    source   TEXT NOT NULL,
    target   TEXT NOT NULL DEFAULT '',
    album_id TEXT NOT NULL DEFAULT '',
    kind     TEXT NOT NULL,
    reason   TEXT NOT NULL DEFAULT '',
    trash    TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX imports_at ON imports(at);

CREATE TABLE playlists (
    id          TEXT PRIMARY KEY,
    owner_id    TEXT NOT NULL,
    name        TEXT NOT NULL,
    comment     TEXT NOT NULL DEFAULT '',
    public      INTEGER NOT NULL DEFAULT 0,
    sort_key    BLOB NOT NULL,
    cover_id    TEXT,                       -- an uploaded cover (uploaded_covers), else NULL (BP-COV-03)
    version     INTEGER NOT NULL,
    updated_by  TEXT,
    created_at  INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    removed_at  INTEGER,
    changed_seq INTEGER NOT NULL,
    -- Pictures made by Segno (Connect contract §7.9.15): gen_cover_id = an uploaded_covers row marked generated, or the one
    -- album's own cover id; gen_key = hash of what it was made from. An upload (cover_id) always wins.
    gen_cover_id TEXT,
    gen_key     TEXT
) STRICT;
CREATE INDEX playlists_seq ON playlists(changed_seq);

CREATE TABLE playlist_songs (
    playlist_id TEXT NOT NULL,
    pos         INTEGER NOT NULL,
    song_id     TEXT NOT NULL,
    PRIMARY KEY (playlist_id, pos)
) STRICT;
CREATE INDEX playlist_songs_song ON playlist_songs(song_id);

CREATE TABLE uploaded_covers (
    id         TEXT PRIMARY KEY,
    mime       TEXT NOT NULL,
    width      INTEGER NOT NULL,
    height     INTEGER NOT NULL,
    data       BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    accent     TEXT,
    accent_for TEXT,
    generated  INTEGER NOT NULL DEFAULT 0
) STRICT;

CREATE TABLE idempotency (
    user_id    TEXT NOT NULL,
    key        TEXT NOT NULL,
    body_hash  TEXT NOT NULL,
    status     INTEGER NOT NULL,
    response   BLOB NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, key)
) STRICT;

CREATE TABLE queues (
    id               TEXT PRIMARY KEY,
    user_id          TEXT NOT NULL,
    name             TEXT NOT NULL,
    items            TEXT NOT NULL,
    current_index    INTEGER NOT NULL,
    position_ms      INTEGER NOT NULL,
    position_at      INTEGER NOT NULL,
    state            TEXT NOT NULL,
    finished         INTEGER NOT NULL DEFAULT 0,
    version          INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL,
    updated_by       TEXT,
    created_at       INTEGER NOT NULL,
    created_by       TEXT,
    lease_id         TEXT,
    lease_device     TEXT,
    lease_granted_at INTEGER,
    lease_expires_at INTEGER,
    station          TEXT, -- the Auto-DJ station refilling this queue, NULL = a plain queue
    played_at        INTEGER, -- last playback by the lease holder (contract §7.1); NULL = never played
    played_by        TEXT,
    shuffle_ranks    TEXT,    -- JSON array parallel to items (the original order) while shuffle is on, NULL = off
    repeat_mode      TEXT NOT NULL DEFAULT 'off', -- off | all | one
    playlist_id      TEXT, -- the playlist the queue was loaded from (BP-Q-04)
    album_id         TEXT -- the album the queue was loaded from (BP-Q-05)
) STRICT;
CREATE INDEX queues_user ON queues(user_id);
CREATE UNIQUE INDEX queues_lease_device ON queues(lease_device) WHERE lease_id IS NOT NULL;
-- One queue per user and station (BP-CONN-34).
CREATE UNIQUE INDEX queues_user_station ON queues(user_id, station) WHERE station IS NOT NULL;

CREATE TABLE resume_points (
    user_id     TEXT NOT NULL,
    kind        TEXT NOT NULL,          -- album (§8)
    target_id   TEXT NOT NULL,
    song_id     TEXT NOT NULL,
    idx         INTEGER NOT NULL,
    position_ms INTEGER NOT NULL,
    updated_at  INTEGER NOT NULL,
    updated_by  TEXT,
    PRIMARY KEY (user_id, kind, target_id)
) STRICT;
CREATE INDEX resume_points_updated ON resume_points(user_id, updated_at);

-- The change-feed position of each album resume point (feed items resume:album:{id}); a row stays when its point is
-- deleted, so the feed sends the delete.
CREATE TABLE resume_log (
    user_id   TEXT NOT NULL,
    target_id TEXT NOT NULL,
    seq       INTEGER NOT NULL,
    PRIMARY KEY (user_id, target_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX resume_log_seq ON resume_log(user_id, seq);

CREATE TABLE plays (
    device_id  TEXT NOT NULL,
    play_id    TEXT NOT NULL,
    user_id    TEXT NOT NULL,
    song_id    TEXT NOT NULL,
    played_at  INTEGER NOT NULL,
    played_ms  INTEGER NOT NULL,
    queue_id   TEXT,
    started_at INTEGER,
    source     TEXT,                -- live | offline; NULL = not recorded
    PRIMARY KEY (device_id, play_id)
) STRICT;
CREATE INDEX plays_dedupe ON plays(user_id, song_id, started_at);
CREATE INDEX plays_song_at ON plays(song_id, played_at);

CREATE TABLE autodj_served (
    user_id    TEXT NOT NULL,
    station    TEXT NOT NULL,
    album_id   TEXT NOT NULL,
    served_at  INTEGER NOT NULL,
    skipped_at INTEGER
) STRICT;
CREATE INDEX autodj_served_user ON autodj_served(user_id, station, served_at);
CREATE INDEX autodj_served_album ON autodj_served(user_id, album_id, served_at);

CREATE TABLE expected_changes (
    library_id TEXT NOT NULL,
    dir        TEXT NOT NULL,
    at         INTEGER NOT NULL,
    PRIMARY KEY (library_id, dir)
) STRICT;

CREATE TABLE autodj_dislikes (
    user_id    TEXT NOT NULL,
    station    TEXT NOT NULL,
    album_id   TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (user_id, station, album_id)
) STRICT;

-- Segno Connect: the live queue, the last player and when it paused: one row per user.
CREATE TABLE live_state (
    user_id     TEXT PRIMARY KEY,
    queue_id    TEXT,             -- the live queue; NULL = none yet (the newest queue is used)
    set_at      INTEGER NOT NULL,
    last_player TEXT,             -- the device that played the live queue last
    paused_at   INTEGER,          -- when the last player paused; NULL = playing or never played
    -- What the last player is doing, display only (BP-CONN-17): 'playing' | 'paused' | 'dropped' (Segno ended its lease
    -- while the queue played); NULL = nothing shown. player_since: when it entered that state.
    player_state TEXT CHECK (player_state IN ('playing', 'paused', 'dropped')),
    player_since INTEGER
) STRICT;

-- Per-user settings set on the web page: key "endOfQueue" = JSON {"mode":"stop"} | {"mode":"station","stationId":"…"}.
CREATE TABLE user_settings (
    user_id TEXT NOT NULL,
    key     TEXT NOT NULL,
    value   TEXT NOT NULL,
    PRIMARY KEY (user_id, key)
) STRICT;
