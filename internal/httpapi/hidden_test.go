package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"segno/internal/catalog"
	"segno/internal/synthlib"
)

// Hidden tracks (contract §4.4): for the apps a hidden song is a removed song; the admin page still
// shows it, dimmed, and shows it again with its id. Segno suggests nothing.
func TestHiddenTracksAPI(t *testing.T) {
	e := newAPI(t)
	a := synthlib.Album{Dir: "Kappa/Bonus"}
	for i, title := range []string{"Opener", "Middle", "Closer", "Closer (Live at Wacken)", "Middle - Remix"} {
		a.Tracks = append(a.Tracks, synthlib.Track{File: string(rune('1'+i)) + " t.flac", Frequency: 300 + i*20,
			Tags: map[string]string{"ARTIST": "Kappa", "ALBUMARTIST": "Kappa", "ALBUM": "Bonus", "TITLE": title,
				"TRACKNUMBER": string(rune('1' + i)), "DATE": "2020"}})
	}
	if err := synthlib.Build(context.Background(), e.root, []synthlib.Album{a}); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	ids := e.songIDs("Bonus")
	if len(ids) != 5 {
		t.Fatalf("songs %v", ids)
	}
	var albumID string
	e.st.R.QueryRow("SELECT id FROM albums WHERE name = 'Bonus'").Scan(&albumID)
	body := `{"name":"Mix","songIds":["` + ids[0] + `","` + ids[3] + `"]}`
	var pl struct{ ID string }
	e.do("POST", "/api/v1/playlists", body, 201, &pl, "Idempotency-Key", "hidden-1")
	cursor, _ := e.sync("", "500")

	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	code, page := c.get("/albums/" + albumID)
	if code != 200 || !strings.Contains(page, "Choose tracks…") || strings.Contains(page, "bonus") {
		t.Fatalf("album page %d: %s", code, page)
	}
	if _, choose := c.get("/albums/" + albumID + "?choose=1"); strings.Count(choose, `name="show"`) != 5 ||
		strings.Count(choose, "checked") != 5 {
		t.Errorf("choose form: %d boxes, %d ticked", strings.Count(choose, `name="show"`), strings.Count(choose, "checked"))
	}
	if code, _ := c.get("/bonus"); code != http.StatusNotFound {
		t.Errorf("Manage → Bonus tracks still answers: %d", code)
	}
	if res := c.post("/albums/"+albumID+"/tracks", url.Values{"do": {"choose"}, "show": {ids[0], ids[1], ids[2]}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("hide: %d", res.StatusCode)
	}

	// The apps: two song deletes, the album and the playlist upserted, counts and lists without them.
	cursor, seen := e.sync(cursor, "500")
	joined := strings.Join(seen, "\n")
	for _, want := range []string{"delete song " + ids[3], "delete song " + ids[4], "upsert album " + albumID, "upsert playlist " + pl.ID} {
		if !strings.Contains(joined, want) {
			t.Errorf("feed after hiding lacks %q: %v", want, seen)
		}
	}
	var al struct {
		Album struct{ SongCount int }
		Songs []catalog.Song
	}
	e.do("GET", "/api/v1/albums/"+albumID+"?include=songs", "", 200, &al)
	if al.Album.SongCount != 3 || len(al.Songs) != 3 {
		t.Errorf("album songCount %d, %d songs", al.Album.SongCount, len(al.Songs))
	}
	var p struct{ Playlist struct{ SongIds []string } }
	e.do("GET", "/api/v1/playlists/"+pl.ID+"?include=songs", "", 200, &p)
	if len(p.Playlist.SongIds) != 1 || p.Playlist.SongIds[0] != ids[0] {
		t.Errorf("playlist songIds %v", p.Playlist.SongIds)
	}
	var sr struct{ Songs struct{ Total int } }
	e.do("GET", "/api/v1/search?q=wacken&types=song", "", 200, &sr)
	if sr.Songs.Total != 0 {
		t.Error("search finds a hidden song")
	}
	if e.song(ids[3], &struct{}{}) {
		t.Error("a hidden song is a live song")
	}

	// The admin page still shows them, dimmed.
	_, page = c.get("/albums/" + albumID)
	if !strings.Contains(page, "2 hidden from apps") || strings.Count(page, `class="hiddentrack"`) != 2 {
		t.Errorf("album page after hiding: %s", page)
	}

	// Hiding everything is refused; choosing shows one again with its id.
	if res := c.post("/albums/"+albumID+"/tracks", url.Values{"do": {"choose"}}); !strings.Contains(res.Header.Get("Location"), "bad=1") {
		t.Errorf("hiding all not refused: %s", res.Header.Get("Location"))
	}
	c.post("/albums/"+albumID+"/tracks", url.Values{"do": {"choose"}, "show": {ids[0], ids[1], ids[2], ids[3]}})
	_, seen = e.sync(cursor, "500")
	if !strings.Contains(strings.Join(seen, "\n"), "upsert song "+ids[3]) {
		t.Errorf("shown again: %v", seen)
	}
	e.do("GET", "/api/v1/playlists/"+pl.ID+"?include=songs", "", 200, &p)
	if len(p.Playlist.SongIds) != 2 {
		t.Errorf("playlist after showing again: %v", p.Playlist.SongIds)
	}
}
