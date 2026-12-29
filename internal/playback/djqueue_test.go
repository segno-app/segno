package playback

import (
	"testing"
	"time"

	"segno/internal/catalog"
)

// One queue per DJ (BP-CONN-34): each station keeps its own hidden queue; load {stationId} continues it.

func (e *env) djq(station string) *row {
	e.t.Helper()
	r, err := djQueue(e.ctx, e.s.St.R, "u_1", station)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

func (e *env) park(device string) string {
	e.t.Helper()
	return e.playing(device, "so_5", "so_6").ID
}

func (e *env) albumsOf(r *row) []string {
	var out []string
	for _, a := range albumIDs(e.ctx, e.s.St.R, r.items) {
		if a == nil {
			out = append(out, "")
		} else {
			out = append(out, *a)
		}
	}
	return out
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func TestDJQueueContinuesAtItsPlace(t *testing.T) {
	e := newEnv(t)
	r, _ := e.station()
	liked := r.ID
	e.hb("phone", liked, 30000)
	e.hb("phone", liked, 60000)
	calm := e.cmd("phone", CommandInput{Action: "load", StationID: "calm", TargetHere: true}).Live.Queue
	if calm.ID == liked || e.djq("calm") == nil {
		t.Fatalf("calm reused liked's queue: %s", calm.ID)
	}
	e.advance(time.Minute)
	back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
	if back.ID != liked || back.CurrentIndex() != 0 || back.Playback.PositionMs < 60000 {
		t.Fatalf("liked continued at %s %d/%d", back.ID, back.CurrentIndex(), back.Playback.PositionMs)
	}
	list, err := e.s.List(e.ctx, "u_1", "", false, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range list {
		if q.Station != "" {
			t.Fatalf("DJ queue %s in GET /queues", q.ID)
		}
	}
	all, _ := e.s.List(e.ctx, "u_1", "", false, true)
	if len(all) != 2 {
		t.Fatalf("GET /queues?station=all: %d queues, want 2", len(all))
	}
}

func TestDJQueueLongBreakRestartsSong(t *testing.T) {
	for _, away := range []time.Duration{11 * time.Hour, 13 * time.Hour} {
		e := newEnv(t)
		r, _ := e.station()
		e.hb("phone", r.ID, 60000)
		e.park("phone")
		e.advance(away)
		back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
		if back.ID != r.ID || back.CurrentIndex() != 0 {
			t.Fatalf("%v: %+v", away, back)
		}
		if away < DJRestartAfter && back.Playback.PositionMs < 60000 {
			t.Fatalf("%v away: position %d, want >=60000", away, back.Playback.PositionMs)
		}
		if away > DJRestartAfter && back.Playback.PositionMs != 0 {
			t.Fatalf("%v away: position %d, want 0", away, back.Playback.PositionMs)
		}
	}
}

func TestDJQueueDislikeWhileParked(t *testing.T) {
	e := newEnv(t)
	r, albums := e.station()
	e.hb("phone", r.ID, 30000)
	e.park("phone")
	if err := e.s.SetDislike(e.ctx, "u_1", "liked", albums[0], true); err != nil {
		t.Fatal(err)
	}
	q := e.djq("liked")
	got := e.albumsOf(q)
	if contains(got, albums[0]) || q.idx != 0 || q.pos != 0 {
		t.Fatalf("parked queue after the dislike: %v at %d/%d", got, q.idx, q.pos)
	}
	back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
	if back.ID != r.ID || back.Playback.PositionMs != 0 || *(*back.Entries)[0].AlbumID == albums[0] {
		t.Fatalf("liked again: %+v", back)
	}
}

func TestDJQueueDropsStaleAlbums(t *testing.T) {
	for _, how := range []string{"played elsewhere", "removed"} {
		e := newEnv(t)
		r, albums := e.station()
		e.hb("phone", r.ID, 30000)
		next := ""
		for _, a := range albums {
			if a != albums[0] {
				next = a
				break
			}
		}
		e.park("phone")
		e.advance(time.Minute)
		switch how {
		case "played elsewhere":
			rows, _ := e.s.St.R.Query("SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL ORDER BY id", next)
			var plays []PlayInput
			for rows.Next() {
				var id string
				rows.Scan(&id)
				plays = append(plays, PlayInput{PlayInstanceID: "pi-" + id, SongID: id, PlayedAt: catalog.FormatTime(e.now.UnixMilli())})
			}
			rows.Close()
			if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", plays); err != nil {
				t.Fatal(err)
			}
		case "removed":
			e.s.St.W.Exec("UPDATE songs SET removed_at = 1 WHERE album_id = ?", next)
		}
		back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
		if back.ID != r.ID || back.CurrentIndex() != 0 || back.Playback.PositionMs < 30000 {
			t.Fatalf("%s: the current album moved: %+v", how, back)
		}
		for _, en := range *back.Entries {
			if en.AlbumID == nil || *en.AlbumID == next {
				t.Fatalf("%s: album %s still in the queue", how, next)
			}
		}
	}
}

func TestDJQueueEmptiedStartsFresh(t *testing.T) {
	e := newEnv(t)
	r, albums := e.station()
	e.park("phone")
	for _, a := range albums {
		if err := e.s.SetDislike(e.ctx, "u_1", "liked", a, true); err != nil {
			t.Fatal(err)
		}
	}
	if q := e.djq("liked"); len(q.items) != 0 {
		t.Fatalf("parked queue keeps %d items", len(q.items))
	}
	back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
	if back.ID != r.ID || back.ItemCount == 0 || back.CurrentIndex() != 0 || back.Playback.PositionMs != 0 {
		t.Fatalf("fresh start: %+v", back)
	}
}

func TestDJQueuePickSkipsParkedAlbums(t *testing.T) {
	for i := 0; i < 6; i++ {
		e := newEnv(t)
		_, albums := e.station()
		e.park("phone")
		e.advance(25 * time.Hour)
		calm := e.cmd("phone", CommandInput{Action: "load", StationID: "calm", TargetHere: true}).Live.Queue
		if first := *(*calm.Entries)[0].AlbumID; contains(albums, first) {
			t.Fatalf("run %d: calm starts with %s, parked in Liked (%v)", i, first, albums)
		}
	}
}

func TestDJQueueTimesOut(t *testing.T) {
	e := newEnv(t)
	e.station()
	e.park("phone")
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(15 * 24 * time.Hour)
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.djq("liked") != nil {
		t.Fatal("the parked DJ queue outlived 14 days")
	}
	if e.live().Queue == nil {
		t.Fatal("the live queue was deleted")
	}
}

func TestDJQueueEndOfQueueContinues(t *testing.T) {
	e := newEnv(t)
	r, _ := e.station()
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", "station", "liked"); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone", "mac")
	e.hb("phone", r.ID, 30000)
	e.hb("phone", r.ID, 60000)
	albumQ := e.park("phone")
	e.p.take()
	e.patch("phone", PlaybackPatch{QueueID: albumQ, PositionMs: 200000, Finished: true})
	live := e.live()
	if live.Queue == nil || live.Queue.ID != r.ID || live.ActivePlayer == nil || live.ActivePlayer.DeviceID != "phone" || live.Queue.Playback.PositionMs < 60000 {
		t.Fatalf("EOQ switch did not resume liked on phone: %+v %+v", live.Queue, live.ActivePlayer)
	}
}
