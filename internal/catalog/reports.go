package catalog

import (
	"context"
	"database/sql"
	"strconv"
	"strings"
)

// Reads for the web pages' lists and reports: the pages format, the catalog knows the tables.

// NameCount is one value and how often it occurs.
type NameCount struct {
	Name string
	N    int
}

func (c *Catalog) nameCounts(ctx context.Context, q string, args ...any) []NameCount {
	rows, err := c.St.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []NameCount
	for rows.Next() {
		var x NameCount
		if rows.Scan(&x.Name, &x.N) == nil {
			out = append(out, x)
		}
	}
	return out
}

// ReleaseTypeCounts counts the live albums per release type, most first; untyped albums count as "album" when
// untyped is set, else they are left out.
func (c *Catalog) ReleaseTypeCounts(ctx context.Context, untyped bool) []NameCount {
	if untyped {
		return c.nameCounts(ctx, "SELECT coalesce(t.value, 'album'), count(*) FROM albums a LEFT JOIN json_each(a.doc, '$.releaseTypes') t "+
			"WHERE a.removed_at IS NULL GROUP BY 1 ORDER BY 2 DESC")
	}
	return c.nameCounts(ctx, "SELECT t.value, count(*) FROM albums a, json_each(a.doc, '$.releaseTypes') t "+
		"WHERE a.removed_at IS NULL GROUP BY t.value ORDER BY count(*) DESC")
}

// RatingCounts counts the live albums per user's rating (0 = unrated).
func (c *Catalog) RatingCounts(ctx context.Context, user string) map[int]int {
	out := map[int]int{}
	for _, x := range c.nameCounts(ctx, "SELECT coalesce(ua.rating, 0), count(*) FROM albums a"+UDJoin("albums", "ua", "a", user)+
		"WHERE a.removed_at IS NULL GROUP BY 1") {
		r, _ := strconv.Atoi(x.Name)
		out[r] = x.N
	}
	return out
}

// DecadeCounts counts the live albums per decade of their original year (1990 = the 1990s), oldest first.
func (c *Catalog) DecadeCounts(ctx context.Context) []NameCount {
	return c.nameCounts(ctx, "SELECT coalesce(json_extract(doc, '$.originalReleaseDate.year'), year) / 10 * 10, count(*) FROM albums "+
		"WHERE removed_at IS NULL AND coalesce(json_extract(doc, '$.originalReleaseDate.year'), year) > 0 GROUP BY 1 ORDER BY 1")
}

// MediaCounts counts the live albums per sidecar media ("" = none), most first.
func (c *Catalog) MediaCounts(ctx context.Context) []NameCount {
	return c.nameCounts(ctx, "SELECT coalesce(json_extract(doc, '$.media'), ''), count(*) FROM albums "+
		"WHERE removed_at IS NULL GROUP BY 1 ORDER BY 2 DESC, 1")
}

// FormatCount is how many live tracks have one codec, bit depth and sample rate.
type FormatCount struct {
	Codec                string
	BitDepth, SampleRate int
	N                    int
}

// FormatCounts counts the live tracks per format, most first.
func (c *Catalog) FormatCounts(ctx context.Context) []FormatCount {
	rows, err := c.St.R.QueryContext(ctx, "SELECT upper(coalesce(json_extract(doc, '$.file.codec'), '?')), coalesce(json_extract(doc, '$.file.bitDepth'), 0), "+
		"coalesce(json_extract(doc, '$.file.sampleRate'), 0), count(*) FROM songs WHERE removed_at IS NULL GROUP BY 1, 2, 3 ORDER BY 4 DESC")
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []FormatCount
	for rows.Next() {
		var f FormatCount
		if rows.Scan(&f.Codec, &f.BitDepth, &f.SampleRate, &f.N) == nil {
			out = append(out, f)
		}
	}
	return out
}

// ArtistAlbums is an album artist's album plays and the ratings of its rated albums (Various Artists left out).
type ArtistAlbums struct {
	ID, Name string
	Plays    int
	Ratings  []int
}

// ArtistAlbumStats sums user's plays and collects user's ratings per album artist over the live albums.
func (c *Catalog) ArtistAlbumStats(ctx context.Context, user string) []*ArtistAlbums {
	rows, err := c.St.R.QueryContext(ctx, "SELECT DISTINCT ar.id, ar.name, a.id, coalesce(ua.play_count, 0), coalesce(ua.rating, 0) "+
		"FROM album_artists aa JOIN albums a ON a.id = aa.album_id "+
		"JOIN artists ar ON ar.id = aa.artist_id"+UDJoin("albums", "ua", "a", user)+"WHERE aa.role = 1 AND a.removed_at IS NULL AND ar.key != 'various artists'")
	if err != nil {
		return nil
	}
	defer rows.Close()
	by := map[string]*ArtistAlbums{}
	var out []*ArtistAlbums
	for rows.Next() {
		var id, name, album string // DISTINCT by album: two album-artist rows on one album count it once
		var p, rt int
		if rows.Scan(&id, &name, &album, &p, &rt) != nil {
			continue
		}
		x := by[id]
		if x == nil {
			x = &ArtistAlbums{ID: id, Name: name}
			by[id] = x
			out = append(out, x)
		}
		x.Plays += p
		if rt > 0 {
			x.Ratings = append(x.Ratings, rt)
		}
	}
	return out
}

// MostPlayedAlbumIDs are the n live albums with the most plays of user.
func (c *Catalog) MostPlayedAlbumIDs(ctx context.Context, user string, n int) []string {
	return c.strings(ctx, "SELECT a.id FROM user_albums ua JOIN albums a ON a.id = ua.album_id WHERE ua.user_id = ? AND "+
		"a.removed_at IS NULL AND ua.play_count > 0 ORDER BY ua.play_count DESC, a.sort_key LIMIT ?", user, n)
}

// AlbumQuery filters live albums like the web page's search: tags such as media:cd and words in name or artist.
type AlbumQuery struct {
	Media, Label, Genre, Tag string // LIKE patterns ("" = no filter); Label also matches the catalogue number
	YearFrom, YearTo         string // original year range ("" = no filter)
	Words                    []string
}

// FindAlbumIDs lists the live albums matching q, by artist and release, at most 500.
func (c *Catalog) FindAlbumIDs(ctx context.Context, q AlbumQuery) []string {
	where := "a.removed_at IS NULL"
	var args []any
	if q.Media != "" {
		where += " AND json_extract(a.doc, '$.media') LIKE ?"
		args = append(args, q.Media)
	}
	if q.Label != "" {
		where += " AND (json_extract(a.doc, '$.recordLabel') LIKE ? OR json_extract(a.doc, '$.catalogNumber') LIKE ?)"
		args = append(args, "%"+q.Label+"%", "%"+q.Label+"%")
	}
	if q.Genre != "" {
		where += " AND EXISTS (SELECT 1 FROM json_each(a.doc, '$.genres') g WHERE g.value LIKE ?)"
		args = append(args, "%"+q.Genre+"%")
	}
	if q.Tag != "" {
		where += " AND EXISTS (SELECT 1 FROM json_each(a.doc, '$.genres') g WHERE g.value LIKE ?)"
		args = append(args, "%"+q.Tag+"%")
	}
	if q.YearFrom != "" {
		where += " AND coalesce(json_extract(a.doc, '$.originalReleaseDate.year'), a.year) BETWEEN ? AND ?"
		args = append(args, q.YearFrom, q.YearTo)
	}
	for _, w := range q.Words {
		where += " AND (a.name LIKE ? OR json_extract(a.doc, '$.artistName') LIKE ?)"
		args = append(args, "%"+w+"%", "%"+w+"%")
	}
	return c.strings(ctx, "SELECT a.id FROM albums a WHERE "+where+" ORDER BY a.artist_sort_key, a.release_sort LIMIT 500", args...)
}

// AlbumIDsBy lists live albums of one release type ("" = all), sorted "added" (newest first), "az" or "year".
func (c *Catalog) AlbumIDsBy(ctx context.Context, releaseType, sortBy string, limit int) []string {
	where := "a.removed_at IS NULL"
	var args []any
	if releaseType != "" {
		where += " AND EXISTS (SELECT 1 FROM json_each(a.doc, '$.releaseTypes') t WHERE t.value = ?)"
		args = append(args, releaseType)
	}
	order := map[string]string{"added": "a.created_at DESC, a.id", "az": "a.sort_key, a.id",
		"year": "coalesce(a.year, 0) DESC, a.release_sort DESC, a.sort_key"}[sortBy]
	if order == "" {
		order = "a.created_at DESC, a.id"
	}
	return c.strings(ctx, "SELECT a.id FROM albums a WHERE "+where+" ORDER BY "+order+" LIMIT "+strconv.Itoa(limit), args...)
}

// ArtistRow is an album artist for the artists page: albums (studio albums, and others), plays, mean rating, newest
// album (ms, 0 none) and other spellings ("" none).
type ArtistRow struct {
	ID, Name      string
	Albums, Other int
	Plays         int
	Rating        float64
	Latest        int64
	Aliases       string
}

// ArtistRows lists the artists with albums of their own, by sort name; letter and filter (a name part) narrow it.
func (c *Catalog) ArtistRows(ctx context.Context, user, letter, filter string) ([]*ArtistRow, error) {
	where := "ar.removed_at IS NULL AND ar.album_count > 0"
	var args []any
	if letter != "" {
		where += " AND ar.letter = ?"
		args = append(args, letter)
	}
	if filter != "" {
		where += " AND (ar.name LIKE ? OR EXISTS (SELECT 1 FROM album_artists aa WHERE aa.artist_id = ar.id AND aa.name LIKE ?))"
		like := "%" + strings.ReplaceAll(strings.ReplaceAll(filter, "%", ""), "_", "") + "%"
		args = append(args, like, like)
	}
	own := "FROM album_artists aa JOIN albums a ON a.id = aa.album_id WHERE aa.artist_id = ar.id AND aa.role = 1 AND a.removed_at IS NULL"
	plays := "FROM album_artists aa JOIN albums a ON a.id = aa.album_id" + UDJoin("albums", "ua", "a", user) +
		"WHERE aa.artist_id = ar.id AND aa.role = 1 AND a.removed_at IS NULL"
	const studio = "(coalesce(json_array_length(a.doc, '$.releaseTypes'), 0) = 0 OR EXISTS (SELECT 1 FROM json_each(a.doc, '$.releaseTypes') t WHERE t.value = 'album'))"
	rows, err := c.St.R.QueryContext(ctx, "SELECT ar.id, ar.name, "+
		"(SELECT count(*) "+own+" AND "+studio+"), (SELECT count(*) "+own+" AND NOT "+studio+"), "+
		"(SELECT coalesce(sum(ua.play_count), 0) "+plays+"), "+OwnRatingSQL(user)+", "+
		"(SELECT max(a.created_at) "+own+"), "+
		"(SELECT group_concat(DISTINCT aa.name) FROM album_artists aa JOIN albums a ON a.id = aa.album_id WHERE aa.artist_id = ar.id "+
		" AND a.removed_at IS NULL AND aa.name != ar.name) "+
		"FROM artists ar WHERE "+where+" ORDER BY ar.sort_key", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ArtistRow
	for rows.Next() {
		a := &ArtistRow{}
		var latest sql.NullInt64
		var aliases sql.NullString
		var ratedSum, rated int
		if err := rows.Scan(&a.ID, &a.Name, &a.Albums, &a.Other, &a.Plays, &ratedSum, &rated, &latest, &aliases); err != nil {
			return nil, err
		}
		if m := MeanRating(ratedSum, rated); m != nil { // the API's meanRating (BP-RATE-01); 0 = unrated
			a.Rating = *m
		}
		a.Latest, a.Aliases = latest.Int64, aliases.String
		out = append(out, a)
	}
	return out, rows.Err()
}

// ArtistLetters are the letters of the artists with albums of their own.
func (c *Catalog) ArtistLetters(ctx context.Context) []string {
	return c.strings(ctx, "SELECT DISTINCT letter FROM artists WHERE removed_at IS NULL AND album_count > 0 ORDER BY letter")
}

// ArtworkCoverage counts the live albums and album artists with a served image and in all, and names up to three
// without one (by sort name), for the overview.
func (c *Catalog) ArtworkCoverage(ctx context.Context) (with, total int, missing []string) {
	c.St.R.QueryRowContext(ctx, "SELECT (SELECT count(*) FROM albums WHERE removed_at IS NULL AND coalesce(upload_cover_id, art_cover_id) IS NOT NULL) + "+
		"(SELECT count(*) FROM artists WHERE removed_at IS NULL AND album_count > 0 AND coalesce(upload_cover_id, art_cover_id) IS NOT NULL), "+
		"(SELECT count(*) FROM albums WHERE removed_at IS NULL) + (SELECT count(*) FROM artists WHERE removed_at IS NULL AND album_count > 0)").Scan(&with, &total)
	missing = c.strings(ctx, "SELECT name FROM (SELECT name, sort_key FROM artists WHERE removed_at IS NULL AND album_count > 0 "+
		"AND coalesce(upload_cover_id, art_cover_id) IS NULL UNION ALL SELECT name, sort_key FROM albums WHERE removed_at IS NULL "+
		"AND coalesce(upload_cover_id, art_cover_id) IS NULL) ORDER BY sort_key LIMIT 3")
	return with, total, missing
}

// DeviceRow is a signed-in device for the overview; LastSeen in ms.
type DeviceRow struct {
	Name, App, AppVersion, Platform string
	LastSeen                        int64
}

// RecentDevices lists the user's signed-in devices but skip, the last seen first, at most 12.
func (c *Catalog) RecentDevices(ctx context.Context, user, skip string) []DeviceRow {
	rows, err := c.St.R.QueryContext(ctx, "SELECT name, app, app_version, platform, last_seen_at FROM devices WHERE user_id = ? "+
		"AND token_hash IS NOT NULL AND id != ? ORDER BY last_seen_at DESC LIMIT 12", user, skip)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []DeviceRow
	for rows.Next() {
		var d DeviceRow
		if rows.Scan(&d.Name, &d.App, &d.AppVersion, &d.Platform, &d.LastSeen) == nil {
			out = append(out, d)
		}
	}
	return out
}

// ImportRow is one line of the inbox's import log; At in ms; Album is "name · artist" ("" for a failed import).
type ImportRow struct {
	At                                          int64
	Source, AlbumID, Kind, Reason, Trash, Album string
}

// Imports lists the newest 200 lines of the import log.
func (c *Catalog) Imports(ctx context.Context) ([]ImportRow, error) {
	rows, err := c.St.R.QueryContext(ctx, "SELECT i.at, i.source, i.album_id, i.kind, i.reason, i.trash, "+
		"coalesce(a.name || ' · ' || json_extract(a.doc, '$.artistName'), '') FROM imports i LEFT JOIN albums a ON a.id = i.album_id "+
		"ORDER BY i.id DESC LIMIT 200")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ImportRow
	for rows.Next() {
		var x ImportRow
		if err := rows.Scan(&x.At, &x.Source, &x.AlbumID, &x.Kind, &x.Reason, &x.Trash, &x.Album); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// PlaylistRow is a playlist for the playlists page; Updated in ms; Cover "" = none uploaded.
type PlaylistRow struct {
	ID, Name, Comment, Owner, Cover string
	GenCover                        string // Segno's picture (playlist pictures, contract §7.9.15)
	GenGenerated                    bool   // GenCover is a generated Shelf/Fan, not a one-album playlist's album cover
	Public, Mine                    bool
	Version, Tracks                 int
	Updated, DurationMs             int64
}

// PlaylistRows lists the playlists user can see, the last updated first.
func (c *Catalog) PlaylistRows(ctx context.Context, user string) ([]PlaylistRow, error) {
	rows, err := c.St.R.QueryContext(ctx, "SELECT p.id, p.name, p.comment, coalesce(us.name, ''), p.public, p.owner_id = ?, "+
		"p.version, p.updated_at, coalesce(p.cover_id, ''), coalesce(p.gen_cover_id, ''), coalesce((SELECT g.generated FROM uploaded_covers g WHERE g.id = p.gen_cover_id), 0), "+
		"(SELECT count(*) FROM playlist_songs ps JOIN songs s ON s.id = ps.song_id WHERE ps.playlist_id = p.id AND s.removed_at IS NULL AND s.hidden_at IS NULL), "+
		"(SELECT coalesce(sum(s.duration_ms), 0) FROM playlist_songs ps JOIN songs s ON s.id = ps.song_id WHERE ps.playlist_id = p.id AND s.removed_at IS NULL AND s.hidden_at IS NULL) "+
		"FROM playlists p LEFT JOIN users us ON us.id = p.owner_id WHERE p.removed_at IS NULL AND (p.owner_id = ? OR p.public) "+
		"ORDER BY p.updated_at DESC", user, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlaylistRow
	for rows.Next() {
		var p PlaylistRow
		if err := rows.Scan(&p.ID, &p.Name, &p.Comment, &p.Owner, &p.Public, &p.Mine, &p.Version, &p.Updated, &p.Cover, &p.GenCover, &p.GenGenerated, &p.Tracks,
			&p.DurationMs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
