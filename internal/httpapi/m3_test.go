package httpapi

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
)

// An offline batch with a skewed clock lands correctly (§9.2).

func TestAPIPlaysSkewedClock(t *testing.T) {
	e := newAPI(t)
	e.longSongs()
	ids := e.songIDs("First")
	so := ids[0]
	// The device clock is 2 h behind; the track ended 1 h ago by that clock.
	devNow := e.now.Add(-2 * time.Hour)
	played := devNow.Add(-time.Hour)
	body := `{"clientNow":"` + FormatTime(devNow) + `","plays":[
		{"playId":"p1","songId":"` + so + `","clientPlayedAt":"` + FormatTime(played) + `","playedMs":150000},
		{"playId":"p2","songId":"` + so + `","clientPlayedAt":"` + FormatTime(played.Add(time.Minute)) + `","playedMs":150000},
		{"playId":"p3","songId":"so_unknown","clientPlayedAt":"` + FormatTime(played) + `"},
		{"playId":"p4","songId":"` + so + `","clientPlayedAt":"` + FormatTime(devNow.AddDate(-2, 0, 0)) + `"}]}`
	var res struct {
		Accepted, Duplicates int
		Rejected             []map[string]string
	}
	e.do("POST", "/api/v1/plays", body, 200, &res)
	if res.Accepted != 2 || res.Duplicates != 0 || len(res.Rejected) != 2 || res.Rejected[0]["code"] != "unknown_song" ||
		res.Rejected[1]["code"] != "too_old" {
		t.Fatalf("upload %+v", res)
	}
	// Re-sent after a lost response: all duplicates.
	e.do("POST", "/api/v1/plays", body, 200, &res)
	if res.Accepted != 0 || res.Duplicates != 2 {
		t.Fatalf("re-send %+v", res)
	}
	// A device clock ahead: a play "in the future" is clamped to the receipt time.
	fast := `{"clientNow":"` + FormatTime(e.now.Add(time.Hour)) + `","plays":[{"playId":"p5","songId":"` + ids[1] +
		`","clientPlayedAt":"` + FormatTime(e.now.Add(3*time.Hour)) + `","playedMs":150000}]}`
	e.do("POST", "/api/v1/plays", fast, 200, &res)
	var s2 catalog.Song
	e.song(ids[1], &s2)
	if s2.LastPlayedAt == nil || *s2.LastPlayedAt != FormatTime(e.now) {
		t.Fatalf("future play not clamped: %v", s2.LastPlayedAt)
	}
	var s catalog.Song
	e.song(so, &s)
	var ar struct{ Artist catalog.Artist }
	e.do("GET", "/api/v1/artists/"+s.Artists[0].ID, "", 200, &ar)
	if ar.Artist.PlayCount < 2 {
		t.Fatalf("artist playCount %d", ar.Artist.PlayCount)
	}
	want := FormatTime(e.now.Add(-time.Hour + time.Minute)) // server time, not the device's
	if s.PlayCount != 2 || s.LastPlayedAt == nil || *s.LastPlayedAt != want {
		t.Fatalf("song playCount %d lastPlayedAt %v, want 2 %s", s.PlayCount, s.LastPlayedAt, want)
	}
	var a struct{ Album catalog.Album }
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if a.Album.PlayCount != 1 { // listens: the median of the songs' counts (two plays of one song, one of the other)
		t.Fatalf("album playCount %d", a.Album.PlayCount)
	}
	// The counts arrive in the feed as userdata.
	_, seen := e.sync("", "500")
	if !strings.Contains(strings.Join(seen, "\n"), "upsert userdata song:"+so) {
		t.Fatal("no userdata change in the feed")
	}
}

// Album plays from coverage (BP-CONN-31): one track played several times is no album play, every track once is one,
// an upload sends the album's userdata.updated-worthy change to the feed, and nothing recounts it at startup.
func TestAPIAlbumPlaysFromCoverage(t *testing.T) {
	e := newAPI(t)
	e.longSongs()
	ids := e.songIDs("First")
	if len(ids) < 2 || len(ids) > 3 {
		t.Fatalf("album First has %d songs, want 2 or 3", len(ids))
	}
	var plays []string
	for i := range 3 { // the first track three times
		plays = append(plays, `{"playId":"a`+strconv.Itoa(i)+`","songId":"`+ids[0]+`","clientPlayedAt":"`+FormatTime(e.now.Add(-time.Duration(3-i)*time.Hour))+`","playedMs":150000}`)
	}
	e.do("POST", "/api/v1/plays", `{"clientNow":"`+FormatTime(e.now)+`","plays":[`+strings.Join(plays, ",")+`]}`, 200, nil)
	var s catalog.Song
	e.song(ids[0], &s)
	var a struct{ Album catalog.Album }
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if s.PlayCount != 3 || a.Album.PlayCount != 0 || a.Album.LastPlayedAt == nil || a.Album.LastListenedAt != nil {
		t.Fatalf("song %d album %d lastPlayed %v lastListened %v, want 3, 0, set, null", s.PlayCount, a.Album.PlayCount,
			a.Album.LastPlayedAt, a.Album.LastListenedAt)
	}
	// The other tracks once (an hour ago, after the repeats): one pass, one album play.
	cursor, _ := e.sync("", "500")
	plays = nil
	for i, id := range ids[1:] {
		plays = append(plays, `{"playId":"b`+strconv.Itoa(i)+`","songId":"`+id+`","clientPlayedAt":"`+FormatTime(e.now.Add(-time.Hour+time.Duration(i)*time.Minute))+`","playedMs":150000}`)
	}
	e.do("POST", "/api/v1/plays", `{"clientNow":"`+FormatTime(e.now)+`","plays":[`+strings.Join(plays, ",")+`]}`, 200, nil)
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if a.Album.PlayCount != 1 || a.Album.LastListenedAt == nil {
		t.Fatalf("album playCount %d lastListened %v after a full pass, want 1, set", a.Album.PlayCount, a.Album.LastListenedAt)
	}
	if _, seen := e.sync(cursor, "500"); !strings.Contains(strings.Join(seen, "\n"), "upsert userdata album:"+s.AlbumID) {
		t.Fatalf("album play not in the feed: %v", seen)
	}
	// A stored count is never recounted (the median rule's recounts are gone): a later song play only adds.
	if _, err := e.st.W.Exec("UPDATE user_albums SET play_count = 99 WHERE user_id = 'u_1' AND album_id = ?", s.AlbumID); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/api/v1/plays", `{"clientNow":"`+FormatTime(e.now)+`","plays":[{"playId":"c0","songId":"`+ids[0]+
		`","clientPlayedAt":"`+FormatTime(e.now.Add(-10*time.Minute))+`","playedMs":150000}]}`, 200, nil)
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if a.Album.PlayCount != 99 {
		t.Fatalf("album playCount %d, want 99 kept", a.Album.PlayCount)
	}
}

// The plays upload result golden (ADR-05).
func TestAPIPlaysGolden(t *testing.T) {
	e := newAPI(t)
	ids := e.songIDs("First")
	var so catalog.Song
	e.song(ids[1], &so)
	e.longSongs()
	repl := map[string]string{ids[0]: "so_A", ids[1]: "so_B", so.AlbumID: "al_1"}
	if so.Cover != nil {
		repl[so.Cover.ID] = "cv_1"
	}
	rec := e.req("POST", "/api/v1/plays", `{"clientNow":"`+FormatTime(e.now)+`","plays":[{"playId":"p1","songId":"`+ids[0]+
		`","clientPlayedAt":"`+FormatTime(e.now)+`","playedMs":150000}]}`)
	checkGoldenRec(t, rec, "plays_result", repl)
}

// longSongs makes the synthetic songs 200 s long, so plays pass the play rule (half the song or 4 min, songs over
// 30 s; contract §7.9.13).
func (e *apiEnv) longSongs() {
	e.t.Helper()
	if _, err := e.st.W.Exec("UPDATE songs SET duration_ms = 200000"); err != nil {
		e.t.Fatal(err)
	}
}

// playlist creates a playlist of ids and returns its id.
func (e *apiEnv) playlist(name string, ids []string) string {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"name": name, "songIds": ids})
	var p struct{ ID string }
	e.do("POST", "/api/v1/playlists", string(b), 201, &p)
	return p.ID
}

// BP-Q-04: a queue loaded from a playlist carries its playlistId through edits and the playlist's deletion; one
// loaded from an album or songs has none.
func TestAPIQueuePlaylistID(t *testing.T) {
	e := newAPI(t)
	ids := e.songIDs("First")
	pl := e.playlist("Road", ids)
	type live struct {
		Queue map[string]any
	}
	var l live
	e.do("POST", "/api/v1/live/command", `{"action":"load","playlistId":"`+pl+`","target":"here"}`, 202, nil)
	e.do("GET", "/api/v1/live", "", 200, &l)
	if l.Queue["playlistId"] != pl || l.Queue["name"] != "Road" {
		t.Fatalf("playlist queue %v", l.Queue)
	}
	e.do("POST", "/api/v1/live/edit", `{"op":"append","songIds":["`+ids[0]+`"]}`, 200, nil)
	var again live
	e.do("GET", "/api/v1/live", "", 200, &again)
	if again.Queue["playlistId"] != pl {
		t.Fatalf("after an edit %v", again.Queue)
	}
	var qs struct{ Items []map[string]any }
	e.do("GET", "/api/v1/queues", "", 200, &qs)
	if len(qs.Items) != 1 || qs.Items[0]["playlistId"] != pl {
		t.Fatalf("summaries %v", qs.Items)
	}
	e.do("DELETE", "/api/v1/playlists/"+pl, "", 204, nil, "If-Match", `"1"`)
	var deleted live
	e.do("GET", "/api/v1/live", "", 200, &deleted)
	if deleted.Queue["playlistId"] != pl {
		t.Fatalf("after the playlist's deletion %v", deleted.Queue)
	}
	for _, load := range []string{`"songIds":["` + ids[0] + `"]`, `"albumId":"` + e.albumID("First") + `"`} {
		e.do("POST", "/api/v1/live/command", `{"action":"load",`+load+`,"target":"here"}`, 202, nil)
		var other live
		e.do("GET", "/api/v1/live", "", 200, &other)
		if _, ok := other.Queue["playlistId"]; ok {
			t.Fatalf("load {%s} queue %v", load, other.Queue)
		}
	}
}
