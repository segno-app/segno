package playback

import (
	"slices"
	"testing"
)

// BP-CONN-40: a DJ's queue is edited like any other while the DJ stays on. Liked starts with two of al_1 (so_1, so_2,
// so_7), al_2 (so_3, so_4), al_3 (so_5, so_6), all rated (e.station).

// outsider is a song of the album the station did not queue.
func outsider(albums []string) string {
	for _, c := range [][2]string{{"al_1", "so_1"}, {"al_2", "so_3"}, {"al_3", "so_5"}} {
		if !contains(albums, c[0]) {
			return c[1]
		}
	}
	return ""
}

// liveRowOf is the live DJ queue as stored.
func (e *env) liveRowOf(q string) *row {
	e.t.Helper()
	r, err := load(e.ctx, e.s.St.R, "u_1", q)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// An edit of the live DJ queue is applied; the queue keeps its station.
func TestDJEditApplied(t *testing.T) {
	e := newEnv(t)
	r, _, _ := e.station()
	n := len(*r.Queue.Items)
	res, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "append", SongIDs: []string{"so_short"}})
	if err != nil || res.Outcome != "applied" {
		t.Fatalf("append to the DJ queue: %+v %v", res, err)
	}
	q := e.liveRowOf(r.QueueID)
	if q.stationID() != "liked" || len(q.items) != n+1 || q.items[n] != "so_short" {
		t.Fatalf("after the append: station %q items %v", q.stationID(), q.items)
	}
}

// Removing the DJ's coming album leaves the playing album last: the same write appends the DJ's next album, not the
// one just removed, and prunes nothing (a song put before the playing album stays); the answer shows the result.
func TestDJEditRefillsAfterRemoval(t *testing.T) {
	e := newEnv(t)
	r, _, albums := e.station()
	q := r.QueueID
	first := albums[0]
	var second string
	var at int
	for i, a := range albums {
		if a != first {
			second, at = a, i
			break
		}
	}
	if second == "" {
		t.Fatalf("one album only: %v", albums)
	}
	before := e.liveRowOf(q).items
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "insert", At: ptr(0), SongIDs: []string{before[at]}}); err != nil {
		t.Fatal(err)
	}
	var drop []int
	for i, a := range e.albumsOf(e.liveRowOf(q)) {
		if i > 0 && a == second {
			drop = append(drop, i)
		}
	}
	res, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "remove", Indices: drop})
	if err != nil {
		t.Fatal(err)
	}
	after := e.liveRowOf(q)
	got := e.albumsOf(after)
	last := got[len(got)-1]
	if after.idx != 1 || got[0] != second || got[1] != first || last == first || last == second {
		t.Fatalf("after removing %s: albums %v, cursor %d", second, got, after.idx)
	}
	if res.Queue == nil || res.Queue.Version != after.version || len(*res.Queue.Items) != len(after.items) {
		t.Fatalf("the answer is not the refilled queue: %+v, stored version %d", res.Queue, after.version)
	}
}

// Removing every item empties the DJ queue like any other: nothing is appended, the queue stays the station's
// (BP-CONN-34 (4) starts it fresh next time).
func TestDJEditEmptiedStaysEmpty(t *testing.T) {
	e := newEnv(t)
	r, _, albums := e.station()
	all := make([]int, len(albums))
	for i := range all {
		all[i] = i
	}
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "remove", Indices: all}); err != nil {
		t.Fatal(err)
	}
	if after := e.liveRowOf(r.QueueID); after.stationID() != "liked" || len(after.items) != 0 {
		t.Fatalf("after removing all: station %q items %v", after.stationID(), after.items)
	}
}

// Skip Album ignores albumId (only Dislike names another album): the playing album goes.
func TestDJSkipAlbumIgnoresAlbumID(t *testing.T) {
	e := newEnv(t)
	r, _, albums := e.station()
	other := ""
	for _, a := range albums {
		if a != albums[0] {
			other = a
		}
	}
	e.cmd("phone", CommandInput{Action: "skipAlbum", AlbumID: other})
	got := e.albumsOf(e.liveRowOf(r.QueueID))
	if contains(got, albums[0]) || !contains(got, other) {
		t.Fatalf("after Skip Album {albumId: %s}: albums %v", other, got)
	}
}

// The prune keeps the earlier part of a split current album and what lies between (BP-CONN-40).
func TestDJPruneStartKeepsSplitAlbum(t *testing.T) {
	a, b, x := "a", "b", "x"
	albums := []*string{&a, &b, &x, &b}
	if got := pruneStart(albums, 3); got != 1 {
		t.Fatalf("pruneStart = %d, want 1", got)
	}
	if got := pruneStart([]*string{&a, &b, &b}, 2); got != 1 {
		t.Fatalf("pruneStart whole run = %d, want 1", got)
	}
}

// Play Next puts a song in the middle of the playing album; Skip Album then drops the whole album, the part after the
// song too, and keeps the song.
func TestDJEditSkipAlbumDropsSplitAlbum(t *testing.T) {
	e := newEnv(t)
	r, _, albums := e.station()
	q := r.QueueID
	album, song := albums[0], outsider(albums)
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "playNext", SongIDs: []string{song}}); err != nil {
		t.Fatal(err)
	}
	if got := e.albumsOf(e.liveRowOf(q)); got[2] != album {
		t.Fatalf("the album is not split: %v", got)
	}
	e.cmd("phone", CommandInput{Action: "skipAlbum"})
	after := e.liveRowOf(q)
	if contains(e.albumsOf(after), album) || after.items[after.idx] != song {
		t.Fatalf("after Skip Album: items %v, cursor %d; %s should be gone and %s current", after.items,
			after.idx, album, song)
	}
}

// A split part before the cursor goes too; the cursor lands after the current run.
func TestDJEditSkipAlbumDropsPartBefore(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	q := r.QueueID
	album, song := albums[0], outsider(albums)
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "playNext", SongIDs: []string{song}}); err != nil {
		t.Fatal(err)
	}
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "jump", CurrentIndex: ptr(2), PositionMs: ptr(int64(0))})
	cur := e.liveRowOf(q)
	if e.albumsOf(cur)[cur.idx] != album || cur.items[slices.Index(cur.items, song)-1] != cur.items[0] {
		t.Fatalf("setup: items %v cursor %d", cur.items, cur.idx)
	}
	_, end := runBounds(albumIDs(e.ctx, e.s.St.R, cur.items), cur.idx)
	next := cur.items[end+1]
	e.cmd("phone", CommandInput{Action: "skipAlbum"})
	after := e.liveRowOf(q)
	if contains(e.albumsOf(after), album) || !slices.Contains(after.items, song) || after.items[after.idx] != next {
		t.Fatalf("after Skip Album: items %v cursor %d; want %s current, %s kept", after.items, after.idx, next, song)
	}
}

// An album split by a song in between never counts as skipped: Next early in its second part records no skip. Liked
// plays al_1 (so_1, so_2, so_7); so_5 of another album goes after so_1.
func TestDJEditSplitAlbumNoSkip(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, CASE id WHEN 'al_3' THEN 1 ELSE 5 END, 1 " +
		"FROM albums WHERE true ON CONFLICT DO UPDATE SET rating = excluded.rating")
	e.p.setOnline("phone")
	r := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	q, lease := r.QueueID, *r.Lease.LeaseID
	first := slices.Index(e.liveRowOf(q).items, "so_1")
	if first < 0 {
		t.Fatalf("al_1 not queued: %v", e.liveRowOf(q).items)
	}
	if first > 0 {
		e.step(q, lease, PlaybackInput{Kind: "track", Cause: "jump", CurrentIndex: ptr(first), PositionMs: ptr(int64(0))})
		first = e.liveRowOf(q).idx // the refill pruned what came before
	}
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "playNext", SongIDs: []string{"so_5"}}); err != nil {
		t.Fatal(err)
	}
	if items := e.liveRowOf(q).items; items[first+1] != "so_5" || items[first+2] != "so_2" || items[first+3] != "so_7" {
		t.Fatalf("not split: %v", items)
	}
	e.hear("phone", q, lease, 0, 120000) // so_1, counted
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "auto", CurrentIndex: ptr(first + 1), PositionMs: ptr(int64(0))})
	e.hear("phone", q, lease, 0, 120000) // so_5, counted
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "auto", CurrentIndex: ptr(first + 2), PositionMs: ptr(int64(0))})
	e.hb("phone", q, lease, 10000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(first + 4), PositionMs: ptr(int64(0))})
	var skipped int
	e.s.St.R.QueryRow("SELECT count(*) FROM autodj_served WHERE album_id = 'al_1' AND skipped_at IS NOT NULL").Scan(&skipped)
	if skipped != 0 {
		t.Fatal("the split album al_1 was recorded as skipped")
	}
}

// An album queued in part by hand never counts as skipped, even one the station served before: two of al_3's three
// songs, Next early in the first.
func TestDJEditPartAlbumNoSkip(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, CASE id WHEN 'al_3' THEN 1 ELSE 5 END, 1 " +
		"FROM albums WHERE true ON CONFLICT DO UPDATE SET rating = excluded.rating")
	e.p.setOnline("phone")
	r := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	q, lease := r.QueueID, *r.Lease.LeaseID
	e.s.St.W.Exec("INSERT INTO autodj_served (user_id, station, album_id, served_at) VALUES ('u_1', 'liked', 'al_3', 1)")
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "playNext", SongIDs: []string{"so_5", "so_6"}}); err != nil {
		t.Fatal(err)
	}
	e.hb("phone", q, lease, 10000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), PositionMs: ptr(int64(0))})
	e.hb("phone", q, lease, 10000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3), PositionMs: ptr(int64(0))})
	var skipped int
	e.s.St.R.QueryRow("SELECT count(*) FROM autodj_served WHERE album_id = 'al_3' AND skipped_at IS NOT NULL").Scan(&skipped)
	if skipped != 0 {
		t.Fatal("the part album al_3 was recorded as skipped")
	}
}
