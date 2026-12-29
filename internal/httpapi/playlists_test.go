package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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

// Playlists (contract §5.3): create with Idempotency-Key, versions and If-Match, append, rename, hide and revive
// removed songs (BP-PL-01), delete, and the feed.
func TestAPIPlaylists(t *testing.T) {
	e := newAPI(t)
	first, double := e.songIDs("First"), e.songIDs("Double")
	cursor, _ := e.sync("", "500")

	body := `{"name":"Mix","songIds":["` + first[0] + `","` + double[0] + `"]}`
	var pl catalog.Playlist
	w := e.do("POST", "/api/v1/playlists", body, 201, &pl, "Idempotency-Key", "k1")
	if pl.Version != 1 || pl.SongCount != 2 || pl.ReadOnly || pl.Owner.Name != "alice" || w.Header().Get("ETag") != `"1"` ||
		pl.UpdatedBy == nil || pl.UpdatedBy.DeviceName != "Pixel" || pl.Cover != nil || len(pl.Mosaic) != 1 { // no upload, no picture yet: the mosaic
		t.Fatalf("created = %+v %v", pl, w.Header())
	}
	// A fresh snapshot carries the playlist with its songIds.
	if _, snap := e.sync("", "3"); !slices.Contains(snap, "upsert playlist "+pl.ID) {
		t.Errorf("snapshot without the playlist: %v", snap)
	}
	var again catalog.Playlist
	e.do("POST", "/api/v1/playlists", body, 201, &again, "Idempotency-Key", "k1")
	if again.ID != pl.ID {
		t.Error("idempotent replay created a second playlist")
	}
	e.do("POST", "/api/v1/playlists", `{"name":"Other"}`, 400, nil, "Idempotency-Key", "k1")
	e.do("POST", "/api/v1/playlists", `{"name":"Bad","songIds":["so_nope"]}`, 422, nil)
	e.do("POST", "/api/v1/playlists", `{"songIds":[]}`, 400, nil)

	path := "/api/v1/playlists/" + pl.ID
	put := `{"name":"Mix 2","comment":"c","public":false,"songIds":["` + double[0] + `","` + first[0] + `","` + first[0] + `"]}`
	e.do("PUT", path, put, 428, nil)
	var conflict struct {
		Code        string
		Current     catalog.Playlist
		CurrentKind string
	}
	e.do("PUT", path, put, 409, &conflict, "If-Match", `"7"`)
	if conflict.Code != "version_conflict" || conflict.Current.Version != 1 || conflict.CurrentKind != "playlist" {
		t.Errorf("conflict = %+v", conflict)
	}
	e.do("PUT", path, put, 200, &pl, "If-Match", `"1"`)
	if pl.Version != 2 || pl.Name != "Mix 2" || pl.SongCount != 3 {
		t.Errorf("after PUT = %+v", pl)
	}
	e.do("POST", path+"/songs", `{}`, 400, nil)
	e.do("POST", path+"/songs", `{"songIds":["`+first[1]+`"]}`, 200, &pl)
	e.do("PATCH", path, `{"name":"Renamed"}`, 200, &pl, "If-Match", `"3"`)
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

	e.do("DELETE", path, "", 409, nil, "If-Match", `"1"`)
	e.do("DELETE", path, "", 204, nil, "If-Match", `"6"`)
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

// eofFunc is a body that calls fn once it is read.
type eofFunc struct {
	io.Reader
	fn func()
}

func (b eofFunc) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		b.fn()
	}
	return n, err
}

// Idempotency-Key (§2.8, BP-IDEM-01): a retry while the first request runs, or after its connection was lost, makes no
// second playlist.
func TestAPIIdempotentRetries(t *testing.T) {
	e := newAPI(t)
	count := func() (n int) {
		if err := e.st.R.QueryRow("SELECT count(*) FROM playlists").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for _, key := range []string{"a", "b", "c", "d", "e"} {
		var wg sync.WaitGroup
		before := count()
		var answers [4]string
		for i := range answers {
			wg.Go(func() {
				w := e.req("POST", "/api/v1/playlists", `{"name":"Mix"}`, "Idempotency-Key", key)
				if w.Code != http.StatusCreated {
					t.Errorf("status %d: %s", w.Code, w.Body)
				}
				var pl catalog.Playlist
				json.Unmarshal(w.Body.Bytes(), &pl)
				answers[i] = pl.ID
			})
		}
		wg.Wait()
		if answers[0] == "" || answers != [4]string{answers[0], answers[0], answers[0], answers[0]} {
			t.Errorf("answers name different playlists: %v", answers)
		}
		if n := count() - before; n != 1 {
			t.Errorf("4 requests at once with one key made %d playlists", n)
		}
	}

	before := count()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := httptest.NewRequest("POST", "/api/v1/playlists", eofFunc{strings.NewReader(`{"name":"Lost"}`), cancel}).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+e.token)
	r.Header.Set("Idempotency-Key", "lost")
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	if w.Code != http.StatusCreated {
		t.Errorf("connection lost: %d %s", w.Code, w.Body)
	}
	var pl catalog.Playlist
	e.do("POST", "/api/v1/playlists", `{"name":"Lost"}`, 201, &pl, "Idempotency-Key", "lost")
	song := e.songIDs("First")[0]
	for range 2 { // "Add to playlist" sent twice (§5.3)
		w := e.do("POST", "/api/v1/playlists/"+pl.ID+"/songs", `{"songIds":["`+song+`"]}`, 200, &pl, "Idempotency-Key", "add")
		if pl.SongCount != 1 || w.Header().Get("ETag") != `"2"` {
			t.Errorf("append sent twice: %d songs, ETag %s", pl.SongCount, w.Header().Get("ETag"))
		}
	}
	e.do("POST", "/api/v1/playlists/"+pl.ID+"/songs", `{"songIds":["`+song+`"]}`, 200, &pl)
	if pl.SongCount != 2 {
		t.Errorf("append without a key: %d songs", pl.SongCount)
	}
	if n := count() - before; n != 1 {
		t.Errorf("a retry after a lost connection: %d playlists", n)
	}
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
