package httpapi

import (
	"strings"
	"testing"
)

// BP-CONN-28: Albums in live REST answers carry progress and the caller's point; an album list's ETag leaves the
// point out, so a moved point keeps cached pages valid, while a progress change does not.
func TestAPIAlbumProgressAndListETag(t *testing.T) {
	e := newAPI(t)
	album := e.albumID("First")
	if _, err := e.st.W.Exec("INSERT INTO user_albums(user_id, album_id, last_started_at, ud_seq) VALUES('u_1', ?, 1000, 1)", album); err != nil {
		t.Fatal(err)
	}
	var songs struct{ Songs []struct{ ID string } }
	e.do("GET", "/api/v1/albums/"+album+"?include=songs", "", 200, &songs)
	if _, err := e.st.W.Exec("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at) "+
		"SELECT id, 'album', ?, ?, 0, 1000, 1 FROM users", album, songs.Songs[0].ID); err != nil {
		t.Fatal(err)
	}
	type item struct {
		ID       string
		Progress *string
		Resume   *struct{ PositionMs int64 }
	}
	var one struct{ Album item }
	e.do("GET", "/api/v1/albums/"+album, "", 200, &one)
	if one.Album.Progress == nil || *one.Album.Progress != "unfinished" || one.Album.Resume == nil || one.Album.Resume.PositionMs != 1000 {
		t.Fatalf("GET album: %+v", one.Album)
	}
	for _, path := range []string{"/api/v1/albums?sort=recent", "/api/v1/albums?sort=name", "/api/v1/albums?sort=recent&fields=name,resume"} {
		e.st.W.Exec("UPDATE resume_points SET position_ms = 1000")
		var a, b struct{ Items []item }
		w1 := e.do("GET", path, "", 200, &a)
		e.st.W.Exec("UPDATE resume_points SET position_ms = 2000")
		w2 := e.do("GET", path, "", 200, &b)
		if w1.Header().Get("ETag") != w2.Header().Get("ETag") || !strings.HasPrefix(w1.Header().Get("ETag"), `W/"`) {
			t.Errorf("%s: the ETag moved with the point, or is not weak: %s", path, w1.Header().Get("ETag"))
		}
		var got int64
		for _, it := range b.Items {
			if it.ID == album && it.Resume != nil {
				got = it.Resume.PositionMs
			}
		}
		if got != 2000 {
			t.Errorf("%s: the body has the old point (%d)", path, got)
		}
		e.do("GET", path, "", 304, nil, "If-None-Match", w1.Header().Get("ETag"))
	}
	// Progress is in the ETag: the point goes (finished after a listen), the page changes.
	w1 := e.do("GET", "/api/v1/albums?sort=recent", "", 200, nil)
	e.st.W.Exec("DELETE FROM resume_points")
	e.st.W.Exec("UPDATE user_albums SET last_listened_at = 2000 WHERE user_id = 'u_1' AND album_id = ?", album)
	w2 := e.do("GET", "/api/v1/albums?sort=recent", "", 200, nil)
	if w1.Header().Get("ETag") == w2.Header().Get("ETag") {
		t.Fatal("the ETag kept a progress change")
	}
}
