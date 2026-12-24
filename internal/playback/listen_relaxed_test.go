package playback

import (
	"testing"
	"time"
)

// BP-CONN-27: an album counts when all its tracks are somewhere in the queue, in any order, other songs allowed in
// between (al_1: so_1, so_2, so_7, 200 s each). The album play is every track counted (BP-CONN-31).

// Another album's song between al_1's tracks: the point moves past it, and the album play counts.
func TestAlbumListenInterleaved(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_5", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 180000) // so_1 counts
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)}) // so_5 (al_3) in between
	if got := e.albumResume("al_1"); got != "so_2@0" {
		t.Fatalf("leaving al_1 for another album's song: point %q, want so_2@0", got)
	}
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)}) // back to al_1: so_2
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3)}) // so_7
	e.hear("phone", q, lease, 0, 120000)                                                // so_7 counts: every track once
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("interleaved album played through: %d listens", n)
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("point after the listen: %q", got)
	}
	if e.s.NowPlayingAlbum(e.ctx, "u_1") != "al_1" {
		t.Fatal("the interleaved album is not the now-playing album")
	}
}

// Tracks in another order (so_2, so_7, so_1, a shuffled whole album) count: the album play counts on the third
// track counted, whichever it is.
func TestAlbumListenReorderedLastByAlbumOrder(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_2", "so_7", "so_1")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", q, lease, 0, 180000) // so_7 counts, the album's last track: not yet a play
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("two of three tracks: %d plays", n)
	}
	if got := e.albumResume("al_1"); got != "so_7@30000" { // written where so_7 was started (30 s heard)
		t.Fatalf("point %q", got)
	}
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 120000) // so_1 counts
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("shuffled whole album: %d plays", n)
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("point after the album play: %q", got)
	}
}

// Songs appended or another album around it change nothing; an album missing a track still never counts.
func TestAlbumListenNeedsEveryTrack(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_3", "so_1", "so_5", "so_7") // al_1 without so_2
	q := r.QueueID
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", q, lease, 0, 200000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 200000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3)})
	e.hear("phone", q, lease, 0, 200000)
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("al_1 without so_2: %d listens", n)
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("al_1 without so_2 wrote a point: %q", got)
	}
}
