package playback

import (
	"testing"
	"time"

	"segno/internal/catalog"
)

// Album plays from coverage (BP-CONN-31): the walk, uploads and live plays.

const minute = int64(60 * 1000)

func trackSet(durs map[string]int64) albumTrackSet {
	a := albumTrackSet{dur: map[string]int64{}}
	for id, d := range durs {
		a.dur[id] = d
		a.total += d
	}
	return a
}

// seq is plays of the songs one minute apart from start (ms); numbered joins sequences and numbers their rows.
func seq(start int64, songs ...string) []albumPlay {
	var out []albumPlay
	for i, s := range songs {
		out = append(out, albumPlay{song: s, at: start + int64(i)*minute})
	}
	return out
}

func numbered(ps ...[]albumPlay) []albumPlay {
	var out []albumPlay
	for _, p := range ps {
		out = append(out, p...)
	}
	for i := range out {
		out[i].rowid = int64(i + 1)
	}
	return out
}

func TestAlbumPassesWalk(t *testing.T) {
	const day = 24 * 60 * minute
	five := trackSet(map[string]int64{"a": 100, "b": 100, "c": 100, "d": 100, "e": 60})     // e: a short closer
	hidden := trackSet(map[string]int64{"a": 100, "b": 100, "c": 100, "d": 100, "e": 1000}) // e: a long hidden track
	one := trackSet(map[string]int64{"x": 100})
	two := trackSet(map[string]int64{"a": 100, "b": 100})
	cases := []struct {
		name  string
		a     albumTrackSet
		plays []albumPlay
		want  int
	}{
		{"straight listen counts once (the left-out closer is absorbed)", five, numbered(seq(0, "a", "b", "c", "d", "e")), 1},
		{"back to back", five, numbered(seq(0, "a", "b", "c", "d", "e"), seq(10*minute, "a", "b", "c", "d", "e")), 2},
		{"shuffled", five, numbered(seq(0, "c", "a", "e", "b", "d")), 1},
		{"repeats inside a pass count once", five, numbered(seq(0, "a", "a", "b", "b", "c", "d")), 1},
		{"one track short", five, numbered(seq(0, "a", "b", "c")), 0},
		{"older than 14 days drops out", five, numbered(seq(0, "a", "b"), seq(15*day, "c", "d", "e")), 0},
		{"within 14 days joins", five, numbered(seq(0, "a", "b"), seq(13*day, "c", "d", "e")), 1},
		{"closer after 25 h is the next pass's", five, numbered(seq(0, "a", "b", "c", "d"), seq(25*60*minute, "e", "a", "b", "c")), 2},
		{"closer after another track is the next pass's", five, numbered(seq(0, "a", "b", "c", "d", "a", "e", "b", "c")), 2},
		{"a long hidden track is needed", hidden, numbered(seq(0, "a", "b", "c", "d")), 0},
		{"a long hidden track completes it", hidden, numbered(seq(0, "a", "b", "c", "d", "e")), 1},
		{"one track: every play", one, numbered(seq(0, "x", "x", "x")), 3},
		{"two tracks: all of them", two, numbered(seq(0, "a", "a", "a")), 0},
		{"two tracks played", two, numbered(seq(0, "a", "b", "b", "a")), 2},
		{"no tracks", trackSet(nil), numbered(seq(0, "a")), 0},
		{"no length", trackSet(map[string]int64{"a": 0}), numbered(seq(0, "a")), 0},
	}
	for _, c := range cases {
		if got := len(albumPasses(c.a, c.plays, nil)); got != c.want {
			t.Errorf("%s: %d passes, want %d", c.name, got, c.want)
		}
	}
	// What new rows add: the closer of a straight listen adds nothing, the fourth track adds the pass.
	p := numbered(seq(0, "a", "b", "c", "d", "e"))
	if with, without := len(albumPasses(five, p, nil)), len(albumPasses(five, p, map[int64]bool{5: true})); with-without != 0 {
		t.Fatalf("the closer added %d", with-without)
	}
	if with, without := len(albumPasses(five, p, nil)), len(albumPasses(five, p, map[int64]bool{4: true})); with-without != 0 {
		t.Fatalf("d with the closer after it added %d (the closer completes the pass without d)", with-without)
	}
	p = numbered(seq(0, "a", "b", "c", "d"))
	if with, without := len(albumPasses(five, p, nil)), len(albumPasses(five, p, map[int64]bool{4: true})); with-without != 1 {
		t.Fatalf("the fourth track added %d", with-without)
	}
}

func (e *env) upload(t *testing.T, plays ...PlayInput) {
	t.Helper()
	res, err := e.s.UploadPlays(e.ctx, "u_1", "phone", catalog.FormatTime(e.s.Now().UnixMilli()), plays)
	if err != nil || len(res.Rejected) != 0 {
		t.Fatalf("upload %+v %v", res, err)
	}
}

func offline(id, song string, at time.Time) PlayInput {
	return PlayInput{PlayID: id, SongID: song, ClientPlayedAt: catalog.FormatTime(at.UnixMilli()), PlayedMs: 200000}
}

// A late upload, older than plays already there, completes a pass: the album play counts at the pass's time, the
// point written before it goes (resume.deleted), the album is not started, and the count never goes down after the
// album gains a track.
func TestAlbumPlaysLateUpload(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	now := e.s.Now()
	e.upload(t, offline("p1", "so_1", now.Add(-2*time.Hour)), offline("p2", "so_2", now.Add(-110*time.Minute)))
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("two of three: %d", n)
	}
	e.s.St.W.Exec("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at) "+
		"VALUES('u_1', 'album', 'al_1', 'so_2', 1, 0, ?)", now.Add(-time.Hour).UnixMilli())
	e.p.take()
	e.upload(t, offline("p3", "so_7", now.Add(-3*time.Hour))) // played before the others, uploaded last
	n, at := e.listens("al_1")
	if want := now.Add(-110 * time.Minute).UnixMilli(); n != 1 || at == nil || *at != want {
		t.Fatalf("late upload: %d at %v, want 1 at %d", n, at, want)
	}
	if e.albumResume("al_1") == "" {
		t.Fatal("the upload deleted a point written after its pass")
	}
	e.s.St.W.Exec("UPDATE resume_points SET updated_at = ? WHERE target_id = 'al_1'", now.Add(-2*time.Hour).UnixMilli())
	e.upload(t, offline("p4", "so_1", now.Add(-30*time.Minute)), offline("p5", "so_2", now.Add(-28*time.Minute)),
		offline("p6", "so_7", now.Add(-26*time.Minute)))
	if n, _ := e.listens("al_1"); n != 2 {
		t.Fatalf("a second pass uploaded: %d", n)
	}
	if e.albumResume("al_1") != "" {
		t.Fatal("the pass left the older point")
	}
	evs := e.p.take()
	if !has(evs, "resume.deleted") || !has(evs, "userdata.updated") {
		t.Fatalf("events %v", evs)
	}
	if v := e.startedAt("albums", "al_1"); v.Valid {
		t.Fatalf("an upload started the album: %v", v)
	}
	// A new long track: the history no longer covers the album, the count stays.
	e.s.St.W.Exec("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, " +
		"duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) " +
		"VALUES('so_8', 'al_1', 'main', 'so_8', 'so_8', 'so_8', x'00', '', 1, 2000000, '', 0, 0, '{}', 0, 0, 1)")
	e.upload(t, offline("p7", "so_2", now.Add(-10*time.Minute)))
	if n, _ := e.listens("al_1"); n != 2 {
		t.Fatalf("after a track was added: %d", n)
	}
}

// A one-track album: every counted play is an album play (rule 4), live too.
func TestAlbumPlaysOneTrack(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("UPDATE songs SET hidden_at = 1 WHERE id IN ('so_4')")
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3")
	e.hear("phone", r.QueueID, lease, 0, 120000)
	if n, _ := e.listens("al_2"); n != 1 {
		t.Fatalf("one track played: %d", n)
	}
	e.upload(t, offline("p1", "so_3", e.s.Now().Add(-time.Hour)))
	if n, _ := e.listens("al_2"); n != 2 {
		t.Fatalf("again: %d", n)
	}
}

// A station album played through counts and starts it (the whole album is in the station's queue).
func TestAlbumPlaysStation(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	first := albums[0]
	n := 0
	for _, a := range albums {
		if a == first {
			n++
		}
	}
	for i := 0; i < n; i++ {
		if i > 0 {
			e.advance(20 * time.Second)
			e.step(r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(i)})
		}
		e.hear("phone", r.QueueID, lease, 0, 180000)
	}
	if got, _ := e.listens(first); got != 1 {
		t.Fatalf("station album %s played through: %d", first, got)
	}
	if v := e.startedAt("albums", first); !v.Valid {
		t.Fatal("the station album was not started")
	}
	if p, _ := e.progress(first); p != "playing" {
		t.Fatalf("progress %q while it plays", p)
	}
}

// A live straight listen of a 5-track album (a short closer) counts once, at its fourth track; the closer writes no
// point and counts no second play; the album is finished once it no longer plays.
func TestAlbumPlaysLiveStraightListen(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	for i, d := range []int64{200000, 200000, 200000, 200000, 60000} {
		id := "so_a" + string(rune('1'+i))
		if _, err := e.s.St.W.Exec("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, track, "+
			"duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) "+
			"VALUES(?, 'al_4', 'main', ?, ?, ?, x'00', '', 1, ?, ?, '', 0, 0, '{}', 0, 0, 1)", id, id, id, id, i+1, d); err != nil {
			t.Fatal(err)
		}
	}
	e.s.St.W.Exec("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, name_key, artist_key, " +
		"doc, created_at, updated_at, changed_seq, song_count) VALUES('al_4', 'main', 'al_4', 'al_4', 'al_4', x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 5)")
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_a1", "so_a2", "so_a3", "so_a4", "so_a5")
	q := r.QueueID
	for i := 0; i < 4; i++ {
		if i > 0 {
			e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(i)})
		}
		e.hear("phone", q, lease, 0, 180000)
		e.advance(20 * time.Second)
	}
	if n, _ := e.listens("al_4"); n != 1 {
		t.Fatalf("four of five tracks: %d plays", n)
	}
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(4)})
	e.hear("phone", q, lease, 0, 60000) // the closer counts as a song play, absorbed into the pass
	if got := e.albumResume("al_4"); got != "" {
		t.Fatalf("the closer wrote a point: %q", got)
	}
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(60000)), Finished: true, Release: true})
	if n, _ := e.listens("al_4"); n != 1 {
		t.Fatalf("straight listen: %d plays", n)
	}
	var closer int
	e.s.St.R.QueryRow("SELECT play_count FROM user_songs WHERE user_id = 'u_1' AND song_id = 'so_a5'").Scan(&closer)
	if closer != 1 {
		t.Fatalf("closer song plays %d", closer)
	}
	if p, pt := e.progress("al_4"); p != "finished" || pt != nil {
		t.Fatalf("progress %q, point %+v", p, pt)
	}
}
