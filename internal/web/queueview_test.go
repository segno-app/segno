package web

import (
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
	"segno/internal/playback"
)

func song(id, album string, track int) *catalog.Song {
	s := &catalog.Song{ID: id, Title: "T" + id, AlbumID: album, AlbumName: "A" + album, DurationMs: 180_000}
	if track > 0 {
		s.Track = &track
	}
	s.ArtistName, s.AlbumArtistName = "Artist", "Artist"
	return s
}

// Runs and the resume run (ADR-14): one run per consecutive album, the same album twice gives two runs,
// one-song runs count, runs without an album are left out; resume = the first run ending after the current item, the
// next album run when the current item has no album, else the last.
func TestRunsAndResume(t *testing.T) {
	songs := []*catalog.Song{song("1", "a", 1), song("2", "a", 2), song("3", "", 0), song("4", "b", 1), song("5", "a", 3), nil}
	runs := albumRuns(songs)
	if len(runs) != 3 || runs[0].Start != 0 || runs[0].Count != 2 || runs[1].AlbumID != "b" || runs[1].Count != 1 ||
		runs[1].Title != "T4" || runs[2].AlbumID != "a" || runs[2].Start != 4 {
		t.Fatalf("runs %+v", runs)
	}
	for cur, want := range map[int]int{0: 0, 1: 0, 2: 1, 3: 1, 4: 2, 5: 2, 9: 2} {
		if got := resumeRun(runs, cur); got != want {
			t.Errorf("current %d: resume %d, want %d", cur, got, want)
		}
	}
	st := makeStrip(songs, 3, false)
	if !st.Ring || st.Runs[0].State != "played" || st.Runs[1].State != "resume" || st.Runs[2].State != "next" ||
		queueTitleFor(st) != "T4" || !strings.Contains(st.Runs[1].Tip, "2nd of 3 · resumes here · Click to play from here") {
		t.Fatalf("strip %+v", st)
	}
	if fin := makeStrip(songs, 3, true); fin.Ring || fin.Runs[0].State == "played" {
		t.Fatalf("finished strip %+v", fin)
	}
	if one := makeStrip(songs[:2], 0, false); one.Ring || queueTitleFor(one) != "Aa" {
		t.Fatalf("one run: %+v", one)
	}
	if queueTitleFor(makeStrip(nil, 0, false)) != "Queue" {
		t.Fatal("an empty queue's title")
	}
}

// The strip's fixed window: capacity from the width (at least 3), all fit without fade; else the resume cover is
// normally the 3rd, clamped at the end, with an extra cover past a cut right edge.
func TestStripWindow(t *testing.T) {
	if w := windowFor(5, 8, 4); w.Start != 0 || w.Count != 5 || w.Extra || w.HiddenBefore != 0 || w.HiddenAfter != 0 {
		t.Fatalf("all fit: %+v", w)
	}
	if w := windowFor(20, 8, 10); w.Start != 8 || w.Count != 8 || !w.Extra || w.HiddenBefore != 8 || w.HiddenAfter != 4 {
		t.Fatalf("middle: %+v", w)
	}
	if w := windowFor(20, 8, 19); w.Start != 12 || w.Extra || w.HiddenAfter != 0 {
		t.Fatalf("end: %+v", w)
	}
	if w := windowFor(20, 8, 0); w.Start != 0 || w.HiddenBefore != 0 || w.HiddenAfter != 12 {
		t.Fatalf("start: %+v", w)
	}
	if got := hiddenTitle(10, 5); got != "10 earlier albums · 5 more after" {
		t.Fatalf("title %q", got)
	}
	if got := hiddenTitle(1, 0); got != "1 earlier album" {
		t.Fatalf("title %q", got)
	}
}

// The caption: "Playing on X · N songs" while another device plays it; else DJ, the song count and the place.
func TestQueueCaption(t *testing.T) {
	now := time.Date(2026, 11, 24, 15, 0, 0, 0, time.Local)
	at := func(d time.Duration) *string { s := catalog.FormatTime(now.Add(-d).UnixMilli()); return &s }
	pixel := &catalog.DeviceRef{DeviceID: "d1", DeviceName: "Pixel"}
	pixelPlayer := &playback.PlayerRef{DeviceID: "d1", DeviceName: "Pixel"}
	kinds := map[string]string{"d1": "phone"}
	q := &playback.Queue{ItemCount: 17, State: "playing"}
	active := &playback.ActivePlayer{DeviceID: "d1", DeviceName: "Galaxy S25", ActivationKind: "play"}
	if c := queueCaption(q, active, kinds, now); c.PlayingOn != "Galaxy S25" || c.Kind != "phone" || c.Text != "17 songs" {
		t.Fatalf("playing: %+v", c)
	}
	q = &playback.Queue{ItemCount: 1, State: "paused", PlayedBy: pixelPlayer, PlayedAt: at(2 * time.Hour), UpdatedAt: *at(time.Minute)}
	if c := queueCaption(q, nil, kinds, now); c.Text != "1 song · Pixel · 2 hours ago" {
		t.Fatalf("paused: %q", c.Text)
	}
	q = &playback.Queue{ItemCount: 9, Finished: true, Station: "liked", PlayedBy: pixelPlayer, UpdatedAt: *at(time.Hour)}
	if c := queueCaption(q, nil, kinds, now); c.Text != "DJ · 9 songs · Finished on Pixel" {
		t.Fatalf("finished: %q", c.Text)
	}
	q = &playback.Queue{UpdatedBy: pixel, UpdatedAt: *at(-time.Hour)} // in the future: now
	if c := queueCaption(q, nil, kinds, now); c.Text != "Empty · Pixel · just now" {
		t.Fatalf("empty: %q", c.Text)
	}
	for d, want := range map[time.Duration]string{30 * time.Second: "just now", 5 * time.Minute: "5 minutes ago",
		time.Minute: "1 minute ago", 3 * time.Hour: "3 hours ago", 20 * time.Hour: "yesterday", 3 * 24 * time.Hour: "3 days ago"} {
		if got := relFull(now, now.Add(-d)); got != want {
			t.Errorf("%v: %q, want %q", d, got, want)
		}
	}
}

// Grouping (BP-Q-07): album blocks get a header (disc headers only with several discs); every other item is a
// standalone row; never reordered; only the current row is marked.
func TestTrackList(t *testing.T) {
	d1, d2 := 1, 2
	songs := []*catalog.Song{song("1", "a", 1), song("2", "a", 2), song("3", "a", 3), song("4", "b", 1), song("5", "b", 2),
		song("6", "", 0), song("7", "c", 2), song("8", "c", 1), song("9", "c", 1)} // c out of track order
	songs[6].Disc, songs[7].Disc, songs[8].Disc = &d1, &d1, &d2
	songs[8].ArtistName = "Guest" // a compilation: the artist line in the block
	l := trackList(songs, 3, false)
	if len(l) != 5 || l[0].Block == nil || l[1].Row == nil || l[3].Row == nil || l[4].Block == nil {
		t.Fatalf("entries %+v", l)
	}
	a := l[0].Block
	if a.ShowDiscs || len(a.Discs[0].Rows) != 3 || a.Discs[0].Rows[2].Num != "3" || a.Meta != "Artist · 9m" || a.Compilation {
		t.Fatalf("block a %+v", a)
	}
	if !l[1].Row.Current || l[1].Row.Index != 3 || !l[1].Row.ShowArtist || l[2].Row.Current {
		t.Fatalf("standalone rows %+v %+v", l[1].Row, l[2].Row)
	}
	c := l[4].Block
	if !c.ShowDiscs || len(c.Discs) != 2 || c.Discs[1].Label != "DISC 2" || !c.Compilation || !c.Discs[0].Rows[0].ShowArtist {
		t.Fatalf("block c %+v", c)
	}
	for _, e := range trackList(songs, 3, true) { // finished: no current row
		if e.Row != nil && e.Row.Current {
			t.Fatal("a current row in a finished queue")
		}
	}
	if fmtHM(69*60_000) != "1h 9m" || fmtHM(42*60_000) != "42m" {
		t.Fatal("fmtHM")
	}
}
