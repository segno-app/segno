package playback

import (
	"testing"
	"time"
)

// BP-Q-05: Play of an album or playlist switches to its newest plain queue (same songs in order, not shuffled, not
// actively played by another device, finished or not) instead of creating another; an edited or shuffled one is left alone.

func (e *env) queueCount() (n int) {
	e.s.St.R.QueryRow("SELECT count(*) FROM queues WHERE station IS NULL").Scan(&n)
	return
}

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

func (e *env) playPlaylist() string {
	e.t.Helper()
	e.p.setOnline("phone")
	r := e.cmd("phone", CommandInput{Action: "load", PlaylistID: "pl_1", TargetHere: true})
	return r.Live.Queue.ID
}

func TestLoadReusesAlbumQueue(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone", "mac")
	first := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	e.patch("phone", PlaybackPatch{QueueID: first.ID, Index: ptr(1), PositionMs: 0})
	// Resume at the point: the same queue at the given place, no new row.
	e.advance(time.Minute)
	again := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", Index: ptr(2), PositionMs: ptr(int64(5000)), TargetHere: true}).Live.Queue
	if again.ID != first.ID || e.queueCount() != 1 {
		t.Fatalf("resume: queue %s (first %s), %d queues", again.ID, first.ID, e.queueCount())
	}
	if l := e.live(); l.Queue.CurrentIndex() != 2 || l.Queue.Playback.PositionMs != 5000 {
		t.Fatalf("resumed at %d/%d", l.Queue.CurrentIndex(), l.Queue.Playback.PositionMs)
	}
	// Finished: Play from Start reuses it at the first song and it is no longer finished.
	e.patch("phone", PlaybackPatch{QueueID: again.ID, PositionMs: 200000, Finished: true})
	e.advance(time.Minute)
	start := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	if l := e.live(); start.ID != first.ID || l.Queue.CurrentIndex() != 0 || l.Queue.Finished {
		t.Fatalf("play from start: queue %s, index %d, finished %v", start.ID, l.Queue.CurrentIndex(), l.Queue.Finished)
	}
	// Another album, then back: still the one queue per album.
	e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_2", TargetHere: true})
	if back := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue; back.ID != first.ID || e.queueCount() != 2 {
		t.Fatalf("back to al_1: queue %s, %d queues", back.ID, e.queueCount())
	}
	// Played on another device while phone holds it: creates a new queue for mac.
	if other := e.cmd("mac", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue; other.ID == first.ID {
		t.Fatal("reused the queue the phone holds")
	}
}

func TestLoadSkipsEditedOrShuffledQueue(t *testing.T) {
	e := newEnv(t)
	e.withPlaylist()
	q := e.playPlaylist()
	e.cmd("phone", CommandInput{Action: "edit_insert", At: "end", SongIDs: &[]string{"so_6"}})
	e.advance(time.Minute)
	q2 := e.playPlaylist()
	if q2 == q || e.queueCount() != 2 {
		t.Fatalf("edited queue reused: %s, %d queues", q2, e.queueCount())
	}
	e.cmd("phone", CommandInput{Action: "set_shuffle", Enabled: ptr(true)})
	e.advance(time.Minute)
	if q3 := e.playPlaylist(); q3 == q2 || q3 == q || e.queueCount() != 3 {
		t.Fatalf("shuffled queue reused: %s, %d queues", q3, e.queueCount())
	}
	e.advance(time.Minute)
	q4 := e.playPlaylist()
	q5 := e.playPlaylist()
	if q4 != q5 || e.queueCount() != 3 {
		t.Fatalf("plain queue: %s then %s, %d queues", q4, q5, e.queueCount())
	}
}

func TestEditInsertClearsPlaylistIdentity(t *testing.T) {
	e := newEnv(t)
	e.withPlaylist()
	e.playPlaylist()
	if got := e.live().Queue.PlaylistID; got != "pl_1" {
		t.Fatalf("loaded playlistId = %q, want pl_1", got)
	}
	// Removing a track from a playlist queue keeps its playlist identity.
	entryID := (*e.live().Queue.Entries)[2].EntryID
	rem := e.cmd("phone", CommandInput{Action: "edit_remove", EntryIDs: []string{entryID}})
	if got := rem.Live.Queue.PlaylistID; got != "pl_1" {
		t.Fatalf("after edit_remove playlistId = %q, want pl_1", got)
	}
	// Inserting additional tracks turns the queue into a mixed queue (no longer pl_1).
	ins := e.cmd("phone", CommandInput{Action: "edit_insert", At: "end", SongIDs: &[]string{"so_6"}})
	if got := ins.Live.Queue.PlaylistID; got != "" {
		t.Fatalf("after edit_insert response playlistId = %q, want empty", got)
	}
	if got := e.live().Queue.PlaylistID; got != "" {
		t.Fatalf("after edit_insert live playlistId = %q, want empty", got)
	}
}
