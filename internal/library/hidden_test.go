package library

import (
	"context"
	"errors"
	"testing"
	"time"
)

// Hidden tracks: a tombstone for the apps that the scanner keeps, Prune never forgets, and that comes back with its id.
func TestHiddenTracks(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	ctx := context.Background()
	e.build(album("A/X", "A", "X", 200, "One", "Two", "Three (Live)"))
	e.build(album("A/Copy", "A", "Copy", 200, "One", "Two", "Three (Live)")) // same bytes elsewhere: a duplicate
	e.scan(Request{})
	ids := e.songs()
	albumID := e.one("SELECT id FROM albums WHERE dir = 'A/X'")
	three := ids["A/X/03 Three (Live).flac"]
	seq := e.count("SELECT changed_seq FROM songs WHERE id = ?", three)

	if err := e.sc.SetHidden(ctx, albumID, map[string]bool{three: true}); err != nil {
		t.Fatal(err)
	}
	if n := e.count("SELECT song_count FROM albums WHERE id = ?", albumID); n != 2 {
		t.Errorf("song_count after hiding = %d, want 2", n)
	}
	if n := e.count("SELECT count(*) FROM songs WHERE id = ? AND removed_at IS NOT NULL AND hidden_at IS NOT NULL AND changed_seq > ?", three, seq); n != 1 {
		t.Fatal("hidden song is not a fresh tombstone (feed delete)")
	}

	// Rescans, full and after the file changed, keep it hidden with the same id; the duplicate copy keeps its own ids.
	e.scan(Request{Full: true})
	e.build(album("A/X", "A", "X", 300, "One", "Two", "Three (Live)")) // re-encoded: other bytes, same paths
	e.scan(Request{})
	if n := e.count("SELECT count(*) FROM songs WHERE id = ? AND hidden_at IS NOT NULL AND removed_at IS NOT NULL AND path = 'A/X/03 Three (Live).flac'", three); n != 1 {
		t.Fatal("hidden song not kept hidden across rescans")
	}
	if e.count("SELECT count(*) FROM songs WHERE album_id = ?", albumID) != 3 {
		t.Error("a rescan created a new song for the hidden file")
	}
	if got := e.songs()["A/Copy/03 Three (Live).flac"]; got == "" || got == three {
		t.Errorf("duplicate copy took the hidden song's id: %q", got)
	}
	if n := e.count("SELECT song_count FROM albums WHERE id = ?", albumID); n != 2 {
		t.Errorf("song_count after rescans = %d", n)
	}

	// Prune never forgets a hidden song.
	e.now = e.now.Add(40 * 24 * time.Hour)
	if err := e.sc.Prune(ctx); err != nil {
		t.Fatal(err)
	}
	if e.count("SELECT count(*) FROM songs WHERE id = ?", three) != 1 {
		t.Fatal("Prune deleted a hidden song")
	}

	// Hiding every track is refused.
	all := map[string]bool{}
	for _, id := range []string{ids["A/X/01 One.flac"], ids["A/X/02 Two.flac"], three} {
		all[id] = true
	}
	if err := e.sc.SetHidden(ctx, albumID, all); !errors.Is(err, ErrAllHidden) {
		t.Errorf("hiding all: %v", err)
	}

	// Showing it again: live, same id, user data sent again, counted again.
	e.st.W.Exec("INSERT INTO user_songs(user_id, song_id, play_count, ud_seq) VALUES('u_1', ?, 3, 1)", three)
	if err := e.sc.SetHidden(ctx, albumID, nil); err != nil {
		t.Fatal(err)
	}
	if got := e.songs()["A/X/03 Three (Live).flac"]; got != three {
		t.Fatalf("shown again with id %q, want %q", got, three)
	}
	if n := e.count("SELECT song_count FROM albums WHERE id = ?", albumID); n != 3 {
		t.Errorf("song_count after showing = %d", n)
	}
	if e.count("SELECT u.ud_seq > s.changed_seq AND play_count = 3 FROM user_songs u JOIN songs s ON s.id = u.song_id WHERE song_id = ?", three) != 1 {
		t.Error("user data not re-sent after the song")
	}

	// A hidden song whose file goes becomes an ordinary tombstone and is pruned.
	if err := e.sc.SetHidden(ctx, albumID, map[string]bool{three: true}); err != nil {
		t.Fatal(err)
	}
	e.rm("A/X/03 Three (Live).flac")
	e.scan(Request{})
	if e.count("SELECT count(*) FROM songs WHERE id = ? AND hidden_at IS NULL AND removed_at IS NOT NULL", three) != 1 {
		t.Fatal("removed hidden song is not an ordinary tombstone")
	}
	e.now = e.now.Add(40 * 24 * time.Hour)
	e.sc.Prune(ctx)
	if e.count("SELECT count(*) FROM songs WHERE id = ?", three) != 0 {
		t.Error("removed hidden song not pruned")
	}
	if e.count("SELECT count(*) FROM user_songs WHERE song_id = ?", three) != 0 {
		t.Error("pruned song's user data kept")
	}
}

// A replaced version keeps a hidden song hidden when the song keeps its id (inbox replacement: same folder).
func TestHiddenSurvivesReplacement(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two (Remix)"))
	e.scan(Request{})
	ids := e.songs()
	albumID := e.one("SELECT id FROM albums WHERE dir = 'A/X'")
	if err := e.sc.SetHidden(context.Background(), albumID, map[string]bool{ids["A/X/02 Two (Remix).flac"]: true}); err != nil {
		t.Fatal(err)
	}
	e.rm("A/X")
	e.build(album("A/X", "A", "X", 700, "One", "Two (Remix)", "Three (Remix)"))
	e.scan(Request{})
	if e.count("SELECT count(*) FROM songs WHERE id = ? AND hidden_at IS NOT NULL", ids["A/X/02 Two (Remix).flac"]) != 1 {
		t.Error("hidden song visible after replacement")
	}
	if n := e.count("SELECT song_count FROM albums WHERE id = ?", albumID); n != 2 {
		t.Errorf("song_count = %d, want 2 (One, Three)", n)
	}
}
