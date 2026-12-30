package playback

import (
	"slices"
	"testing"
)

// BP-CONN-40: a DJ's queue is edited like any other while the DJ stays on.

func (e *env) albumsOf(r *row) []string {
	var out []string
	for _, a := range albumIDs(e.ctx, e.s.St.R, r.items) {
		if a == nil {
			out = append(out, "")
		} else {
			out = append(out, *a)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}

func outsider(albums []string) string {
	for _, c := range [][2]string{{"al_1", "so_1"}, {"al_2", "so_3"}, {"al_3", "so_5"}} {
		if !contains(albums, c[0]) {
			return c[1]
		}
	}
	return ""
}

func (e *env) liveRowOf(q string) *row {
	e.t.Helper()
	r, err := load(e.ctx, e.s.St.R, "u_1", q)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func TestDJEditApplied(t *testing.T) {
	e := newEnv(t)
	r, _ := e.station()
	n := len(*r.Entries)
	res := e.cmd("phone", CommandInput{Action: "edit_insert", At: "end", SongIDs: &[]string{"so_short"}})
	if res.Live == nil {
		t.Fatalf("append to the DJ queue: %+v", res)
	}
	q := e.liveRowOf(r.ID)
	if q.stationID() != "liked" || len(q.items) != n+1 || q.items[n] != "so_short" {
		t.Fatalf("after the append: station %q items %v", q.stationID(), q.items)
	}
}

func TestDJEditRefillsAfterRemoval(t *testing.T) {
	e := newEnv(t)
	r, albums := e.station()
	q := r.ID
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
	e.cmd("phone", CommandInput{Action: "edit_insert", At: "start", SongIDs: &[]string{before[at]}})
	cur := e.liveRowOf(q)
	var drop []string
	for i, a := range e.albumsOf(cur) {
		if i > 0 && a == second {
			drop = append(drop, cur.entryIDs[i])
		}
	}
	res := e.cmd("phone", CommandInput{Action: "edit_remove", EntryIDs: drop})
	after := e.liveRowOf(q)
	got := e.albumsOf(after)
	last := got[len(got)-1]
	if after.idx != 1 || got[0] != second || got[1] != first || last == first || last == second {
		t.Fatalf("after removing %s: albums %v, cursor %d", second, got, after.idx)
	}
	if res.Live.Queue == nil || res.Live.Queue.ItemsVersion != after.itemsVersion || len(*res.Live.Queue.Entries) != len(after.items) {
		t.Fatalf("answer mismatch: %+v vs %d", res.Live.Queue, after.itemsVersion)
	}
}

func TestDJEditEmptiedStaysEmpty(t *testing.T) {
	e := newEnv(t)
	r, _ := e.station()
	cur := e.liveRowOf(r.ID)
	e.cmd("phone", CommandInput{Action: "edit_remove", EntryIDs: append([]string{}, cur.entryIDs...)})
	if after := e.liveRowOf(r.ID); after.stationID() != "liked" || len(after.items) != 0 {
		t.Fatalf("after removing all: station %q items %v", after.stationID(), after.items)
	}
}

func TestDJSkipAlbumIgnoresAlbumID(t *testing.T) {
	e := newEnv(t)
	r, albums := e.station()
	other := ""
	for _, a := range albums {
		if a != albums[0] {
			other = a
		}
	}
	e.cmd("phone", CommandInput{Action: "skipAlbum", AlbumID: other})
	got := e.albumsOf(e.liveRowOf(r.ID))
	if contains(got, albums[0]) || !contains(got, other) {
		t.Fatalf("after Skip Album {albumId: %s}: albums %v", other, got)
	}
}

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

func TestDJEditSkipAlbumDropsSplitAlbum(t *testing.T) {
	e := newEnv(t)
	r, albums := e.station()
	q := r.ID
	album, song := albums[0], outsider(albums)
	e.cmd("phone", CommandInput{Action: "edit_insert", At: "next", SongIDs: &[]string{song}})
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

func TestDJEditSkipAlbumDropsPartBefore(t *testing.T) {
	e := newEnv(t)
	r, albums := e.station()
	q := r.ID
	album, song := albums[0], outsider(albums)
	e.cmd("phone", CommandInput{Action: "edit_insert", At: "next", SongIDs: &[]string{song}})
	e.patch("phone", PlaybackPatch{QueueID: q, Index: ptr(2), PositionMs: 0})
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

func TestDJEditRefillExcludesRemovedAlbum(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	// Restrict Liked to exactly two albums (al_1, al_2); leave al_3 unrated as library fallback.
	if _, err := e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES ('u_1', 'al_1', 5, 1), ('u_1', 'al_2', 5, 1)"); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone")
	r := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
	q := r.ID
	cur := e.liveRowOf(q)
	albums := e.albumsOf(cur)
	first := albums[0]
	var second string
	for _, a := range albums {
		if a != first {
			second = a
			break
		}
	}
	if second == "" {
		t.Fatalf("expected two distinct albums in initial DJ queue: %v", albums)
	}
	var drop []string
	for i, a := range albums {
		if a == second {
			drop = append(drop, cur.entryIDs[i])
		}
	}
	e.cmd("phone", CommandInput{Action: "edit_remove", EntryIDs: drop})
	got := e.albumsOf(e.liveRowOf(q))
	if contains(got, second) {
		t.Fatalf("removed album %s was immediately re-picked by edit refill: %v", second, got)
	}
	if !contains(got, "al_3") {
		t.Fatalf("expected fallback album al_3 after removing %s, got %v", second, got)
	}
}
