package playback

import (
	"testing"
	"time"
)

// BP-CONN-39: a play is counted once after a lost connection, whichever of the offline upload and the live count
// reaches Segno first; a song played twice in a row still counts twice.

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// songPlays is the number of plays rows of song and its play_count.
func songPlays(e *env, song string) (rows, count int) {
	e.s.St.R.QueryRow("SELECT count(*) FROM plays WHERE song_id = ?", song).Scan(&rows)
	e.s.St.R.QueryRow("SELECT coalesce(max(play_count), 0) FROM user_songs WHERE user_id = 'u_1' AND song_id = ?", song).Scan(&count)
	return
}

// uploadPlay sends one offline play of song from the phone, started at start with played ms heard.
func (e *env) uploadPlay(song string, start time.Time, played int64) *PlaysResult {
	e.t.Helper()
	res, err := e.s.UploadPlays(e.ctx, "u_1", "phone", rfc3339(e.s.Now()), []PlayInput{{PlayID: "off_1", SongID: song,
		ClientPlayedAt: rfc3339(start.Add(time.Duration(played) * time.Millisecond)), PlayedMs: played,
		StartedAt: rfc3339(start)}})
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

// A 200 s song (a play at 100 s) starts online; the phone's writes fail from 60 s on, it crosses the threshold offline
// and records the play. At reconnect its upload and its first write race: either order counts one play. With the
// lease expired meanwhile, the returning write credits the outage (BP-CONN-23) and the same holds.
func TestReconnectPlayCountedOnce(t *testing.T) {
	for _, c := range []struct {
		name        string
		expired     bool
		uploadFirst bool
	}{{"short gap, upload first", false, true}, {"short gap, write first", false, false},
		{"expired lease, upload first", true, true}, {"expired lease, write first", true, false}} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t)
			e.s.St.W.Exec("UPDATE songs SET duration_ms = 200000 WHERE id = 'so_1'")
			e.p.setOnline("phone", "mac")
			r, lease := e.playing("phone", "so_1", "so_2")
			q := r.QueueID
			start := e.s.Now()
			e.hb("phone", q, lease, 30000)
			e.hb("phone", q, lease, 60000)
			if c.expired {
				e.advance(LeaseTTL + time.Second)
				e.expire()
				e.advance(19 * time.Second) // 150 s
			} else {
				e.advance(50 * time.Second) // 110 s
			}
			pos := e.s.Now().Sub(start).Milliseconds()
			if c.uploadFirst {
				e.uploadPlay("so_1", start, 100000)
			}
			if _, h := e.doWrite("phone", q, lease, hb(pos)); h != "200" {
				t.Fatalf("the write at reconnect: %s", h)
			}
			if !c.uploadFirst {
				if res := e.uploadPlay("so_1", start, 100000); res.Duplicates != 1 {
					t.Fatalf("the upload after the live count: %+v", res)
				}
			}
			if rows, count := songPlays(e, "so_1"); rows != 1 || count != 1 {
				t.Fatalf("%d plays rows, play_count %d; want 1 and 1", rows, count)
			}
		})
	}
}

// Music that started offline and still plays at reconnect: the phone hands it over with a load at its position
// (5:00 of a 10 min song), after recording the play at 4:00. The live play's start is the load's time minus the
// position, so it matches the upload's start: one play in either order, also when the live count (at 9:00) comes
// first.
func TestReconnectLongSongCountedOnce(t *testing.T) {
	for _, order := range []string{"upload first", "upload during the song", "upload after the live count"} {
		t.Run(order, func(t *testing.T) {
			e := newEnv(t)
			e.s.St.W.Exec("UPDATE songs SET duration_ms = 600000 WHERE id = 'so_1'")
			e.p.setOnline("phone", "mac")
			start := e.s.Now()
			e.advance(300 * time.Second)
			if order == "upload first" {
				e.uploadPlay("so_1", start, 240000)
			}
			songs := []string{"so_1", "so_2"}
			r := e.cmd("phone", CommandInput{Action: "load", SongIDs: &songs, Target: "here", PositionMs: ptr(int64(300000))})
			if r.Lease == nil || r.Lease.LeaseID == nil {
				t.Fatalf("load here: %+v", r)
			}
			q, lease := r.QueueID, *r.Lease.LeaseID
			e.hb("phone", q, lease, 330000)
			if order == "upload during the song" {
				e.uploadPlay("so_1", start, 240000)
			}
			e.hear("phone", q, lease, 330000, 570000)
			if order == "upload after the live count" {
				if res := e.uploadPlay("so_1", start, 240000); res.Duplicates != 1 {
					t.Fatalf("the upload after the live count: %+v", res)
				}
			}
			e.step(q, lease, PlaybackInput{Kind: "track", Cause: "auto", CurrentIndex: ptr(1), PositionMs: ptr(int64(0))})
			if rows, count := songPlays(e, "so_1"); rows != 1 || count != 1 {
				t.Fatalf("%d plays rows, play_count %d; want 1 and 1", rows, count)
			}
		})
	}
}

// A 200 s song played in full offline and right after again online (repeat): two starts 200 s apart, two plays, in
// either order of the upload and the live count.
func TestReconnectRepeatCountsTwice(t *testing.T) {
	for _, uploadFirst := range []bool{true, false} {
		e := newEnv(t)
		e.s.St.W.Exec("UPDATE songs SET duration_ms = 200000 WHERE id = 'so_1'")
		e.p.setOnline("phone", "mac")
		start := e.s.Now()
		e.advance(200 * time.Second)
		if uploadFirst {
			e.uploadPlay("so_1", start, 200000)
		}
		songs := []string{"so_1", "so_2"}
		r := e.cmd("phone", CommandInput{Action: "load", SongIDs: &songs, Target: "here", PositionMs: ptr(int64(0))})
		q, lease := r.QueueID, *r.Lease.LeaseID
		e.hear("phone", q, lease, 0, 120000)
		if !uploadFirst {
			e.uploadPlay("so_1", start, 200000)
		}
		if rows, count := songPlays(e, "so_1"); rows != 2 || count != 2 {
			t.Fatalf("upload first %v: %d plays rows, play_count %d; want 2 and 2", uploadFirst, rows, count)
		}
	}
}

// A holder whose writes stopped during so_1 moves on to a 10 min so_2 offline and reconnects with a track write at
// 5:00 of it, after recording so_2's play at 4:00: the live start is the write's time minus 5:00, one play in either
// order.
func TestReconnectTrackWriteMidSongCountedOnce(t *testing.T) {
	for _, uploadFirst := range []bool{true, false} {
		e := newEnv(t)
		e.s.St.W.Exec("UPDATE songs SET duration_ms = 600000 WHERE id = 'so_2'")
		e.p.setOnline("phone", "mac")
		r, lease := e.playing("phone", "so_1", "so_2")
		q := r.QueueID
		e.hb("phone", q, lease, 30000)
		e.advance(170 * time.Second) // so_1 ends offline at 200 s; so_2 starts
		start := e.s.Now()
		e.advance(300 * time.Second)
		if uploadFirst {
			e.uploadPlay("so_2", start, 240000)
		}
		if _, h := e.doWrite("phone", q, lease, PlaybackInput{Kind: "track", Cause: "auto", CurrentIndex: ptr(1),
			PositionMs: ptr(int64(300000))}); h != "200" {
			t.Fatalf("the track write at reconnect: %s", h)
		}
		e.hear("phone", q, lease, 300000, 570000)
		if !uploadFirst {
			if res := e.uploadPlay("so_2", start, 240000); res.Duplicates != 1 {
				t.Fatalf("the upload after the live count: %+v", res)
			}
		}
		if rows, count := songPlays(e, "so_2"); rows != 1 || count != 1 {
			t.Fatalf("upload first %v: %d plays rows, play_count %d; want 1 and 1", uploadFirst, rows, count)
		}
	}
}

// al_1 (so_1, so_2, so_7) plays whole on the phone; so_1 and so_2 count live. The writes stop at 0:10 of so_7, the
// phone records so_7's play offline and its upload completes the album's pass (the point deleted). The reconnect
// write's live play is the upload's: the run is listened, so neither that write nor a pause starts the album again
// or opens its point.
func TestReconnectUploadedPassKeepsAlbumListened(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "auto", CurrentIndex: ptr(1), PositionMs: ptr(int64(0))})
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "auto", CurrentIndex: ptr(2), PositionMs: ptr(int64(0))})
	start := e.s.Now()
	e.advance(10 * time.Second)
	e.step(q, lease, hb(10000))
	e.advance(110 * time.Second) // writes fail; the play at 100 s is recorded offline
	e.uploadPlay("so_7", start, 100000)
	var passes int
	e.s.St.R.QueryRow("SELECT coalesce(max(play_count), 0) FROM user_albums WHERE user_id = 'u_1' AND album_id = 'al_1'").Scan(&passes)
	if passes != 1 || e.albumResume("al_1") != "" {
		t.Fatalf("the upload: %d passes, point %q; want 1 and none", passes, e.albumResume("al_1"))
	}
	e.step(q, lease, hb(120000))
	if rows, _ := songPlays(e, "so_7"); rows != 1 {
		t.Fatalf("so_7: %d plays rows, want 1", rows)
	}
	if got := e.s.listenedIn(q); got != "al_1" {
		t.Fatalf("listened run %q, want al_1", got)
	}
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(120000))})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("a pause after the uploaded pass opened the point %q", got)
	}
	var started, listened int64
	e.s.St.R.QueryRow("SELECT coalesce(max(last_started_at), 0), coalesce(max(last_listened_at), 0) FROM user_albums WHERE user_id = 'u_1' AND album_id = 'al_1'").
		Scan(&started, &listened)
	if started > listened {
		t.Fatalf("the album started again (%d) after its pass (%d)", started, listened)
	}
}
