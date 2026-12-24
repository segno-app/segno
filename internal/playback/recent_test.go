package playback

import (
	"fmt"
	"net/url"
	"slices"
	"testing"

	"segno/internal/catalog"
)

// BP-CONN-28: GET /albums?sort=recent is every started album by lastStartedAt, newest first, with its progress and
// the caller's point; the now-playing album first with progress playing; the progress filter; paging by cursor
// without repeats or gaps, also across equal times and with the now-playing album on the first page.
func TestRecentAlbums(t *testing.T) {
	e := newEnv(t)
	e.s.Cat = &catalog.Catalog{St: e.s.St, Now: e.s.Now}
	must := func(q string, a ...any) {
		t.Helper()
		if _, err := e.s.St.W.Exec(q, a...); err != nil {
			t.Fatal(q, err)
		}
	}
	list := func(p url.Values) *RecentPage {
		t.Helper()
		pg, err := e.s.RecentAlbums(e.ctx, "u_1", p)
		if err != nil {
			t.Fatal(err)
		}
		return pg
	}
	ids := func(pg *RecentPage) []string {
		var out []string
		for _, it := range pg.Items {
			a := it.(*LiveAlbum)
			p := "null"
			if a.Progress != nil {
				p = *a.Progress
			}
			out = append(out, a.ID+":"+p)
		}
		return out
	}
	all := func(p url.Values, size int) []string {
		t.Helper()
		var got []string
		cursor := ""
		for pages := 0; ; pages++ {
			q := url.Values{"limit": {fmt.Sprint(size)}, "cursor": {cursor}}
			for k, v := range p {
				q[k] = v
			}
			pg := list(q)
			got = append(got, ids(pg)...)
			if !pg.HasMore {
				return got
			}
			if pages > 20 {
				t.Fatal("paging does not end")
			}
			cursor = pg.Cursor
		}
	}
	if pg := list(url.Values{}); len(pg.Items) != 0 || pg.HasMore || pg.Cursor != "" {
		t.Fatalf("empty: %+v", pg)
	}
	for i := 4; i <= 9; i++ { // al_4 … al_9, one song each
		al := fmt.Sprintf("al_%d", i)
		must("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, name_key, artist_key, "+
			"doc, created_at, updated_at, changed_seq, song_count) VALUES(?, 'main', ?, ?, ?, x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 1)",
			al, al, al, al)
		must("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, duration_ms, "+
			"content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) "+
			"VALUES(?, ?, 'main', ?, ?, ?, x'00', '', 1, 200000, '', 0, 0, '{}', 0, 0, 1)", "so_"+al, al, al, al, al)
	}
	started := func(al string, at int64) {
		must("INSERT INTO user_albums(user_id, album_id, last_started_at, ud_seq) VALUES('u_1', ?, ?, 1) "+
			"ON CONFLICT DO UPDATE SET last_started_at = excluded.last_started_at", al, at)
	}
	listen := func(al string, at int64) {
		must("INSERT INTO user_albums(user_id, album_id, last_listened_at, ud_seq) VALUES('u_1', ?, ?, 1) "+
			"ON CONFLICT DO UPDATE SET last_listened_at = excluded.last_listened_at", al, at)
	}
	point := func(user, al, song string, at int64) {
		must("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at, updated_by) "+
			"VALUES(?, 'album', ?, ?, 0, 61000, ?, 'mac')", user, al, song, at)
	}
	started("al_2", 1000)
	listen("al_2", 1000) // a listen at its start's time: finished
	started("al_3", 5000)
	listen("al_3", 4000) // listened before the last start, no point: unfinished (a start whose point went)
	started("al_4", 3000)
	started("al_5", 3000) // the same time as al_4: ties by album id, newest id first
	point("u_1", "al_5", "so_al_5", 3500)
	started("al_6", 9000)
	listen("al_6", 9500) // finished
	started("al_7", 4000)
	point("u_1", "al_7", "so_al_7", 4000)
	must("INSERT INTO users(id, name, password_hash, created_at) VALUES('u_2', 'bob', '', 0)")
	point("u_2", "al_4", "so_al_4", 8000) // another user's point: not ours (al_4 stays unfinished by its start alone)
	listen("al_8", 7000)                  // a listen without a start (before the fill's date): not in the list
	started("al_9", 7000)
	must("UPDATE albums SET removed_at = 1 WHERE id = 'al_9'") // removed: never listed
	want := []string{"al_6:finished", "al_3:unfinished", "al_7:unfinished", "al_5:unfinished", "al_4:unfinished", "al_2:finished"}
	pg := list(url.Values{})
	if got := ids(pg); !slices.Equal(got, want) || pg.HasMore {
		t.Fatalf("list\n got %v\nwant %v", got, want)
	}
	a7 := pg.Items[2].(*LiveAlbum)
	if a7.LastStartedAt == nil || *a7.LastStartedAt != "1970-01-01T00:00:04.000Z" || a7.Resume == nil || a7.Resume.PositionMs != 61000 ||
		a7.Resume.SongDurationMs != 200000 || a7.Resume.Target == nil || a7.Resume.Target.Name != "al_7" ||
		a7.Resume.UpdatedBy == nil || a7.Resume.UpdatedBy.Kind == nil || *a7.Resume.UpdatedBy.Kind != "desktop" {
		t.Fatalf("al_7 %+v %+v", a7, a7.Resume)
	}
	if a := pg.Items[4].(*LiveAlbum); a.Resume != nil { // u_2's point on al_4 is not the caller's
		t.Fatalf("al_4 carries another user's point: %+v", a.Resume)
	}
	for size := 1; size <= len(want); size++ {
		if got := all(nil, size); !slices.Equal(got, want) {
			t.Errorf("limit %d: %v", size, got)
		}
	}
	if pg := list(url.Values{"cursor": {pg.Cursor}}); len(pg.Items) != 0 || pg.HasMore {
		t.Fatalf("after the end: %v", ids(pg))
	}
	// The progress filter.
	if got := ids(list(url.Values{"progress": {"finished"}})); !slices.Equal(got, []string{"al_6:finished", "al_2:finished"}) {
		t.Fatalf("finished: %v", got)
	}
	if got := all(url.Values{"progress": {"unfinished"}}, 1); !slices.Equal(got,
		[]string{"al_3:unfinished", "al_7:unfinished", "al_5:unfinished", "al_4:unfinished"}) {
		t.Fatalf("unfinished: %v", got)
	}
	// The now-playing album (al_1, a whole-album run) leads the first page with progress playing, also before it was
	// ever started, and is on no later page; every page size gives the same list.
	e.playing("phone", "so_1", "so_2")
	wantNow := append([]string{"al_1:playing"}, want...)
	for size := 1; size <= len(wantNow); size++ {
		if got := all(nil, size); !slices.Equal(got, wantNow) {
			t.Errorf("playing, limit %d: %v", size, got)
		}
	}
	started("al_1", 500) // an old start: still first while it plays
	if got := ids(list(url.Values{"limit": {"2"}})); !slices.Equal(got, []string{"al_1:playing", "al_6:finished"}) {
		t.Fatalf("playing first: %v", got)
	}
	if got := ids(list(url.Values{"progress": {"unfinished"}, "limit": {"1"}})); !slices.Equal(got, []string{"al_3:unfinished"}) {
		t.Fatalf("the playing album in a progress filter: %v", got)
	}
	if got := ids(list(url.Values{"albumId": {"al_7"}})); !slices.Equal(got, []string{"al_7:unfinished"}) {
		t.Fatalf("albumId filter leaves the playing album out: %v", got)
	}
	// A filter with two arguments (artistId), paged one by one (BP-CONN-28).
	must("INSERT INTO artists(id, name, sort_name, sort_key, letter, key, updated_at, changed_seq) VALUES('ar_x', 'X', 'X', x'00', 'X', 'x', 0, 1)")
	for _, al := range []string{"al_3", "al_7", "al_2"} {
		must("INSERT INTO album_artists VALUES(?, 'ar_x', 1, 0, 'X')", al)
	}
	if got := all(url.Values{"artistId": {"ar_x"}}, 1); !slices.Equal(got, []string{"al_3:unfinished", "al_7:unfinished", "al_2:finished"}) {
		t.Fatalf("artistId filter, paged: %v", got)
	}
	for _, p := range []url.Values{{"offset": {"2"}}, {"order": {"asc"}}, {"letter": {"A"}}, {"cursor": {"nope"}}, {"limit": {"0"}},
		{"limit": {"501"}}, {"progress": {"playing"}}} {
		if _, err := e.s.RecentAlbums(e.ctx, "u_1", p); err == nil {
			t.Errorf("%v accepted", p)
		}
	}
}
