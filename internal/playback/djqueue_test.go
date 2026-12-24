package playback

import (
	"errors"
	"testing"
	"time"
)

// One queue per DJ (BP-CONN-34, §10.1): each station keeps its own hidden queue; load {stationId} continues it. The
// numbers in the test comments are those of BP-CONN-34.

// djq is the user's queue of station (nil when there is none).
func (e *env) djq(station string) *row {
	e.t.Helper()
	r, err := djQueue(e.ctx, e.s.St.R, "u_1", station)
	if err != nil {
		e.t.Fatal(err)
	}
	return r
}

// park plays a plain queue (so_5, so_6) here on device, so the DJ queue playing until now is left; its lease.
func (e *env) park(device string) (string, string) {
	e.t.Helper()
	r, lease := e.playing(device, "so_5", "so_6")
	return r.QueueID, lease
}

// albumsOf lists the album of each item of r.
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

// BP-CONN-34 (1) and (2): a second DJ gets its own queue; choosing the first again switches to its queue at its place (same id,
// no queue.created), and both stay out of GET /queues.
func TestDJQueueContinuesAtItsPlace(t *testing.T) {
	e := newEnv(t)
	r, lease, _ := e.station()
	liked := r.QueueID
	e.hb("phone", liked, lease, 30000)
	e.hb("phone", liked, lease, 60000)
	calm := e.cmd("phone", CommandInput{Action: "load", StationID: "calm", Target: "here"})
	if calm.QueueID == liked || e.djq("calm") == nil {
		t.Fatalf("calm reused liked's queue: %s", calm.QueueID)
	}
	e.advance(time.Minute)
	e.p.take()
	back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	if back.QueueID != liked || back.Outcome != "play_here" {
		t.Fatalf("liked again: %+v", back)
	}
	if back.Queue.CurrentIndex != 0 || back.Queue.PositionMs < 60000 {
		t.Fatalf("liked continued at %d/%d, want item 0 at 1:00", back.Queue.CurrentIndex, back.Queue.PositionMs)
	}
	if has(e.p.take(), "queue.created") {
		t.Fatal("queue.created on continuing a DJ")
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
		t.Fatalf("GET /queues?station=all: %d queues, want the two DJ queues", len(all))
	}
}

// BP-CONN-34 (2): the live DJ that another device plays is taken over at its place, never copied.
func TestDJQueueTakeover(t *testing.T) {
	e := newEnv(t)
	r, lease, _ := e.station()
	e.p.setOnline("phone", "mac")
	e.hb("phone", r.QueueID, lease, 30000)
	e.p.take()
	res := e.cmd("mac", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	if res.QueueID != r.QueueID || res.Outcome != "play_here" || res.Queue.PositionMs < 30000 {
		t.Fatalf("takeover: %+v", res)
	}
	if find(e.p.take(), "phone", "queue.command", "stop") == nil {
		t.Fatal("the phone was not stopped")
	}
}

// BP-CONN-34 (3): up to 12 hours away the DJ continues at the exact position; longer, its current song starts again at
// 0:00 (a new start: it counts again) on the same item.
func TestDJQueueLongBreakRestartsSong(t *testing.T) {
	for _, away := range []time.Duration{11 * time.Hour, 13 * time.Hour} {
		e := newEnv(t)
		r, lease, _ := e.station()
		e.heard("phone", r.QueueID, lease) // so the song counted once, at 2:00
		e.park("phone")
		e.advance(away)
		back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
		if back.QueueID != r.QueueID || back.Queue.CurrentIndex != 0 {
			t.Fatalf("%v: %+v", away, back)
		}
		lease = *back.Lease.LeaseID
		if away < DJRestartAfter {
			if back.Queue.PositionMs < 120000 {
				t.Fatalf("%v away: position %d, want 2:00", away, back.Queue.PositionMs)
			}
			continue
		}
		if back.Queue.PositionMs != 0 {
			t.Fatalf("%v away: position %d, want 0:00", away, back.Queue.PositionMs)
		}
		e.heard("phone", r.QueueID, lease)
		if n := livePlays(e); n != 2 {
			t.Fatalf("%v away: %d plays, want the song counted again", away, n)
		}
	}
}

// BP-CONN-34 (4): a dislike on the station takes the album out of the parked queue at once; the cursor moves to the next
// album at 0:00.
func TestDJQueueDislikeWhileParked(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	e.hb("phone", r.QueueID, lease, 30000)
	e.park("phone")
	e.p.take()
	if err := e.s.SetDislike(e.ctx, "u_1", "liked", albums[0], true); err != nil {
		t.Fatal(err)
	}
	if !has(e.p.take(), "queue.updated") {
		t.Fatal("no queue.updated for the parked queue")
	}
	q := e.djq("liked")
	got := e.albumsOf(q)
	if contains(got, albums[0]) || q.idx != 0 || q.pos != 0 {
		t.Fatalf("parked queue after the dislike: %v at %d/%d", got, q.idx, q.pos)
	}
	back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	if back.QueueID != r.QueueID || back.Queue.PositionMs != 0 || *(*back.Queue.AlbumIDs)[0] == albums[0] {
		t.Fatalf("liked again: %+v", back.Queue)
	}
}

// BP-CONN-34 (4): on the switch Segno drops an album with an album play in another queue since the DJ was parked, and an
// album removed from the library.
func TestDJQueueDropsStaleAlbums(t *testing.T) {
	for _, how := range []string{"played elsewhere", "removed"} {
		e := newEnv(t)
		r, lease, albums := e.station()
		e.hb("phone", r.QueueID, lease, 30000)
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
			songs := []string{}
			rows, _ := e.s.St.R.Query("SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL ORDER BY id", next)
			for rows.Next() {
				var id string
				rows.Scan(&id)
				songs = append(songs, id)
			}
			rows.Close()
			pr, pl := e.playing("phone", songs...)
			for i := range songs {
				if i > 0 {
					if _, err := e.write("phone", pr.QueueID, pl, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(i), PositionMs: ptr(int64(0))}); err != nil {
						t.Fatal(err)
					}
				}
				e.heard("phone", pr.QueueID, pl)
			}
			var n int
			e.s.St.R.QueryRow("SELECT coalesce((SELECT play_count FROM user_albums WHERE user_id = 'u_1' AND album_id = ?), 0)", next).Scan(&n)
			if n != 1 {
				t.Fatalf("%s: album plays %d, want 1", how, n)
			}
		case "removed":
			e.s.St.W.Exec("UPDATE songs SET removed_at = 1 WHERE album_id = ?", next)
		}
		back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
		if back.QueueID != r.QueueID || back.Queue.CurrentIndex != 0 || back.Queue.PositionMs < 30000 {
			t.Fatalf("%s: the current album moved: %+v", how, back.Queue)
		}
		for _, a := range *back.Queue.AlbumIDs {
			if a != nil && *a == next || a == nil {
				t.Fatalf("%s: album %s still in the queue", how, next)
			}
		}
	}
}

// BP-CONN-34 (4): a parked queue whose albums all went starts fresh on the next start, in the same queue.
func TestDJQueueEmptiedStartsFresh(t *testing.T) {
	e := newEnv(t)
	r, _, albums := e.station()
	e.park("phone")
	for _, a := range albums {
		if err := e.s.SetDislike(e.ctx, "u_1", "liked", a, true); err != nil {
			t.Fatal(err)
		}
	}
	if q := e.djq("liked"); len(q.items) != 0 {
		t.Fatalf("parked queue keeps %d items", len(q.items))
	}
	back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	if back.QueueID != r.QueueID || back.Queue.ItemCount == 0 || back.Queue.CurrentIndex != 0 || back.Queue.PositionMs != 0 {
		t.Fatalf("fresh start: %+v", back.Queue)
	}
}

// BP-CONN-34 (5): a DJ's pick leaves out the albums still to play in the user's other DJ queues. A day later the parked
// albums are no longer pending (BP-DJ-01), so only this rule keeps them out; several runs, as the pick is random.
func TestDJQueuePickSkipsParkedAlbums(t *testing.T) {
	for i := 0; i < 6; i++ {
		e := newEnv(t)
		_, _, albums := e.station() // Liked holds two of the three albums
		e.park("phone")
		e.advance(25 * time.Hour)
		calm := e.cmd("phone", CommandInput{Action: "load", StationID: "calm", Target: "here"})
		if first := *(*calm.Queue.AlbumIDs)[0]; contains(albums, first) {
			t.Fatalf("run %d: calm starts with %s, parked in Liked (%v)", i, first, albums)
		}
	}
}

// BP-CONN-34 (6): a parked DJ queue untouched for 14 days is deleted like any queue; the live one is kept.
func TestDJQueueTimesOut(t *testing.T) {
	e := newEnv(t)
	r, _, _ := e.station()
	_, lease := e.park("phone")
	e.write("phone", e.live().Queue.ID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(0))})
	e.advance(15 * 24 * time.Hour)
	e.expire()
	e.p.take()
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if e.djq("liked") != nil {
		t.Fatal("the parked DJ queue outlived 14 days")
	}
	if d := find(e.p.take(), "", "queue.deleted", ""); d == nil || d["queueId"] != r.QueueID {
		t.Fatalf("queue.deleted %v", d)
	}
	if e.live().Queue == nil {
		t.Fatal("the live queue was deleted")
	}
}

// BP-CONN-11: leaving a DJ mid-album for another queue records no skip, and neither does coming back.
func TestDJQueueParkingIsNoSkip(t *testing.T) {
	e := newEnv(t)
	r, lease, _ := e.station()
	e.hb("phone", r.QueueID, lease, 30000)
	e.park("phone")
	e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
	var n int
	e.s.St.R.QueryRow("SELECT count(*) FROM autodj_served WHERE skipped_at IS NOT NULL").Scan(&n)
	if n != 0 {
		t.Fatalf("%d skips recorded", n)
	}
}

// BP-CONN-34 (7): the end-of-queue switch goes to the set station's own queue at its place.
func TestDJQueueEndOfQueueContinues(t *testing.T) {
	e := newEnv(t)
	r, lease, _ := e.station()
	e.setEnd("station", "liked")
	e.p.setOnline("phone", "mac")
	e.hb("phone", r.QueueID, lease, 30000)
	e.hb("phone", r.QueueID, lease, 60000)
	album, alease := e.park("phone")
	e.p.take()
	e.finish(album, alease)
	sw := find(e.p.take(), "phone", "queue.command", "switch")
	if sw == nil || sw["queueId"] != r.QueueID {
		t.Fatalf("end-of-queue switch %v, want liked's queue %s", sw, r.QueueID)
	}
	args, _ := sw["args"].(map[string]any)
	if args["index"] != 0 || args["positionMs"].(int64) < 60000 {
		t.Fatalf("switch args %v, want item 0 at 1:00", args)
	}
}

// BP-CONN-34 (2): a DJ continued on its last album gets the next album in the switch's own write: the routed start already
// carries it, and no items command follows.
func TestDJQueueRefillsInTheSwitch(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	e.p.setOnline("phone", "mac")
	e.hb("phone", r.QueueID, lease, 30000)
	e.park("phone")
	other := ""
	for _, a := range albums {
		if a != albums[0] {
			other = a
		}
	}
	if err := e.s.SetDislike(e.ctx, "u_1", "liked", other, true); err != nil { // only the current album is left
		t.Fatal(err)
	}
	if got := e.albumsOf(e.djq("liked")); contains(got, other) {
		t.Fatalf("parked queue %v", got)
	}
	e.p.take()
	back := e.cmd("mac", CommandInput{Action: "load", StationID: "liked"}) // routed to the phone
	if back.Outcome != "sent" || back.QueueID != r.QueueID {
		t.Fatalf("liked again: %+v", back)
	}
	ev := e.p.take()
	if find(ev, "phone", "queue.command", "items") != nil {
		t.Fatal("an items command after the switch")
	}
	q := e.djq("liked")
	got := e.albumsOf(q)
	if got[q.idx] != albums[0] || q.pos < 30000 || got[len(got)-1] == albums[0] {
		t.Fatalf("after the switch: %v at %d/%d", got, q.idx, q.pos)
	}
}

// BP-CONN-34 (3), routed: after a long break the switch routed to the phone starts the song at 0:00, and its credit
// starts anew whatever write confirms it (a playing state at 0:00 or a little past it, BP-CONN-06), so the song counts
// again.
func TestDJQueueLongBreakRoutedCountsAgain(t *testing.T) {
	for _, at := range []int64{0, 250} {
		e := newEnv(t)
		r, lease, _ := e.station()
		e.p.setOnline("phone", "mac")
		e.heard("phone", r.QueueID, lease)
		_, pl := e.park("phone")
		e.write("phone", e.live().Queue.ID, pl, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(1000))})
		e.advance(13 * time.Hour)
		e.p.take()
		if back := e.cmd("admin-web", CommandInput{Action: "load", StationID: "liked"}); back.Outcome != "sent" || back.QueueID != r.QueueID {
			t.Fatalf("at %d: liked again: %+v", at, back)
		}
		sw := find(e.p.take(), "phone", "queue.command", "switch")
		if sw == nil || sw["args"].(map[string]any)["positionMs"] != int64(0) {
			t.Fatalf("at %d: routed switch %v", at, sw)
		}
		nl := *sw["lease"].(*Lease).LeaseID
		if _, err := e.write("phone", r.QueueID, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(at)}); err != nil {
			t.Fatal(err)
		}
		e.heard("phone", r.QueueID, nl)
		if n := livePlays(e); n != 2 {
			t.Fatalf("at %d: %d plays, want the song counted again", at, n)
		}
	}
}

// BP-CONN-34 (2): choosing the live DJ while another device plays it is Play: the holder keeps its place (play, not a
// load or switch back to the stored position), and the queue is not changed, even with a stale album in it.
func TestDJQueueLiveIsPlay(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	e.p.setOnline("phone", "mac")
	e.hb("phone", r.QueueID, lease, 30000)
	e.s.St.W.Exec("UPDATE songs SET removed_at = 1 WHERE album_id = ?", albums[len(albums)-1])
	v := e.djq("liked").version
	e.advance(10 * time.Second)
	e.p.take()
	res := e.cmd("mac", CommandInput{Action: "load", StationID: "liked"})
	ev := e.p.take()
	if res.Outcome != "sent" || find(ev, "phone", "queue.command", "play") == nil ||
		find(ev, "phone", "queue.command", "load") != nil || find(ev, "phone", "queue.command", "switch") != nil {
		t.Fatalf("live DJ chosen again: %+v, events %v", res, summary(ev))
	}
	if q := e.djq("liked"); q.version != v || q.holder() != "phone" {
		t.Fatalf("the playing DJ queue changed: version %d → %d, holder %s", v, q.version, q.holder())
	}
}

// BP-CONN-34 (4): a stale current album moves the cursor to the first item after it at 0:00; a finished DJ queue
// starts fresh in the same queue.
func TestDJQueueStaleCurrentAndFinished(t *testing.T) {
	for _, how := range []string{"current removed", "finished"} {
		e := newEnv(t)
		r, lease, albums := e.station()
		e.hb("phone", r.QueueID, lease, 30000)
		e.park("phone")
		switch how {
		case "current removed":
			e.s.St.W.Exec("UPDATE songs SET removed_at = 1 WHERE album_id = ?", albums[0])
		case "finished":
			e.s.St.W.Exec("UPDATE queues SET finished = 1 WHERE id = ?", r.QueueID)
		}
		back := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", Target: "here"})
		q := e.djq("liked")
		got := e.albumsOf(q)
		if back.QueueID != r.QueueID || q.idx != 0 || q.finished || q.pos != 0 || len(got) == 0 {
			t.Fatalf("%s: %v at %d/%d finished %v", how, got, q.idx, q.pos, q.finished)
		}
		if how == "current removed" && contains(got, albums[0]) {
			t.Fatalf("%s: the removed album is still there: %v", how, got)
		}
	}
}

// BP-CONN-34 (4): a dislike leaves the live DJ queue to Dislike itself (djSkip), and on a parked queue it keeps
// updatedAt, so the park time does not move.
func TestDJQueueDislikeLiveUntouchedParkedKeepsUpdatedAt(t *testing.T) {
	e := newEnv(t)
	r, _, albums := e.station()
	other := albums[len(albums)-1]
	before := e.djq("liked")
	if err := e.s.SetDislike(e.ctx, "u_1", "liked", other, true); err != nil {
		t.Fatal(err)
	}
	if q := e.djq("liked"); q.version != before.version || len(q.items) != len(before.items) {
		t.Fatalf("the live DJ queue changed: %d items, version %d", len(q.items), q.version)
	}
	e.park("phone")
	parked := e.djq("liked")
	e.advance(time.Hour)
	if err := e.s.SetDislike(e.ctx, "u_1", "liked", albums[0], true); err != nil {
		t.Fatal(err)
	}
	q := e.djq("liked")
	if q.id != r.QueueID || q.updatedAt != parked.updatedAt || q.version != parked.version+1 {
		t.Fatalf("parked dislike: updatedAt %d → %d, version %d → %d", parked.updatedAt, q.updatedAt, parked.version, q.version)
	}
}

// BP-CONN-34 (7) with BP-CONN-04: the end-of-queue switch to a DJ queue on its last album carries the refill, and a
// cannot_play answer still reverts to the finished album queue.
func TestDJQueueEndOfQueueRefillRevert(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	e.setEnd("station", "liked")
	e.p.setOnline("phone", "mac")
	e.hb("phone", r.QueueID, lease, 30000)
	album, alease := e.park("phone")
	if err := e.s.SetDislike(e.ctx, "u_1", "liked", albums[len(albums)-1], true); err != nil { // only the current album left
		t.Fatal(err)
	}
	n := len(e.djq("liked").items)
	e.p.take()
	e.finish(album, alease)
	sw := find(e.p.take(), "phone", "queue.command", "switch")
	if sw == nil || sw["queueId"] != r.QueueID || len(e.djq("liked").items) <= n {
		t.Fatalf("switch %v, %d items (were %d)", sw, len(e.djq("liked").items), n)
	}
	nl := *sw["lease"].(*Lease).LeaseID
	e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, nl, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandID: sw["commandId"].(string), CommandError: CannotPlay})
	deadline := time.Now().Add(2 * time.Second)
	for *e.live().LiveQueueID != album {
		if time.Now().After(deadline) {
			t.Fatalf("not reverted: live %s", *e.live().LiveQueueID)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// BP-CONN-34 (2): a current album that became the queue's last after the start's pre-check (a dislike, a play
// elsewhere) has the write ask for the next album instead of committing a queue that runs dry; the retry commits.
func TestDJQueueLastAlbumAfterThePreCheck(t *testing.T) {
	e := newEnv(t)
	r, lease, albums := e.station()
	e.hb("phone", r.QueueID, lease, 30000)
	e.park("phone")
	for _, a := range albums { // written as segno autodj-dislike does: the parked queue keeps them until the switch
		if a == albums[0] {
			continue
		}
		if err := e.s.RecordDislike(e.ctx, "u_1", "liked", a, true); err != nil {
			t.Fatal(err)
		}
	}
	in := CommandInput{Action: "load", StationID: "liked", Target: "here"}
	if _, err := e.s.switchStation(e.ctx, "u_1", "phone", stationByID("liked"), in, nil, nil); !errors.Is(err, errNeedRefill) {
		t.Fatalf("switch without the next album: %v", err)
	}
	if back := e.cmd("phone", in); back.QueueID != r.QueueID {
		t.Fatalf("the start: %+v", back)
	}
	got := e.albumsOf(e.djq("liked"))
	if got[0] != albums[0] || got[len(got)-1] == albums[0] {
		t.Fatalf("not refilled: %v", got)
	}
}
