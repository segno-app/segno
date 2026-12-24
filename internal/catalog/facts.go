package catalog

import (
	"context"
	"database/sql"
)

// Facts the web pages show beside the contract objects (the pages read the database only
// through the catalog, so one place knows the tables and the pages and the API cannot drift apart).

// Totals are the library's counts: live albums and their tracks, playing time, size, rated albums and plays;
// artists with albums of their own and guests (artists without).
type Totals struct {
	Albums, Tracks, Rated, Plays int
	DurationMs, SizeBytes        int64
	Artists, Guests              int
}

// Totals counts the library.
func (c *Catalog) Totals(ctx context.Context, user string) (Totals, error) {
	var t Totals
	if err := c.St.R.QueryRowContext(ctx, "SELECT count(*), coalesce(sum(a.song_count), 0), coalesce(sum(a.duration_ms), 0), "+
		"coalesce(sum(a.size_bytes), 0), coalesce(sum(ua.rating > 0), 0), coalesce(sum(ua.play_count), 0) FROM albums a"+
		UDJoin("albums", "ua", "a", user)+"WHERE a.removed_at IS NULL").
		Scan(&t.Albums, &t.Tracks, &t.DurationMs, &t.SizeBytes, &t.Rated, &t.Plays); err != nil {
		return t, err
	}
	err := c.St.R.QueryRowContext(ctx, "SELECT coalesce(sum(album_count > 0), 0), coalesce(sum(album_count = 0), 0) FROM artists "+
		"WHERE removed_at IS NULL").Scan(&t.Artists, &t.Guests)
	return t, err
}

// AlbumFolder is an album's folder in the library and its sidecar id ("" when none).
func (c *Catalog) AlbumFolder(ctx context.Context, id string) (dir, extID string) {
	c.St.R.QueryRowContext(ctx, "SELECT dir, ext_id FROM albums WHERE id = ?", id).Scan(&dir, &extID)
	return dir, extID
}

// CopySince is when the album's current copy came in (a replacement or restore; ms), 0 for the first copy.
func (c *Catalog) CopySince(ctx context.Context, albumID string) int64 {
	var at sql.NullInt64
	c.St.R.QueryRowContext(ctx, "SELECT max(at) FROM imports WHERE album_id = ? AND kind IN ('replaced', 'restored')", albumID).Scan(&at)
	return at.Int64
}

// CoverSource says where an album's or artist's served image comes from: "your choice" (an upload), "from <provider>",
// or "from a provider" when the provider is not recorded.
func (c *Catalog) CoverSource(ctx context.Context, kind, id string) string {
	table := "albums"
	if kind == "artist" {
		table = "artists"
	}
	src := "from a provider"
	c.St.R.QueryRowContext(ctx, "SELECT CASE WHEN upload_cover_id IS NOT NULL THEN 'your choice' "+
		"WHEN art_source != '' THEN 'from ' || art_source ELSE 'from a provider' END FROM "+table+" WHERE id = ?", id).Scan(&src)
	return src
}

// CoverQuality is a stored image's measurement (artwork scoring); Score is invalid until measured.
type CoverQuality struct {
	Width, Height        int
	Score, Eff, Halftone sql.NullFloat64
	JPEGQuality          sql.NullInt64
}

// CoverQuality reads a stored image's size and score; ok = false for an unknown cover.
func (c *Catalog) CoverQuality(ctx context.Context, coverID string) (q CoverQuality, ok bool) {
	err := c.St.R.QueryRowContext(ctx, "SELECT width, height, score, eff, jpeg_q, halftone FROM covers WHERE id = ?", coverID).
		Scan(&q.Width, &q.Height, &q.Score, &q.Eff, &q.JPEGQuality, &q.Halftone)
	return q, err == nil
}

// CoverFile is a stored image's file extension and media type.
func (c *Catalog) CoverFile(ctx context.Context, coverID string) (ext, mime string, err error) {
	err = c.St.R.QueryRowContext(ctx, "SELECT ext, mime FROM covers WHERE id = ?", coverID).Scan(&ext, &mime)
	return ext, mime, err
}

// ArtistAliases are the other spellings an artist's albums use for it, sorted.
func (c *Catalog) ArtistAliases(ctx context.Context, id, name string) []string {
	return c.strings(ctx, "SELECT DISTINCT aa.name FROM album_artists aa JOIN albums a ON a.id = aa.album_id "+
		"WHERE aa.artist_id = ? AND a.removed_at IS NULL AND aa.name != ? ORDER BY aa.name", id, name)
}

// Label is a short name for an album ("Name · Artist") or an artist, "" when unknown.
func (c *Catalog) Label(ctx context.Context, kind, id string) string {
	var name string
	if kind == "artist" {
		c.St.R.QueryRowContext(ctx, "SELECT name FROM artists WHERE id = ?", id).Scan(&name)
	} else {
		c.St.R.QueryRowContext(ctx, "SELECT name || ' · ' || json_extract(doc, '$.artistName') FROM albums WHERE id = ?", id).Scan(&name)
	}
	return name
}

// MusicBrainzIDs are an album's MusicBrainz ids as read from its files: per song, the album's, and its album
// artists' joined with "; " (for the tags of a download).
type MusicBrainzIDs struct {
	Tracks              map[string]string // song id -> MB track id
	Album, AlbumArtists string
}

// MusicBrainzIDs reads them.
func (c *Catalog) MusicBrainzIDs(ctx context.Context, albumID string) MusicBrainzIDs {
	ids := MusicBrainzIDs{Tracks: map[string]string{}}
	if rows, err := c.St.R.QueryContext(ctx, "SELECT id, mb_track_id FROM songs WHERE album_id = ? AND mb_track_id != ''", albumID); err == nil {
		for rows.Next() {
			var id, mb string
			rows.Scan(&id, &mb)
			ids.Tracks[id] = mb
		}
		rows.Close()
	}
	c.St.R.QueryRowContext(ctx, "SELECT mbid FROM albums WHERE id = ?", albumID).Scan(&ids.Album)
	c.St.R.QueryRowContext(ctx, "SELECT coalesce(group_concat(ar.mbid, '; '), '') FROM (SELECT ar.mbid FROM album_artists aa "+
		"JOIN artists ar ON ar.id = aa.artist_id WHERE aa.album_id = ? AND aa.role = 1 AND ar.mbid != '' ORDER BY aa.pos) ar", albumID).Scan(&ids.AlbumArtists)
	return ids
}

// strings runs a one-column query; nil on an error.
func (c *Catalog) strings(ctx context.Context, q string, args ...any) []string {
	rows, err := c.St.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if rows.Scan(&v) == nil {
			out = append(out, v)
		}
	}
	return out
}
