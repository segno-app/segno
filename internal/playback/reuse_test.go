package playback

import (
	"testing"
	"time"
)

// BP-Q-05: Play of an album or playlist switches to its newest plain queue (same songs in order, not shuffled, not
// leased by another device, finished or not) instead of creating another; an edited or shuffled one is left alone.

func (e *env) queueCount() (n int) {
	e.s.St.R.QueryRow("SELECT count(*) FROM queues WHERE station IS NULL").Scan(&n)
	return
}

// withPlaylist gives the service a catalog and the playlist pl_1 of u_1: so_3, so_5, so_1.
func (e *env) withPlaylist() {
	e.t.Helper()
	e.withCatalog()
	for _, q := range []string{
		"INSERT INTO playlists(id, owner_id, name, sort_key, version, created_at, updated_at, changed_seq) " +
			"VALUES('pl_1', 'u_1', 'Road', x'00', 1, 0, 0, 1)",
		"INSERT INTO playlist_songs(playlist_id, pos, song_id) VALUES('pl_1', 0, 'so_3'), ('pl_1', 1, 'so_5'), ('pl_1', 2, 'so_1')",
	} {
		if _, err := e.s.St.W.Exec(q); err != nil {
			e.t.Fatal(err)
		}
	}
}

// playPlaylist loads pl_1 and plays it here on the phone; it returns the queue and the lease.
func (e *env) playPlaylist() (string, string) {
	e.t.Helper()
	e.p.setOnline("phone")
	r := e.cmd("phone", CommandInput{Action: "load", PlaylistID: "pl_1", Target: "here"})
	if r.Outcome != "play_here" || r.Lease == nil || r.Lease.LeaseID == nil {
		e.t.Fatalf("load playlist: %+v", r)
	}
	return r.QueueID, *r.Lease.LeaseID
}

func TestLoadReusesAlbumQueue(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone", "mac")
	first := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", Target: "here"})
	e.step(first.QueueID, *first.Lease.LeaseID, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	// Resume at the point: the same queue at the given place, no new row.
	e.advance(time.Minute)
	again := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", Index: ptr(2), PositionMs: ptr(int64(5000)), Target: "here"})
	if again.QueueID != first.QueueID || e.queueCount() != 1 {
		t.Fatalf("resume: queue %s (first %s), %d queues", again.QueueID, first.QueueID, e.queueCount())
	}
	if l := e.live(); l.Queue.CurrentIndex != 2 || l.Queue.PositionMs != 5000 {
		t.Fatalf("resumed at %d/%d", l.Queue.CurrentIndex, l.Queue.PositionMs)
	}
	// Finished: Play from Start reuses it at the first song and it is no longer finished.
	e.step(again.QueueID, *again.Lease.LeaseID, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true})
	e.advance(time.Minute)
	start := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", Target: "here"})
	if l := e.live(); start.QueueID != first.QueueID || l.Queue.CurrentIndex != 0 || l.Queue.Finished {
		t.Fatalf("play from start: queue %s, index %d, finished %v", start.QueueID, l.Queue.CurrentIndex, l.Queue.Finished)
	}
	// Another album, then back: still the one queue per album.
	e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_2", Target: "here"})
	if back := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", Target: "here"}); back.QueueID != first.QueueID ||
		e.queueCount() != 2 {
		t.Fatalf("back to al_1: queue %s, %d queues", back.QueueID, e.queueCount())
	}
	// Played on another device: a new queue for this one.
	if other := e.cmd("mac", CommandInput{Action: "load", AlbumID: "al_1", Target: "here"}); other.QueueID == first.QueueID {
		t.Fatal("reused the queue the phone holds")
	}
}

func TestLoadSkipsEditedOrShuffledQueue(t *testing.T) {
	e := newEnv(t)
	e.withPlaylist()
	q, _ := e.playPlaylist()
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "append", SongIDs: []string{"so_6"}}); err != nil {
		t.Fatal(err)
	}
	e.advance(time.Minute)
	q2, _ := e.playPlaylist()
	if q2 == q || e.queueCount() != 2 {
		t.Fatalf("edited queue reused: %s, %d queues", q2, e.queueCount())
	}
	e.cmd("phone", CommandInput{Action: "shuffle", On: ptr(true)})
	e.advance(time.Minute)
	if q3, _ := e.playPlaylist(); q3 == q2 || q3 == q || e.queueCount() != 3 {
		t.Fatalf("shuffled queue reused: %s, %d queues", q3, e.queueCount())
	}
	// The plain one is reused from now on.
	e.advance(time.Minute)
	q4, _ := e.playPlaylist()
	q5, _ := e.playPlaylist()
	if q4 != q5 || e.queueCount() != 3 {
		t.Fatalf("plain queue: %s then %s, %d queues", q4, q5, e.queueCount())
	}
}

// BP-Q-05, BP-CONN-06: a load that reuses the queue playing here settles the song playing until then, as the drop of
// a replaced queue does: its last seconds count toward its play.
func TestLoadReuseSettlesThePlayingSong(t *testing.T) {
	e := newEnv(t)
	e.withPlaylist()
	q, lease := e.playPlaylist()
	e.hear("phone", q, lease, 0, 90000) // 90 s of so_3 (200 s): no play yet
	e.advance(20 * time.Second)
	if r := e.cmd("phone", CommandInput{Action: "load", PlaylistID: "pl_1", Index: ptr(2), Target: "here"}); r.QueueID != q {
		t.Fatalf("not reused: %s", r.QueueID)
	}
	var n int
	e.s.St.R.QueryRow("SELECT count(*) FROM plays WHERE song_id = 'so_3' AND source = 'live'").Scan(&n)
	if n != 1 {
		t.Fatalf("so_3 plays %d", n)
	}
}
