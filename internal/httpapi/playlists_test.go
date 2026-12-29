package httpapi

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"segno/internal/catalog"
)

// songIDs returns the ids of the songs of the album named name, in album order.
func (e *apiEnv) songIDs(name string) []string {
	e.t.Helper()
	var page struct{ Items []catalog.Album }
	e.do("GET", "/api/v1/albums?limit=100", "", 200, &page)
	for _, a := range page.Items {
		if a.Name == name {
			var obj struct{ Songs []catalog.Song }
			e.do("GET", "/api/v1/albums/"+a.ID+"?include=songs", "", 200, &obj)
			var ids []string
			for _, s := range obj.Songs {
				ids = append(ids, s.ID)
			}
			return ids
		}
	}
	e.t.Fatalf("no album %q", name)
	return nil
}

// Playlists (contract §5.3): create, last-write-wins PUT/PATCH/DELETE, append, hide and revive
// removed songs (BP-PL-01), and the feed.
func TestAPIPlaylists(t *testing.T) {
	e := newAPI(t)
	first, double := e.songIDs("First"), e.songIDs("Double")
	cursor, _ := e.sync("", "500")

	body := `{"name":"Mix","songIds":["` + first[0] + `","` + double[0] + `"]}`
	var pl catalog.Playlist
	w := e.do("POST", "/api/v1/playlists", body, 201, &pl)
	if pl.Version != 1 || pl.SongCount != 2 || pl.ReadOnly || pl.Owner.Name != "alice" || w.Header().Get("ETag") != `"1"` ||
		pl.UpdatedBy == nil || pl.UpdatedBy.DeviceName != "Pixel" || pl.Cover != nil || len(pl.Mosaic) != 1 { // no upload, no picture yet: the mosaic
		t.Fatalf("created = %+v %v", pl, w.Header())
	}
	// A fresh snapshot carries the playlist with its songIds.
	if _, snap := e.sync("", "3"); !slices.Contains(snap, "upsert playlist "+pl.ID) {
		t.Errorf("snapshot without the playlist: %v", snap)
	}
	e.do("POST", "/api/v1/playlists", `{"name":"Bad","songIds":["so_nope"]}`, 422, nil)
	e.do("POST", "/api/v1/playlists", `{"songIds":[]}`, 400, nil)

	path := "/api/v1/playlists/" + pl.ID
	put := `{"name":"Mix 2","comment":"c","public":false,"songIds":["` + double[0] + `","` + first[0] + `","` + first[0] + `"]}`
	e.do("PUT", path, put, 200, &pl)
	if pl.Version != 2 || pl.Name != "Mix 2" || pl.SongCount != 3 {
		t.Errorf("after PUT = %+v", pl)
	}
	e.do("POST", path+"/songs", `{}`, 400, nil)
	e.do("POST", path+"/songs", `{"songIds":["`+first[1]+`"]}`, 200, &pl)
	e.do("PATCH", path, `{"name":"Renamed"}`, 200, &pl)
	if pl.Version != 4 || pl.Name != "Renamed" || pl.SongCount != 4 {
		t.Errorf("after append and PATCH = %+v", pl)
	}
	var full struct {
		Playlist catalog.Playlist
		Songs    []catalog.Song
	}
	e.do("GET", path+"?include=songs", "", 200, &full)
	want := []string{double[0], first[0], first[0], first[1]}
	if !slices.Equal(*full.Playlist.SongIDs, want) || len(full.Songs) != 4 || full.Songs[2].ID != first[0] {
		t.Errorf("songIds = %v, songs %d", *full.Playlist.SongIDs, len(full.Songs))
	}
	for _, q := range []string{"", "?include=songs"} { // never 304: the picture and songs change without a version (§2.7)
		if w = e.req("GET", path+q, "", "If-None-Match", `"4"`); w.Code != 200 || w.Header().Get("ETag") != `"4"` {
			t.Errorf("GET %s with the version ETag: %d", q, w.Code)
		}
	}

	// Lists and search carry no songIds (contract §4.5), only songCount.
	for _, u := range []string{"/api/v1/playlists", "/api/v1/search?q=renamed&types=playlist"} {
		if w := e.req("GET", u, ""); w.Code != 200 || strings.Contains(w.Body.String(), `"songIds"`) ||
			!strings.Contains(w.Body.String(), `"songCount":4`) {
			t.Errorf("GET %s: %d %s", u, w.Code, w.Body.String())
		}
	}
	// The feed carries the playlist with its songIds.
	var feed feedPage
	e.do("GET", "/api/v1/library/changes?cursor="+cursor, "", 200, &feed)
	if n := len(feed.Changes); n == 0 || feed.Changes[n-1].Type != "playlist" ||
		!strings.Contains(string(feed.Changes[n-1].Data), `"songIds":["`+double[0]) {
		t.Errorf("feed = %+v", feed.Changes)
	}
	cursor = feed.Cursor

	// A scan removes Alpha/First: its songs are hidden (version +1, updatedBy kept), then come back at their positions.
	moved := filepath.Join(t.TempDir(), "First")
	e.expect("Alpha")
	if err := os.Rename(filepath.Join(e.root, "Alpha/First"), moved); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	e.do("GET", path+"?include=songs", "", 200, &full)
	if full.Playlist.Version != 5 || !slices.Equal(*full.Playlist.SongIDs, []string{double[0]}) || full.Playlist.SongCount != 1 ||
		full.Playlist.UpdatedBy == nil || full.Playlist.UpdatedBy.DeviceName != "Pixel" {
		t.Errorf("after removal = %+v %v", full.Playlist, *full.Playlist.SongIDs)
	}
	var changes []string
	cursor, changes = e.sync(cursor, "500")
	if !slices.Contains(changes, "upsert playlist "+pl.ID) {
		t.Errorf("no playlist upsert after the removal: %v", changes)
	}
	if err := os.Rename(moved, filepath.Join(e.root, "Alpha/First")); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	e.do("GET", path, "", 200, &full)
	if full.Playlist.Version != 6 || !slices.Equal(*full.Playlist.SongIDs, want) {
		t.Errorf("after revival = %+v %v", full.Playlist, *full.Playlist.SongIDs)
	}

	// Lists, batch, search.
	var page catalog.Page
	e.do("GET", "/api/v1/playlists?sort=updated", "", 200, &page)
	if page.Total != 1 {
		t.Errorf("playlists = %+v", page)
	}
	var lib catalog.LibraryInfo
	e.do("GET", "/api/v1/library", "", 200, &lib)
	if lib.Counts["playlists"] != 1 {
		t.Errorf("library counts = %v", lib.Counts)
	}

	e.do("DELETE", path, "", 204, nil)
	e.do("GET", path, "", 404, nil)
	_, changes = e.sync(cursor, "500")
	if !slices.Contains(changes, "delete playlist "+pl.ID) {
		t.Errorf("no playlist delete in the feed: %v", changes)
	}
}

// Search (contract §5.6, BP-SEARCH-01/02): prefix words over names and artists, folded, ranked.
func TestAPISearch(t *testing.T) {
	e := newAPI(t)
	type res struct {
		Albums, Artists, Songs, Playlists struct {
			Items []map[string]any
			Total int
		}
	}
	var r res
	e.do("GET", "/api/v1/search?q=alpha", "", 200, &r)
	if r.Artists.Total != 1 || r.Albums.Total != 1 || r.Songs.Total != 2 || r.Albums.Items[0]["name"] != "First" {
		t.Errorf("alpha = %+v", r)
	}
	r = res{}
	e.do("GET", "/api/v1/search?q=ALPHA+tw&types=song&fields=title", "", 200, &r)
	if r.Songs.Total != 1 || r.Songs.Items[0]["title"] != "Two" || r.Albums.Items != nil {
		t.Errorf("alpha tw = %+v", r)
	}
	r = res{}
	// Songs also match their album name; the exact name ranks first.
	e.do("GET", "/api/v1/search?q=fi&types=album,song", "", 200, &r)
	if r.Albums.Total != 2 || r.Songs.Total != 3 { // First, Fixed; One, Two (album First), Right (album Fixed)
		t.Errorf("fi = %+v", r)
	}
	e.do("POST", "/api/v1/playlists", `{"name":"Fïrst choice"}`, 201, nil)
	r = res{}
	e.do("GET", "/api/v1/search?q=first&limits=album:1", "", 200, &r)
	if r.Playlists.Total != 1 || len(r.Albums.Items) != 1 || r.Albums.Items[0]["name"] != "First" {
		t.Errorf("first = %+v", r)
	}
	e.do("GET", "/api/v1/search?q=", "", 400, nil)
	e.do("GET", "/api/v1/search?q=x&types=genre", "", 400, nil)
}

// A playlist or album whose name is longer than a queue's may be: the queue gets the name cut (§7.9.5); a name the
// client sends is still checked.
func TestAPILoadLongName(t *testing.T) {
	e := newAPI(t)
	var pl catalog.Playlist
	e.do("POST", "/api/v1/playlists", `{"name":"`+strings.Repeat("ü", 101)+`","songIds":["`+e.songIDs("First")[0]+`"]}`, 201, &pl)
	a := e.command(`{"action":"load","playlistId":"`+pl.ID+`"}`, 200)
	if a.Live.Queue.Name != strings.Repeat("ü", 100) {
		t.Errorf("queue name %q", a.Live.Queue.Name)
	}
	e.do("POST", "/api/v1/live/command", `{"action":"load","playlistId":"`+pl.ID+`","name":"`+strings.Repeat("n", 101)+`"}`, 400, nil)
}
