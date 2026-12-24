package playback

import (
	"strconv"
	"sync"
	"testing"
	"time"

	"segno/internal/catalog"
)

// Play counting and Continue Listening across pauses, edits, Segno's own moves and stations (BP-CONN-06, BP-CONN-11,
// BP-CONN-12).

func livePlays(e *env) (n int) {
	e.s.St.R.QueryRow("SELECT count(*) FROM plays WHERE source = 'live'").Scan(&n)
	return
}

// withCatalog gives the service a catalog (album resume points, stations) and al_1 a third song, so_7.
func (e *env) withCatalog() {
	e.t.Helper()
	e.s.Cat = &catalog.Catalog{St: e.s.St, Now: e.s.Now}
	if _, err := e.s.St.W.Exec("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, " +
		"duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) " +
		"VALUES('so_7', 'al_1', 'main', 'so_7', 'so_7', 'so_7', x'00', '', 1, 200000, '', 0, 0, '{}', 0, 0, 1)"); err != nil {
		e.t.Fatal(err)
	}
	e.s.St.W.Exec("UPDATE albums SET song_count = 3 WHERE id = 'al_1'")
}

// albumResume is the album's resume point as "song@pos", "" when there is none.
func (e *env) albumResume(album string) string {
	e.t.Helper()
	p, err := e.s.GetResume(e.ctx, "u_1", album)
	if err != nil || p == nil {
		return ""
	}
	return p.SongID + "@" + strconv.FormatInt(p.PositionMs, 10)
}

// hear plays the current song on from position from to to with a heartbeat every 30 s (30 s of credit each).
func (e *env) hear(dev, q, lease string, from, to int64) {
	e.t.Helper()
	for pos := from + 30000; pos <= to; pos += 30000 {
		e.hb(dev, q, lease, pos)
	}
}

// hb is a heartbeat 30 s after the last write.
func (e *env) hb(dev, q, lease string, pos int64) {
	e.t.Helper()
	e.advance(30 * time.Second)
	if _, err := e.write(dev, q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(pos)}); err != nil {
		e.t.Fatal(err)
	}
}

// A holder's own resume (pause, then live/command play) goes on with the song's tracking: a 200 s song played
// in full with pauses at 60 s and 150 s counts once; a 10 min song counted at 4:00, paused at 4:30 and resumed is
// not counted again.
func TestPlaysPauseResume(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2") // 200 s songs: a play at 100 s
	q := r.QueueID
	pauseResume := func(pos int64) {
		t.Helper()
		if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(pos)}); err != nil {
			t.Fatal(err)
		}
		e.advance(5 * time.Second)
		lease = e.resume("phone") // the pause ended the lease; Play grants a fresh one (§7.9.4)
	}
	e.hb("phone", q, lease, 30000)
	e.hb("phone", q, lease, 60000)
	pauseResume(60000)
	e.hb("phone", q, lease, 90000)
	e.hb("phone", q, lease, 120000)
	if n := livePlays(e); n != 1 {
		t.Fatalf("120 s of 200 s heard with a pause at 60 s: %d plays", n)
	}
	e.hb("phone", q, lease, 150000)
	pauseResume(150000)
	e.hb("phone", q, lease, 180000)
	e.advance(20 * time.Second)
	e.write("phone", q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if n := livePlays(e); n != 1 {
		t.Fatalf("a song played in full with two pauses: %d plays", n)
	}

	e = newEnv(t)
	e.s.St.W.Exec("UPDATE songs SET duration_ms = 600000 WHERE id = 'so_1'")
	e.p.setOnline("phone")
	r, lease = e.playing("phone", "so_1", "so_2")
	q = r.QueueID
	for p := int64(30000); p <= 270000; p += 30000 {
		e.hb("phone", q, lease, p)
	}
	pauseResume(270000)
	for p := int64(300000); p <= 570000; p += 30000 {
		e.hb("phone", q, lease, p)
	}
	if n := livePlays(e); n != 1 {
		t.Fatalf("a 10 min song paused once at 4:30: %d plays", n)
	}
}

// Segno's own index shifts (an edit removing an earlier item, shuffle off) keep the song's tracking: the
// tracker goes by the song at the cursor, not by its index.
func TestPlaysIndexShift(t *testing.T) {
	orig := []string{"so_3", "so_1", "so_2", "so_4", "so_5", "so_6"}
	for _, shift := range []string{"edit", "shuffle off"} {
		e := newEnv(t)
		e.p.setOnline("phone")
		r, lease := e.playing("phone", orig...)
		q := r.QueueID
		at := 2
		if shift == "shuffle off" { // a shuffled order where the item at "at" is not in its original place
			for {
				items := *e.cmd("phone", CommandInput{Action: "shuffle", On: ptr(true)}).Queue.Items
				if items[at] != orig[at] {
					break
				}
				e.cmd("phone", CommandInput{Action: "shuffle", On: ptr(false)})
			}
		}
		if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(at)}); err != nil {
			t.Fatal(err)
		}
		e.hb("phone", q, lease, 30000)
		e.hb("phone", q, lease, 60000)
		switch shift {
		case "edit":
			if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "remove", From: ptr(0)}); err != nil {
				t.Fatal(err)
			}
		case "shuffle off":
			e.cmd("mac", CommandInput{Action: "shuffle", On: ptr(false)})
		}
		if idx := e.live().Queue.CurrentIndex; idx == at {
			t.Fatalf("%s: the index did not shift", shift)
		}
		e.hb("phone", q, lease, 90000)
		e.hb("phone", q, lease, 120000)
		if n := livePlays(e); n != 1 {
			t.Fatalf("%s at 60 s, 120 s of 200 s heard: %d plays", shift, n)
		}
	}
}

// When Segno ends or pauses the holder's playing, the time since its last write is settled (at most one
// heartbeat interval): a load of something else or a pause Segno applies after the threshold counts the play; a
// lease that ran out while the holder was away credits no more than that, also when the holder comes back hours later.
func TestPlaysSettle(t *testing.T) {
	for _, how := range []string{"load", "pause"} {
		e := newEnv(t)
		e.p.setOnline("phone")
		r, lease := e.playing("phone", "so_1", "so_2")
		e.hb("phone", r.QueueID, lease, 30000)
		e.hb("phone", r.QueueID, lease, 60000)
		e.hb("phone", r.QueueID, lease, 90000)
		e.advance(25 * time.Second) // 115 s played: over half
		switch how {
		case "load":
			e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}})
		case "pause":
			e.p.setOnline() // the phone is away: Segno pauses the queue itself
			if res := e.cmd("mac", CommandInput{Action: "pause"}); res.Outcome != "applied" {
				t.Fatalf("pause: %+v", res)
			}
		}
		if n := livePlays(e); n != 1 {
			t.Fatalf("115 of 200 s played, then %s: %d plays", how, n)
		}
		var dev string
		e.s.St.R.QueryRow("SELECT device_id FROM plays").Scan(&dev)
		if dev != "phone" {
			t.Fatalf("%s: the play's device %q", how, dev)
		}
	}

	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.hb("phone", r.QueueID, lease, 30000)
	e.p.setOnline()
	e.advance(2 * time.Hour)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	// The track change with the old lease re-grants it and credits as
	// if there had been no expiry (§7.9.4), min(elapsed, the rest of the song) = 170 s, so the song counts.
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	if n := livePlays(e); n != 1 {
		t.Fatalf("30 s heard, the lease ran out while away, back after 2 h with its lease re-granted: %d plays, want 1", n)
	}

	// The same without the way back (the Mac played the queue meanwhile): the phone's write is lease_lost, no play.
	e = newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease = e.playing("phone", "so_1", "so_2")
	e.hb("phone", r.QueueID, lease, 30000)
	e.p.setOnline("mac")
	e.advance(2 * time.Hour)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.cmd("mac", CommandInput{Action: "play", Target: "here"})
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)}); code(err) != "lease_lost" {
		t.Fatalf("the phone back after the Mac played: %v", err)
	}
	if n := livePlays(e); n != 0 {
		t.Fatalf("30 s heard, the lease ran out while away and never came back: %d plays", n)
	}

	// An expired lease credits nothing (the holder was silent, maybe asleep): a 60 s song with a heartbeat
	// at 0:01 is no play, even though the cap (renewMs + 2 s) would reach its half.
	e = newEnv(t)
	e.s.St.W.Exec("UPDATE songs SET duration_ms = 60000 WHERE id = 'so_1'")
	e.p.setOnline("phone")
	r, lease = e.playing("phone", "so_1", "so_2")
	e.advance(time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(1000))}); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline()
	e.advance(2 * time.Hour)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	if n := livePlays(e); n != 0 {
		t.Fatalf("a 60 s song heard to 0:01, then its lease expired: %d plays", n)
	}
}

// Album resume points follow only a run that holds the whole album (every live track); a playlist or mix with
// two songs of an album in a row neither moves nor deletes the album's point.
func TestPlaysResumeWholeAlbumOnly(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7", "so_3") // al_1 whole, then al_2
	step := func(q, lease string, in PlaybackInput) {
		t.Helper()
		if _, err := e.write("phone", q, lease, in); err != nil {
			t.Fatal(err)
		}
	}
	e.hear("phone", r.QueueID, lease, 0, 120000) // track 1 counts as a play: the visit may start a point (BP-CONN-22)
	step(r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if got := e.albumResume("al_1"); got != "so_2@0" {
		t.Fatalf("whole album, track 2: %q", got)
	}
	step(r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	step(r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(5000))})
	if got := e.albumResume("al_1"); got != "so_7@5000" {
		t.Fatalf("whole album, paused on track 3: %q", got)
	}

	m, lease := e.playing("phone", "so_1", "so_2", "so_3") // two of al_1's three songs, then al_2
	step(m.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	step(m.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(7000))})
	if got := e.albumResume("al_1"); got != "so_7@5000" {
		t.Fatalf("a partial run moved the album's point: %q", got)
	}
	lease = e.resume("phone")
	step(m.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	if got := e.albumResume("al_1"); got != "so_7@5000" {
		t.Fatalf("leaving a partial run deleted the album's point: %q", got)
	}
}

// The prune keeps the live queue also when it is live by fallback (no stored live queue: after a DELETE of
// it, or a database from before live_state), and leaves its version alone (BP-CONN-05).
func TestPruneKeepsFallbackLiveQueue(t *testing.T) {
	e := newEnv(t)
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	e.s.St.W.Exec("DELETE FROM live_state")
	if l := e.live(); l.LiveQueueID == nil || *l.LiveQueueID != r.QueueID {
		t.Fatalf("live by fallback: %v", l.LiveQueueID)
	}
	v := e.live().Queue.Version
	e.advance(FinishedTTL + time.Hour)
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	l := e.live()
	if l.LiveQueueID == nil || *l.LiveQueueID != r.QueueID {
		t.Fatalf("the fallback live queue was pruned: live %v", l.LiveQueueID)
	}
	if l.Queue.Version != v {
		t.Fatalf("version %d → %d", v, l.Queue.Version)
	}
}

// station starts Liked here on the phone (al_1..al_3 rated) and returns the queue, the lease and its album per item.
func (e *env) station() (*CommandResult, string, []string) {
	e.t.Helper()
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	e.p.setOnline("phone")
	r := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	if r.Outcome != "play_here" || r.Lease == nil {
		e.t.Fatalf("station start: %+v", r)
	}
	var albums []string
	for _, a := range *r.Queue.AlbumIDs {
		albums = append(albums, *a)
	}
	return r, *r.Lease.LeaseID, albums
}

// Skip Album and Dislike keep the dropped album's resume point (BP-CONN-28).
func TestPlaysStationSkipKeepsResume(t *testing.T) {
	for _, action := range []string{"skipAlbum", "dislike"} {
		e := newEnv(t)
		r, lease, albums := e.station()
		e.hear("phone", r.QueueID, lease, 0, 120000) // a counted play first (BP-CONN-22)
		if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), PositionMs: ptr(int64(100))}); err != nil {
			t.Fatal(err)
		}
		if e.albumResume(albums[0]) == "" {
			t.Fatalf("%s: no resume point to start with", action)
		}
		before := e.albumResume(albums[0])
		e.cmd("phone", CommandInput{Action: action})
		if got := e.albumResume(albums[0]); got != before {
			t.Fatalf("%s: the dropped album's resume point %q, was %q", action, got, before)
		}
	}
}

// Dislike {albumId} of an album that is not playing keeps the place: the holder gets items (not load at 0:00),
// the queue keeps its position and the song's play tracking goes on.
func TestPlaysDislikeOtherAlbumKeepsPlace(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	other := ""
	for _, a := range albums {
		if a != albums[0] {
			other = a
		}
	}
	e.hb("phone", r.QueueID, lease, 30000)
	e.hb("phone", r.QueueID, lease, 60000)
	e.p.take()
	res := e.cmd("phone", CommandInput{Action: "dislike", AlbumID: other})
	cmd := find(e.p.take(), "phone", "queue.command", "")
	if cmd == nil || cmd["action"] != "items" {
		t.Fatalf("the holder got %v", cmd)
	}
	if res.Queue.CurrentIndex != 0 || res.Queue.PositionMs != 60000 {
		t.Fatalf("the place moved: index %d at %d", res.Queue.CurrentIndex, res.Queue.PositionMs)
	}
	e.hb("phone", r.QueueID, lease, 90000)
	e.hb("phone", r.QueueID, lease, 120000)
	if n := livePlays(e); n != 1 {
		t.Fatalf("120 s of 200 s heard with a dislike of another album at 60 s: %d plays", n)
	}
}

// heard plays the song at the cursor (200 s) from 0:00 to 2:00 with heartbeats: one play.
func (e *env) heard(dev, q, lease string) {
	e.t.Helper()
	for p := int64(30000); p <= 120000; p += 30000 {
		e.hb(dev, q, lease, p)
	}
}

// A play that starts again at 0:00 on the song at the cursor is a new start (contract §7.9.13, BP-CONN-06):
// switch to the same queue with index 0, Play after a stop at 0:00 (here and routed to the holder), a holder seek
// to 0.
func TestPlaysRestartAtZero(t *testing.T) {
	for _, how := range []string{"switch index 0", "stopped, play here", "stopped, routed play", "seek 0"} {
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		r, lease := e.playing("phone", "so_1", "so_2")
		q := r.QueueID
		e.heard("phone", q, lease)
		if n := livePlays(e); n != 1 {
			t.Fatalf("%s: first play: %d", how, n)
		}
		e.advance(time.Second)
		switch how {
		case "switch index 0":
			if res := e.cmd("phone", CommandInput{Action: "switch", QueueID: q, Index: ptr(0)}); res.Outcome != "play_here" {
				t.Fatalf("switch: %+v", res)
			}
		case "stopped, play here", "stopped, routed play":
			if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(0))}); err != nil {
				t.Fatal(err)
			}
			e.advance(time.Second)
			if how == "stopped, play here" {
				if res := e.cmd("phone", CommandInput{Action: "play"}); res.Outcome != "play_here" {
					t.Fatalf("play: %+v", res)
				}
				break
			}
			if res := e.cmd("mac", CommandInput{Action: "play"}); res.Outcome != "sent" {
				t.Fatalf("routed play: %+v", res)
			}
			if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0))}); err != nil {
				t.Fatal(err)
			}
		case "seek 0":
			if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "seek", PositionMs: ptr(int64(0))}); err != nil {
				t.Fatal(err)
			}
		}
		e.heard("phone", q, lease)
		if n := livePlays(e); n != 2 {
			t.Errorf("%s, then 2:00 of so_1 again: %d plays", how, n)
		}
	}
}

// Two quick holder track writes into the station's last album refill it once: no album is served (recorded
// in autodj_served, its cooldown started) without being appended (BP-CONN-11).
func TestPlaysRefillOnce(t *testing.T) {
	for attempt := 0; attempt < 5; attempt++ {
		e := newEnv(t)
		r, lease, albums := e.station()
		last := 0
		for i, a := range albums {
			if a != albums[0] {
				last = i
				break
			}
		}
		// Into the last album without its refill (no catalog for that write), then the refills of two such writes at
		// once.
		cat := e.s.Cat
		e.s.Cat = nil
		if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(last)}); err != nil {
			t.Fatal(err)
		}
		e.s.Cat = cat
		var wg sync.WaitGroup
		for range 2 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				e.s.refill(e.ctx, "u_1", "phone", r.QueueID)
			}()
		}
		wg.Wait()
		var served int
		e.s.St.R.QueryRow("SELECT count(*) FROM autodj_served").Scan(&served)
		inQueue := map[string]bool{}
		for _, a := range *e.live().Queue.AlbumIDs {
			inQueue[*a] = true
		}
		if served != 3 || len(inQueue) != 2 {
			t.Fatalf("attempt %d: %d serves for a start of 2 albums and one refill, albums in the queue %v", attempt, served, inQueue)
		}
	}
}

// The song's tracking goes on when another device takes over mid-song, by play here or by a transfer:
// 60 s on the phone and 60 s on the Mac are one play, counted for the Mac.
func TestPlaysCarryOnToAnotherDevice(t *testing.T) {
	old := resultTimeout
	resultTimeout = 300 * time.Millisecond
	t.Cleanup(func() { resultTimeout = old })
	for _, how := range []string{"play here", "transfer"} {
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		r, lease := e.playing("phone", "so_1", "so_2")
		q := r.QueueID
		e.hb("phone", q, lease, 30000)
		e.hb("phone", q, lease, 60000)
		e.advance(time.Second)
		var macLease string
		switch how {
		case "play here":
			res := e.cmd("mac", CommandInput{Action: "play", Target: "here"})
			if res.Outcome != "play_here" || res.Lease == nil {
				t.Fatalf("play here: %+v", res)
			}
			macLease = *res.Lease.LeaseID
		case "transfer":
			e.p.take()
			if res, err := e.s.Transfer(e.ctx, "u_1", "phone", "mac", ""); err != nil || res.Outcome != "sent" {
				t.Fatalf("transfer: %+v %v", res, err)
			}
			take := find(e.p.take(), "mac", "queue.command", "takeover")
			if take == nil {
				t.Fatal("no takeover")
			}
			macLease = *take["lease"].(*Lease).LeaseID
			if _, err := e.s.Playback(e.ctx, "u_1", "mac", q, macLease, take["version"].(int64),
				PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(61000))}); err != nil {
				t.Fatalf("takeover's first write: %v", err)
			}
		}
		e.hb("mac", q, macLease, 91000)
		e.hb("mac", q, macLease, 121000)
		if n := livePlays(e); n != 1 {
			t.Fatalf("%s at 1:00, 2:01 of so_1 heard on two devices: %d plays", how, n)
		}
		var dev string
		e.s.St.R.QueryRow("SELECT device_id FROM plays").Scan(&dev)
		if dev != "mac" {
			t.Fatalf("%s: the play's device %q", how, dev)
		}
	}
}

// BP-CONN-33: the phone heard 1:46 of a 4:22 song, went silent and its lease ran
// out; the Mac played the queue here and, as the apps do after a play here, wrote "track" to the same item at the place
// it started. That write goes on with the song's start, so 30 s more on the Mac count the play (not a new start
// with no credit). A takeover's first write the same way.
func TestPlaysTrackWriteSameItemGoesOn(t *testing.T) {
	old := resultTimeout
	resultTimeout = 300 * time.Millisecond
	t.Cleanup(func() { resultTimeout = old })
	for _, how := range []string{"play here", "transfer"} {
		e := newEnv(t)
		e.s.St.W.Exec("UPDATE songs SET duration_ms = 262400 WHERE id = 'so_1'")
		e.p.setOnline("phone", "mac")
		r, lease := e.playing("phone", "so_1", "so_2")
		q := r.QueueID
		e.hear("phone", q, lease, 0, 90000)
		e.advance(16 * time.Second) // 1:46 heard (106 s; the play counts at 131.2 s)
		if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(106000))}); err != nil {
			t.Fatal(err)
		}
		var macLease string
		switch how {
		case "play here":
			e.p.setOnline("mac")
			e.advance(70 * time.Second)
			if err := e.s.ExpireDue(e.ctx); err != nil {
				t.Fatal(err)
			}
			e.advance(16 * time.Minute)
			res := e.cmd("mac", CommandInput{Action: "play"})
			if res.Outcome != "play_here" || res.Lease == nil {
				t.Fatalf("play here: %+v", res)
			}
			macLease = *res.Lease.LeaseID
		case "transfer":
			e.p.take()
			if res, err := e.s.Transfer(e.ctx, "u_1", "phone", "mac", ""); err != nil || res.Outcome != "sent" {
				t.Fatalf("transfer: %+v %v", res, err)
			}
			take := find(e.p.take(), "mac", "queue.command", "takeover")
			if take == nil {
				t.Fatal("no takeover")
			}
			macLease = *take["lease"].(*Lease).LeaseID
		}
		var pos int64
		e.s.St.R.QueryRow("SELECT position_ms FROM queues WHERE id = ?", q).Scan(&pos)
		if _, err := e.write("mac", q, macLease, PlaybackInput{Kind: "track", Cause: "resume", CurrentIndex: ptr(0), SongID: ptr("so_1"),
			State: ptr("playing"), PositionMs: ptr(pos)}); err != nil {
			t.Fatalf("%s: the Mac's track write: %v", how, err)
		}
		if n := livePlays(e); n != 0 {
			t.Fatalf("%s: 1:46 heard: %d plays", how, n)
		}
		e.hb("mac", q, macLease, pos+30000)
		if n := livePlays(e); n != 1 {
			t.Fatalf("%s: 1:46 on the phone, then 0:30 on the Mac after its track write to the same item: %d plays", how, n)
		}
	}
}

// With repeat one, the holder's restart of the song (a track write to the same index, or a seek to 0) is a
// new start: two times 2:00 are two plays.
func TestPlaysRepeatOne(t *testing.T) {
	// A track write to the same item a few milliseconds in (the app's position at the restart) is a new start too
	// (BP-CONN-33).
	for _, restart := range []PlaybackInput{{Kind: "track", Cause: "repeat", CurrentIndex: ptr(0)}, {Kind: "track", Cause: "repeat", CurrentIndex: ptr(0),
		PositionMs: ptr(int64(18))}, {Kind: "seek", PositionMs: ptr(int64(0))}} {
		e := newEnv(t)
		e.p.setOnline("phone")
		r, lease := e.playing("phone", "so_1", "so_2")
		q := r.QueueID
		e.cmd("phone", CommandInput{Action: "repeat", Mode: "one"})
		e.heard("phone", q, lease)
		e.hb("phone", q, lease, 150000) // a playing holder heartbeats: 70 s silent, its lease expires (BP-CONN-10)
		e.advance(50 * time.Second)     // to the song's end
		if _, err := e.write("phone", q, lease, restart); err != nil {
			t.Fatal(err)
		}
		e.heard("phone", q, lease)
		if n := livePlays(e); n != 2 {
			t.Fatalf("repeat one, restart by %s: %d plays", restart.Kind, n)
		}
	}
}

// A pause Segno applies after the threshold counts the play and ends the lease; the holder that comes back resumes with
// a fresh lease and adds no second play of that start.
func TestPlaysSegnoPauseThenHolderWrite(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2")
	q := r.QueueID
	e.hb("phone", q, lease, 30000)
	e.hb("phone", q, lease, 60000)
	e.hb("phone", q, lease, 90000)
	e.advance(25 * time.Second)
	e.p.setOnline()
	if res := e.cmd("mac", CommandInput{Action: "pause"}); res.Outcome != "applied" {
		t.Fatalf("pause: %+v", res)
	}
	if n := livePlays(e); n != 1 {
		t.Fatalf("115 of 200 s, then Segno's pause: %d plays", n)
	}
	e.p.setOnline("phone")
	e.advance(5 * time.Second)
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(120000))}); code(err) != "lease_lost" {
		t.Fatalf("the holder's write after Segno's pause ended its lease: %v", err)
	}
	lease = e.resume("phone")
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(120000))}); err != nil {
		t.Fatal(err)
	}
	e.hb("phone", q, lease, 150000)
	e.hb("phone", q, lease, 180000)
	if n := livePlays(e); n != 1 {
		t.Fatalf("the holder's state writes after Segno's pause: %d plays", n)
	}
}

// An edit that removes one track from the middle of a whole album leaves a partial run, which writes no
// album resume point on a track change or a pause (BP-CONN-12).
func TestPlaysResumePartialAfterEdit(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7", "so_3") // al_1 whole, then al_2
	q := r.QueueID
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "remove", From: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)}); err != nil {
		t.Fatal(err)
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("a track change in so_1, so_7 of al_1: %q", got)
	}
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(5000))}); err != nil {
		t.Fatal(err)
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("a pause in so_1, so_7 of al_1: %q", got)
	}
}
