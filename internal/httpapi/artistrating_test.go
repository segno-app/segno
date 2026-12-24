package httpapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	"segno/internal/synthlib"
)

// artistRating is the part of the Artist object BP-RATE-01 adds; MeanRating is raw so a test can tell null from 0.
type artistRating struct {
	ID         string
	MeanRating json.RawMessage
	RatedCount *int
}

// An artist's mean rating in the API (BP-RATE-01, REQ-LIB-03, api-v1 §4.5): the web artist page's numbers, on
// GET /artists/{id}, the artist list, search and batch, and in the change feed as the artist's user data when one of
// its own albums is rated.
func TestArtistMeanRating(t *testing.T) {
	e := newAPI(t)
	var albums []synthlib.Album
	for i, name := range []string{"One", "Two", "Three"} {
		albums = append(albums, synthlib.Album{Dir: "Rho/" + name, Tracks: []synthlib.Track{{File: "01 t.flac", Frequency: 700 + i*20,
			Tags: map[string]string{"ARTIST": "Rho", "ALBUMARTIST": "Rho", "ALBUM": "Rho " + name, "TITLE": name,
				"TRACKNUMBER": "1", "DATE": "2001"}}}})
	}
	if err := synthlib.Build(context.Background(), e.root, albums); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	rho, double := e.artistID("Rho"), e.albumID("Double")
	// Rho is also a guest on Beta's Double ("appears on"): its rating never counts for Rho.
	if _, err := e.st.W.Exec("INSERT INTO album_artists VALUES(?, ?, 2, 0, 'Rho')", double, rho); err != nil {
		t.Fatal(err)
	}
	get := func(path string) artistRating {
		t.Helper()
		var v struct{ Artist artistRating }
		e.do("GET", path, "", 200, &v)
		return v.Artist
	}
	check := func(where string, got artistRating, mean string, n int) {
		t.Helper()
		if string(got.MeanRating) != mean || got.RatedCount == nil || *got.RatedCount != n {
			c := -1
			if got.RatedCount != nil {
				c = *got.RatedCount
			}
			t.Errorf("%s: meanRating %s ratedCount %d, want %s %d", where, got.MeanRating, c, mean, n)
		}
	}
	check("unrated", get("/api/v1/artists/"+rho), "null", 0)

	for _, a := range []struct{ id, rating string }{{e.albumID("Rho One"), "4"}, {e.albumID("Rho Two"), "5"}, {double, "1"}} {
		e.do("PUT", "/api/v1/albums/"+a.id+"/rating", `{"rating":`+a.rating+`}`, 200, nil)
	}
	check("GET /artists/{id}", get("/api/v1/artists/"+rho), "4.5", 2)
	check("Beta", get("/api/v1/artists/"+e.artistID("Beta")), "1", 1)

	var list struct{ Items []artistRating }
	e.do("GET", "/api/v1/artists?limit=100", "", 200, &list)
	found := false
	for _, a := range list.Items {
		if a.ID == rho {
			found = true
			check("GET /artists", a, "4.5", 2)
		}
		if a.MeanRating == nil || a.RatedCount == nil {
			t.Errorf("GET /artists: %s without meanRating/ratedCount", a.ID)
		}
	}
	if !found {
		t.Fatal("Rho not in GET /artists")
	}
	var search struct {
		Artists struct{ Items []artistRating }
	}
	e.do("GET", "/api/v1/search?q=rho&types=artist", "", 200, &search)
	if len(search.Artists.Items) != 1 {
		t.Fatalf("search: %+v", search)
	}
	check("search", search.Artists.Items[0], "4.5", 2)

	// The web artist page shows the same numbers.
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	res, err := adminClient(t, srv).Get(srv.URL + "/artists/" + rho)
	if err != nil {
		t.Fatal(err)
	}
	page, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if !strings.Contains(string(page), `4.5</b><span>mean rating (2 rated)`) {
		t.Errorf("web artist page does not show 4.5 over 2 rated albums")
	}

	// The feed: rating one of Rho's own albums sends Rho's user data with the new mean; a guest album's rating does not.
	// Rho Three has a second album artist, Alpha: both come, each with its own mean.
	alpha, three := e.artistID("Alpha"), e.albumID("Rho Three")
	if _, err := e.st.W.Exec("INSERT INTO album_artists VALUES(?, ?, 1, 1, 'Alpha')", three, alpha); err != nil {
		t.Fatal(err)
	}
	cursor, _ := e.sync("", "500")
	e.do("PUT", "/api/v1/albums/"+three+"/rating", `{"rating":4}`, 200, nil)
	var p feedPage
	e.do("GET", "/api/v1/library/changes?limit=500&cursor="+cursor, "", 200, &p)
	var ud, udAlpha *artistRating
	for _, c := range p.Changes {
		if c.Type == "userdata" && (c.ID == "artist:"+rho || c.ID == "artist:"+alpha) {
			v := &artistRating{}
			if err := json.Unmarshal(c.Data, v); err != nil {
				t.Fatal(err)
			}
			if c.ID == "artist:"+rho {
				ud = v
			} else {
				udAlpha = v
			}
		}
		if c.Type == "artist" {
			t.Errorf("a rating sent the artist as content: %s", c.ID)
		}
	}
	if ud == nil {
		t.Fatalf("no userdata artist:%s after rating its album: %+v", rho, p.Changes)
	}
	check("feed userdata", *ud, "4.3", 3)
	if udAlpha == nil {
		t.Fatalf("no userdata artist:%s (second album artist) after the rating", alpha)
	}
	check("feed userdata, second album artist", *udAlpha, "4", 1)
	cursor = p.Cursor
	e.do("PUT", "/api/v1/albums/"+double+"/rating", `{"rating":2}`, 200, nil)
	e.do("GET", "/api/v1/library/changes?limit=500&cursor="+cursor, "", 200, &p)
	for _, c := range p.Changes {
		if c.ID == "artist:"+rho {
			t.Errorf("a guest album's rating sent Rho's user data")
		}
	}
	check("after", get("/api/v1/artists/"+rho), "4.3", 3)
}
