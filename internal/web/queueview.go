package web

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"segno/internal/catalog"
	"segno/internal/playback"
)

// The queue display (the Mac app's display): album runs,
// the resume run, the cover strip's fixed window, the caption and the grouped track list. The web keeps its own sizes
// (40 px strip covers, 4 px radius, 6 px gap, 2 px ring) and colours. live.js has the same window function.

// stripCapacity is the strip's capacity rendered without JavaScript; live.js sizes it to the width.
const stripCapacity = 8

// albumRun is one run of consecutive items of the same album (Segno's runs); runs without an album are left out.
type albumRun struct {
	Start, Count int
	AlbumID      string
	Title        string // the album's name, or the song's title for a one-song run
	Artist       string
	Cover        *catalog.Cover
	Ordinal      int    // 1-based among the album runs
	State        string // played | resume | next
	Tip          string
}

// albumRuns splits the items into album runs, in play order. songs[i] may be nil (an unknown song: no album).
func albumRuns(songs []*catalog.Song) []albumRun {
	var out []albumRun
	for i := 0; i < len(songs); {
		so := songs[i]
		if so == nil || so.AlbumID == "" {
			i++
			continue
		}
		j := i + 1
		for j < len(songs) && songs[j] != nil && songs[j].AlbumID == so.AlbumID {
			j++
		}
		r := albumRun{Start: i, Count: j - i, AlbumID: so.AlbumID, Title: so.AlbumName, Artist: so.AlbumArtistName, Cover: so.Cover}
		if r.Count == 1 {
			r.Title, r.Artist = so.Title, so.ArtistName
		}
		if r.Artist == "" {
			r.Artist = so.ArtistName
		}
		out = append(out, r)
		i = j
	}
	for k := range out {
		out[k].Ordinal = k + 1
	}
	return out
}

// resumeRun is the index of the run playback resumes in: the first run that ends after currentIndex (so the next album
// run when the current item is in no run), else the last run; -1 without runs.
func resumeRun(runs []albumRun, current int) int {
	for k, r := range runs {
		if r.Start+r.Count > current {
			return k
		}
	}
	return len(runs) - 1
}

// stripWindow is the strip's fixed window (never scrolls): the first visible run and how many, from the strip width
// in pixels. All fit: all, no fade. Too many: the resume run is normally the 3rd; a side with hidden covers fades; cut
// on the right, one more cover is drawn past the window so the edge cuts it under the fade.
type stripWindow struct {
	Start, Count              int // the window (Count covers from Start)
	Extra                     bool
	HiddenBefore, HiddenAfter int
}

func windowFor(total, capacity, resume int) stripWindow {
	capacity = max(3, capacity)
	if total <= capacity {
		return stripWindow{Start: 0, Count: total}
	}
	start := min(max(0, resume-2), total-capacity)
	w := stripWindow{Start: start, Count: capacity, HiddenBefore: start, HiddenAfter: total - start - capacity}
	w.Extra = w.HiddenAfter > 0
	return w
}

// ordinal is "1st", "2nd", "3rd", "4th", …
func ordinal(n int) string {
	suf := "th"
	if n%100 < 11 || n%100 > 13 {
		switch n % 10 {
		case 1:
			suf = "st"
		case 2:
			suf = "nd"
		case 3:
			suf = "rd"
		}
	}
	return strconv.Itoa(n) + suf
}

// strip is a queue's cover strip: every run (live.js shows the window), the default window marked for the page
// without JavaScript, the ring and the tooltip.
type strip struct {
	Runs                []albumRun
	Resume              int
	Ring                bool // more than one run and not finished
	Finished            bool
	Win                 stripWindow
	Title               string // "10 earlier albums · 5 more after"
	FadeLeft, FadeRight bool
}

func makeStrip(songs []*catalog.Song, current int, finished bool) strip {
	runs := albumRuns(songs)
	st := strip{Runs: runs, Finished: finished, Resume: resumeRun(runs, current)}
	st.Ring = len(runs) > 1 && !finished
	for k := range runs {
		r := &runs[k]
		switch {
		case finished:
			r.State = "next"
		case k < st.Resume:
			r.State = "played"
		case k == st.Resume:
			r.State = "resume"
		default:
			r.State = "next"
		}
		what := map[string]string{"played": "played", "resume": "resumes here", "next": "up next"}[r.State]
		if finished {
			what = "played"
		}
		name := r.Title
		if r.Artist != "" {
			name += " · " + r.Artist
		}
		r.Tip = fmt.Sprintf("%s\n%s of %d · %s · Click to play from here", name, ordinal(r.Ordinal), len(runs), what)
	}
	st.Win = windowFor(len(runs), stripCapacity, max(st.Resume, 0))
	st.FadeLeft, st.FadeRight = st.Win.HiddenBefore > 0, st.Win.HiddenAfter > 0
	st.Title = hiddenTitle(st.Win.HiddenBefore, st.Win.HiddenAfter)
	return st
}

// Visible says whether run k is drawn in the default window (the extra cover past the window included).
func (s strip) Visible(k int) bool {
	end := s.Win.Start + s.Win.Count
	if s.Win.Extra {
		end++
	}
	return k >= s.Win.Start && k < end
}

func hiddenTitle(before, after int) string {
	var parts []string
	plural := func(n int, one, many string) string {
		if n == 1 {
			return one
		}
		return many
	}
	if before > 0 {
		parts = append(parts, fmt.Sprintf("%d earlier %s", before, plural(before, "album", "albums")))
	}
	if after > 0 {
		parts = append(parts, fmt.Sprintf("%d more after", after))
	}
	return strings.Join(parts, " · ")
}

// queueTitleFor is the resume run's title, else "Queue" (never the stored name).
func queueTitleFor(st strip) string {
	if st.Resume >= 0 && st.Resume < len(st.Runs) {
		return st.Runs[st.Resume].Title
	}
	return "Queue"
}

// relFull is a past time in full units: "just now", "5 minutes ago", "2 hours ago", "yesterday", "3 days ago",
// else the date; a future time counts as now.
func relFull(now, t time.Time) string {
	if t.After(now) {
		t = now
	}
	d := now.Sub(t)
	unit := func(n int, one string) string {
		if n == 1 {
			return "1 " + one + " ago"
		}
		return strconv.Itoa(n) + " " + one + "s ago"
	}
	y, m, dd := now.Date()
	today := time.Date(y, m, dd, 0, 0, 0, 0, now.Location())
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return unit(int(d.Minutes()), "minute")
	case !t.Before(today):
		return unit(int(d.Hours()), "hour")
	case !t.Before(today.AddDate(0, 0, -1)):
		return "yesterday"
	case !t.Before(today.AddDate(0, 0, -6)):
		return unit(int(today.Sub(time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())).Hours()/24), "day")
	case t.Year() == now.Year():
		return t.Format("Jan 2")
	}
	return t.Format("Jan 2, 2006")
}

// caption is a queue's caption: "Playing on Galaxy S25 · 17 songs" while another device plays it, else
// "DJ · N songs · Pixel · 2 hours ago" / "N songs · Finished on Pixel".
type caption struct {
	PlayingOn, Kind string // set while a device plays it
	Text            string
}

func queueCaption(q *playback.Queue, active *playback.ActivePlayer, kinds map[string]string, now time.Time) caption {
	songs := "Empty"
	switch q.ItemCount {
	case 0:
	case 1:
		songs = "1 song"
	default:
		songs = strconv.Itoa(q.ItemCount) + " songs"
	}
	if active != nil && q.State == "playing" {
		return caption{PlayingOn: active.DeviceName, Kind: kinds[active.DeviceID], Text: songs}
	}
	var parts []string
	if q.Station != "" {
		parts = append(parts, "DJ")
	}
	parts = append(parts, songs)
	name := ""
	switch {
	case q.PlayedBy != nil:
		name = q.PlayedBy.DeviceName
	case q.UpdatedBy != nil:
		name = q.UpdatedBy.DeviceName
	}
	when := q.UpdatedAt
	if q.PlayedAt != nil {
		when = *q.PlayedAt
	}
	switch {
	case q.Finished && name != "":
		parts = append(parts, "Finished on "+name)
	case q.Finished:
		parts = append(parts, "Finished")
	default:
		place := name
		if t, err := time.Parse("2006-01-02T15:04:05.000Z", when); err == nil {
			if place != "" {
				place += " · "
			}
			place += relFull(now, t.In(now.Location()))
		}
		if place != "" {
			parts = append(parts, place)
		}
	}
	return caption{Text: strings.Join(parts, " · ")}
}

// The track list: album blocks (BP-Q-07, catalog.AlbumBlocks) get a header; every other item is a standalone row.
// Never reordered.
type listRow struct {
	Index      int
	Song       *catalog.Song
	Num        string // the track number, "–" without one
	Current    bool
	ShowArtist bool // in an album block: only on compilations
	// Unavailable is an item whose song is gone: a static, muted "Unavailable song" row, so rows = items.
	Unavailable bool
}

type discGroup struct {
	Label, Subtitle string // "DISC 2", the disc subtitle
	DurMs           int64
	Rows            []listRow
}

type albumBlock struct {
	Cover       *catalog.Cover
	AlbumID     string
	Title       string
	Meta        string // "Album artist · 1971 · 42m"
	ShowDiscs   bool
	Discs       []discGroup
	FirstIndex  int
	Compilation bool
}

type listEntry struct {
	Block *albumBlock
	Row   *listRow // a standalone row
}

func trackList(songs []*catalog.Song, current int, finished bool) []listEntry {
	var out []listEntry
	row := func(i int) listRow {
		so := songs[i]
		r := listRow{Index: i, Song: so, Num: "–", Current: i == current && !finished}
		if so == nil {
			r.Song, r.Unavailable = &catalog.Song{Title: "Unavailable song"}, true
		}
		if so != nil && so.Track != nil && *so.Track > 0 {
			r.Num = strconv.Itoa(*so.Track)
		}
		return r
	}
	blocks := catalog.AlbumBlocks(songs)
	for i := 0; i < len(songs); {
		if len(blocks) == 0 || blocks[0][0] != i {
			r := row(i)
			r.ShowArtist = !r.Unavailable
			out = append(out, listEntry{Row: &r})
			i++
			continue
		}
		so, j := songs[i], blocks[0][1]
		blocks = blocks[1:]
		b := &albumBlock{Cover: so.Cover, AlbumID: so.AlbumID, Title: so.AlbumName, FirstIndex: i}
		var total int64
		discs := map[int]bool{}
		subtitle := false
		for k := i; k < j; k++ {
			s := songs[k]
			total += s.DurationMs
			if s.ArtistName != s.AlbumArtistName && s.AlbumArtistName != "" {
				b.Compilation = true
			}
			d := 1 // a missing disc number counts as disc 1
			if s.Disc != nil && *s.Disc > 0 {
				d = *s.Disc
			}
			discs[d] = true
			if s.DiscSubtitle != nil && *s.DiscSubtitle != "" {
				subtitle = true
			}
			if n := len(b.Discs); n == 0 || discNum(songs, b.Discs[n-1].Rows[0].Index) != d {
				g := discGroup{Label: "DISC " + strconv.Itoa(d)}
				if s.DiscSubtitle != nil {
					g.Subtitle = *s.DiscSubtitle
				}
				b.Discs = append(b.Discs, g)
			}
			g := &b.Discs[len(b.Discs)-1]
			r := row(k)
			g.Rows = append(g.Rows, r)
			g.DurMs += s.DurationMs
		}
		b.ShowDiscs = len(discs) > 1 || subtitle
		for gi := range b.Discs {
			for ri := range b.Discs[gi].Rows {
				b.Discs[gi].Rows[ri].ShowArtist = b.Compilation
			}
		}
		meta := []string{}
		if a := so.AlbumArtistName; a != "" {
			meta = append(meta, a)
		} else if so.ArtistName != "" {
			meta = append(meta, so.ArtistName)
		}
		if so.Year != nil && *so.Year > 0 {
			meta = append(meta, strconv.Itoa(*so.Year))
		}
		meta = append(meta, fmtHM(total))
		b.Meta = strings.Join(meta, " · ")
		out = append(out, listEntry{Block: b})
		i = j
	}
	return out
}

func discNum(songs []*catalog.Song, i int) int {
	if songs[i] != nil && songs[i].Disc != nil && *songs[i].Disc > 0 {
		return *songs[i].Disc
	}
	return 1
}

// fmtHM is a block, disc or queue length: "42m", "1h 9m".
func fmtHM(ms int64) string {
	m := (ms + 30_000) / 60_000
	if m < 60 {
		return strconv.FormatInt(m, 10) + "m"
	}
	return fmt.Sprintf("%dh %dm", m/60, m%60)
}

// rowCtx is a track row with its card for the "trow" template: in an album block (rowCtx) or standalone (soloCtx).
type rowContext struct {
	Card *queueCard
	Row  listRow
	Solo bool
}

func rowCtx(c *queueCard, r listRow) rowContext   { return rowContext{c, r, false} }
func soloCtx(c *queueCard, r *listRow) rowContext { return rowContext{c, *r, true} }
