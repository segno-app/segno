package playback

import (
	"database/sql"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
)

// Recently Played as album history (BP-CONN-28): album starts, points that never expire, the end of an
// album without a listen, listens, offline plays, the feed's resume items and resume.updated.

func (e *env) startedAt(table, id string) sql.NullInt64 {
	e.t.Helper()
	var v sql.NullInt64
	t := map[string]string{"albums": "user_albums WHERE user_id = 'u_1' AND album_id", "artists": "user_artists WHERE user_id = 'u_1' AND artist_id"}[table]
	if err := e.s.St.R.QueryRow("SELECT max(last_started_at) FROM "+t+" = ?", id).Scan(&v); err != nil {
		e.t.Fatal(err)
	}
	return v
}

// progress is the album's progress for u_1 as live REST answers give it, with its point ("" for null).
func (e *env) progress(album string) (string, *ResumePoint) {
	e.t.Helper()
	objs, err := e.s.Cat.Objects(e.ctx, "album", "u_1", []string{album})
	if err != nil || len(objs) != 1 {
		e.t.Fatalf("album %s: %v %v", album, objs, err)
	}
	live, err := e.s.LiveAlbums(e.ctx, "u_1", objs)
	if err != nil {
		e.t.Fatal(err)
	}
	la := live[0].(*LiveAlbum)
	if la.Progress == nil {
		return "", la.Resume
	}
	return *la.Progress, la.Resume
}

// A whole album in the queue is started once a song of it has 30 s heard: lastStartedAt of the album and its
// own artists, userdata.updated, and the point opens where it plays. Every further song start of the visit moves
// lastStartedAt; a playlist with a few of its songs starts nothing.
func TestAlbumStartAfter30s(t *testing.T) {
	e := newEnv(t)
	e.withCatalog() // al_1 = so_1, so_2, so_7
	e.s.St.W.Exec("INSERT INTO artists(id, name, sort_name, sort_key, letter, key, updated_at, changed_seq) VALUES('ar_a', 'A', 'A', x'00', 'A', 'a', 0, 1)")
	e.s.St.W.Exec("INSERT INTO album_artists VALUES('al_1', 'ar_a', 1, 0, 'A')")
	e.p.setOnline("phone")
	// A playlist with one song of al_1 and one of al_2: no album is started, however long it plays.
	r, lease := e.playing("phone", "so_1", "so_3")
	e.hear("phone", r.QueueID, lease, 0, 120000)
	if v := e.startedAt("albums", "al_1"); v.Valid {
		t.Fatalf("a partial album started: %v", v)
	}
	if p, _ := e.progress("al_1"); p != "" {
		t.Fatalf("never started: progress %q", p)
	}
	r, lease = e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.p.take()
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(20000))})
	if v := e.startedAt("albums", "al_1"); v.Valid || e.albumResume("al_1") != "" {
		t.Fatalf("started after 20 s: %v, point %q", v, e.albumResume("al_1"))
	}
	e.advance(10 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(30000))})
	first := e.startedAt("albums", "al_1")
	if !first.Valid || first.Int64 != e.s.Now().UnixMilli() {
		t.Fatalf("not started after 30 s: %v", first)
	}
	if got := e.albumResume("al_1"); got != "so_1@30000" {
		t.Fatalf("point after 30 s: %q", got)
	}
	if a := e.startedAt("artists", "ar_a"); a != first {
		t.Fatalf("artist lastStartedAt %v, want %v", a, first)
	}
	ev := e.p.take()
	var ud map[string]any
	for _, p := range ev {
		if m, ok := p.data.(map[string]any); ok && p.typ == "userdata.updated" && m["kind"] == "album" {
			ud = m
		}
	}
	if ud == nil || ud["id"] != "al_1" || ud["lastStartedAt"] != catalog.FormatTime(first.Int64) {
		t.Fatalf("userdata.updated %v", ud)
	}
	// It plays: progress playing, with its point.
	if p, pt := e.progress("al_1"); p != "playing" || pt == nil || pt.SongID != "so_1" {
		t.Fatalf("playing: %q %+v", p, pt)
	}
	// The next track: the point moves at once; lastStartedAt moves once that song has 30 s heard.
	e.advance(10 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if got := e.albumResume("al_1"); got != "so_2@0" {
		t.Fatalf("point after the track change: %q", got)
	}
	if v := e.startedAt("albums", "al_1"); v != first {
		t.Fatalf("lastStartedAt moved by the track change alone: %v", v)
	}
	e.hear("phone", q, lease, 0, 30000)
	if v := e.startedAt("albums", "al_1"); !v.Valid || v.Int64 <= first.Int64 {
		t.Fatalf("lastStartedAt after 30 s of the next song: %v (first %v)", v, first)
	}
	// Paused: no longer playing after the resume window; unfinished with its point.
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(40000))})
	e.advance(e.s.ResumeWindow + time.Minute)
	if p, pt := e.progress("al_1"); p != "unfinished" || pt == nil || pt.SongID != "so_2" || pt.PositionMs != 40000 {
		t.Fatalf("paused: %q %+v", p, pt)
	}
}

// Album start on Segno's own stop: 30 s heard, then a load replaces the queue before the next heartbeat; the start and the
// point are written from the settled tracking.
func TestAlbumStartOnSegnoStop(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3", "so_4")
	e.hb("phone", r.QueueID, lease, 20000)
	e.advance(15 * time.Second) // 35 s heard by the time Segno stops it
	_ = r
	e.playing("phone", "so_5", "so_6")
	if v := e.startedAt("albums", "al_2"); !v.Valid {
		t.Fatal("al_2 not started by the settled 35 s")
	}
	if got := e.albumResume("al_2"); !strings.HasPrefix(got, "so_3@") {
		t.Fatalf("point %q", got)
	}
}

// BP-CONN-32: an album point not written for 14 days expires, with resume.deleted and a feed delete;
// the album stays started and unfinished. One whose song the server forgot goes too.
func TestResumeAlbumPointExpiry(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	day := 24 * time.Hour
	old, recent := e.s.Now().Add(-15*day).UnixMilli(), e.s.Now().Add(-13*day).UnixMilli()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, last_started_at, ud_seq) VALUES('u_1', 'al_3', ?, 1) "+
		"ON CONFLICT DO UPDATE SET last_started_at = excluded.last_started_at", old)
	e.s.St.W.Exec("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at) "+
		"VALUES('u_1', 'album', 'al_1', 'so_2', 1, 0, ?), ('u_1', 'album', 'al_2', 'so_3', 0, 0, ?), "+
		"('u_1', 'album', 'al_3', 'so_5', 0, 0, ?)", recent, recent, old)
	e.p.take()
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.albumResume("al_1") == "" || e.albumResume("al_2") == "" || e.albumResume("al_3") != "" {
		t.Fatalf("13 days kept, 15 days gone: al_1 %q al_2 %q al_3 %q", e.albumResume("al_1"), e.albumResume("al_2"), e.albumResume("al_3"))
	}
	if !has(e.p.take(), "resume.deleted") {
		t.Fatal("no resume.deleted for the expired point")
	}
	if p, pt := e.progress("al_3"); p != "unfinished" || pt != nil {
		t.Fatalf("expired album: progress %q, point %+v", p, pt)
	}
	var logged int
	e.s.St.R.QueryRow("SELECT count(*) FROM resume_log WHERE user_id = 'u_1' AND target_id = 'al_3' AND seq > 0").Scan(&logged)
	if logged != 1 {
		t.Fatal("the expired point is not in the resume log")
	}
	// The now-playing album's point does not expire (resumed, not written yet).
	e.s.St.W.Exec("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at) "+
		"VALUES('u_1', 'album', 'al_3', 'so_5', 0, 0, ?)", old)
	e.p.setOnline("phone")
	e.playing("phone", "so_5", "so_6", "so_short")
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.albumResume("al_3") == "" {
		t.Fatal("the now-playing album's point expired")
	}
	e.s.St.W.Exec("DELETE FROM songs WHERE id = 'so_3'") // forgotten by the server
	e.p.take()
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.albumResume("al_2") != "" || e.albumResume("al_1") == "" {
		t.Fatal("prune kept the point of a forgotten song, or dropped the other")
	}
	if !has(e.p.take(), "resume.deleted") {
		t.Fatal("no resume.deleted")
	}
	var n int
	e.s.St.R.QueryRow("SELECT count(*) FROM resume_log WHERE user_id = 'u_1' AND target_id = 'al_2' AND seq > 0").Scan(&n)
	if n != 1 {
		t.Fatal("the pruned point is not in the resume log")
	}
}

// Leaving an album at its last track, not counted as a play, without an album play keeps the point at the last track (the album
// stays in Recently Played). An album play (BP-CONN-31) deletes the point, and progress is finished.
func TestAlbumEndWithoutListenKeepsPoint(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3", "so_4", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 60000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", q, lease, 0, 60000) // 120 s of 400 s
	e.advance(time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	if n, _ := e.listens("al_2"); n != 0 {
		t.Fatalf("a listen with 120 s of 400 s: %d", n)
	}
	if got := e.albumResume("al_2"); got != "so_4@0" {
		t.Fatalf("left at the end: point %q, want so_4@0", got)
	}
	if p, _ := e.progress("al_2"); p != "unfinished" {
		t.Fatalf("progress %q", p)
	}
	// al_1 with every track counted: an album play, no point, finished once it no longer plays.
	e.hear("phone", q, lease, 0, 180000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3)})
	e.hear("phone", q, lease, 0, 150000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(4)})
	e.hear("phone", q, lease, 0, 120000)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(200000)), Finished: true, Release: true})
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("al_1 listens %d", n)
	}
	if p, pt := e.progress("al_1"); p != "finished" || pt != nil {
		t.Fatalf("al_1: %q %+v", p, pt)
	}
	started, listened := e.startedAt("albums", "al_1"), sql.NullInt64{}
	e.s.St.R.QueryRow("SELECT last_listened_at FROM user_albums WHERE user_id = 'u_1' AND album_id = 'al_1'").Scan(&listened)
	if !started.Valid || listened.Int64 < started.Int64 {
		t.Fatalf("listen %v before the last start %v", listened, started)
	}
}

// An offline play (POST /plays) counts as a play but starts no album.
func TestOfflinePlayStartsNothing(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	at := e.s.Now().Add(-time.Hour)
	res, err := e.s.UploadPlays(e.ctx, "u_1", "phone", catalog.FormatTime(e.s.Now().UnixMilli()), []PlayInput{
		{PlayID: "p1", SongID: "so_1", ClientPlayedAt: catalog.FormatTime(at.UnixMilli()), PlayedMs: 200000},
		{PlayID: "p2", SongID: "so_2", ClientPlayedAt: catalog.FormatTime(at.Add(4 * time.Minute).UnixMilli()), PlayedMs: 200000},
	})
	if err != nil || len(res.Rejected) != 0 {
		t.Fatalf("upload %+v %v", res, err)
	}
	var plays int
	e.s.St.R.QueryRow("SELECT play_count FROM user_songs WHERE user_id = 'u_1' AND song_id = 'so_1'").Scan(&plays)
	if plays != 1 {
		t.Fatalf("offline play not counted: %d", plays)
	}
	if v := e.startedAt("albums", "al_1"); v.Valid {
		t.Fatalf("an offline play started the album: %v", v)
	}
}

// The feed's resume items (type resume, id album:<id>): in the snapshot, then upserts and deletes as the point moves;
// resume.updated carries the full point without its target.
func TestFeedResumeItems(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.Cat.ResumeFeed = FeedPoints
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3", "so_4")
	q := r.QueueID
	e.p.take()
	e.hear("phone", q, lease, 0, 30000)
	var upd map[string]any
	for _, p := range e.p.take() {
		if p.typ == "resume.updated" {
			b, _ := json.Marshal(p.data)
			json.Unmarshal(b, &upd)
		}
	}
	if upd == nil || upd["songId"] != "so_3" || upd["positionMs"] != float64(30000) || upd["songDurationMs"] != float64(200000) ||
		upd["index"] != float64(0) || upd["updatedBy"] == nil || upd["kind"] != "album" || upd["targetId"] != "al_2" {
		t.Fatalf("resume.updated %v", upd)
	}
	if _, ok := upd["target"]; ok {
		t.Fatalf("resume.updated carries target: %v", upd)
	}
	e.hear("phone", q, lease, 30000, 120000) // so_3 counts (BP-CONN-31: every track for the album play)
	only := map[string]bool{"resume": true}
	snap, err := e.s.Cat.Changes(e.ctx, "u_1", "", 500, only)
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Changes) != 1 || snap.Changes[0].Type != "resume" || snap.Changes[0].ID != "album:al_2" || snap.Changes[0].Op != "upsert" {
		t.Fatalf("snapshot %+v", snap.Changes)
	}
	head := snap.Head
	feedAfter := func() []catalog.Change {
		t.Helper()
		f, err := e.s.Cat.Changes(e.ctx, "u_1", head, 500, nil)
		if err != nil {
			t.Fatal(err)
		}
		head = f.Cursor
		var out []catalog.Change
		for _, c := range f.Changes {
			if c.Type == "resume" {
				out = append(out, c)
			}
		}
		return out
	}
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	ch := feedAfter()
	if len(ch) != 1 || ch[0].Op != "upsert" || ch[0].ID != "album:al_2" {
		t.Fatalf("after the track change %+v", ch)
	}
	if b, _ := json.Marshal(ch[0].Data); !strings.Contains(string(b), `"songId":"so_4"`) || strings.Contains(string(b), `"target"`) {
		t.Fatalf("feed item %s", b)
	}
	e.hear("phone", q, lease, 0, 90000)      // so_4 not counted yet: no album play
	feedAfter()                              // synced right before the album play
	e.hear("phone", q, lease, 90000, 120000) // so_4 counts: the album play
	if n, _ := e.listens("al_2"); n != 1 {
		t.Fatalf("listens %d", n)
	}
	if ch := feedAfter(); len(ch) != 1 || ch[0].Op != "delete" || ch[0].ID != "album:al_2" {
		t.Fatalf("after the listen %+v", ch)
	}
	// library.changed names resume.
	if data, _, err := e.s.Cat.LibraryChanged(e.ctx, 0); err != nil || !strings.Contains(strings.Join(data["types"].([]string), ","), "resume") {
		t.Fatalf("library.changed %v %v", data, err)
	}
	// A snapshot pages through several points one by one.
	e.s.St.W.Exec("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at) " +
		"VALUES('u_1', 'album', 'al_1', 'so_1', 0, 0, 1), ('u_1', 'album', 'al_3', 'so_5', 0, 0, 1)")
	var got []string
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		f, err := e.s.Cat.Changes(e.ctx, "u_1", cursor, 1, only)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range f.Changes {
			got = append(got, c.ID)
		}
		if f.Phase == "changes" || !f.HasMore {
			break
		}
		cursor = f.Cursor
	}
	if strings.Join(got, ",") != "album:al_1,album:al_3" {
		t.Fatalf("snapshot paged by 1: %v", got)
	}
}

// Album start for short songs and compilations: a song of 30 s or less starts its album at 90 %; a compilation's
// start moves no artist's lastStartedAt.
func TestAlbumStartShortSongAndCompilation(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("UPDATE songs SET duration_ms = 20000 WHERE id IN ('so_3', 'so_4')")
	e.s.St.W.Exec(`UPDATE albums SET doc = '{"isCompilation": true}' WHERE id = 'al_2'`)
	e.s.St.W.Exec("INSERT INTO artists(id, name, sort_name, sort_key, letter, key, updated_at, changed_seq) VALUES('ar_va', 'VA', 'VA', x'00', 'V', 'va', 0, 1)")
	e.s.St.W.Exec("INSERT INTO album_artists VALUES('al_2', 'ar_va', 1, 0, 'VA')")
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3", "so_4")
	e.advance(17 * time.Second)
	e.step(r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(17000))})
	if e.startedAt("albums", "al_2").Valid {
		t.Fatal("started at 17 s of a 20 s song")
	}
	e.advance(2 * time.Second)
	e.step(r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(19000))})
	if !e.startedAt("albums", "al_2").Valid || e.albumResume("al_2") == "" {
		t.Fatal("a 20 s song at 19 s did not start its album")
	}
	if e.startedAt("artists", "ar_va").Valid {
		t.Fatal("a compilation moved its artist's lastStartedAt")
	}
}

// GET /artists?sort=recent: artists of started albums, newest first, each once.
func TestArtistsSortRecent(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	for _, q := range []string{
		"INSERT INTO artists(id, name, sort_name, sort_key, letter, key, updated_at, changed_seq, album_count) VALUES " +
			"('ar_a', 'A', 'A', x'00', 'A', 'a', 0, 1, 1), ('ar_b', 'B', 'B', x'00', 'B', 'b', 0, 1, 1), " +
			"('ar_c', 'C', 'C', x'00', 'C', 'c', 0, 1, 1)",
		"INSERT INTO user_artists(user_id, artist_id, last_started_at, ud_seq) VALUES ('u_1', 'ar_a', 200, 1), ('u_1', 'ar_b', 300, 1), " +
			"('u_2', 'ar_c', 400, 1)", // another user's start never shows (REQ-LIB-01)
		"INSERT INTO album_artists VALUES('al_1', 'ar_a', 1, 0, 'A'), ('al_2', 'ar_b', 1, 0, 'B'), ('al_3', 'ar_c', 1, 0, 'C')",
	} {
		if _, err := e.s.St.W.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	page, err := e.s.Cat.List(e.ctx, "artist", "u_1", map[string][]string{"sort": {"recent"}})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, it := range page.Items {
		got = append(got, it.(*catalog.Artist).ID)
	}
	if strings.Join(got, ",") != "ar_b,ar_a" || page.Total != 2 {
		t.Fatalf("artists sort=recent: %v (total %d)", got, page.Total)
	}
}

// A listen moves lastStartedAt too, so a visit of short songs that never reached 30 s is in Recently
// Played, finished.
func TestListenMovesLastStarted(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("UPDATE songs SET duration_ms = 40000 WHERE id IN ('so_3', 'so_4')")
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3", "so_4")
	q := r.QueueID
	e.advance(25 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(25000))})
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if e.startedAt("albums", "al_2").Valid {
		t.Fatal("started with 25 s of a 40 s song")
	}
	e.advance(25 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(25000))})
	n, listened := e.listens("al_2")
	started := e.startedAt("albums", "al_2")
	if n != 1 || listened == nil || !started.Valid || started.Int64 != *listened {
		t.Fatalf("listens %d at %v, lastStartedAt %v", n, listened, started)
	}
	if p, _ := e.progress("al_2"); p != "playing" {
		t.Fatalf("progress while playing %q", p)
	}
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(40000)), Finished: true, Release: true})
	if p, pt := e.progress("al_2"); p != "finished" || pt != nil {
		t.Fatalf("after the end: %q %+v", p, pt)
	}
}
