package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"

	"segno/internal/catalog"
)

// Album page: the sidecar's tags are the genres, one list of genre: search links; no Sound or Browse
// tags card, and no Auto-DJ badge or card.
func TestAlbumPageGenres(t *testing.T) {
	e := newAPI(t)
	var albums struct{ Items []catalog.Album }
	e.do("GET", "/api/v1/albums?sort=name&limit=100", "", 200, &albums)
	id := albums.Items[0].ID
	e.st.W.Exec(`UPDATE albums SET doc = json_set(doc, '$.genres', json('["Post-Rock"]'), '$.tags', json('["Post-Rock"]'))`)
	e.do("PUT", "/api/v1/albums/"+id+"/rating", `{"rating":3}`, 200, nil)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	_, body := adminClient(t, srv).get("/albums/" + id)
	if !strings.Contains(body, `<a class="gtag" href="/?q=genre%3APost-Rock">Post-Rock</a>`) {
		t.Fatal("no genre link")
	}
	// No Auto-DJ on the album page: no station badge, no dislike card.
	for _, gone := range []string{"Plays on Work", "Auto-DJ", "Dislike on", "<h3>Sound</h3>", "Browse tags"} {
		if strings.Contains(body, gone) {
			t.Fatalf("album page: %q should be gone", gone)
		}
	}
}
