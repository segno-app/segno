// Package catalog reads the library for the API: objects (contract §4.5), lists, letters, the change feed, batch reads
// and user data (ratings, stars).
package catalog

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// ErrNotFound: unknown id, or a tombstone (clients never see tombstones).
var ErrNotFound = errors.New("not found")

// Catalog reads the library.
type Catalog struct {
	St  *store.Store
	Now func() time.Time
	// CoverSizes are the rendition sizes offered (GET /server covers.sizes); empty without ImageMagick.
	CoverSizes []int
	// OnPlaylistChange is called after a playlist write (its picture may change, contract §7.9.15); nil = none.
	OnPlaylistChange func(id string)
	// ResumeFeed loads the user's album resume points by album id for the feed's resume items (BP-CONN-28), read with
	// tx; set by the server (playback). nil leaves resume items out of the feed.
	ResumeFeed func(ctx context.Context, tx *sql.Tx, user string, albumIDs []string) (map[string]any, error)

	search searchIndex
}

// cover builds a Cover object.
func (c *Catalog) cover(id string, w, h int64) *Cover {
	sizes := c.CoverSizes
	if sizes == nil {
		sizes = []int{}
	}
	cv := &Cover{ID: id, ETag: CoverETag(id), Sizes: sizes}
	cv.Original.Width, cv.Original.Height = int(w), int(h)
	return cv
}

// CoverObject builds a Cover object with the offered sizes (the live view's now block).
func (c *Catalog) CoverObject(id string, w, h int64) *Cover { return c.cover(id, w, h) }

// PlayAlbum is one of an artist's own albums for the artist menu (contract §7.9.15). DateKey is the
// discography date (yyyymmdd-like; 0 = undated).
type PlayAlbum struct {
	ID        string
	Rating    int
	PlayCount int
	DateKey   int64
	Year      int
}

const discographyDate = "coalesce(json_extract(a.doc, '$.originalReleaseDate.year') * 10000 + " +
	"coalesce(json_extract(a.doc, '$.originalReleaseDate.month'), 0) * 100 + coalesce(json_extract(a.doc, '$.originalReleaseDate.day'), 0), " +
	"CAST(nullif(a.release_sort, '') AS INTEGER), a.year * 10000, 0)"

// ArtistPlayAlbums is the artist's name and own albums (album artist) in the include=albums order, oldest first.
func (c *Catalog) ArtistPlayAlbums(ctx context.Context, user, artist string) (string, []PlayAlbum, error) {
	var name string
	if err := c.St.R.QueryRowContext(ctx, "SELECT name FROM artists WHERE id = ? AND removed_at IS NULL", artist).Scan(&name); err != nil {
		return "", nil, ErrNotFound
	}
	rows, err := c.St.R.QueryContext(ctx, "SELECT a.id, coalesce(ua.rating, 0), coalesce(ua.play_count, 0), "+discographyDate+", coalesce(a.year, 0) FROM albums a "+
		UDJoin("albums", "ua", "a", user)+"WHERE a.removed_at IS NULL AND a.id IN (SELECT aa.album_id FROM album_artists aa WHERE aa.artist_id = ? AND aa.role = 1) "+
		"ORDER BY "+discographyOrder, artist)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var out []PlayAlbum
	for rows.Next() {
		var p PlayAlbum
		if err := rows.Scan(&p.ID, &p.Rating, &p.PlayCount, &p.DateKey, &p.Year); err != nil {
			return "", nil, err
		}
		out = append(out, p)
	}
	return name, out, rows.Err()
}

// AlbumSongIDs is an album's live songs in disc, track (nulls last), sort title, id order.
func (c *Catalog) AlbumSongIDs(ctx context.Context, album string) ([]string, error) {
	return c.ids(ctx, "SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL ORDER BY disc, track IS NULL, track, sort_key, id", album)
}

// Ref is {id, name}.
type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Cover is the contract's Cover object. Sizes are the renditions offered (empty without ImageMagick).
type Cover struct {
	ID       string `json:"id"`
	ETag     string `json:"etag"`
	Sizes    []int  `json:"sizes"`
	Original struct {
		Width  int `json:"width"`
		Height int `json:"height"`
	} `json:"original"`
	// Generated: a picture Segno made for a playlist (Shelf/Fan, transparent; BP-CONN-08);
	// absent for uploads and album covers, also when a one-album playlist uses its album's cover.
	Generated bool `json:"generated,omitempty"`
}

// CoverETag is the ETag of a cover's original bytes (contract §6.5).
func CoverETag(id string) string { return `"` + id + `-original"` }

// Userdata is the userdata record of the feed (contract §4.5).
type Userdata struct {
	Rating       int     `json:"rating"`
	StarredAt    *string `json:"starredAt"`
	PlayCount    int     `json:"playCount"`
	LastPlayedAt *string `json:"lastPlayedAt"`
}

// Album is the contract's Album object.
type Album struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	SortName  string `json:"sortName"`
	SortKey   string `json:"sortKey"` // sort=name order, compared bytewise (§4.5, SortKeyOf)
	Letter    string `json:"letter"`  // letter index section (§5.4)
	LibraryID string `json:"libraryId"`
	// ReleaseKey: sort=highlights order, compared bytewise ascending, then id (BP-LIST-02, ReleaseKeyOf).
	ReleaseKey string `json:"releaseKey"`
	library.AlbumDoc
	Artists        []Ref              `json:"artists"`
	Credit         []CreditPart       `json:"credit"` // the album artists as text with links
	Year           *int               `json:"year"`
	SongCount      int                `json:"songCount"`
	DurationMs     int64              `json:"durationMs"`
	Discs          []library.DiscInfo `json:"discs"`
	Cover          *Cover             `json:"cover"`
	Accent         json.RawMessage    `json:"accent"`       // Accent JSON (§6.7) of the cover, null until computed
	WindowColors   json.RawMessage    `json:"windowColors"` // WindowColors JSON (§6.9), as Accent
	WaveformsReady int                `json:"waveformsReady"`
	SizeBytes      int64              `json:"sizeBytes"`
	AudioFormat    *string            `json:"audioFormat"` // "FLAC 16/44.1", "MP3 320", "…, mixed" (BP-OBJ-01); null without songs
	CreatedAt      string             `json:"createdAt"`
	UpdatedAt      string             `json:"updatedAt"`
	UserRating     int                `json:"userRating"`
	StarredAt      *string            `json:"starredAt"`
	PlayCount      int                `json:"playCount"`
	LastPlayedAt   *string            `json:"lastPlayedAt"`
	LastListenedAt *string            `json:"lastListenedAt"` // the last album listen (BP-CONN-22), null before one
	LastStartedAt  *string            `json:"lastStartedAt"`  // the album's last start as an album (BP-CONN-28), null before one
	AppearsOn      *bool              `json:"appearsOn,omitempty"`
	ud             AlbumUserdata      // for the feed
	coverID        sql.NullString
	startedAt      int64 // lastStartedAt and lastListenedAt in ms (0 = null), for Finished
	listenedAt     int64
}

// Started reports whether the album was ever started as an album (lastStartedAt set, BP-CONN-28).
func (a *Album) Started() bool { return a.startedAt > 0 }

// Finished reports whether the album's last album play is at or after its last start (BP-CONN-28: progress finished
// when it has no open point). An album never started is not finished (BP-CONN-31: plays outside a whole-album queue
// start nothing).
func (a *Album) Finished() bool { return a.startedAt > 0 && a.listenedAt >= a.startedAt }

// Song is the contract's Song object.
type Song struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	AlbumID   string `json:"albumId"`
	AlbumName string `json:"albumName"`
	library.SongDoc
	Artists      []Ref        `json:"artists"`
	AlbumArtists []Ref        `json:"albumArtists"`
	Credit       []CreditPart `json:"credit"` // artistName as text with links to the song\'s artists
	Track        *int         `json:"track"`
	Disc         *int         `json:"disc"`
	DurationMs   int64        `json:"durationMs"`
	Year         *int         `json:"year"`
	Cover        *Cover       `json:"cover"`
	Waveform     *WaveformRef `json:"waveform"`
	CreatedAt    string       `json:"createdAt"`
	UpdatedAt    string       `json:"updatedAt"`
	UserRating   int          `json:"userRating"`
	StarredAt    *string      `json:"starredAt"`
	PlayCount    int          `json:"playCount"`
	LastPlayedAt *string      `json:"lastPlayedAt"`
	ud           Userdata
	// Path and LibraryID are for the media handlers, never sent (BP-SEC-01).
	Path      string `json:"-"`
	LibraryID string `json:"-"`
	MTime     int64  `json:"-"`
}

// Artist is the contract's Artist object.
type Artist struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	SortName     string          `json:"sortName"`
	SortKey      string          `json:"sortKey"` // sort=name order, compared bytewise (§4.5, SortKeyOf)
	Letter       string          `json:"letter"`  // letter index section (§5.4)
	Genres       []string        `json:"genres"`
	AlbumCount   int             `json:"albumCount"`
	ReleaseCount int             `json:"releaseCount"` // own albums (album artist), the artist menu's releases (Segno Connect)
	SongCount    int             `json:"songCount"`
	Accent       json.RawMessage `json:"accent"`
	WindowColors json.RawMessage `json:"windowColors"`
	Cover        *Cover          `json:"cover"`
	UserRating   int             `json:"userRating"`
	StarredAt    *string         `json:"starredAt"`
	PlayCount    int             `json:"playCount"`
	LastPlayedAt *string         `json:"lastPlayedAt"`
	// MeanRating and RatedCount: the mean of its own albums' ratings above 0 and how many those are (BP-RATE-01).
	MeanRating *float64 `json:"meanRating"`
	RatedCount int      `json:"ratedCount"`
	// LastStartedAt: the newest start of its own albums, compilations skipped (BP-CONN-28; GET /artists?sort=recent).
	LastStartedAt *string `json:"lastStartedAt"`
	UpdatedAt     string  `json:"updatedAt"`
	ud            ArtistUserdata
}

// AlbumUserdata is an album's user data in the feed: Userdata and its listens (BP-CONN-22, additive).
type AlbumUserdata struct {
	Userdata
	LastListenedAt *string `json:"lastListenedAt"`
	LastStartedAt  *string `json:"lastStartedAt"` // BP-CONN-28
}

// ArtistUserdata is an artist's userdata in the feed: its own user data and the mean rating of its own albums, which
// moves with their ratings (BP-RATE-01).
type ArtistUserdata struct {
	Userdata
	MeanRating    *float64 `json:"meanRating"`
	RatedCount    int      `json:"ratedCount"`
	LastStartedAt *string  `json:"lastStartedAt"` // BP-CONN-28
}

// ownRatedAlbums is the FROM/WHERE of user's rated albums of an artist (correlated on ar.id): its own live albums (album
// artist, not "appears on") with a rating above 0, the web artist page's rule (BP-RATE-01).
func ownRatedAlbums(user string) string {
	return "FROM user_albums ual JOIN albums al ON al.id = ual.album_id WHERE ual.user_id = " + userLit(user) +
		" AND ual.rating > 0 AND al.removed_at IS NULL AND al.id IN " +
		"(SELECT aa.album_id FROM album_artists aa WHERE aa.artist_id = ar.id AND aa.role = 1)"
}

// OwnRatingSQL selects the sum and the count of user's ratings of an artist's rated albums, for MeanRating.
func OwnRatingSQL(user string) string {
	return "(SELECT coalesce(sum(ual.rating), 0) " + ownRatedAlbums(user) + "), (SELECT count(*) " + ownRatedAlbums(user) + ")"
}

// MeanRating is sum/n rounded half up to one decimal (13/4 = 3.25 -> 3.3), or nil when nothing is rated
// (BP-RATE-01). The API, the artists page and the artist page all use it.
func MeanRating(sum, n int) *float64 {
	if n <= 0 {
		return nil
	}
	v := float64((20*sum+n)/(2*n)) / 10 // tenths, rounded half up in integers
	return &v
}

// SortKeyOf is Album/Artist.sortKey (§4.5): the letter (§5.4) followed by the stored root collation key of the sort
// name (library.SortKey) in lower-case hex. GET /albums|/artists?sort=name orders by letter, collation key, id; hex
// keeps the byte order of the key (a prefix stays a prefix), so comparing sortKey bytewise, then id, is that order.
func SortKeyOf(letter string, key []byte) string {
	return letter + hex.EncodeToString(key)
}

// ReleaseKeyOf is Album.releaseKey (§4.5, BP-LIST-02): the order of GET /albums?sort=highlights (newest release first)
// as one string, so a client that has the albums from the feed can sort them the same way without the server's rule.
// Compared bytewise ascending, then by id, it is that order: "0" for a dated album or "1" for an undated one (last),
// the day key (releaseDay; 0 undated) and createdAt (ms; ties: added last first), each inverted and in 16 lower-case
// hex digits, then the sort name's collation key in lower-case hex (ties by sortName, as the list). The inversion
// MaxInt64 − v (in uint64) reverses the order of every int64, so no value overflows its width. It does not
// depend on the rating: the client filters userRating >= 4 itself.
func ReleaseKeyOf(day sql.NullInt64, createdMs int64, key []byte) string {
	inv := func(v int64) uint64 { return uint64(math.MaxInt64) - uint64(v) }
	dated, d := 1, int64(0)
	if day.Valid {
		dated, d = 0, day.Int64
	}
	return fmt.Sprintf("%d%016x%016x", dated, inv(d), inv(createdMs)) + hex.EncodeToString(key)
}

// WaveformRef is Song.waveform (§4.5): present once the waveform is computed.
type WaveformRef struct {
	ETag string `json:"etag"`
}

// WaveformETag is hash(contentHash, algorithm version) (§6.6).
func WaveformETag(contentHash string) string {
	return `"wf` + strconv.Itoa(library.WaveformVersion) + "-" + contentHash[:min(16, len(contentHash))] + `"`
}

// FormatTime is the contract's timestamp format (§2.10).
func FormatTime(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func optTime(v sql.NullInt64) *string {
	if !v.Valid {
		return nil
	}
	s := FormatTime(v.Int64)
	return &s
}

func optInt(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

// q is a query runner: the read pool or a read transaction (the feed reads one page in one transaction).
type q interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func idsJSON(ids []string) string {
	b, _ := json.Marshal(ids)
	return string(b)
}

// albumSelect is the album columns with user's user data (REQ-LIB-01).
func albumSelect(user string) string {
	return "SELECT a.id, a.name, a.sort_name, a.letter, a.sort_key, a.library_id, a.doc, a.year, a.song_count, a.duration_ms, a.discs, " +
		"a.size_bytes, a.created_at, a.updated_at, coalesce(ua.rating, 0), ua.starred_at, coalesce(ua.play_count, 0), ua.last_played_at, " +
		"ua.last_listened_at, ua.last_started_at, c.id, c.width, c.height, a.rg, c.accent, c.window_colors, " +
		"(SELECT count(*) FROM songs w WHERE w.album_id = a.id AND w.removed_at IS NULL AND w.wf IS NOT NULL " +
		"AND w.wf_for = w.content_hash || '/" + strconv.Itoa(library.WaveformVersion) + "'), " +
		releaseDay + " " +
		"FROM albums a LEFT JOIN covers c ON c.id = " + library.AlbumCover + UDJoin("albums", "ua", "a", user)
}

// albums loads live albums by id, keeping the order of ids; missing ids are skipped.
func (c *Catalog) albums(ctx context.Context, db q, user string, ids []string) ([]*Album, error) {
	return c.albumsWith(ctx, db, user, ids, true)
}

// albumsWith is albums; formats = false leaves audioFormat out (the feed's userdata records, which never send it:
// it reads every song of the albums).
func (c *Catalog) albumsWith(ctx context.Context, db q, user string, ids []string, formats bool) ([]*Album, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, albumSelect(user)+"WHERE a.removed_at IS NULL AND a.id IN (SELECT value FROM json_each(?))",
		idsJSON(ids))
	if err != nil {
		return nil, err
	}
	byID := map[string]*Album{}
	for rows.Next() {
		a := &Album{}
		var doc, discs string
		var year, starred, played, listened, started sql.NullInt64
		var created, updated int64
		var cw, ch sql.NullInt64
		var rg, accent, window sql.NullString
		var key []byte
		var day sql.NullInt64
		if err := rows.Scan(&a.ID, &a.Name, &a.SortName, &a.Letter, &key, &a.LibraryID, &doc, &year, &a.SongCount, &a.DurationMs, &discs,
			&a.SizeBytes, &created, &updated, &a.UserRating, &starred, &a.PlayCount, &played, &listened, &started, &a.coverID, &cw, &ch, &rg,
			&accent, &window, &a.WaveformsReady, &day); err != nil {
			rows.Close()
			return nil, err
		}
		a.SortKey = SortKeyOf(a.Letter, key)
		a.ReleaseKey = ReleaseKeyOf(day, created, key)
		json.Unmarshal([]byte(doc), &a.AlbumDoc)
		a.Genres, a.Tags = nonNil(a.Genres), nonNil(a.Tags)
		if rg.Valid {
			// Computed gain wins over tags (REQ-RG-02).
			json.Unmarshal([]byte(rg.String), &a.AlbumDoc.ReplayGain)
		}
		json.Unmarshal([]byte(discs), &a.Discs)
		a.Year = optInt(year)
		a.CreatedAt, a.UpdatedAt = FormatTime(created), FormatTime(updated)
		a.StarredAt, a.LastPlayedAt, a.LastListenedAt = optTime(starred), optTime(played), optTime(listened)
		a.LastStartedAt, a.startedAt, a.listenedAt = optTime(started), started.Int64, listened.Int64
		if a.coverID.Valid {
			a.Cover = c.cover(a.coverID.String, cw.Int64, ch.Int64)
		}
		if accent.Valid {
			a.Accent = json.RawMessage(accent.String)
		}
		if window.Valid {
			a.WindowColors = json.RawMessage(window.String)
		}
		a.Artists = []Ref{}
		a.ud = AlbumUserdata{Userdata{a.UserRating, a.StarredAt, a.PlayCount, a.LastPlayedAt}, a.LastListenedAt, a.LastStartedAt}
		byID[a.ID] = a
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if formats {
		labels, err := audioFormats(ctx, db, ids)
		if err != nil {
			return nil, err
		}
		for id, f := range labels {
			if a := byID[id]; a != nil && f != "" {
				a.AudioFormat = &f
			}
		}
	}
	rows, err = db.QueryContext(ctx, "SELECT album_id, artist_id, name FROM album_artists WHERE role = 1 AND "+
		"album_id IN (SELECT value FROM json_each(?)) ORDER BY album_id, pos", idsJSON(ids))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var aid string
		var r Ref
		if err := rows.Scan(&aid, &r.ID, &r.Name); err != nil {
			rows.Close()
			return nil, err
		}
		if a := byID[aid]; a != nil {
			a.Artists = append(a.Artists, r)
		}
	}
	rows.Close()
	out := make([]*Album, 0, len(ids))
	for _, id := range ids {
		if a := byID[id]; a != nil {
			a.Credit = albumCredit(a.Artists)
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

// songSelect is the song columns with user's user data (REQ-LIB-01).
func songSelect(user string) string {
	return "SELECT s.id, s.title, s.album_id, a.name, s.doc, s.track, s.disc, s.duration_ms, s.year, s.created_at, " +
		"s.updated_at, coalesce(us.rating, 0), us.starred_at, coalesce(us.play_count, 0), us.last_played_at, s.path, s.library_id, s.mtime, " +
		"c.id, c.width, c.height, s.rg, s.rg_for, s.wf IS NOT NULL AND s.wf_for = s.content_hash || '/" +
		strconv.Itoa(library.WaveformVersion) + "' FROM songs s JOIN albums a ON a.id = s.album_id LEFT JOIN covers c ON c.id = " +
		library.AlbumCover + UDJoin("songs", "us", "s", user)
}

func (c *Catalog) songs(ctx context.Context, db q, user string, ids []string) ([]*Song, error) {
	return c.songsWhere(ctx, db, user, "s.removed_at IS NULL", ids)
}

// songsWhere loads the songs ids that match cond (the client queries: live songs only).
func (c *Catalog) songsWhere(ctx context.Context, db q, user, cond string, ids []string) ([]*Song, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, songSelect(user)+"WHERE "+cond+" AND s.id IN (SELECT value FROM json_each(?))",
		idsJSON(ids))
	if err != nil {
		return nil, err
	}
	byID := map[string]*Song{}
	for rows.Next() {
		s := &Song{}
		var doc string
		var track, year, starred, played sql.NullInt64
		var disc int
		var created, updated int64
		var cid sql.NullString
		var cw, ch sql.NullInt64
		var rg, rgFor sql.NullString
		var hasWF bool
		if err := rows.Scan(&s.ID, &s.Title, &s.AlbumID, &s.AlbumName, &doc, &track, &disc, &s.DurationMs, &year, &created,
			&updated, &s.UserRating, &starred, &s.PlayCount, &played, &s.Path, &s.LibraryID, &s.MTime, &cid, &cw, &ch,
			&rg, &rgFor, &hasWF); err != nil {
			rows.Close()
			return nil, err
		}
		json.Unmarshal([]byte(doc), &s.SongDoc)
		s.Genres, s.Tags = nonNil(s.Genres), nonNil(s.Tags)
		if rg.Valid && strings.HasPrefix(rgFor.String, s.File.ContentHash+"/") {
			// Computed for these exact bytes: wins over tags (REQ-RG-02).
			json.Unmarshal([]byte(rg.String), &s.SongDoc.ReplayGain)
		}
		if hasWF {
			s.Waveform = &WaveformRef{WaveformETag(s.File.ContentHash)}
		}
		s.Track, s.Year, s.Disc = optInt(track), optInt(year), &disc
		s.CreatedAt, s.UpdatedAt = FormatTime(created), FormatTime(updated)
		s.StarredAt, s.LastPlayedAt = optTime(starred), optTime(played)
		if cid.Valid {
			s.Cover = c.cover(cid.String, cw.Int64, ch.Int64)
		}
		s.Artists, s.AlbumArtists = []Ref{}, []Ref{}
		s.ud = Userdata{s.UserRating, s.StarredAt, s.PlayCount, s.LastPlayedAt}
		byID[s.ID] = s
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = db.QueryContext(ctx, "SELECT song_id, artist_id, name, role FROM song_artists WHERE "+
		"song_id IN (SELECT value FROM json_each(?)) ORDER BY song_id, role, pos", idsJSON(ids))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var sid string
		var r Ref
		var role int
		if err := rows.Scan(&sid, &r.ID, &r.Name, &role); err != nil {
			rows.Close()
			return nil, err
		}
		if s := byID[sid]; s != nil {
			if role == 0 {
				s.Artists = append(s.Artists, r)
			} else {
				s.AlbumArtists = append(s.AlbumArtists, r)
			}
		}
	}
	rows.Close()
	out := make([]*Song, 0, len(ids))
	for _, id := range ids {
		if s := byID[id]; s != nil {
			s.Credit = songCredit(s.ArtistName, s.Artists)
			out = append(out, s)
		}
	}
	return out, rows.Err()
}

func (c *Catalog) artists(ctx context.Context, db q, user string, ids []string) ([]*Artist, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, "SELECT ar.id, ar.name, ar.sort_name, ar.letter, ar.sort_key, ar.genres, ar.album_count, ar.song_count, "+
		"coalesce(ur.rating, 0), ur.starred_at, coalesce(ur.play_count, 0), ur.last_played_at, ur.last_started_at, ar.updated_at, "+
		"c.id, c.width, c.height, c.accent, c.window_colors, "+
		"(SELECT count(*) FROM albums al WHERE al.removed_at IS NULL AND al.id IN (SELECT aa.album_id FROM album_artists aa "+
		"WHERE aa.artist_id = ar.id AND aa.role = 1)), "+OwnRatingSQL(user)+" FROM artists ar "+
		"LEFT JOIN covers c ON c.id = "+library.ArtistCover+UDJoin("artists", "ur", "ar", user)+
		"WHERE ar.removed_at IS NULL AND ar.id IN (SELECT value FROM json_each(?))", idsJSON(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[string]*Artist{}
	for rows.Next() {
		a := &Artist{}
		var genres string
		var starred, played, started sql.NullInt64
		var updated int64
		var cid, accent, window sql.NullString
		var cw, ch sql.NullInt64
		var key []byte
		var ratedSum int
		if err := rows.Scan(&a.ID, &a.Name, &a.SortName, &a.Letter, &key, &genres, &a.AlbumCount, &a.SongCount, &a.UserRating, &starred,
			&a.PlayCount, &played, &started, &updated, &cid, &cw, &ch, &accent, &window, &a.ReleaseCount, &ratedSum, &a.RatedCount); err != nil {
			return nil, err
		}
		a.MeanRating = MeanRating(ratedSum, a.RatedCount)
		a.SortKey = SortKeyOf(a.Letter, key)
		if cid.Valid { // REQ-ART-04: local artist.*, a provider image or an admin upload; never an album cover
			a.Cover = c.cover(cid.String, cw.Int64, ch.Int64)
		}
		if accent.Valid {
			a.Accent = json.RawMessage(accent.String)
		}
		if window.Valid {
			a.WindowColors = json.RawMessage(window.String)
		}
		json.Unmarshal([]byte(genres), &a.Genres)
		if a.Genres == nil {
			a.Genres = []string{}
		}
		a.StarredAt, a.LastPlayedAt, a.UpdatedAt = optTime(starred), optTime(played), FormatTime(updated)
		a.LastStartedAt = optTime(started)
		a.ud = ArtistUserdata{Userdata{a.UserRating, a.StarredAt, a.PlayCount, a.LastPlayedAt}, a.MeanRating, a.RatedCount,
			a.LastStartedAt}
		byID[a.ID] = a
	}
	out := make([]*Artist, 0, len(ids))
	for _, id := range ids {
		if a := byID[id]; a != nil {
			out = append(out, a)
		}
	}
	return out, rows.Err()
}

// Objects loads live objects of one type ("album", "song", "artist", "playlist") by id, in the order of ids. Playlists
// are those user can see, without songIds (lists, search, batch: contract §4.5, songIds only in the feed and with
// include=songs; a long playlist's ids would be most of a list response).
func (c *Catalog) Objects(ctx context.Context, typ, user string, ids []string) ([]any, error) {
	return c.objects(ctx, c.St.R, typ, user, ids, false)
}

// objects is Objects; songIDs adds the playlists' songIds (the feed).
// albumUserdata is the objects type of albums read only for their userdata record (the feed): no audioFormat.
const albumUserdata = "album userdata"

func (c *Catalog) objects(ctx context.Context, db q, typ, user string, ids []string, songIDs bool) ([]any, error) {
	var out []any
	switch typ {
	case "playlist":
		list, err := c.playlists(ctx, db, user, ids, songIDs)
		for _, v := range list {
			out = append(out, v)
		}
		return out, err
	case "album", albumUserdata:
		list, err := c.albumsWith(ctx, db, user, ids, typ == "album")
		for _, v := range list {
			out = append(out, v)
		}
		return out, err
	case "song":
		list, err := c.songs(ctx, db, user, ids)
		for _, v := range list {
			out = append(out, v)
		}
		return out, err
	case "artist":
		list, err := c.artists(ctx, db, user, ids)
		for _, v := range list {
			out = append(out, v)
		}
		return out, err
	}
	return nil, nil
}

// ObjectID returns the id of a loaded object.
func ObjectID(v any) string {
	switch o := v.(type) {
	case *Album:
		return o.ID
	case *Song:
		return o.ID
	case *Artist:
		return o.ID
	case *Playlist:
		return o.ID
	}
	return ""
}

// Album returns one album and, with songs, its songs in disc, track, title order.
func (c *Catalog) Album(ctx context.Context, user, id string, withSongs bool) (*Album, []*Song, error) {
	list, err := c.albums(ctx, c.St.R, user, []string{id})
	if err != nil {
		return nil, nil, err
	}
	if len(list) == 0 {
		return nil, nil, ErrNotFound
	}
	if !withSongs {
		return list[0], nil, nil
	}
	ids, err := c.ids(ctx, "SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL "+
		"ORDER BY disc, track IS NULL, track, sort_key, id", id)
	if err != nil {
		return nil, nil, err
	}
	songs, err := c.songs(ctx, c.St.R, user, ids)
	return list[0], songs, err
}

// AlbumTracks is the admin page's tracklist: the album's songs whose files are present, hidden ones included, in disc,
// track, title order, and the ids of the hidden ones (hidden tracks, REQ-LIB-02). Never for a client.
func (c *Catalog) AlbumTracks(ctx context.Context, user, id string) ([]*Song, map[string]bool, error) {
	ids, err := c.ids(ctx, "SELECT id FROM songs WHERE album_id = ? AND "+library.FilePresent+
		" ORDER BY disc, track IS NULL, track, sort_key, id", id)
	if err != nil {
		return nil, nil, err
	}
	hidden := map[string]bool{}
	h, err := c.ids(ctx, "SELECT id FROM songs WHERE album_id = ? AND hidden_at IS NOT NULL", id)
	for _, x := range h {
		hidden[x] = true
	}
	if err != nil {
		return nil, nil, err
	}
	songs, err := c.songsWhere(ctx, c.St.R, user, "(s.removed_at IS NULL OR s.hidden_at IS NOT NULL)", ids)
	return songs, hidden, err
}

// Song returns one song.
func (c *Catalog) Song(ctx context.Context, user, id string) (*Song, error) {
	list, err := c.songs(ctx, c.St.R, user, []string{id})
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return list[0], nil
}

// Artist returns one artist and, with albums, its albums: albums where it is an album artist first, then those it
// only appears on, each by original release date, release date, year, then sortName (contract §5.2).
func (c *Catalog) Artist(ctx context.Context, user, id string, withAlbums bool) (*Artist, []*Album, error) {
	list, err := c.artists(ctx, c.St.R, user, []string{id})
	if err != nil {
		return nil, nil, err
	}
	if len(list) == 0 {
		return nil, nil, ErrNotFound
	}
	if !withAlbums {
		return list[0], nil, nil
	}
	own, err := c.ids(ctx, artistOwnAlbumsSQL, id)
	if err != nil {
		return nil, nil, err
	}
	other, err := c.ids(ctx, artistOtherAlbumsSQL, id)
	if err != nil {
		return nil, nil, err
	}
	albums, err := c.albums(ctx, c.St.R, user, append(own, other...))
	for i, a := range albums {
		v := i >= len(own)
		a.AppearsOn = &v
	}
	return list[0], albums, err
}

// artistOwnAlbumsSQL and artistOtherAlbumsSQL (the artist page's own releases and "appears on") start from the artist's
// link rows (album_artists_artist, song_artists_artist). A correlated EXISTS per album made them O(albums x the
// artist's song links): 180-700 ms for 2,200 albums.
const artistOwnAlbumsSQL = "SELECT a.id FROM albums a WHERE a.removed_at IS NULL AND a.id IN (SELECT aa.album_id FROM album_artists aa " +
	"WHERE aa.artist_id = ?1 AND aa.role = 1) ORDER BY " + discographyOrder

const artistOtherAlbumsSQL = "SELECT a.id FROM albums a WHERE a.removed_at IS NULL AND a.id IN (" +
	"SELECT aa.album_id FROM album_artists aa WHERE aa.artist_id = ?1 AND aa.role = 2 " +
	"UNION SELECT s.album_id FROM song_artists sa JOIN songs s ON s.id = sa.song_id " +
	"WHERE sa.artist_id = ?1 AND sa.role = 0 AND s.removed_at IS NULL) " +
	"AND a.id NOT IN (SELECT aa.album_id FROM album_artists aa WHERE aa.artist_id = ?1 AND aa.role = 1) ORDER BY " + discographyOrder

// discographyOrder: original release date, else release date, else year; then sortName.
const discographyOrder = "coalesce(json_extract(a.doc, '$.originalReleaseDate.year') * 10000 + " +
	"coalesce(json_extract(a.doc, '$.originalReleaseDate.month'), 0) * 100 + coalesce(json_extract(a.doc, '$.originalReleaseDate.day'), 0), " +
	"CAST(nullif(a.release_sort, '') AS INTEGER), a.year * 10000, 0), a.sort_key, a.id"

func (c *Catalog) ids(ctx context.Context, query string, args ...any) ([]string, error) {
	return queryIDs(ctx, c.St.R, query, args...)
}

func queryIDs(ctx context.Context, db q, query string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// Select keeps only the named top-level members of an encoded object (fields=, contract §2.9); id is always kept,
// unknown names are ignored.
func Select(v any, fields []string) (any, error) {
	if len(fields) == 0 {
		return v, nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	keep := map[string]json.RawMessage{"id": m["id"]}
	for _, f := range fields {
		if raw, ok := m[strings.TrimSpace(f)]; ok {
			keep[strings.TrimSpace(f)] = raw
		}
	}
	return keep, nil
}

// nonNil serves a missing list as [] (an album document written before the field existed).
func nonNil(l []string) []string {
	if l == nil {
		return []string{}
	}
	return l
}
