package catalog

import (
	"context"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"segno/internal/store"
)

// BP-LIST-01: sort=highlights lists the albums rated 4 or 5 by release year, inside a year full dates by date and
// year-only albums by the day they were added, clamped into the year; ties by createdAt, newest first; undated last.
func TestHighlightsOrder(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rate := func(id string, r int) { rateAs(t, st, "u", id, r) }
	defer st.Close()
	day := func(s string) int64 {
		d, err := time.Parse("2006-01-02 15:04", s)
		if err != nil {
			t.Fatal(err)
		}
		return d.UnixMilli()
	}
	// full ties on day and createdAt: by sortName (a prefix first), then id
	sortKeys := map[string]string{"al_tie_a": "w", "al_tie_b": "w", "al_tie_c": "v", "al_tie_d": "w\x00"}
	for i, a := range []struct {
		id, rs  string
		added   string
		rating  int
		removed bool
	}{
		{"al_full_mar", "20250315", "2025-01-02 10:00", 5, false},
		{"al_year_jun", "20250000", "2025-06-10 10:00", 4, false},     // year only, added 10 June 2025: after 15 March
		{"al_year_late", "20240000", "2026-02-01 10:00", 4, false},    // 2024, added 2026: 31 Dec 2024
		{"al_full_dec", "20241231", "2024-12-31 09:00", 5, false},     // same day key as al_year_late, added earlier
		{"al_full_jan", "20240105", "2024-01-05 09:00", 4, false},     // 5 Jan 2024
		{"al_year_early", "20240000", "2023-05-01 10:00", 5, false},   // added before its year: 1 Jan 2024
		{"al_month", "20240700", "2024-03-01 10:00", 4, false},        // July 2024, added March: 1 July
		{"al_undated", "", "2026-03-01 10:00", 5, false},              // last
		{"al_rated3", "20260101", "2026-01-01 10:00", 3, false},       // not a highlight
		{"al_removed", "20260101", "2026-01-01 10:00", 5, true},       // gone
		{"al_year_jun2", "20250000", "2025-06-10 12:00", 4, false},    // same day as al_year_jun, added later: first
		{"al_full_mar_old", "20250315", "2020-01-01 10:00", 4, false}, // same date as al_full_mar, added earlier
		{"al_full_mar_new", "20250315", "2025-09-01 10:00", 4, false}, // same date, added later: first of the three
		{"al_year_today", "20260000", time.Now().UTC().Format("2006-01-02 15:04"), 4, false},
		{"al_feb", "20230200", "2023-12-01 10:00", 4, false},   // February 2023, added later: 28 February
		{"al_feb28", "20230228", "2023-03-01 10:00", 4, false}, // 28 February, added before al_feb: after it
		{"al_tie_b", "20220510", "2022-06-01 10:00", 4, false},
		{"al_tie_a", "20220510", "2022-06-01 10:00", 5, false},
		{"al_tie_c", "20220510", "2022-06-01 10:00", 4, false},
		{"al_tie_d", "20220510", "2022-06-01 10:00", 4, false},
		{"al_undated_old", "", "2020-03-01 10:00", 4, false}, // undated: added last first
		{"al_rated0", "20220000", "2022-06-01 10:00", 0, false},
	} {
		var removed any
		if a.removed {
			removed = 1
		}
		sortKey, ok := sortKeys[a.id]
		if !ok {
			sortKey = a.id
		}
		if _, err := st.W.Exec(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,
			artist_key,year,release_sort,song_count,doc,created_at,updated_at,changed_seq,removed_at)
			VALUES(?,'lib',?,?,?,?,'A',x'61',?,'k',NULL,?,1,'{}',?,0,?,?)`,
			a.id, a.id, a.id, a.id, []byte(sortKey), a.id, a.rs, day(a.added), i+1, removed); err != nil {
			t.Fatal(err)
		}
		rate(a.id, a.rating)
	}
	c := &Catalog{St: st, Now: time.Now}
	page, err := c.List(ctx, "album", "u", url.Values{"sort": {"highlights"}, "limit": {"24"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range page.Items {
		got = append(got, it.(*Album).ID)
	}
	want := []string{"al_year_today",
		"al_year_jun2", "al_year_jun", "al_full_mar_new", "al_full_mar", "al_full_mar_old",
		"al_year_late", "al_full_dec", "al_month", "al_full_jan", "al_year_early",
		"al_feb", "al_feb28",
		"al_tie_c", "al_tie_a", "al_tie_b", "al_tie_d",
		"al_undated", "al_undated_old"}
	if !slices.Equal(got, want) || page.Total != len(want) {
		t.Fatalf("highlights\n got %v (total %d)\nwant %v", got, page.Total, want)
	}
	// BP-LIST-02: every live album carries releaseKey, whatever its rating; the albums rated 4 or 5 sorted by
	// (releaseKey, id) bytewise are the sort=highlights list.
	objs, err := c.Objects(ctx, "album", "u", append([]string{"al_removed", "al_rated3", "al_rated0"}, want...))
	if err != nil {
		t.Fatal(err)
	}
	var albums []*Album
	for _, o := range objs {
		a := o.(*Album)
		if a.ReleaseKey == "" {
			t.Fatalf("%s: no releaseKey", a.ID)
		}
		albums = append(albums, a)
	}
	if len(albums) != len(want)+2 { // removed albums are not served
		t.Fatalf("%d albums", len(albums))
	}
	slices.SortFunc(albums, func(x, y *Album) int {
		if c := strings.Compare(x.ReleaseKey, y.ReleaseKey); c != 0 {
			return c
		}
		return strings.Compare(x.ID, y.ID)
	})
	var byKey []string
	for _, a := range albums {
		if a.UserRating >= 4 {
			byKey = append(byKey, a.ID)
		}
	}
	if !slices.Equal(byKey, want) {
		t.Fatalf("by releaseKey\n got %v\nwant %v", byKey, want)
	}
	// The feed's albums (the client's index) carry the same key.
	keys := map[string]string{}
	for _, a := range albums {
		keys[a.ID] = a.ReleaseKey
	}
	feed, err := c.Changes(ctx, "u", "", 500, map[string]bool{"album": true})
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ch := range feed.Changes {
		if a, ok := ch.Data.(*Album); ok {
			if n++; a.ReleaseKey != keys[a.ID] {
				t.Fatalf("feed %s: %q, list %q", a.ID, a.ReleaseKey, keys[a.ID])
			}
		}
	}
	if n != len(albums) {
		t.Fatalf("feed albums %d, want %d", n, len(albums))
	}
	if k := albums[0].ReleaseKey; k[:1] != "0" || len(k) < 33 {
		t.Fatalf("key shape %q", k)
	}
	// order=asc reverses the dated ones; undated stays last
	page, _ = c.List(ctx, "album", "u", url.Values{"sort": {"highlights"}, "order": {"asc"}, "limit": {"2"}})
	if page.Items[0].(*Album).ID != "al_tie_c" { // the oldest dated: 10 May 2022, ties by sortName
		t.Fatalf("asc first %s", page.Items[0].(*Album).ID)
	}
}

// BP-LIST-02 at the edges: odd release dates, createdAt before 1970, empty sort keys; the key order of
// the rated albums is the sort=highlights list, every key is digits and lower-case hex of a fixed head; a rating change
// leaves the key alone and sends only user data in the feed.
func TestReleaseKeyEdges(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rate := func(id string, r int) { rateAs(t, st, "u", id, r) }
	defer st.Close()
	const day = 86400000
	for _, a := range []struct {
		id, rs  string
		created int64
		sortKey string
		rating  int
	}{
		{"al_zero", "0", 5 * day, "a", 5},             // year 0: 1 January of year 0
		{"al_short", "2001", 5 * day, "a", 5},         // a four-digit release_sort: day 2001
		{"al_y10000", "100000000", 5 * day, "a", 5},   // year 10000 (a sidecar typo): newest
		{"al_y20000", "200000000", 5 * day, "a", 5},   // year 20000: newer still
		{"al_dec9999", "99991200", 5 * day, "a", 5},   // SQLite cannot compute the month end: undated
		{"al_month13", "20241300", 5 * day, "a", 5},   // malformed month: undated
		{"al_leap", "20240200", 20000 * day, "a", 5},  // February 2024 added later: 29 February
		{"al_feb29", "20240229", 19000 * day, "b", 5}, // the same day, added earlier
		{"al_pre1970", "", -1000, "a", 5},             // undated, added before 1970: last
		{"al_epoch", "", 0, "a", 5},                   // undated, added at 0
		{"al_undated_new", "", 30000 * day, "a", 5},   // undated, added after al_dec9999: before it
		{"al_empty", "20200101", 10 * day, "", 5},     // empty sort key before x'00'
		{"al_nul", "20200101", 10 * day, "\x00", 5},
		{"al_unrated", "20230101", 10 * day, "a", 0}, // rated later in the test
		{"al_three", "20250101", 10 * day, "a", 3},   // not a highlight
		{"al_negday", "-20240000", 10 * day, "a", 5}, // a negative release_sort (cannot come from a scan)
	} {
		if _, err := st.W.Exec(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,
			artist_key,year,release_sort,song_count,doc,created_at,updated_at,changed_seq)
			VALUES(?,'lib',?,?,?,?,'A',x'61',?,'k',NULL,?,1,'{}',?,0,0)`, // changed_seq 0: before the feed head
			a.id, a.id, a.id, a.id, []byte(a.sortKey), a.id, a.rs, a.created); err != nil {
			t.Fatal(err)
		}
		rate(a.id, a.rating)
	}
	c := &Catalog{St: st, Now: time.Now}
	check := func(label string) map[string]string {
		t.Helper()
		page, err := c.List(ctx, "album", "u", url.Values{"sort": {"highlights"}, "limit": {"500"}})
		if err != nil {
			t.Fatal(err)
		}
		var want []string
		for _, it := range page.Items {
			want = append(want, it.(*Album).ID)
		}
		ids, err := c.ids(ctx, "SELECT id FROM albums ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		objs, err := c.Objects(ctx, "album", "u", ids)
		if err != nil {
			t.Fatal(err)
		}
		keys := map[string]string{}
		var albums []*Album
		for _, o := range objs {
			a := o.(*Album)
			keys[a.ID] = a.ReleaseKey
			for _, r := range a.ReleaseKey {
				if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
					t.Fatalf("%s: key %q", a.ID, a.ReleaseKey)
				}
			}
			if len(a.ReleaseKey) < 33 {
				t.Fatalf("%s: key %q", a.ID, a.ReleaseKey)
			}
			albums = append(albums, a)
		}
		slices.SortFunc(albums, func(x, y *Album) int {
			if c := strings.Compare(x.ReleaseKey, y.ReleaseKey); c != 0 {
				return c
			}
			return strings.Compare(x.ID, y.ID)
		})
		var got []string
		for _, a := range albums {
			if a.UserRating >= 4 {
				got = append(got, a.ID)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s: by releaseKey\n got %v\nwant %v", label, got, want)
		}
		return keys
	}
	before := check("edges")
	page, _ := c.List(ctx, "album", "u", url.Values{"sort": {"highlights"}, "limit": {"3"}})
	if id := page.Items[0].(*Album).ID; id != "al_y20000" {
		t.Fatalf("newest %s", id)
	}
	head, err := headCursor(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.SetAlbumRating(ctx, "u", "al_unrated", 5); err != nil {
		t.Fatal(err)
	}
	after := check("rated")
	if before["al_unrated"] != after["al_unrated"] {
		t.Fatalf("rating moved the key: %q → %q", before["al_unrated"], after["al_unrated"])
	}
	feed, err := c.Changes(ctx, "u", head, 500, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ch := range feed.Changes {
		if ch.Type == "album" {
			t.Fatalf("a rating sent the album: %+v", ch)
		}
	}
	if len(feed.Changes) == 0 {
		t.Fatal("no userdata change for the rating")
	}
}

// headCursor is the changes cursor at the current head (the feed's ETag).
func headCursor(c *Catalog) (string, error) {
	f, err := store.ReadFeedState(c.St.R)
	return encodeCursor(f.Epoch, "c", strconv.FormatInt(f.Head, 10)), err
}

// rateAs gives user's rating of an album a user row (ud_seq 0: before the feed head); 0 writes none.
func rateAs(t *testing.T, st *store.Store, user, album string, rating int) {
	t.Helper()
	if rating == 0 {
		return
	}
	if _, err := st.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES(?, ?, ?, 0)", user, album, rating); err != nil {
		t.Fatal(err)
	}
}

// sort=rating and sort=playCount order by the calling user's own values (BP-AUTH-06); an album without a user row
// counts as 0, and another user's values change nothing.
func TestRatingAndPlayCountSortsPerUser(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for i, id := range []string{"al_a", "al_b", "al_c"} {
		if _, err := st.W.Exec(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,
			artist_key,song_count,doc,created_at,updated_at,changed_seq) VALUES(?,'lib',?,?,?,?,'A',x'61',?,'k',1,'{}',0,0,?)`,
			id, id, id, id, []byte(id), id, i+1); err != nil {
			t.Fatal(err)
		}
	}
	for _, q := range []string{
		"INSERT INTO user_albums(user_id, album_id, rating, play_count, ud_seq) VALUES ('u', 'al_b', 5, 1, 0), ('u', 'al_c', 2, 9, 0)",
		"INSERT INTO user_albums(user_id, album_id, rating, play_count, ud_seq) VALUES ('v', 'al_a', 5, 50, 0)",
	} {
		if _, err := st.W.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	c := &Catalog{St: st, Now: time.Now}
	for sort, want := range map[string][]string{"rating": {"al_b", "al_c", "al_a"}, "playCount": {"al_c", "al_b", "al_a"}} {
		page, err := c.List(ctx, "album", "u", url.Values{"sort": {sort}})
		if err != nil {
			t.Fatal(sort, err)
		}
		var got []string
		for _, it := range page.Items {
			got = append(got, it.(*Album).ID)
		}
		if !slices.Equal(got, want) {
			t.Errorf("sort=%s: %v, want %v", sort, got, want)
		}
	}
}

// Another user's rating moves the feed head but gives the caller nothing; the caller's cursor still reaches the head,
// so the next poll is at the head (BP-AUTH-06, §5.1).
func TestFeedCursorPassesOtherUsersData(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.W.Exec(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,
		artist_key,song_count,doc,created_at,updated_at,changed_seq) VALUES('al_a','lib','a','a','a',x'61','A',x'61','a','k',1,'{}',0,0,0)`); err != nil {
		t.Fatal(err)
	}
	c := &Catalog{St: st, Now: time.Now}
	f, _ := store.ReadFeedState(st.R)
	start := encodeCursor(f.Epoch, "c", strconv.FormatInt(f.Head, 10))
	if err := c.SetAlbumRating(ctx, "v", "al_a", 4); err != nil {
		t.Fatal(err)
	}
	feed, err := c.Changes(ctx, "u", start, 500, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, _ = store.ReadFeedState(st.R)
	if len(feed.Changes) != 0 || feed.Cursor != encodeCursor(f.Epoch, "c", strconv.FormatInt(f.Head, 10)) {
		t.Fatalf("u's feed after v's rating: %d changes, cursor %s, head %d", len(feed.Changes), feed.Cursor, f.Head)
	}
	if feed, err = c.Changes(ctx, "v", start, 500, nil); err != nil || len(feed.Changes) == 0 {
		t.Fatalf("v's own rating not in v's feed: %v %v", feed, err)
	}
}
