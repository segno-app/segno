package catalog

import (
	"bytes"
	"context"
	"database/sql"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"segno/internal/library"
	"segno/internal/store"
)

// Search (contract §5.6, BP-SEARCH-01..03): an in-memory index of folded names, rebuilt when the generation moved
// (any content commit, playlist writes included; ADR-05). WarmCaches rebuilds it after commits
// in the background, so a query rarely waits for a rebuild (about 0.6 s for 23,500 songs); a query
// never gets an index older than the generation it read. A query is a linear scan; only the requested page is sorted
// fully. Play counts for the tie-break are those of the last rebuild.

// SearchTypes in response order.
var SearchTypes = []string{"album", "artist", "song", "playlist"}

type searchEntry struct {
	id        string
	name      string   // folded name, words joined by one space
	nameWords []string // words of the name and the sort name
	other     []string // artist names; for songs also the album name
	sortKey   []byte
	mbid      string // MusicBrainz id: a query that is a UUID finds it (as in Navidrome)
	playCount int
	owner     string // playlists
	public    bool
}

type searchIndex struct {
	mu         sync.Mutex
	generation int64
	byType     map[string][]searchEntry
	building   chan struct{} // closed when the running rebuild ends; nil when none runs
}

var folder = cases.Fold()

// fold is case- and diacritic-insensitive matching (BP-SEARCH-01): NFKD, combining marks dropped, the letters NFKD
// does not split spelled out (library.Translit), case-folded.
func fold(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(library.Translit.Replace(s)) {
		if !unicode.Is(unicode.Mn, r) {
			b.WriteRune(r)
		}
	}
	return folder.String(b.String())
}

func words(s string) []string {
	return strings.FieldsFunc(fold(s), notWordRune)
}

func notWordRune(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }

// indexWords are the words of a name plus, for each part with punctuation inside, the joined form, as Navidrome
// indexes them: "AC/DC" is found by "acdc", "R.E.M." by "rem", "Don't" by "dont", "a-ha" by "aha".
//
// German umlauts are also indexed spelled out, so "haendel" finds "Händel" (and "handel" still does).
func indexWords(s string) []string {
	out := words(s)
	if alt := umlauts.Replace(s); alt != s {
		for _, w := range words(alt) {
			if !slices.Contains(out, w) {
				out = append(out, w)
			}
		}
	}
	for _, part := range strings.Fields(fold(s)) {
		joined := strings.Map(func(r rune) rune {
			if notWordRune(r) {
				return -1
			}
			return r
		}, part)
		if joined != "" && joined != part && !slices.Contains(out, joined) {
			out = append(out, joined)
		}
	}
	return out
}

var umlauts = strings.NewReplacer("ä", "ae", "Ä", "Ae", "ö", "oe", "Ö", "Oe", "ü", "ue", "Ü", "Ue")

// cjk reports whether w has Chinese, Japanese or Korean letters: such names have no spaces between words, so they
// match anywhere in a word, not only at its start (as in Navidrome).
func cjk(w string) bool {
	for _, r := range w {
		if unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul) {
			return true
		}
	}
	return false
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// SearchResult is one type's part of the response.
type SearchResult struct {
	Items []any `json:"items"`
	Total int   `json:"total"`
}

// Search answers GET /search. It returns the matching objects per requested type.
func (c *Catalog) Search(ctx context.Context, user string, p url.Values) (map[string]*SearchResult, error) {
	query := strings.TrimSpace(p.Get("q"))
	if query == "" {
		return nil, &ErrBadParam{"q", "required"}
	}
	types := SearchTypes
	if v := p.Get("types"); v != "" {
		types = nil
		for _, t := range strings.Split(v, ",") {
			t = strings.TrimSpace(t)
			if !contains(SearchTypes, t) {
				return nil, &ErrBadParam{"types", "album, artist, song, playlist"}
			}
			types = append(types, t)
		}
	}
	intParam := func(name string, def, lo, hi int) (int, error) {
		v := p.Get(name)
		if v == "" {
			return def, nil
		}
		n, err := strconv.Atoi(v)
		if err != nil || n < lo || n > hi {
			return 0, &ErrBadParam{name, "a number from " + strconv.Itoa(lo) + " to " + strconv.Itoa(hi)}
		}
		return n, nil
	}
	limit, err := intParam("limit", 20, 1, 100)
	if err != nil {
		return nil, err
	}
	offset, err := intParam("offset", 0, 0, 1<<30)
	if err != nil {
		return nil, err
	}
	limits := map[string]int{}
	if v := p.Get("limits"); v != "" {
		for _, part := range strings.Split(v, ",") {
			t, n, ok := strings.Cut(strings.TrimSpace(part), ":")
			num, err := strconv.Atoi(n)
			if !ok || !contains(SearchTypes, t) || err != nil || num < 1 || num > 100 {
				return nil, &ErrBadParam{"limits", "type:number with numbers from 1 to 100"}
			}
			limits[t] = num
		}
	}
	idx, err := c.searchIndex(ctx)
	if err != nil {
		return nil, err
	}
	qWords := words(query)
	qName := strings.Join(qWords, " ")
	if q := strings.ToLower(query); uuidRe.MatchString(q) {
		qWords, qName = nil, "mbid:"+q
	}
	allArtists, err := roleAll(p)
	if err != nil {
		return nil, err
	}
	out := map[string]*SearchResult{}
	for _, t := range types {
		n := limit
		if l, ok := limits[t]; ok {
			n = l
		}
		ids, total := rankTop(idx[t], qWords, qName, user, t == "playlist", t == "artist" && !allArtists, offset+n)
		res := &SearchResult{Items: []any{}, Total: total}
		if offset < len(ids) {
			ids = ids[offset:min(len(ids), offset+n)]
			objs, err := c.Objects(ctx, t, user, ids)
			if err != nil {
				return nil, err
			}
			if objs != nil {
				res.Items = objs
			}
		}
		out[t] = res
	}
	return out, nil
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// prefixOfAny reports whether w starts a word of list, or, when anywhere (w is CJK, see cjk), occurs in one.
func prefixOfAny(w string, anywhere bool, list []string) bool {
	for _, x := range list {
		if strings.HasPrefix(x, w) || anywhere && strings.Contains(x, w) {
			return true
		}
	}
	return false
}

// rankTop returns the ids of the matching entries in BP-SEARCH-02 order: exact name, name prefix, all words in the
// name, artist (or album) matches; ties by playCount desc (all users' plays: the index is shared), then sort name, then id. Playlists match by name only;
// albumArtistsOnly leaves out artists without albums of their own. It returns the first k ids (k < 0: all) plus the
// total number of matches. Only those k are sorted: a broad query ("a") matches thousands of entries.
func rankTop(entries []searchEntry, qWords []string, qName, user string, playlists, albumArtistsOnly bool, k int) ([]string, int) {
	if mbid, ok := strings.CutPrefix(qName, "mbid:"); ok && !playlists {
		var ids []string
		for _, e := range entries {
			if e.mbid == mbid && !(albumArtistsOnly && !e.public) {
				ids = append(ids, e.id)
			}
		}
		total := len(ids)
		if k >= 0 && k < len(ids) {
			ids = ids[:k]
		}
		return ids, total
	}
	if len(qWords) == 0 {
		return nil, 0
	}
	anywhere := make([]bool, len(qWords)) // cjk once per query word, not once per entry and word
	for i, w := range qWords {
		anywhere[i] = cjk(w)
	}
	var hits []hit
	for i := range entries {
		e := &entries[i]
		if playlists && e.owner != user && !e.public || albumArtistsOnly && !e.public {
			continue
		}
		inName := true
		ok := true
		for i, w := range qWords {
			if prefixOfAny(w, anywhere[i], e.nameWords) {
				continue
			}
			inName = false
			if playlists || !prefixOfAny(w, anywhere[i], e.other) {
				ok = false
				break
			}
		}
		if !ok {
			continue
		}
		tier := 3
		switch {
		case e.name == qName:
			tier = 0
		case strings.HasPrefix(e.name, qName):
			tier = 1
		case inName:
			tier = 2
		}
		hits = append(hits, hit{e, tier})
	}
	total := len(hits)
	if k >= 0 && k < len(hits) {
		hits = topHits(hits, k)
	} else {
		sort.Slice(hits, func(i, j int) bool { return hitLess(hits[i], hits[j]) })
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.e.id
	}
	return ids, total
}

type hit struct {
	e    *searchEntry
	tier int
}

func hitLess(a, b hit) bool {
	if a.tier != b.tier {
		return a.tier < b.tier
	}
	if a.e.playCount != b.e.playCount {
		return a.e.playCount > b.e.playCount
	}
	if c := bytes.Compare(a.e.sortKey, b.e.sortKey); c != 0 {
		return c < 0
	}
	return a.e.id < b.e.id
}

// topHits returns the k smallest hits in order, keeping a max-heap of k (O(n log k)); hitLess is a total order, so the
// result equals the first k of a full sort.
func topHits(hits []hit, k int) []hit {
	if k == 0 {
		return nil
	}
	h := make([]hit, 0, k)
	down := func(i int) {
		for {
			l, big := 2*i+1, i
			if l < len(h) && hitLess(h[big], h[l]) {
				big = l
			}
			if r := l + 1; r < len(h) && hitLess(h[big], h[r]) {
				big = r
			}
			if big == i {
				return
			}
			h[i], h[big] = h[big], h[i]
			i = big
		}
	}
	for _, x := range hits {
		if len(h) < k {
			h = append(h, x)
			for i := len(h) - 1; i > 0; {
				p := (i - 1) / 2
				if !hitLess(h[p], h[i]) {
					break
				}
				h[p], h[i] = h[i], h[p]
				i = p
			}
			continue
		}
		if hitLess(x, h[0]) {
			h[0] = x
			down(0)
		}
	}
	sort.Slice(h, func(i, j int) bool { return hitLess(h[i], h[j]) })
	return h
}

// WarmCaches rebuilds the search index if the generation moved, so the next request finds it ready. main calls it,
// debounced, after commits.
func (c *Catalog) WarmCaches(ctx context.Context) {
	c.searchIndex(ctx)
}

// searchIndex returns an index at least as new as the generation at the call, rebuilding it if needed. One rebuild
// runs at a time; other callers wait for it and use its result when it is new enough.
func (c *Catalog) searchIndex(ctx context.Context) (map[string][]searchEntry, error) {
	f, err := store.ReadFeedState(c.St.R)
	if err != nil {
		return nil, err
	}
	ix := &c.search
	for {
		ix.mu.Lock()
		if ix.byType != nil && ix.generation >= f.Generation {
			idx := ix.byType
			ix.mu.Unlock()
			return idx, nil
		}
		if ch := ix.building; ch != nil {
			ix.mu.Unlock()
			select {
			case <-ch:
				continue
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		ch := make(chan struct{})
		ix.building = ch
		ix.mu.Unlock()
		byType, gen, err := c.loadSearch(ctx)
		ix.mu.Lock()
		if err == nil {
			ix.byType, ix.generation = byType, gen
		}
		ix.building = nil
		close(ch)
		ix.mu.Unlock()
		if err != nil {
			return nil, err
		}
	}
}

// loadSearch reads the search entries and the generation they are at least as new as.
func (c *Catalog) loadSearch(ctx context.Context) (map[string][]searchEntry, int64, error) {
	// The generation is read before the rows, so a commit in between only causes one more rebuild.
	f, err := store.ReadFeedState(c.St.R)
	if err != nil {
		return nil, 0, err
	}
	byType := map[string][]searchEntry{}
	load := func(typ, query string) error {
		rows, err := c.St.R.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var e searchEntry
			var name, sortName, other, owner, mbid sql.NullString
			if err := rows.Scan(&e.id, &name, &sortName, &e.sortKey, &e.playCount, &other, &owner, &e.public, &mbid); err != nil {
				return err
			}
			e.name = strings.Join(words(name.String), " ")
			e.nameWords = append(indexWords(name.String), indexWords(sortName.String)...)
			e.other = indexWords(other.String)
			e.owner, e.mbid = owner.String, strings.ToLower(mbid.String)
			byType[typ] = append(byType[typ], e)
		}
		return rows.Err()
	}
	for _, l := range []struct{ typ, query string }{
		// Like Navidrome: albums also match their catalogue number and disc titles, songs their disc subtitle.
		// For artists the "public" column says whether it is an album artist (shown without role=all).
		{"artist", "SELECT id, name, sort_name, sort_key, (SELECT coalesce(sum(u.play_count), 0) FROM user_artists u WHERE u.artist_id = artists.id), " +
			"'', '', album_count > 0, mbid FROM artists WHERE removed_at IS NULL"},
		{"album", "SELECT a.id, a.name, a.sort_name, a.sort_key, (SELECT coalesce(sum(u.play_count), 0) FROM user_albums u WHERE u.album_id = a.id), " +
			"coalesce((SELECT group_concat(name, ' ') FROM album_artists WHERE album_id = a.id), '') || ' ' || " +
			"coalesce(json_extract(a.doc, '$.catalogNumber'), '') || ' ' || " +
			"coalesce((SELECT group_concat(value ->> '$.title', ' ') FROM json_each(a.discs)), ''), '', 0, a.mbid " +
			"FROM albums a WHERE a.removed_at IS NULL"},
		{"song", "SELECT s.id, s.title, json_extract(s.doc, '$.sortTitle'), s.sort_key, (SELECT coalesce(sum(u.play_count), 0) FROM user_songs u WHERE u.song_id = s.id), " +
			"coalesce((SELECT group_concat(name, ' ') FROM song_artists WHERE song_id = s.id), '') || ' ' || " +
			"coalesce(json_extract(s.doc, '$.artistName'), '') || ' ' || al.name || ' ' || " +
			"coalesce(json_extract(s.doc, '$.discSubtitle'), ''), '', 0, s.mb_track_id " +
			"FROM songs s JOIN albums al ON al.id = s.album_id WHERE s.removed_at IS NULL"},
		{"playlist", "SELECT id, name, '', sort_key, 0, '', owner_id, public, '' FROM playlists WHERE removed_at IS NULL"},
	} {
		if err := load(l.typ, l.query); err != nil {
			return nil, 0, err
		}
	}
	return byType, f.Generation, nil
}
