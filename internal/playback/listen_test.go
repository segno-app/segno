package playback

import (
	"segno/internal/catalog"
	"testing"
	"time"
)

// Continue Listening (BP-CONN-22/28) and album plays (BP-CONN-31): a visit starts a point once it is
// started; an album play is a pass over its tracks (al_1 is so_1, so_2, so_7, 3 × 200 s: all three counted plays,
// each at 100 s); the now-playing album is not in Continue.

// listens is the album's play count (BP-CONN-31) and the time of its last album play.
func (e *env) listens(album string) (n int, at *int64) {
	e.t.Helper()
	e.s.St.R.QueryRow("SELECT coalesce(max(play_count), 0), max(last_listened_at) FROM user_albums WHERE user_id = 'u_1' AND album_id = ?", album).Scan(&n, &at)
	return
}

func (e *env) step(q, lease string, in PlaybackInput) {
	e.t.Helper()
	if _, err := e.write("phone", q, lease, in); err != nil {
		e.t.Fatal(err)
	}
}

// shelf is Continue Listening: the albums with an open point, newest first, without the now-playing album.
func (e *env) shelf() []string {
	e.t.Helper()
	rows, err := e.s.St.R.Query("SELECT target_id FROM resume_points WHERE user_id = 'u_1' AND kind = 'album' " +
		"ORDER BY updated_at DESC")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	nowPlaying := e.s.NowPlayingAlbum(e.ctx, "u_1")
	var out []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		if id != nowPlaying {
			out = append(out, id)
		}
	}
	return out
}

// A pause 20 s into track 1 or a skip after a few seconds starts no point; a visit that is started does.
func TestContinueNeedsACountedPlay(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(20000))})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("paused 20 s into track 1: point %q", got)
	}
	lease = e.resume("phone")
	e.advance(5 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("skipped to track 2 after 25 s: point %q", got)
	}
	e.hear("phone", q, lease, 0, 120000) // track 2 counts at 100 s
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(120000))})
	if got := e.albumResume("al_1"); got != "so_2@120000" {
		t.Fatalf("paused after a counted play: point %q", got)
	}
	// An existing point is updated by a later visit also before its first counted play.
	lease = e.resume("phone")
	e.advance(10 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(130000))})
	if got := e.albumResume("al_1"); got != "so_2@130000" {
		t.Fatalf("second pause: %q", got)
	}
}

// Played through: the album play counts when its last track counts (100 s in, every track then counted once); the
// point goes and is not written again by a pause on the last track; the queue's end counts no second play.
func TestAlbumListenPlayedThrough(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if got := e.albumResume("al_1"); got != "so_2@0" {
		t.Fatalf("track 2: %q", got)
	}
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("a play at the last track's start: %d", n)
	}
	e.p.take()
	e.hear("phone", q, lease, 0, 90000)
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("a play before the last track counted: %d", n)
	}
	e.hb("phone", q, lease, 120000) // so_7 counts
	n, at := e.listens("al_1")
	if n != 1 || at == nil || *at != e.now.UnixMilli() {
		t.Fatalf("album play when the last track counts: %d at %v", n, at)
	}
	// BP-CONN-30/31: the album's userdata.updated carries the new count and dates; resume.deleted goes with it.
	var ud map[string]any
	evs := e.p.take()
	for _, p := range evs {
		if m, ok := p.data.(map[string]any); ok && p.typ == "userdata.updated" && m["kind"] == "album" {
			ud = m
		}
	}
	if ud == nil || ud["playCount"] != 1 || ud["lastListenedAt"] != catalog.FormatTime(*at) ||
		ud["lastPlayedAt"] != catalog.FormatTime(*at) {
		t.Fatalf("userdata.updated after the album play: %v", ud)
	}
	if !has(evs, "resume.deleted") {
		t.Fatal("no resume.deleted with the album play")
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("point after the album play: %q", got)
	}
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(120000))})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("a pause on the played last track wrote a point: %q", got)
	}
	lease = e.resume("phone")
	e.hear("phone", q, lease, 120000, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(200000)), Finished: true})
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("the queue's end counted again: %d", n)
	}
}

// Rule 1 for 1–3 tracks: a jump past a track counts no album play, however long the rest plays; the missing track's
// play later (within 14 days, from a playlist) completes it, without starting the album (rule 7).
func TestAlbumListenJumpNeedsEveryTrack(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 120000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)}) // jump past so_2
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(200000))})
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("so_2 left out: %d plays", n)
	}
	if got := e.albumResume("al_1"); got == "" {
		t.Fatal("no point without an album play")
	}
	started := e.startedAt("albums", "al_1")
	e.advance(3 * 24 * time.Hour)
	r, lease = e.playing("phone", "so_2", "so_3") // a playlist: so_2 three days later
	e.hear("phone", r.QueueID, lease, 0, 120000)
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("so_2 three days later: %d plays", n)
	}
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("point after the album play: %q", got)
	}
	if v := e.startedAt("albums", "al_1"); v != started {
		t.Fatalf("a playlist play moved lastStartedAt: %v, was %v", v, started)
	}
}

// A partial run (a playlist with two of al_1's songs) never counts a listen.
func TestAlbumListenWholeRunOnly(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_7")
	e.hear("phone", r.QueueID, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", r.QueueID, lease, 0, 180000)
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("two of three songs: %d listens", n)
	}
}

// Continue Listening leaves out the live queue's album while it plays and while it is paused inside the resume window;
// resume.updated tells the apps when it comes back.
func TestContinueLeavesOutNowPlaying(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 120000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if e.albumResume("al_1") == "" {
		t.Fatal("no point")
	}
	if got := e.shelf(); len(got) != 0 {
		t.Fatalf("playing: shelf %v", got)
	}
	if got := e.s.NowPlayingAlbum(e.ctx, "u_1"); got != "al_1" {
		t.Fatalf("now playing %q", got)
	}
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(0))})
	if got := e.shelf(); len(got) != 0 {
		t.Fatalf("paused inside the window: shelf %v", got)
	}
	e.advance(e.s.ResumeWindow + time.Second)
	if got := e.shelf(); len(got) != 1 || got[0] != "al_1" {
		t.Fatalf("paused past the window: shelf %v", got)
	}
	// Playing again takes it off the shelf, with resume.updated.
	e.p.take()
	res := e.cmd("phone", CommandInput{Action: "play"})
	if res.Lease == nil || res.Lease.LeaseID == nil {
		t.Fatalf("play: %+v", res)
	}
	e.step(q, *res.Lease.LeaseID, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0))})
	if got := e.shelf(); len(got) != 0 {
		t.Fatalf("playing again: shelf %v", got)
	}
	if !has(e.p.take(), "resume.updated") {
		t.Fatal("no resume.updated when it started playing")
	}
	// A playlist with one of its songs is not "now playing" for the album.
	e.playing("phone", "so_1", "so_3")
	if got := e.s.NowPlayingAlbum(e.ctx, "u_1"); got != "" {
		t.Fatalf("a partial run is now playing %q", got)
	}
}

// BP-CONN-28: a station album left early with fewer than half its tracks heard keeps its point; the skip still
// counts for the station's skip rule (it deleted the point before).
func TestStationSkipRuleKeepsResume(t *testing.T) {
	for cause, want := range map[string]int{"next": 1, "previous": 1, "jump": 1, "auto": 0, "repeat": 0, "resume": 0} {
		t.Run(cause, func(t *testing.T) { stationSkip(t, cause, want) })
	}
}

// stationSkip leaves a station album early with a track write of cause; want: the skips recorded (BP-CONN-11, only
// the user's hand counts).
func stationSkip(t *testing.T, cause string, want int) {
	e := newEnv(t)
	r, lease, albums := e.station()
	e.hear("phone", r.QueueID, lease, 0, 60000) // 60 s of track 1: started, no counted play
	before := e.albumResume(albums[0])
	if before == "" {
		t.Fatal("no point after 60 s heard")
	}
	next := -1
	for i, a := range albums {
		if a != albums[0] {
			next = i
			break
		}
	}
	e.advance(10 * time.Second)
	e.step(r.QueueID, lease, PlaybackInput{Kind: "track", Cause: cause, CurrentIndex: ptr(next)})
	var skipped int
	e.s.St.R.QueryRow("SELECT count(*) FROM autodj_served WHERE album_id = ? AND skipped_at IS NOT NULL", albums[0]).Scan(&skipped)
	if skipped != want {
		t.Fatalf("skips recorded: %d, want %d", skipped, want)
	}
	if got := e.albumResume(albums[0]); got == "" {
		t.Fatal("the skip deleted the point")
	}
}

// listenedOnLast plays al_1 (then al_2 when next) through to 120 s into its last track: one album play, no point.
func (e *env) listenedOnLast(songs ...string) (string, string) {
	e.t.Helper()
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", songs...)
	q := r.QueueID
	for i := 1; i <= 2; i++ {
		e.hear("phone", q, lease, 0, 180000)
		e.advance(20 * time.Second)
		e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(i)})
	}
	e.hear("phone", q, lease, 0, 120000)
	if n, _ := e.listens("al_1"); n != 1 || e.albumResume("al_1") != "" {
		e.t.Fatalf("setup: %d listens, point %q", n, e.albumResume("al_1"))
	}
	return q, lease
}

// The listen is kept per queue, so a fresh tracker (a Segno-applied move) or a trip to the next album and
// back writes no point for the listened album and counts no second listen.
func TestAlbumListenSurvivesTrackerReset(t *testing.T) {
	e := newEnv(t)
	q, lease := e.listenedOnLast("so_1", "so_2", "so_7")
	e.cmd("phone", CommandInput{Action: "seek", PositionMs: ptr(int64(10000))}) // applied by Segno: resetTrack
	e.hear("phone", q, lease, 10000, 130000)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(130000))})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("after a Segno move: point %q", got)
	}
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("after a Segno move: %d listens", n)
	}

	e = newEnv(t)
	q, lease = e.listenedOnLast("so_1", "so_2", "so_7", "so_3", "so_4")
	e.hear("phone", q, lease, 120000, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3)}) // into al_2
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)}) // previous: al_1's last track
	e.hear("phone", q, lease, 0, 120000)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(120000))})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("back from the next album: point %q", got)
	}
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("back from the next album: %d listens", n)
	}
}

// Repeat all back to track 1 is a new pass: 5 s and a pause start no point, a started visit does, and
// every track counted again is a second album play.
func TestAlbumListenRepeatAllWrap(t *testing.T) {
	e := newEnv(t)
	q, lease := e.listenedOnLast("so_1", "so_2", "so_7")
	e.hear("phone", q, lease, 120000, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(0)}) // wrap
	e.advance(5 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(5000))})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("5 s into the second pass: point %q", got)
	}
	lease = e.resume("phone")
	e.hear("phone", q, lease, 5000, 185000)
	e.advance(15 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if got := e.albumResume("al_1"); got != "so_2@0" {
		t.Fatalf("second pass, track 2: point %q", got)
	}
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 120000)
	if n, _ := e.listens("al_1"); n != 2 {
		t.Fatalf("second pass played through: %d listens", n)
	}
}

// A Segno move back to the run's first track is a new pass; track 1's play then starts a point.
func TestAlbumListenSegnoMoveToFirstTrack(t *testing.T) {
	e := newEnv(t)
	q, lease := e.listenedOnLast("so_1", "so_2", "so_7")
	e.cmd("phone", CommandInput{Action: "jump", Index: ptr(0)}) // applied by Segno (the presser holds the lease)
	e.hear("phone", q, lease, 0, 120000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if got := e.albumResume("al_1"); got != "so_2@0" {
		t.Fatalf("second pass after a Segno jump to track 1: point %q", got)
	}
}

// When Segno ends the holder's playing (another load here), the album's point is written from the
// settled tracking, as a pause would.
func TestAlbumPointOnSegnoStop(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	e.hear("phone", r.QueueID, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", r.QueueID, lease, 0, 60000)
	e.advance(10 * time.Second)
	e.playing("phone", "so_3", "so_4") // the lease moves: Segno ends al_1's playing at 1:10
	if got := e.albumResume("al_1"); got != "so_2@70000" {
		t.Fatalf("point after Segno stopped al_1: %q", got)
	}
}

// BP-CONN-31: back to track 1 and a jump onto the last track count nothing yet (track 1's
// repeat is the same pass); the last track's counted play does, with resume.deleted.
func TestAlbumListenOnJumpToLast(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.hear("phone", q, lease, 0, 180000)
	e.advance(20 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", q, lease, 0, 120000)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(0)}) // back to track 1
	e.hear("phone", q, lease, 0, 120000)                                                // so_1 again: a repeat in the pass
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)}) // jump to the last track
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("the jump alone: %d plays", n)
	}
	e.p.take()
	e.hear("phone", q, lease, 0, 120000)
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("every track counted, so_1 twice: %d plays", n)
	}
	if e.albumResume("al_1") != "" || !has(e.p.take(), "resume.deleted") {
		t.Fatal("the album play left the point or sent no resume.deleted")
	}
}

// BP-CONN-28: a queue that finished on the album's last track without an album play keeps the point at the last
// track, also after a load drops the queue.
func TestAlbumFinishedUnderHalfKeepsPoint(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.hear("phone", q, lease, 0, 120000)
	e.advance(10 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 30000)
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(200000)), Finished: true})
	if got := e.albumResume("al_1"); got != "so_7@0" {
		t.Fatalf("finished: point %q, want so_7@0", got)
	}
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("an album play with so_1 not counted: %d", n)
	}
	e.playing("phone", "so_3", "so_4")
	if got := e.albumResume("al_1"); got != "so_7@0" {
		t.Fatalf("finished, then a load: point %q", got)
	}
}

// BP-CONN-28 rule 4: an album left at its last track after that track counted as a play keeps no point, without an
// album play too (a Resume would only replay the song just heard): neither when the queue ends there nor when the
// queue moves on to another album.
func TestAlbumLastTrackPlayedDropsPoint(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	q := r.QueueID
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 60000)
	if got := e.albumResume("al_1"); got != "so_7@30000" {
		t.Fatalf("started on its last track: point %q, want so_7@30000", got)
	}
	e.p.take()
	e.hear("phone", q, lease, 60000, 120000) // so_7 (200 s) counts at 100 s
	e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), PositionMs: ptr(int64(200000)), Finished: true})
	if n, _ := e.listens("al_1"); n != 0 {
		t.Fatalf("an album play with so_1 and so_2 not counted: %d", n)
	}
	if got := e.albumResume("al_1"); got != "" || !has(e.p.take(), "resume.deleted") {
		t.Fatalf("finished on its played last track: point %q", got)
	}
	if p, _ := e.progress("al_1"); p != "unfinished" {
		t.Fatalf("progress %q", p)
	}

	// The same through a move to the next album, and a jump elsewhere.
	r, lease = e.playing("phone", "so_1", "so_2", "so_7", "so_3", "so_4")
	q = r.QueueID
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 120000)
	if got := e.albumResume("al_1"); got == "" {
		t.Fatal("a new visit started on its last track opened no point")
	}
	e.p.take()
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3)})
	if got := e.albumResume("al_1"); got != "" || !has(e.p.take(), "resume.deleted") {
		t.Fatalf("left after its played last track: point %q", got)
	}
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "jump", CurrentIndex: ptr(2)})
	e.hear("phone", q, lease, 0, 120000)
	if got := e.albumResume("al_1"); got == "" {
		t.Fatal("back on its last track: no point")
	}
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "jump", CurrentIndex: ptr(4)})
	if got := e.albumResume("al_1"); got != "" {
		t.Fatalf("jumped away from its played last track: point %q", got)
	}

	// The jump away that itself counts the short last track (so_6, 40 s of al_3) opens no point just to delete it.
	if _, err := e.s.St.W.Exec("UPDATE songs SET duration_ms = 40000 WHERE id = 'so_short'"); err != nil {
		t.Fatal(err)
	}
	r, lease = e.playing("phone", "so_5", "so_6", "so_short", "so_3", "so_4")
	q = r.QueueID
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "jump", CurrentIndex: ptr(2)})
	e.p.take()
	e.advance(31 * time.Second)
	e.step(q, lease, PlaybackInput{Kind: "track", Cause: "jump", CurrentIndex: ptr(4)})
	if ev := e.p.take(); has(ev, "resume.updated") || e.albumResume("al_3") != "" {
		t.Fatalf("jumped away as the last track counted: point %q", e.albumResume("al_3"))
	}
}

// The Continue card's target carries the album's rating for its badge.
func TestResumeTargetRating(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES('u_1', 'al_1', 4, 1) " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	e.s.St.W.Exec("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at) " +
		"VALUES('u_1', 'album', 'al_1', 'so_2', 1, 0, 1)")
	if g, err := e.s.GetResume(e.ctx, "u_1", "al_1"); err != nil || g.Target.UserRating != 4 {
		t.Fatalf("GET %+v, %v", g, err)
	}
}
