package playback

import (
	"testing"
	"time"
)

// Segno Connect edge cases: unanswered starts, the end-of-queue revert, stop's leaseId, play tracking, a long outage.

// waitFor polls cond for up to 2 s.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// §7.9.9: a routed play that granted the phone a lease and got no answer takes the lease
// back; only "a target that wrote with the lease meanwhile keeps it". Here the Mac changes repeat or shuffle (version
// +1) while the phone stays silent: the phone never wrote, so after the result timeout its lease must be gone.
func TestUnansweredStartAfterOtherWrite(t *testing.T) {
	shortTimeout(t, 200*time.Millisecond)
	for _, tc := range []struct {
		name string
		in   CommandInput
	}{
		{"repeat", CommandInput{Action: "repeat", Mode: "all"}},
		{"shuffle", CommandInput{Action: "shuffle", On: ptr(true)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.p.setOnline("phone", "mac")
			r, lease := e.playing("phone", "so_1", "so_2", "so_3")
			if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); err != nil {
				t.Fatal(err)
			}
			e.p.take()
			if res := e.cmd("mac", CommandInput{Action: "play", CommandID: "c_p"}); res.Outcome != "sent" || res.Target.DeviceID != "phone" {
				t.Fatalf("routed play: %+v", res)
			}
			if pl := find(e.p.take(), "phone", "queue.command", "play"); pl == nil || leaseOf(pl) == "" {
				t.Fatal("no play with a lease to the phone")
			}
			e.cmd("mac", tc.in) // version +1; the phone never answers
			time.Sleep(400 * time.Millisecond)
			q, err := e.s.Get(e.ctx, "u_1", "", r.QueueID)
			if err != nil {
				t.Fatal(err)
			}
			if q.Lease != nil {
				t.Fatalf("after the unanswered start the silent phone still holds the lease (expires %s)", q.Lease.ExpiresAt)
			}
		})
	}
}

// §7.9.12: the end-of-queue revert happens "only while the station queue is still live with that lease
// at the switch's version; anything the user did meanwhile wins". The phone does not answer the switch; within
// the 6 s the Mac plays the station queue here and pauses with release. The revert must leave the station queue live.
func TestEndOfQueueRevertAfterMacPlayed(t *testing.T) {
	shortTimeout(t, 2*time.Second) // the Mac plays before it, also on a loaded machine
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", "station", "liked"); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone", "mac")
	a, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", a.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	sw := find(e.p.take(), "phone", "queue.command", "switch")
	if sw == nil || leaseOf(sw) == "" {
		t.Fatal("no switch with a lease to the phone")
	}
	station := sw["queueId"].(string)
	res := e.cmd("mac", CommandInput{Action: "play", Target: "here"})
	if res.Outcome != "play_here" || res.QueueID != station {
		t.Fatalf("Mac play here: %+v", res)
	}
	if _, err := e.write("mac", station, *res.Lease.LeaseID, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond) // past the result timeout of the phone's switch
	if l := e.live(); *l.LiveQueueID != station {
		t.Fatalf("the revert made the finished album queue live again after the Mac played the station queue: live %s (album %s)", *l.LiveQueueID, a.QueueID)
	}
}

// §7.9.8: queue.command stop names the lease it revokes in args.leaseId, so
// a client can tell a stop for an older lease from one for its current lease.
func TestStopCarriesLeaseID(t *testing.T) {
	stopLease := func(t *testing.T, ev []pushed, reason string) string {
		t.Helper()
		s := find(ev, "phone", "queue.command", "stop")
		if s == nil {
			t.Fatalf("no stop to the phone: %v", summary(ev))
		}
		args := s["args"].(map[string]any)
		if args["reason"] != reason {
			t.Fatalf("stop reason %v, want %s", args["reason"], reason)
		}
		id, _ := args["leaseId"].(string)
		return id
	}
	t.Run("resumed_elsewhere", func(t *testing.T) {
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		_, lease := e.playing("phone", "so_1", "so_2")
		e.p.take()
		e.cmd("mac", CommandInput{Action: "play", Target: "here"})
		if got := stopLease(t, e.p.take(), "resumed_elsewhere"); got != lease {
			t.Fatalf("stop args.leaseId %q, want the revoked %q", got, lease)
		}
	})
	t.Run("transferred", func(t *testing.T) {
		e := newEnv(t)
		q, lease, nl, cmd := transferToMac(t, e)
		if _, err := e.write("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), CommandID: cmd}); err != nil {
			t.Fatal(err)
		}
		if got := stopLease(t, e.p.take(), "transferred"); got != lease {
			t.Fatalf("stop args.leaseId %q, want the revoked %q", got, lease)
		}
	})
	t.Run("expired, then resumed_elsewhere", func(t *testing.T) {
		// BP-CONN-23: the expiry sends no stop; the grant to another device stops the online phone, naming its expired lease.
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		_, lease := e.playing("phone", "so_1", "so_2")
		e.p.take()
		e.advance(LeaseTTL + time.Second)
		if err := e.s.ExpireDue(e.ctx); err != nil {
			t.Fatal(err)
		}
		e.p.take()
		e.cmd("mac", CommandInput{Action: "play", Target: "here"})
		if got := stopLease(t, e.p.take(), "resumed_elsewhere"); got != lease {
			t.Fatalf("stop args.leaseId %q, want the expired %q", got, lease)
		}
	})
}

// BP-CONN-06: a live play's device_id is the holder. The phone moves to so_short (20 s) with a track write
// and plays it to the end; before its next write the Mac loads here, which ends the phone's playing and credits the
// 20 s: the play counts, and it is the phone's.
func TestPlayAfterTrackWriteHasDevice(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_short")
	e.advance(5 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), PositionMs: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	e.advance(20 * time.Second)
	e.cmd("mac", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}, Target: "here"})
	var dev string
	var n int
	e.s.St.R.QueryRow("SELECT count(*), coalesce(max(device_id), '') FROM plays WHERE song_id = 'so_short' AND source = 'live'").Scan(&n, &dev)
	if n != 1 {
		t.Fatalf("so_short played in full: %d live plays", n)
	}
	if dev != "phone" {
		t.Fatalf("the play of so_short is stored with device_id %q, want the holder phone", dev)
	}
}

// §7.9.13: a song of 30 s or less counts once it played to the end. The phone plays the last song,
// so_short (20 s), heartbeat at 0:10, and at its end writes {state: stopped, finished: true, release: true} with
// positionMs 0 (the stopped player's position): the song played to the end and must count.
func TestShortLastSongFinishedAtZero(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_short")
	e.advance(10 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, hb(10000)); err != nil {
		t.Fatal(err)
	}
	e.advance(10 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true,
		PositionMs: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	if n := livePlays(e); n != 1 {
		t.Fatalf("a 20 s last song played to its end, finished at positionMs 0: %d live plays", n)
	}
}

// Station skip rule (contract §7.9.5): an album left before its last track with fewer than half its tracks heard is a
// skip. A station album of three 20 s songs: the phone plays ss_1 (started by load here, so the tracking was reset)
// and ss_2 in full with track writes only (no heartbeat in a 20 s song), then jumps to the next album from ss_2.
// Two of three heard: no skip.
func TestResetTrackLosesHeard(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := e.s.St.W.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, name_key, artist_key, " +
		"doc, created_at, updated_at, changed_seq, song_count) VALUES('al_s', 'main', 'al_s', 'al_s', 'al_s', x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 3)")
	for _, id := range []string{"ss_1", "ss_2", "ss_3"} {
		must("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, duration_ms, "+
			"content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) "+
			"VALUES(?, 'al_s', 'main', ?, ?, ?, x'00', '', 1, 20000, '', 0, 0, '{}', 0, 0, 1)", id, id, id, id)
	}
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "ss_1", "ss_2", "ss_3", "so_3", "so_4")
	must("UPDATE queues SET station = 'liked' WHERE id = ?", r.QueueID)
	must("INSERT INTO autodj_served(user_id, station, album_id, served_at) VALUES('u_1', 'liked', 'al_s', ?)", e.s.Now().UnixMilli()-1000)
	e.advance(20 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), PositionMs: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	e.advance(20 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3), SongID: ptr("so_3"), PositionMs: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	if n := livePlays(e); n != 2 {
		t.Fatalf("ss_1 and ss_2 played in full: %d live plays", n)
	}
	var skipped int
	e.s.St.R.QueryRow("SELECT count(*) FROM autodj_served WHERE album_id = 'al_s' AND skipped_at IS NOT NULL").Scan(&skipped)
	if skipped != 0 {
		t.Fatal("al_s left after 2 of its 3 tracks were heard was recorded as a station skip")
	}
}

// §7.9.4 (paused-holder rule, resume window): the phone pauses (no release) and Segno is down for 2 h. After the
// restart the lease that ran out long ago must not be renewed: the first sweep expires it and, the resume window
// over, Play no longer goes to the phone.
func TestStartRevivesLongExpiredLease(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, pausedState()); err != nil {
		t.Fatal(err)
	}
	e.advance(2 * time.Hour) // the server was down: no sweep
	if err := e.s.Start(e.ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	l := e.live()
	if l.Queue.Lease != nil {
		t.Errorf("a lease that ran out 2 h before the restart lives on: expires %s", l.Queue.Lease.ExpiresAt)
	}
	if l.PlayTarget != nil && l.PlayTarget.DeviceID != nil && *l.PlayTarget.DeviceID == "phone" {
		t.Errorf("playTarget is the phone (%s) 2 h after its pause, the resume window long over", l.PlayTarget.Reason)
	}
}
