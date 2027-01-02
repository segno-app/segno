package httpapi

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
)

// Connect v2 song-end play uploads (POST /api/v1/plays), album plays from coverage, and queue playlistId.

func TestAPIPlaysDedupAndTimestamps(t *testing.T) {
	e := newAPI(t)
	e.longSongs()
	ids := e.songIDs("First")
	so := ids[0]
	played := e.now.Add(-time.Hour)
	body := `{"plays":[
		{"playInstanceId":"p1","songId":"` + so + `","playedAt":"` + FormatTime(played) + `"},
		{"playInstanceId":"p2","songId":"` + so + `","playedAt":"` + FormatTime(played.Add(time.Minute)) + `"},
		{"playInstanceId":"p3","songId":"so_unknown","playedAt":"` + FormatTime(played) + `"},
		{"playInstanceId":"p4","songId":"` + so + `","playedAt":"` + FormatTime(e.now.AddDate(-2, 0, 0)) + `"}]}`
	var res struct {
		Accepted []string `json:"accepted"`
	}
	e.do("POST", "/api/v1/plays", body, 200, &res)
	// p1, p2 (valid), p3 (unknown_song accepted to avoid infinite outbox retry); p4 too_old skipped.
	if len(res.Accepted) != 3 {
		t.Fatalf("upload %+v", res)
	}
	// Re-sent after lost response: idempotent, accepted again without double counting!
	e.do("POST", "/api/v1/plays", body, 200, &res)
	if len(res.Accepted) != 3 {
		t.Fatalf("re-send %+v", res)
	}

	// Future playedAt is clamped to receipt time.
	fast := `{"plays":[{"playInstanceId":"p5","songId":"` + ids[1] + `","playedAt":"` + FormatTime(e.now.Add(3*time.Hour)) + `"}]}`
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
	want := FormatTime(played.Add(time.Minute))
	if s.PlayCount != 2 || s.LastPlayedAt == nil || *s.LastPlayedAt != want {
		t.Fatalf("song playCount %d lastPlayedAt %v, want 2 %s", s.PlayCount, s.LastPlayedAt, want)
	}
	var a struct{ Album catalog.Album }
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if a.Album.PlayCount != 1 {
		t.Fatalf("album playCount %d", a.Album.PlayCount)
	}
	_, seen := e.sync("", "500")
	if !strings.Contains(strings.Join(seen, "\n"), "upsert userdata song:"+so) {
		t.Fatal("no userdata change in the feed")
	}
}

func TestAPIAlbumPlaysFromCoverage(t *testing.T) {
	e := newAPI(t)
	e.longSongs()
	ids := e.songIDs("First")
	if len(ids) < 2 || len(ids) > 3 {
		t.Fatalf("album First has %d songs, want 2 or 3", len(ids))
	}
	var plays []string
	for i := range 3 {
		plays = append(plays, `{"playInstanceId":"a`+strconv.Itoa(i)+`","songId":"`+ids[0]+`","playedAt":"`+FormatTime(e.now.Add(-time.Duration(3-i)*time.Hour))+`"}`)
	}
	e.do("POST", "/api/v1/plays", `{"plays":[`+strings.Join(plays, ",")+`]}`, 200, nil)
	var s catalog.Song
	e.song(ids[0], &s)
	var a struct{ Album catalog.Album }
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if s.PlayCount != 3 || a.Album.PlayCount != 0 || a.Album.LastPlayedAt == nil || a.Album.LastListenedAt != nil {
		t.Fatalf("song %d album %d lastPlayed %v lastListened %v, want 3, 0, set, null", s.PlayCount, a.Album.PlayCount,
			a.Album.LastPlayedAt, a.Album.LastListenedAt)
	}
	cursor, _ := e.sync("", "500")
	plays = nil
	for i, id := range ids[1:] {
		plays = append(plays, `{"playInstanceId":"b`+strconv.Itoa(i)+`","songId":"`+id+`","playedAt":"`+FormatTime(e.now.Add(-time.Hour+time.Duration(i)*time.Minute))+`"}`)
	}
	e.do("POST", "/api/v1/plays", `{"plays":[`+strings.Join(plays, ",")+`]}`, 200, nil)
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if a.Album.PlayCount != 1 || a.Album.LastListenedAt == nil {
		t.Fatalf("album playCount %d lastListened %v after full pass, want 1, set", a.Album.PlayCount, a.Album.LastListenedAt)
	}
	if _, seen := e.sync(cursor, "500"); !strings.Contains(strings.Join(seen, "\n"), "upsert userdata album:"+s.AlbumID) {
		t.Fatalf("album play not in the feed: %v", seen)
	}
	if _, err := e.st.W.Exec("UPDATE user_albums SET play_count = 99 WHERE user_id = 'u_1' AND album_id = ?", s.AlbumID); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/api/v1/plays", `{"plays":[{"playInstanceId":"c0","songId":"`+ids[0]+`","playedAt":"`+FormatTime(e.now.Add(-10*time.Minute))+`"}]}`, 200, nil)
	e.do("GET", "/api/v1/albums/"+s.AlbumID, "", 200, &a)
	if a.Album.PlayCount != 99 {
		t.Fatalf("album playCount %d, want 99 kept", a.Album.PlayCount)
	}
}

func (e *apiEnv) longSongs() {
	e.t.Helper()
	if _, err := e.st.W.Exec("UPDATE songs SET duration_ms = 200000"); err != nil {
		e.t.Fatal(err)
	}
}

func (e *apiEnv) playlist(name string, ids []string) string {
	e.t.Helper()
	b, _ := json.Marshal(map[string]any{"name": name, "songIds": ids})
	var p struct{ ID string }
	e.do("POST", "/api/v1/playlists", string(b), 201, &p)
	return p.ID
}

func TestAPIQueuePlaylistID(t *testing.T) {
	e := newAPI(t)
	ids := e.songIDs("First")
	pl := e.playlist("Road", ids)
	type live struct {
		Queue map[string]any
	}
	var l live
	e.do("POST", "/api/v1/live/command", `{"action":"load","playlistId":"`+pl+`","targetHere":true}`, 200, nil)
	e.do("GET", "/api/v1/live", "", 200, &l)
	if l.Queue["playlistId"] != pl || l.Queue["name"] != "Road" {
		t.Fatalf("playlist queue %v", l.Queue)
	}
	var qs struct{ Items []map[string]any }
	e.do("GET", "/api/v1/queues", "", 200, &qs)
	if len(qs.Items) != 1 || qs.Items[0]["playlistId"] != pl {
		t.Fatalf("summaries %v", qs.Items)
	}
	e.do("DELETE", "/api/v1/playlists/"+pl, "", 204, nil)
	var deleted live
	e.do("GET", "/api/v1/live", "", 200, &deleted)
	if deleted.Queue["playlistId"] != pl {
		t.Fatalf("after playlist deletion %v", deleted.Queue)
	}
	e.do("POST", "/api/v1/live/command", `{"action":"edit_insert","at":"end","songIds":["`+ids[0]+`"]}`, 200, nil)
	var again live
	e.do("GET", "/api/v1/live", "", 200, &again)
	if _, ok := again.Queue["playlistId"]; ok {
		t.Fatalf("after edit_insert playlistId should be cleared: %v", again.Queue)
	}
	qs.Items = nil
	e.do("GET", "/api/v1/queues", "", 200, &qs)
	if len(qs.Items) != 1 {
		t.Fatalf("summaries after edit_insert %v", qs.Items)
	}
	if _, ok := qs.Items[0]["playlistId"]; ok {
		t.Fatalf("summary playlistId should be cleared after edit_insert: %v", qs.Items[0])
	}
	for _, load := range []string{`"songIds":["` + ids[0] + `"]`, `"albumId":"` + e.albumID("First") + `"`} {
		e.do("POST", "/api/v1/live/command", `{"action":"load",`+load+`,"targetHere":true}`, 200, nil)
		var other live
		e.do("GET", "/api/v1/live", "", 200, &other)
		if _, ok := other.Queue["playlistId"]; ok {
			t.Fatalf("load {%s} queue %v", load, other.Queue)
		}
	}
}
