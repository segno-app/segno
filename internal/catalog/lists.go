package catalog

import (
	"context"
	"errors"
	"hash/fnv"
	"math/rand/v2"
	"net/url"
	"strconv"
	"strings"
	"time"

	"segno/internal/store"
)

// ErrBadParam is a list parameter the contract does not allow; the message names it.
type ErrBadParam struct{ Field, Reason string }

func (e *ErrBadParam) Error() string { return e.Field + ": " + e.Reason }

// Page is an offset-list response (contract §2.5).
type Page struct {
	Items      []any  `json:"items"`
	Offset     int    `json:"offset"`
	Limit      int    `json:"limit"`
	Total      int    `json:"total"`
	Generation string `json:"generation"`
}

// PageSize is limits.pageSize (contract §3.6).
const PageSize = 500

// listSpec describes one list type: its table alias, sorts and default orders.
type listSpec struct {
	table string
	sorts map[string]string // sort name -> ORDER BY expression (before the tie-breakers)
}

// listIndex is the covering list index of each table: a list or count whose filters
// are all columns of it names it with INDEXED BY, so its plan never depends on planner statistics.
var listIndex = map[string]string{"albums a": "albums_list", "artists a": "artists_list"}

// coveredByListIndex reports whether every filter of p is a column of the list index (no doc, no other tables).
func coveredByListIndex(typ string, p url.Values) bool {
	for _, k := range []string{"genre", "tag", "artistId", "albumId"} {
		if p.Get(k) != "" {
			return false
		}
	}
	return typ != "artist" || p.Get("libraryId") == ""
}

// listFrom is the FROM clause of a list query: the table, pinned to its list index when the filters allow it.
func listFrom(table, typ string, p url.Values) string {
	if ix, ok := listIndex[table]; ok && coveredByListIndex(typ, p) {
		return table + " INDEXED BY " + ix
	}
	return table
}

// Sort expressions are split on ", " into ORDER BY terms, so a term itself has no ", " (coalesce(x,0)).
var specs = map[string]listSpec{
	"album": {"albums a", map[string]string{
		"name": "a.letter, a.sort_key", "artist": "a.artist_sort_key", "added": "a.created_at", "released": "a.release_sort",
		"played": "u.last_played_at", "playCount": "coalesce(u.play_count,0)", "year": "a.year", "rating": "coalesce(u.rating,0)", "random": "",
		"highlights": ""}}, // highlights: highlightsOrder
	"artist": {"artists a", map[string]string{"name": "a.letter, a.sort_key", "albumCount": "a.album_count",
		"played": "u.last_played_at", "recent": "u.last_started_at", "random": ""}}, // recent: BP-CONN-28
	"playlist": {"playlists a", map[string]string{"name": "a.sort_key", "updated": "a.updated_at"}},
}

var descDefault = map[string]bool{"added": true, "released": true, "played": true, "playCount": true, "rating": true,
	"highlights": true, "recent": true}

// Highlights (BP-LIST-01): the albums rated 4 or 5, newest release first. The whole rule is here.
const highlightsCond = "u.rating >= 4"

// releaseDay is the day key of sort=highlights, as YYYYMMDD (NULL for an undated album): a full release date
// (release_sort: releaseDate, else originalReleaseDate, else year, as YYYYMMDD with 00 for an unknown month or day) is
// its own key; a year-only album counts as the day it was added to the library (createdAt, UTC) clamped into its
// release year, so one added in a later year counts as 31 December (and one added before it as 1 January); a
// year-and-month album is clamped into its month the same way. Album.releaseKey (BP-LIST-02) is built from it.
const releaseDay = "CASE WHEN " + releaseSort + " % 100 > 0 THEN " + releaseSort +
	" WHEN " + releaseSort + " / 100 % 100 > 0 THEN min(max(" + addedDay + ", " + releaseSort + " / 100 * 100 + 1), " + monthEnd + ")" +
	" ELSE min(max(" + addedDay + ", " + releaseSort + " / 10000 * 10000 + 101), " + releaseSort + " / 10000 * 10000 + 1231) END"

const (
	releaseSort = "CAST(nullif(a.release_sort, '') AS INTEGER)"
	addedDay    = "CAST(strftime('%Y%m%d', a.created_at / 1000, 'unixepoch') AS INTEGER)"
	// the month's last day, so a February album clamps to the 28th or 29th (BP-LIST-01)
	monthEnd = "CAST(strftime('%Y%m%d', printf('%04d-%02d-01', " + releaseSort + " / 10000, " + releaseSort + " / 100 % 100), " +
		"'+1 month', '-1 day') AS INTEGER)"
)

// highlightsOrder is the ORDER BY of sort=highlights (before the tie-breakers sortName, id): by release year, and
// inside the year by the day key (releaseDay). Ties: createdAt newest first. Undated albums (no day key, also one
// SQLite cannot compute, such as December 9999) come last, the same test as releaseKey's (BP-LIST-02). desc = newest
// first (the default).
func highlightsOrder(desc bool) string {
	dir := " DESC"
	if !desc {
		dir = " ASC"
	}
	return releaseDay + " IS NULL, " + releaseDay + dir + ", a.created_at" + dir + ", "
}

// where builds the filter clause of a list query (contract §5.2). User data is the caller's row, alias u (UDJoin).
func where(typ string, p url.Values) (string, []any, error) {
	conds := []string{"a.removed_at IS NULL"}
	var args []any
	add := func(c string, a ...any) { conds = append(conds, c); args = append(args, a...) }
	intParam := func(name string) (int, bool, error) {
		v := p.Get(name)
		if v == "" {
			return 0, false, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, false, &ErrBadParam{name, "not a number"}
		}
		return n, true, nil
	}
	timeParam := func(name string) (int64, bool, error) {
		v := p.Get(name)
		if v == "" {
			return 0, false, nil
		}
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return 0, false, &ErrBadParam{name, "not an RFC 3339 timestamp"}
		}
		return t.UnixMilli(), true, nil
	}
	if g := p.Get("genre"); g != "" {
		src := "a.doc, '$.genres'"
		if typ == "artist" {
			src = "a.genres"
		}
		add("EXISTS (SELECT 1 FROM json_each("+src+") WHERE lower(value) = lower(?))", g)
	}
	// tag=: the album's genre tags, the same list as genre=. Artists have no tags.
	if t := p.Get("tag"); t != "" && typ != "artist" {
		add("EXISTS (SELECT 1 FROM json_each(a.doc, '$.tags') WHERE lower(value) = lower(?))", t)
	}
	if typ != "artist" {
		for _, f := range []struct{ name, op string }{{"year", "="}, {"fromYear", ">="}, {"toYear", "<="}} {
			n, ok, err := intParam(f.name)
			if err != nil {
				return "", nil, err
			}
			if ok {
				add("a.year "+f.op+" ?", n)
			}
		}
	}
	if typ == "artist" {
		// Artists with albums of their own by default; role=all adds guests and compilation track artists.
		all, err := roleAll(p)
		if err != nil {
			return "", nil, err
		}
		if !all {
			add("a.album_count > 0")
		}
	}
	if id := p.Get("artistId"); id != "" {
		switch typ {
		case "album":
			add(artistAlbumFilter, id, id)
		case "artist":
			add("a.id = ?", id)
		}
	}
	if id := p.Get("albumId"); id != "" {
		switch typ {
		case "album":
			add("a.id = ?", id)
		case "artist":
			add("(EXISTS (SELECT 1 FROM album_artists x WHERE x.album_id = ? AND x.artist_id = a.id))", id)
		}
	}
	if id := p.Get("libraryId"); id != "" {
		if typ == "artist" {
			add("EXISTS (SELECT 1 FROM album_artists x JOIN albums y ON y.id = x.album_id WHERE x.artist_id = a.id "+
				"AND y.library_id = ? AND y.removed_at IS NULL)", id)
		} else {
			add("a.library_id = ?", id)
		}
	}
	switch p.Get("rated") {
	case "true":
		add("u.rating > 0")
	case "false":
		add("coalesce(u.rating, 0) = 0")
	case "":
	default:
		return "", nil, &ErrBadParam{"rated", "true or false"}
	}
	if n, ok, err := intParam("minRating"); err != nil {
		return "", nil, err
	} else if ok {
		if n < 1 || n > 5 {
			return "", nil, &ErrBadParam{"minRating", "1 to 5"}
		}
		add("u.rating >= ?", n)
	}
	if p.Get("starred") == "true" {
		add("u.starred_at IS NOT NULL")
	}
	if t, ok, err := timeParam("addedSince"); err != nil {
		return "", nil, err
	} else if ok && typ != "artist" {
		add("a.created_at >= ?", t)
	}
	if t, ok, err := timeParam("playedSince"); err != nil {
		return "", nil, err
	} else if ok {
		add("u.last_played_at >= ?", t)
	}
	if l := p.Get("letter"); l != "" {
		if l != "#" && (len(l) != 1 || l[0] < 'A' || l[0] > 'Z') {
			return "", nil, &ErrBadParam{"letter", "A-Z or #"}
		}
		if s := p.Get("sort"); s != "" && s != "name" {
			return "", nil, &ErrBadParam{"letter", "only with sort=name"}
		}
		add("a.letter = ?", l)
	}
	return strings.Join(conds, " AND "), args, nil
}

// roleAll reads the artist role parameter: "albumArtist" (default) or "all".
func roleAll(p url.Values) (bool, error) {
	switch p.Get("role") {
	case "", "albumArtist":
		return false, nil
	case "all":
		return true, nil
	}
	return false, &ErrBadParam{"role", "albumArtist or all"}
}

// Generation returns the current generation as the contract's opaque string.
func (c *Catalog) Generation(ctx context.Context) (string, error) {
	f, err := store.ReadFeedState(c.St.R)
	return "g_" + strconv.FormatInt(f.Generation, 10), err
}

// List answers GET /albums, /artists, /playlists (contract §5.2); playlists are those user can see.
func (c *Catalog) List(ctx context.Context, typ, user string, p url.Values) (*Page, error) {
	spec, ok := specs[typ]
	if !ok {
		return nil, errors.New("unknown list type")
	}
	offset, limit := 0, 100
	if v := p.Get("offset"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return nil, &ErrBadParam{"offset", "a number >= 0"}
		}
		offset = n
	}
	if v := p.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > PageSize {
			return nil, &ErrBadParam{"limit", "1 to 500"}
		}
		limit = n
	}
	sortName := p.Get("sort")
	if sortName == "" {
		sortName = "name"
	}
	expr, ok := spec.sorts[sortName]
	if !ok {
		return nil, &ErrBadParam{"sort", "unknown sort"}
	}
	desc := descDefault[sortName]
	switch p.Get("order") {
	case "asc":
		desc = false
	case "desc":
		desc = true
	case "":
	default:
		return nil, &ErrBadParam{"order", "asc or desc"}
	}
	var cond string
	var args []any
	var err error
	if typ == "playlist" {
		cond, args = "a.removed_at IS NULL AND (a.owner_id = ? OR a.public = 1)", []any{user} // no §5.2 filters
	} else if cond, args, err = where(typ, p); err != nil {
		return nil, err
	}
	if sortName == "played" {
		cond += " AND u.last_played_at IS NOT NULL"
	}
	if sortName == "highlights" {
		cond += " AND " + highlightsCond
	}
	if sortName == "recent" { // artists of started albums (BP-CONN-28); albums' sort=recent is playback's cursor list
		cond += " AND u.last_started_at IS NOT NULL"
	}
	gen, err := c.Generation(ctx)
	if err != nil {
		return nil, err
	}
	page := &Page{Items: []any{}, Offset: offset, Limit: limit, Generation: gen}
	from := listFrom(spec.table, typ, p)
	if typ != "playlist" {
		from += UDJoin(map[string]string{"album": "albums", "artist": "artists"}[typ], "u", "a", user)
	}
	if err := c.St.R.QueryRowContext(ctx, "SELECT count(*) FROM "+from+" WHERE "+cond, args...).Scan(&page.Total); err != nil {
		return nil, err
	}
	var ids []string
	if sortName == "random" {
		all, err := c.ids(ctx, "SELECT a.id FROM "+from+" WHERE "+cond+" ORDER BY a.id", args...)
		if err != nil {
			return nil, err
		}
		shuffle(all, p.Get("seed"))
		if offset < len(all) {
			ids = all[offset:min(len(all), offset+limit)]
		}
	} else {
		dir := " ASC"
		if desc {
			dir = " DESC"
		}
		order := ""
		for _, part := range strings.Split(expr, ", ") {
			order += part + dir + ", "
		}
		tie := "a.sort_key, a.id" // ties by sortName, then id (§5.2); sort_key not twice when the sort ends in it
		if strings.HasSuffix(expr, "a.sort_key") {
			tie = "a.id"
		}
		if sortName == "highlights" {
			order = highlightsOrder(desc)
		}
		ids, err = c.ids(ctx, "SELECT a.id FROM "+from+" WHERE "+cond+" ORDER BY "+order+tie+" LIMIT ? OFFSET ?",
			append(args, limit, offset)...)
		if err != nil {
			return nil, err
		}
	}
	items, err := c.Objects(ctx, typ, user, ids)
	if err != nil {
		return nil, err
	}
	if items != nil {
		page.Items = items
	}
	return page, nil
}

// shuffle orders ids randomly; the same seed gives the same order (stable paging, contract §5.2).
func shuffle(ids []string, seed string) {
	var r *rand.Rand
	if seed == "" {
		r = rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64()))
	} else {
		h := fnv.New64a()
		h.Write([]byte(seed))
		r = rand.New(rand.NewPCG(h.Sum64(), 0x5e9))
	}
	r.Shuffle(len(ids), func(i, j int) { ids[i], ids[j] = ids[j], ids[i] })
}

// artistAlbumFilter (artistId on /albums) starts from the artist's link rows; a correlated EXISTS per album scanned
// the whole table (100-460 ms for 2,200 albums).
const artistAlbumFilter = "a.id IN (SELECT x.album_id FROM album_artists x WHERE x.artist_id = ? UNION SELECT s.album_id FROM song_artists x " +
	"JOIN songs s ON s.id = x.song_id WHERE x.artist_id = ? AND s.removed_at IS NULL)"

// AlbumFilter is the §5.2 filter clause of an album list (alias a, live albums, the caller's user data as alias u from
// UDJoin), for lists built outside this package
// (playback's sort=recent, BP-CONN-28).
func AlbumFilter(p url.Values) (string, []any, error) { return where("album", p) }
