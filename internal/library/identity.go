package library

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"segno/internal/store"
)

// Identity (REQ-ID-01/02, requirements §1.2). plan decides, with reads only, which stored album and songs the unit's
// album and files take over; apply writes the result in one transaction. Only the scanner changes library content and
// scans are serialised, so the plan is still valid when apply runs.

type oldSong struct {
	id, albumID, lib, path, pathNoExt, titleKey, mbTrackID, hash string
	disc, track                                                  int
	durationMs                                                   int64
	removed                                                      bool
}

type plan struct {
	albumID   string          // "" = a new album
	songIDs   []string        // per song: the id it takes over, "" = new
	unitSongs []string        // live songs stored under the unit directory before this scan
	keep      map[string]bool // unit songs whose file exists but could not be read: left alone
}

// FilePresent selects the songs whose file is in the library: live songs and hidden ones (a hidden song is a tombstone
// for the apps only, 0003_hidden_tracks.sql). The scanner and its identity rules treat both as live.
const FilePresent = "(removed_at IS NULL OR hidden_at IS NOT NULL)"

// oldSong.removed is a real tombstone (file gone); a hidden song counts as live.
const songCols = "id, album_id, library_id, path, path_noext, title_key, mb_track_id, content_hash, disc, coalesce(track, 0), duration_ms, removed_at IS NOT NULL AND hidden_at IS NULL"

func (s *Scanner) loadSongs(ctx context.Context, where string, args ...any) ([]oldSong, error) {
	rows, err := s.St.R.QueryContext(ctx, "SELECT "+songCols+" FROM songs WHERE "+where+" ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []oldSong
	for rows.Next() {
		var o oldSong
		if err := rows.Scan(&o.id, &o.albumID, &o.lib, &o.path, &o.pathNoExt, &o.titleKey, &o.mbTrackID, &o.hash,
			&o.disc, &o.track, &o.durationMs, &o.removed); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s *Scanner) plan(ctx context.Context, root Root, u Unit, a *AlbumModel, songs []SongModel, unreadable map[string]bool,
	rep *Report) (plan, error) {
	p := plan{keep: map[string]bool{}}
	// Load every song under this unit (live, hidden and tombstones) in one query; live/hidden songs form unit.
	unitAll, err := s.loadSongs(ctx, "library_id = ? AND "+sqlUnder("path"), root.ID, u.Dir, u.Dir, u.Dir)
	if err != nil {
		return p, err
	}
	var unit []oldSong
	for _, o := range unitAll {
		if o.removed {
			continue
		}
		unit = append(unit, o)
		p.unitSongs = append(p.unitSongs, o.id)
		if unreadable[o.path] {
			p.keep[o.id] = true
		}
	}
	if len(songs) == 0 {
		return p, nil
	}
	if p.albumID, err = s.matchAlbum(ctx, root, u, a, rep); err != nil {
		return p, err
	}
	var albumSongs []oldSong
	if p.albumID != "" {
		if albumSongs, err = s.loadSongs(ctx, "album_id = ?", p.albumID); err != nil {
			return p, err
		}
	}
	// Every eligible candidate lies in unitAll or albumSongs (files never move between folders in the managed library).
	candidates := append(append([]oldSong(nil), unitAll...), albumSongs...)

	// A candidate song belongs to this album or lies in this unit, and is a tombstone or a song of this unit (being
	// re-read). Files never move between folders in the managed library (no moved-folder
	// matching), so a song is never taken from another album.
	eligible := func(o oldSong) bool {
		inUnit := o.lib == root.ID && underDir(o.path, u.Dir)
		return (o.removed || inUnit) && (inUnit || (p.albumID != "" && o.albumID == p.albumID))
	}
	p.songIDs = make([]string, len(songs))
	claimed := map[string]bool{}
	take := func(i int, cands []oldSong, ok func(oldSong) bool) {
		var free []string
		seen := map[string]bool{}
		for _, c := range cands {
			if !claimed[c.id] && !seen[c.id] && ok(c) && eligible(c) {
				seen[c.id] = true
				free = append(free, c.id)
			}
		}
		if len(free) == 1 {
			p.songIDs[i] = free[0]
			claimed[free[0]] = true
		}
	}
	near := func(i int) func(oldSong) bool {
		return func(o oldSong) bool {
			d := o.durationMs - songs[i].File.DurationMs
			return o.titleKey == songs[i].TitleKey || (d >= -3000 && d <= 3000)
		}
	}
	matchAll := func(cands []oldSong, ok func(int, oldSong) bool) {
		for i := range songs {
			if p.songIDs[i] == "" {
				take(i, cands, func(o oldSong) bool { return ok(i, o) })
			}
		}
	}
	// 0. A file keeps the live song stored at its own path (same title key or duration), so a new copy of the same
	// recording cannot take its MusicBrainz track id away (implementation detail of rules 1 and 2).
	for i := range songs {
		for _, o := range unit {
			if o.path == songs[i].File.Rel && !claimed[o.id] && near(i)(o) {
				p.songIDs[i] = o.id
				claimed[o.id] = true
				break
			}
		}
	}
	// 1. MusicBrainz track id (within the album or unit, eligible).
	matchAll(candidates, func(i int, o oldSong) bool {
		return songs[i].MBTrackID != "" && o.mbTrackID == songs[i].MBTrackID
	})
	// 2. Same path ignoring the extension, and the same title key or a duration within ±3 s.
	matchAll(candidates, func(i int, o oldSong) bool {
		return o.lib == root.ID && o.pathNoExt == songs[i].PathNoExt && near(i)(o)
	})
	// 3. Same content hash (a file renamed within its album).
	matchAll(candidates, func(i int, o oldSong) bool {
		return o.hash == songs[i].File.Hash
	})
	if p.albumID != "" {
		// 4. Same album + disc + track, and the same title key or a duration within ±3 s.
		matchAll(albumSongs, func(i int, o oldSong) bool {
			return songs[i].Track > 0 && o.disc == songs[i].Disc && o.track == songs[i].Track && near(i)(o)
		})
		// 5. The single leftover per disc + track.
		type dt struct{ d, t int }
		newAt := map[dt][]int{}
		for i := range songs {
			if p.songIDs[i] == "" && songs[i].Track > 0 {
				k := dt{songs[i].Disc, songs[i].Track}
				newAt[k] = append(newAt[k], i)
			}
		}
		oldAt := map[dt][]oldSong{}
		for _, o := range albumSongs {
			if !claimed[o.id] && o.track > 0 && eligible(o) {
				k := dt{o.disc, o.track}
				oldAt[k] = append(oldAt[k], o)
			}
		}
		for k, is := range newAt {
			if len(is) == 1 && len(oldAt[k]) == 1 {
				p.songIDs[is[0]] = oldAt[k][0].id
				claimed[oldAt[k][0].id] = true
			}
		}
	}
	// A new song that has a live twin elsewhere is a duplicate copy: new id and a warning.
	for i := range songs {
		if p.songIDs[i] != "" {
			continue
		}
		c, err := s.loadSongs(ctx, "content_hash = ? AND "+FilePresent, songs[i].File.Hash)
		if err != nil {
			return p, err
		}
		for _, o := range c {
			if claimed[o.id] || !eligible(o) {
				rep.warn(songs[i].File.Rel, "duplicate_of: "+o.id)
				break
			}
		}
	}
	return p, nil
}

type oldAlbum struct {
	id, lib, dir string
	year         sql.NullInt64
	removed      bool
}

// matchAlbum applies the album match rules of requirements §1.2 in order; the first rule with exactly one candidate
// wins. "" = a new album.
func (s *Scanner) matchAlbum(ctx context.Context, root Root, u Unit, a *AlbumModel, rep *Report) (string, error) {
	load := func(where string, args ...any) ([]oldAlbum, error) {
		rows, err := s.St.R.QueryContext(ctx, "SELECT id, library_id, dir, year, removed_at IS NOT NULL FROM albums WHERE "+
			where+" ORDER BY removed_at IS NOT NULL, coalesce(removed_at, 0) DESC, id", args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []oldAlbum
		for rows.Next() {
			var o oldAlbum
			if err := rows.Scan(&o.id, &o.lib, &o.dir, &o.year, &o.removed); err != nil {
				return nil, err
			}
			out = append(out, o)
		}
		return out, rows.Err()
	}
	// 1. album.id from the sidecar, also matching live albums (two directories may share one album).
	if a.ExtID != "" {
		c, err := load("ext_id = ?", a.ExtID)
		if err != nil {
			return "", err
		}
		if len(c) == 1 {
			return c[0].id, nil
		}
	}
	// 2. The album stored for this folder, live or a tombstone, whatever its name now: in the managed library a folder
	// is one album (named by its id, inbox.go), and only Segno moves folders, so there is nothing else to match
	// (no MusicBrainz album id or artist + name matching across folders). A live album first,
	// then the newest tombstone.
	c, err := load("library_id = ? AND dir = ?", root.ID, u.Dir)
	if err != nil || len(c) == 0 {
		return "", err
	}
	return c[0].id, nil
}

// changes collects the albums and artists a commit touched, so their counts and tombstones are refreshed once.
// Playlists holding a song that was hidden (tombstoned) or revived get one version step each (BP-PL-01).
type changes struct{ albums, artists, playlists map[string]bool }

func newChanges() *changes {
	return &changes{albums: map[string]bool{}, artists: map[string]bool{}, playlists: map[string]bool{}}
}

// notePlaylists records the playlists that hold a song whose visibility changed.
func (c *changes) notePlaylists(tx *store.Tx, songID string) error {
	ids, err := queryStrings(tx, "SELECT DISTINCT playlist_id FROM playlist_songs WHERE song_id = ?", songID)
	for _, id := range ids {
		c.playlists[id] = true
	}
	return err
}

func (c *changes) noteSong(tx *store.Tx, id string) error {
	var album string
	if err := tx.QueryRow("SELECT album_id FROM songs WHERE id = ?", id).Scan(&album); err != nil {
		return err
	}
	c.albums[album] = true
	ids, err := queryStrings(tx, "SELECT artist_id FROM song_artists WHERE song_id = ?", id)
	for _, a := range ids {
		c.artists[a] = true
	}
	return err
}

func (c *changes) noteAlbum(tx *store.Tx, id string) error {
	c.albums[id] = true
	ids, err := queryStrings(tx, "SELECT artist_id FROM album_artists WHERE album_id = ?", id)
	for _, a := range ids {
		c.artists[a] = true
	}
	return err
}

func (c *changes) refresh(tx *store.Tx, now int64) error {
	for _, id := range sortedKeys(c.albums) {
		if err := refreshAlbum(tx, id, now); err != nil {
			return err
		}
		if err := c.noteAlbum(tx, id); err != nil {
			return err
		}
	}
	for _, id := range sortedKeys(c.artists) {
		if err := refreshArtist(tx, id, now); err != nil {
			return err
		}
	}
	// A server write: version +1 and a feed upsert, updated_by and updated_at unchanged (contract §5.3).
	for _, id := range sortedKeys(c.playlists) {
		res, err := tx.Exec("UPDATE playlists SET version = version + 1, changed_seq = ? WHERE id = ? AND removed_at IS NULL",
			tx.NextSeq(), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			tx.MarkContent()
		}
	}
	return nil
}

// DiscInfo is one entry of the Album discs list (contract §4.5).
type DiscInfo struct {
	Disc       int     `json:"disc"`
	Title      *string `json:"title"`
	SongCount  int     `json:"songCount"`
	DurationMs int64   `json:"durationMs"`
}

// refreshAlbum recomputes an album's counts and discs from its live songs; an album without live songs becomes a
// tombstone (requirements §1.2).
func refreshAlbum(tx *store.Tx, id string, now int64) error {
	var count int
	var dur, size int64
	if err := tx.QueryRow("SELECT count(*), coalesce(sum(duration_ms), 0), coalesce(sum(size_bytes), 0) FROM songs "+
		"WHERE album_id = ? AND removed_at IS NULL", id).Scan(&count, &dur, &size); err != nil {
		return err
	}
	if count == 0 {
		// An album without visible songs is gone; its hidden songs become ordinary tombstones, so they are pruned with
		// it, or come back visible if the album does.
		if _, err := tx.Exec("UPDATE songs SET hidden_at = NULL WHERE album_id = ? AND hidden_at IS NOT NULL", id); err != nil {
			return err
		}
		res, err := tx.Exec("UPDATE albums SET removed_at = ?, changed_seq = ? WHERE id = ? AND removed_at IS NULL",
			now, tx.NextSeq(), id)
		if n, _ := res.RowsAffected(); err == nil && n > 0 {
			tx.MarkContent()
		}
		return err
	}
	rows, err := tx.Query("SELECT disc, count(*), sum(duration_ms), "+
		"(SELECT json_extract(s2.doc, '$.discSubtitle') FROM songs s2 WHERE s2.album_id = s.album_id AND s2.disc = s.disc "+
		"AND s2.removed_at IS NULL AND json_extract(s2.doc, '$.discSubtitle') IS NOT NULL "+
		"GROUP BY 1 ORDER BY count(*) DESC, 1 LIMIT 1) "+
		"FROM songs s WHERE album_id = ? AND removed_at IS NULL GROUP BY disc ORDER BY disc", id)
	if err != nil {
		return err
	}
	discs := []DiscInfo{}
	for rows.Next() {
		var d DiscInfo
		var title sql.NullString
		if err := rows.Scan(&d.Disc, &d.SongCount, &d.DurationMs, &title); err != nil {
			rows.Close()
			return err
		}
		if title.Valid {
			d.Title = &title.String
		}
		discs = append(discs, d)
	}
	rows.Close()
	discJSON, _ := json.Marshal(discs)
	// The album's user data goes out again after this write when it was a tombstone, or when writeAlbum revived it
	// earlier in this scan (its user rows are newer than its last content write; a rating since then is sent again too,
	// which is harmless): the feed gives the album first.
	var gone bool
	var oldSeq int64
	if err := tx.QueryRow("SELECT removed_at IS NOT NULL, changed_seq FROM albums WHERE id = ?", id).Scan(&gone, &oldSeq); err != nil &&
		err != sql.ErrNoRows {
		return err
	}
	if !gone {
		var newer int
		if err := tx.QueryRow("SELECT count(*) FROM user_albums WHERE album_id = ? AND ud_seq > ?", id, oldSeq).Scan(&newer); err != nil {
			return err
		}
		gone = newer > 0
	}
	res, err := tx.Exec("UPDATE albums SET song_count = ?, duration_ms = ?, size_bytes = ?, discs = ?, removed_at = NULL, "+
		"changed_seq = ?, updated_at = ? WHERE id = ? AND (song_count != ? OR duration_ms != ? OR size_bytes != ? OR "+
		"discs != ? OR removed_at IS NOT NULL)",
		count, dur, size, string(discJSON), tx.NextSeq(), now, id, count, dur, size, string(discJSON))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		tx.MarkContent()
		if err := reviveUserdata(tx, "albums", id, gone); err != nil {
			return err
		}
	}
	return nil // album plays are not recounted when its songs change (BP-CONN-31 rule 7)
}

// refreshArtist recomputes an artist's name (the spelling most of its albums use), counts and genres; an artist without
// live albums or songs becomes a tombstone (requirements §1.2, BP-ID-03).
func refreshArtist(tx *store.Tx, id string, now int64) error {
	var albums, guest, songs int
	if err := tx.QueryRow("SELECT "+
		"(SELECT count(DISTINCT a.id) FROM album_artists aa JOIN albums a ON a.id = aa.album_id "+
		" WHERE aa.artist_id = ?1 AND aa.role = 1 AND a.removed_at IS NULL), "+
		"(SELECT count(DISTINCT a.id) FROM album_artists aa JOIN albums a ON a.id = aa.album_id "+
		" WHERE aa.artist_id = ?1 AND aa.role = 2 AND a.removed_at IS NULL), "+
		"(SELECT count(DISTINCT s.id) FROM song_artists sa JOIN songs s ON s.id = sa.song_id "+
		" WHERE sa.artist_id = ?1 AND s.removed_at IS NULL)", id).Scan(&albums, &guest, &songs); err != nil {
		return err
	}
	if albums+guest+songs == 0 {
		res, err := tx.Exec("UPDATE artists SET removed_at = ?, changed_seq = ? WHERE id = ? AND removed_at IS NULL",
			now, tx.NextSeq(), id)
		if n, _ := res.RowsAffected(); err == nil && n > 0 {
			tx.MarkContent()
		}
		return err
	}
	var name, canonical string
	if err := tx.QueryRow("SELECT canonical_name FROM artists WHERE id = ?", id).Scan(&canonical); err != nil {
		return err
	}
	// The tracker's name for the artist's id when it has several spellings (canonical.go), else
	// the spelling most of its albums use, the newest album's on a tie (one id, several spellings);
	// for guests and track artists without albums of their own, the same over their guest albums, then their songs.
	err := tx.QueryRow("SELECT name FROM ("+
		"SELECT aa.name, count(DISTINCT a.id) n, max(coalesce(a.year, 0)) y, max(a.created_at) c, aa.role src "+
		" FROM album_artists aa JOIN albums a ON a.id = aa.album_id "+
		" WHERE aa.artist_id = ?1 AND a.removed_at IS NULL GROUP BY aa.role, aa.name "+
		"UNION ALL SELECT sa.name, count(*), 0, 0, 3 FROM song_artists sa JOIN songs s ON s.id = sa.song_id "+
		" WHERE sa.artist_id = ?1 AND s.removed_at IS NULL GROUP BY sa.name) ORDER BY src, n DESC, y DESC, c DESC, name LIMIT 1", id).Scan(&name)
	if err != nil {
		return err
	}
	if canonical != "" {
		name = canonical
	}
	genres, err := queryStrings(tx, "SELECT g.value FROM album_artists aa JOIN albums a ON a.id = aa.album_id, "+
		"json_each(a.doc, '$.genres') g WHERE aa.artist_id = ? AND aa.role = 1 AND a.removed_at IS NULL "+
		"GROUP BY g.value ORDER BY count(*) DESC, g.value LIMIT 10", id)
	if err != nil {
		return err
	}
	if genres == nil {
		genres = []string{}
	}
	gj, _ := json.Marshal(genres)
	sig := sigOf(name, albums, songs, string(gj))
	sortName := SortName(name)
	gone, err := wasRemoved(tx, "artists", id)
	if err != nil {
		return err
	}
	res, err := tx.Exec("UPDATE artists SET name = ?, sort_name = ?, sort_key = ?, letter = ?, album_count = ?, song_count = ?, "+
		"genres = ?, sig = ?, removed_at = NULL, "+
		"updated_at = ?, changed_seq = ? WHERE id = ? AND (sig != ? OR removed_at IS NOT NULL)",
		name, sortName, SortKey(sortName), Letter(sortName), albums, songs, string(gj), sig, now, tx.NextSeq(), id, sig)
	if err != nil {
		return err
	}
	if err := reviveUserdata(tx, "artists", id, gone); err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		tx.MarkContent()
	}
	return nil
}

func sigOf(parts ...any) string {
	b, _ := json.Marshal(parts)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:16])
}

// resolveArtist finds or creates the artist for a credit: by the sidecar id, else MusicBrainz id, else the
// artist key (BP-ID-03). Tombstones are found too, so an artist that comes back keeps its id.
func resolveArtist(tx *store.Tx, c Credit, now int64) (string, error) {
	var id string
	find := func(q string, args ...any) error {
		err := tx.QueryRow(q+" ORDER BY removed_at IS NOT NULL, id LIMIT 1", args...).Scan(&id)
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	key := ArtistKey(c.Name)
	if c.ExtID != "" {
		if err := find("SELECT id FROM artists WHERE ext_id = ?", c.ExtID); err != nil {
			return "", err
		}
	}
	if id == "" && c.MBID != "" {
		if err := find("SELECT id FROM artists WHERE mbid = ?", c.MBID); err != nil {
			return "", err
		}
	}
	if id == "" {
		// The same key with a different MusicBrainz id is another artist.
		if err := find("SELECT id FROM artists WHERE key = ? AND (mbid = '' OR ? = '' OR mbid = ?) AND (ext_id = '' OR ? = '' OR ext_id = ?)",
			key, c.MBID, c.MBID, c.ExtID, c.ExtID); err != nil {
			return "", err
		}
	}
	if id != "" {
		_, err := tx.Exec("UPDATE artists SET mbid = CASE WHEN mbid = '' THEN ? ELSE mbid END, "+
			"ext_id = CASE WHEN ext_id = '' THEN ? ELSE ext_id END WHERE id = ?", c.MBID, c.ExtID, id)
		return id, err
	}
	id = NewID("ar_")
	sortName := SortName(c.Name)
	_, err := tx.Exec("INSERT INTO artists(id, name, sort_name, sort_key, letter, key, mbid, ext_id, updated_at, changed_seq) "+
		"VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", id, c.Name, sortName, SortKey(sortName), Letter(sortName), key, c.MBID, c.ExtID,
		now, tx.NextSeq())
	tx.MarkContent()
	return id, err
}

// apply writes the plan: the album, its artists, its songs and the tombstones of songs no file took over.
func (s *Scanner) apply(ctx context.Context, root Root, u Unit, fp string, a *AlbumModel, songs []SongModel, p plan,
	rep *Report) error {
	return s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		now := s.Now().UnixMilli()
		ch := newChanges()
		for _, id := range p.unitSongs {
			if err := ch.noteSong(tx, id); err != nil {
				return err
			}
		}
		for _, id := range p.songIDs {
			if id != "" {
				if err := ch.noteSong(tx, id); err != nil {
					return err
				}
			}
		}
		// Albums stored for this directory are refreshed too (a reused folder leaves its old album empty).
		olds, err := queryStrings(tx, "SELECT id FROM albums WHERE library_id = ? AND dir = ?", root.ID, u.Dir)
		if err != nil {
			return err
		}
		for _, id := range olds {
			if err := ch.noteAlbum(tx, id); err != nil {
				return err
			}
		}
		claimed := map[string]bool{}
		if len(songs) > 0 {
			// The oldest audio-file mtime of the unit, capped at now (REQ-NEW-01): hardlinks keep the originals' times, so
			// a fresh download is "now" and a bulk import keeps its age.
			createdAt := now
			for _, sm := range songs {
				createdAt = min(createdAt, sm.File.MTime/1e6)
			}
			albumID, err := s.writeAlbum(tx, root, u, a, p.albumID, createdAt, now)
			if err != nil {
				return err
			}
			if err := ch.noteAlbum(tx, albumID); err != nil {
				return err
			}
			albumArtists := make([]string, len(a.Artists))
			for i, c := range a.Artists {
				if albumArtists[i], err = resolveArtist(tx, c, now); err != nil {
					return err
				}
				ch.artists[albumArtists[i]] = true
			}
			for i, sm := range songs {
				claimed[p.songIDs[i]] = true
				if err := s.writeSong(tx, root, albumID, a, albumArtists, sm, p.songIDs[i], createdAt, now, ch, rep); err != nil {
					return err
				}
			}
		}
		for _, id := range p.unitSongs {
			if !claimed[id] && !p.keep[id] {
				if err := tombstoneSong(tx, id, now, ch); err != nil {
					return err
				}
				rep.Removed++
			}
		}
		if _, err := tx.Exec("INSERT INTO units(library_id, dir, fingerprint) VALUES(?, ?, ?) "+
			"ON CONFLICT DO UPDATE SET fingerprint = excluded.fingerprint", root.ID, u.Dir, fp); err != nil {
			return err
		}
		return ch.refresh(tx, now)
	})
}

func (s *Scanner) writeAlbum(tx *store.Tx, root Root, u Unit, a *AlbumModel, id string, createdAt, now int64) (string, error) {
	doc, _ := json.Marshal(a.Doc)
	var year any
	if a.Year > 0 {
		year = a.Year
	}
	artistNames := make([]string, 0, len(a.Artists)+len(a.With))
	for _, c := range append(append([]Credit{}, a.Artists...), a.With...) {
		artistNames = append(artistNames, c.Name+"\x00"+c.MBID+"\x00"+c.ExtID)
	}
	sig := sigOf(root.ID, u.Dir, a.Name, a.SortName, a.ArtistSortName, a.MBID, a.ExtID, a.Year, a.ReleaseSort,
		string(doc), artistNames)
	cols := "library_id = ?, dir = ?, name = ?, sort_name = ?, sort_key = ?, letter = ?, artist_sort_key = ?, name_key = ?, " +
		"artist_key = ?, mbid = ?, ext_id = ?, year = ?, release_sort = ?, doc = ?, sig = ?"
	vals := []any{root.ID, u.Dir, a.Name, a.SortName, SortKey(a.SortName), Letter(a.SortName), SortKey(a.ArtistSortName),
		a.NameKey, a.ArtistKey, a.MBID, a.ExtID, year, a.ReleaseSort, string(doc), sig}
	if id == "" {
		id = NewID("al_")
		// A managed album folder is named after its album id (inbox.go); a new album found there takes that id.
		if albumDirName.MatchString(u.Dir) {
			var taken int
			tx.QueryRow("SELECT count(*) FROM albums WHERE id = ?", u.Dir).Scan(&taken)
			if taken == 0 {
				id = u.Dir
			}
		}
		_, err := tx.Exec("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, "+
			"name_key, artist_key, mbid, ext_id, year, release_sort, doc, sig, created_at, updated_at, changed_seq) "+
			"VALUES(?, "+strings.Repeat("?, ", 15)+"?, ?, ?)", append(append([]any{id}, vals...), createdAt, now, tx.NextSeq())...)
		tx.MarkContent()
		if err != nil {
			return "", err
		}
	} else {
		gone, err := wasRemoved(tx, "albums", id)
		if err != nil {
			return "", err
		}
		res, err := tx.Exec("UPDATE albums SET "+cols+", removed_at = NULL, updated_at = ?, changed_seq = ? "+
			"WHERE id = ? AND (sig != ? OR removed_at IS NOT NULL)",
			append(vals, now, tx.NextSeq(), id, sig)...)
		if err != nil {
			return "", err
		}
		if err := reviveUserdata(tx, "albums", id, gone); err != nil {
			return "", err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			tx.MarkContent()
		}
	}
	if _, err := tx.Exec("DELETE FROM album_artists WHERE album_id = ?", id); err != nil {
		return "", err
	}
	for role, list := range map[int][]Credit{1: a.Artists, 2: a.With} {
		for pos, c := range list {
			aid, err := resolveArtist(tx, c, now)
			if err != nil {
				return "", err
			}
			if _, err := tx.Exec("INSERT OR IGNORE INTO album_artists(album_id, artist_id, role, pos, name) VALUES(?, ?, ?, ?, ?)",
				id, aid, role, pos, c.Name); err != nil {
				return "", err
			}
		}
	}
	return id, nil
}

func (s *Scanner) writeSong(tx *store.Tx, root Root, albumID string, a *AlbumModel, albumArtists []string, sm SongModel,
	id string, createdAt, now int64, ch *changes, rep *Report) error {
	doc, _ := json.Marshal(sm.Doc)
	var track, year any
	if sm.Track > 0 {
		track = sm.Track
	}
	if sm.Year > 0 {
		year = sm.Year
	}
	credits := make([]string, len(sm.Artists))
	for i, c := range sm.Artists {
		credits[i] = c.Name + "\x00" + c.MBID
	}
	sortTitle := sm.Doc.SortTitle
	// The Song object shows its album's name, so it is part of its signature: a renamed album re-sends its songs. (A new
	// cover is the artwork worker's business; it moves the songs itself.)
	sig := sigOf(albumID, root.ID, sm.File.Rel, sm.Title, sm.Disc, track, sm.File.DurationMs, sm.MBTrackID, year, string(doc),
		credits, albumArtists, a.Name)
	vals := []any{albumID, root.ID, sm.File.Rel, sm.PathNoExt, sm.Title, SortKey(sortTitle), sm.TitleKey, sm.Disc, track,
		sm.File.DurationMs, sm.MBTrackID, sm.File.Hash, sm.File.Size, sm.File.MTime, year, string(doc), sig}
	if id == "" {
		id = NewID("so_")
		if _, err := tx.Exec("INSERT INTO songs(album_id, library_id, path, path_noext, title, sort_key, title_key, disc, track, "+
			"duration_ms, mb_track_id, content_hash, size_bytes, mtime, year, doc, sig, id, created_at, updated_at, changed_seq) "+
			"VALUES("+strings.Repeat("?, ", 20)+"?)", append(vals, id, createdAt, now, tx.NextSeq())...); err != nil {
			return err
		}
		tx.MarkContent()
		rep.Added++
	} else {
		var removed bool
		var oldSig string
		if err := tx.QueryRow("SELECT removed_at IS NOT NULL AND hidden_at IS NULL, sig FROM songs WHERE id = ?", id).Scan(&removed, &oldSig); err != nil {
			return fmt.Errorf("song %s: %w", id, err)
		}
		if removed || oldSig != sig {
			if _, err := tx.Exec("UPDATE songs SET album_id = ?, library_id = ?, path = ?, path_noext = ?, title = ?, sort_key = ?, "+
				"title_key = ?, disc = ?, track = ?, duration_ms = ?, mb_track_id = ?, content_hash = ?, size_bytes = ?, mtime = ?, "+
				"year = ?, doc = ?, sig = ?, "+
				// A hidden song stays hidden when its file changes.
				"removed_at = CASE WHEN hidden_at IS NULL THEN NULL ELSE removed_at END, updated_at = ?, changed_seq = ? WHERE id = ?",
				append(vals, now, tx.NextSeq(), id)...); err != nil {
				return err
			}
			if err := reviveUserdata(tx, "songs", id, removed); err != nil {
				return err
			}
			tx.MarkContent()
			if removed {
				if err := ch.notePlaylists(tx, id); err != nil {
					return err
				}
				rep.Revived++
			} else {
				rep.Updated++
			}
		} else if _, err := tx.Exec("UPDATE songs SET size_bytes = ?, mtime = ? WHERE id = ?", sm.File.Size, sm.File.MTime, id); err != nil {
			return err
		}
	}
	// The artists the song linked to before are refreshed too: one left without songs or albums becomes a tombstone.
	before, err := queryStrings(tx, "SELECT artist_id FROM song_artists WHERE song_id = ?", id)
	if err != nil {
		return err
	}
	for _, aid := range before {
		ch.artists[aid] = true
	}
	if _, err := tx.Exec("DELETE FROM song_artists WHERE song_id = ?", id); err != nil {
		return err
	}
	// Track credits become artists only on compilations: elsewhere a song links to its album's artists
	// and keeps its credit ("BABYMETAL & Electric Callboy") as text only, so no fictional artists appear and no client
	// links to one.
	if a.compilation() {
		for pos, c := range sm.Artists {
			aid, err := resolveArtist(tx, c, now)
			if err != nil {
				return err
			}
			ch.artists[aid] = true
			if _, err := tx.Exec("INSERT OR IGNORE INTO song_artists(song_id, artist_id, role, pos, name) VALUES(?, ?, 0, ?, ?)",
				id, aid, pos, c.Name); err != nil {
				return err
			}
		}
	} else {
		for pos, aid := range albumArtists {
			if _, err := tx.Exec("INSERT OR IGNORE INTO song_artists(song_id, artist_id, role, pos, name) VALUES(?, ?, 0, ?, ?)",
				id, aid, pos, a.Artists[pos].Name); err != nil {
				return err
			}
		}
	}
	for pos, aid := range albumArtists {
		if _, err := tx.Exec("INSERT OR IGNORE INTO song_artists(song_id, artist_id, role, pos, name) VALUES(?, ?, 1, ?, ?)",
			id, aid, pos, a.Artists[pos].Name); err != nil {
			return err
		}
	}
	return nil
}

// udTables is each content table's user-data table and item column (REQ-LIB-01).
var udTables = map[string][2]string{"songs": {"user_songs", "song_id"}, "albums": {"user_albums", "album_id"},
	"artists": {"user_artists", "artist_id"}}

// wasRemoved reports whether the item is a tombstone, read before an UPDATE that may revive it.
func wasRemoved(tx *store.Tx, table, id string) (bool, error) {
	var gone bool
	err := tx.QueryRow("SELECT removed_at IS NOT NULL FROM "+table+" WHERE id = ?", id).Scan(&gone)
	if err == sql.ErrNoRows {
		err = nil
	}
	return gone, err
}

// reviveUserdata sends every user's user data of an item that was a tombstone again (the apps dropped it with the
// delete). It runs after the content UPDATE, so ud_seq > changed_seq and the feed gives the item before its user data.
func reviveUserdata(tx *store.Tx, table, id string, wasGone bool) error {
	if !wasGone {
		return nil
	}
	return bumpUserdata(tx, table, id)
}

// bumpUserdata gives every user's row of an item a new ud_seq.
func bumpUserdata(tx *store.Tx, table, id string) error {
	t := udTables[table]
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM "+t[0]+" WHERE "+t[1]+" = ?", id).Scan(&n); err != nil || n == 0 {
		return err
	}
	_, err := tx.Exec("UPDATE "+t[0]+" SET ud_seq = ? WHERE "+t[1]+" = ?", tx.NextSeq(), id)
	return err
}
