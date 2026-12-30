package httpapi

import (
	"testing"

	"segno/internal/catalog"
)

// Auto-DJ (REQ-DJ-01, BP-DJ-01): happy path over HTTP, with goldens for the two new shapes.
func TestAPIAutoDJ(t *testing.T) {
	e := newAPI(t)
	var albums struct{ Items []catalog.Album }
	e.do("GET", "/api/v1/albums?sort=name&limit=100", "", 200, &albums)
	byName := map[string]string{}
	for _, a := range albums.Items {
		byName[a.Name] = a.ID
	}
	double, first := byName["Double"], byName["First"]
	e.do("PUT", "/api/v1/albums/"+double+"/rating", `{"rating":5}`, 200, nil)

	checkGoldenRec(t, e.req("GET", "/api/v1/autodj/stations", ""), "autodj_stations", nil)

	// The station's pick is Segno's own (POST /autodj/{station}/next is gone with Segno Connect; Segno refills).
	next := e.next("liked", nil, "")
	if next.Album.ID != double || len(next.Songs) != 2 || *next.Songs[0].Disc != 1 || *next.Songs[1].Disc != 2 {
		t.Fatalf("liked: %s %+v", next.Album.Name, next.Songs)
	}
	// The only liked album is in the queue: Liked plays a random other album (BP-DJ-01).
	if next = e.next("liked", []string{double}, ""); next.Album.ID == double {
		t.Fatal("liked fallback picked an excluded album")
	}
	// An explicit skip is recorded; with nothing else liked the fallback still offers it.
	e.next("liked", nil, double)
	var skips int
	if err := e.st.R.QueryRow("SELECT count(*) FROM autodj_served WHERE album_id = ? AND skipped_at IS NOT NULL", double).Scan(&skips); err != nil || skips != 1 {
		t.Fatalf("skips %d %v", skips, err)
	}
	// Calm and Energy by dislikes (§10.1): untagged and not judged yet, both albums are calm and the 5★ one is
	// also energy; a Calm dislike leaves Double on Energy only.
	e.do("PUT", "/api/v1/albums/"+first+"/rating", `{"rating":3}`, 200, nil)
	e.do("PUT", "/api/v1/autodj/calm/dislikes/"+double, "", 204, nil)
	if next = e.next("energy", nil, ""); next.Album.ID != double {
		t.Fatalf("energy: %s", next.Album.Name)
	}
	if next = e.next("calm", nil, ""); next.Album.ID != first {
		t.Fatalf("calm: %s", next.Album.Name)
	}
	for _, old := range []string{"workout", "work", "occasional"} { // stations that do not exist
		e.do("PUT", "/api/v1/autodj/"+old+"/dislikes/"+first, "", 404, nil)
		e.do("POST", "/api/v1/live/command", `{"action":"load","stationId":"`+old+`"}`, 404, nil)
	}

	// DJ queues are normal queues in GET /queues carrying their station name; each load {stationId} starts a fresh
	// DJ queue (unless that station is already live and playing), and switching back to an earlier DJ queue continues it.
	e.do("GET", "/api/v1/autodj/queue", "", 404, nil)
	type start struct {
		Live struct {
			ActivePlayer *struct{ DeviceID string }
			Queue        struct {
				ID, Name, Station string
				Version           int
				ItemCount         int
			}
		}
	}
	var a1, a2, a3 start
	e.do("POST", "/api/v1/live/command", `{"action":"load","stationId":"liked"}`, 200, &a1)
	e.do("POST", "/api/v1/live/command", `{"action":"load","stationId":"calm"}`, 200, &a2)
	if a1.Live.ActivePlayer == nil || a1.Live.Queue.Station != "liked" || a1.Live.Queue.Name != "Liked" || a1.Live.Queue.ItemCount == 0 ||
		a2.Live.Queue.ID == a1.Live.Queue.ID || a2.Live.Queue.Station != "calm" || a2.Live.Queue.Name != "Calm" {
		t.Fatalf("station starts: %+v then %+v", a1, a2)
	}
	// Starting Liked again creates a fresh DJ queue; earlier DJ queues stay visible in GET /queues.
	e.do("POST", "/api/v1/live/command", `{"action":"load","stationId":"liked"}`, 200, &a3)
	if a3.Live.Queue.ID == a1.Live.Queue.ID || a3.Live.Queue.Station != "liked" {
		t.Fatalf("liked again should create fresh queue: %+v, first %+v", a3, a1)
	}
	// skipAlbum works on a station queue.
	e.do("POST", "/api/v1/live/command", `{"action":"skipAlbum"}`, 200, nil)
	ids := func(path string) map[string]bool {
		var list struct{ Items []struct{ ID string } }
		e.do("GET", path, "", 200, &list)
		m := map[string]bool{}
		for _, q := range list.Items {
			m[q.ID] = true
		}
		return m
	}
	if l := ids("/api/v1/queues"); !l[a1.Live.Queue.ID] || !l[a2.Live.Queue.ID] || !l[a3.Live.Queue.ID] {
		t.Fatalf("GET /queues missing DJ queues: %v", l)
	}
	if l := ids("/api/v1/queues?station=all"); !l[a1.Live.Queue.ID] || !l[a2.Live.Queue.ID] || !l[a3.Live.Queue.ID] {
		t.Fatalf("GET /queues?station=all missing DJ queues: %v", l)
	}
	e.do("GET", "/api/v1/queues?station=liked", "", 400, nil)
}

type djNext struct {
	Album *catalog.Album
	Songs []*catalog.Song
}

// next is the station's pick (Segno's own AutoDJNext).
func (e *apiEnv) next(station string, exclude []string, skipped string) djNext {
	e.t.Helper()
	var uid string
	e.st.R.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid)
	a, songs, err := e.play.AutoDJNext(e.t.Context(), uid, station, exclude, skipped)
	if err != nil {
		e.t.Fatalf("next %s: %v", station, err)
	}
	return djNext{a, songs}
}

// Per-station dislikes (autodj 3, §10.1): PUT and DELETE /autodj/{station}/dislikes/{album} are 204; a
// disliked album is never picked on that station, still on another; GET /albums/{id} lists dislikedStations.
func TestAPIAutoDJDislikes(t *testing.T) {
	e := newAPI(t)
	var albums struct{ Items []catalog.Album }
	e.do("GET", "/api/v1/albums?sort=name&limit=100", "", 200, &albums)
	byName := map[string]string{}
	for _, a := range albums.Items {
		byName[a.Name] = a.ID
	}
	double := byName["Double"]
	e.do("PUT", "/api/v1/albums/"+double+"/rating", `{"rating":5}`, 200, nil) // the only Liked album; also Unlistened none

	checkGoldenRec(t, e.req("PUT", "/api/v1/autodj/liked/dislikes/"+double, ""), "autodj_dislike_put", nil)
	e.do("PUT", "/api/v1/autodj/liked/dislikes/"+double, "", 204, nil) // idempotent
	fb := e.next("liked", nil, "")                                     // its one album is disliked: a random album instead
	if fb.Album.ID == "" {
		t.Fatal("liked fallback: no album")
	}
	var page struct {
		DislikedStations []string `json:"dislikedStations"`
	}
	e.do("GET", "/api/v1/albums/"+double, "", 200, &page)
	if len(page.DislikedStations) != 1 || page.DislikedStations[0] != "liked" {
		t.Fatalf("dislikedStations %v", page.DislikedStations)
	}
	rec := e.req("GET", "/api/v1/albums/"+double+"?fields=id,name", "")
	rec.Header().Del("ETag") // a hash over the random album id
	checkGoldenRec(t, rec, "album_disliked", map[string]string{double: "al_DOUBLE"})

	checkGoldenRec(t, e.req("DELETE", "/api/v1/autodj/liked/dislikes/"+double, ""), "autodj_dislike_delete", nil)
	if next := e.next("liked", nil, ""); next.Album.ID != double {
		t.Fatalf("after undo: %s", next.Album.ID)
	}
	var n int
	if e.st.R.QueryRow("SELECT count(*) FROM autodj_dislikes").Scan(&n); n != 0 {
		t.Fatalf("%d dislikes after undo", n)
	}
	e.do("PUT", "/api/v1/autodj/workout/dislikes/"+double, "", 404, nil) // unknown station
	e.do("DELETE", "/api/v1/autodj/nope/dislikes/"+double, "", 404, nil)
	e.do("PUT", "/api/v1/autodj/liked/dislikes/al_nope", "", 404, nil) // unknown album
}
