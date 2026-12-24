package httpapi

import (
	"strings"
	"testing"

	"segno/internal/catalog"
)

// BP-LIST-03: GET /songs?ids= answers the songs asked for, in the order asked, each once; unknown ids are left out;
// no ids is 400, more than limits.pageSize is 413.
func TestSongsByID(t *testing.T) {
	e := newAPI(t)
	var obj struct{ Songs []catalog.Song }
	var page catalog.Page
	e.do("GET", "/api/v1/albums?letter=F&fields=name", "", 200, &page)
	e.do("GET", "/api/v1/albums/"+page.Items[0].(map[string]any)["id"].(string)+"?include=songs", "", 200, &obj)
	if len(obj.Songs) != 2 {
		t.Fatalf("album songs %d", len(obj.Songs))
	}
	a, b := obj.Songs[0].ID, obj.Songs[1].ID
	var got struct{ Items []catalog.Song }
	e.do("GET", "/api/v1/songs?ids="+b+",so_unknown,"+a+","+b, "", 200, &got)
	if len(got.Items) != 2 || got.Items[0].ID != b || got.Items[1].ID != a || got.Items[0].Title == "" {
		t.Fatalf("songs = %+v", got.Items)
	}
	e.do("GET", "/api/v1/songs?ids=so_unknown", "", 200, &got)
	if got.Items == nil || len(got.Items) != 0 {
		t.Fatalf("only unknown ids: %+v", got.Items)
	}
	var sel struct{ Items []map[string]any }
	e.do("GET", "/api/v1/songs?ids="+a+"&fields=title", "", 200, &sel)
	if len(sel.Items) != 1 || len(sel.Items[0]) != 2 || sel.Items[0]["id"] != a || sel.Items[0]["title"] == nil {
		t.Fatalf("fields=title: %v", sel.Items)
	}
	e.do("GET", "/api/v1/songs", "", 400, nil)
	e.do("GET", "/api/v1/songs?ids="+strings.Repeat(a+",", catalog.PageSize+1), "", 413, nil)
}
