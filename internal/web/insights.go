package web

import (
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"

	"segno/internal/auth"
	"segno/internal/catalog"
)

// Web interface: Statistics.

type bar struct {
	Label, Value, Sub, Link string
	N                       float64
	Pct                     int
	Year                    int // decades
}

func bars(list []bar) []bar {
	var top float64
	for _, b := range list {
		top = max(top, b.N)
	}
	for i := range list {
		if top > 0 {
			list[i].Pct = int(list[i].N * 100 / top)
		}
		if list[i].Value == "" {
			list[i].Value = strconv.FormatFloat(list[i].N, 'f', -1, 64)
		}
	}
	return list
}

// decadeFloor is the first decade with a bar of its own; older albums share the "Earlier" bar.
const decadeFloor = 1960

// decadeBars turns per-decade counts (oldest first) into bars: one "Earlier" bar for everything before decadeFloor,
// then one bar per decade, with 0 for decades without albums between the first and the last (a continuous axis).
func decadeBars(counts []catalog.NameCount) []bar {
	var db []bar
	earlier := 0
	for _, c := range counts {
		dec, _ := strconv.Atoi(c.Name)
		if dec < decadeFloor {
			earlier += c.N
			continue
		}
		if len(db) == 0 && earlier > 0 {
			db = append(db, bar{Label: "Earlier", Sub: fmt.Sprintf("Before %d", decadeFloor), Year: decadeFloor - 10, N: float64(earlier)})
		}
		for len(db) > 0 && db[len(db)-1].Year+10 < dec {
			y := db[len(db)-1].Year + 10
			db = append(db, bar{Label: fmt.Sprintf("%ds", y), Sub: fmt.Sprintf("%ds", y), Year: y, Value: "0"})
		}
		db = append(db, bar{Label: fmt.Sprintf("%ds", dec), Sub: fmt.Sprintf("%ds", dec), Year: dec, N: float64(c.N)})
	}
	if len(db) == 0 && earlier > 0 {
		db = append(db, bar{Label: "Earlier", Sub: fmt.Sprintf("Before %d", decadeFloor), N: float64(earlier)})
	}
	return db
}

// webStats is the statistics page: key figures, ratings, decades, artists by plays or rating, top albums, formats.
func (s *Pages) webStats(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	d := map[string]any{}
	t, _ := s.Cat.Totals(ctx, u.ID)
	albums, tracks, rated, plays, dur, size, artists, guests := t.Albums, t.Tracks, t.Rated, t.Plays, t.DurationMs, t.SizeBytes, t.Artists, t.Guests
	types := ""
	for _, c := range s.Cat.ReleaseTypeCounts(ctx, true) {
		if types != "" {
			types += " · "
		}
		types += fmt.Sprintf("%d %s", c.N, releaseTypeLabel(c.Name, c.N != 1))
	}
	ratedPct := 0
	if albums > 0 {
		ratedPct = rated * 100 / albums
	}
	d["KPIs"] = []bar{{Label: "Albums", Value: strconv.Itoa(albums), Sub: types}, {Label: "Artists", Value: strconv.Itoa(artists), Sub: fmt.Sprintf("%d more as guests", guests)},
		{Label: "Tracks", Value: strconv.Itoa(tracks), Sub: fmtHours(dur)}, {Label: "On disk", Value: fmtBytes(size)},
		{Label: "Album plays", Value: strconv.Itoa(plays), Sub: "all time"}, {Label: "Rated", Value: strconv.Itoa(ratedPct) + "%", Sub: fmt.Sprintf("%d of %d albums", rated, albums)}}
	// Albums by rating.
	byRating := s.Cat.RatingCounts(ctx, u.ID)
	var rb []bar
	for rt := 5; rt >= 1; rt-- {
		rb = append(rb, bar{Label: fmt.Sprintf("%d ★", rt), N: float64(byRating[rt])})
	}
	rb = append(rb, bar{Label: "Unrated", N: float64(byRating[0])})
	d["Ratings"] = bars(rb)
	// Albums by decade (original year), as full years ("1990s") so 1960s and 2060s can't share a label.
	// Everything before the 1960s is one "Earlier" bar: a lone 1860 recording shouldn't stretch the axis by a century.
	d["Decades"] = bars(decadeBars(s.Cat.DecadeCounts(ctx)))
	// Favourite artists: by album plays, or mean / median album rating (rated albums only).
	by := r.URL.Query().Get("by")
	if by != "mean" && by != "median" {
		by = "plays"
	}
	d["By"] = by
	agg := s.Cat.ArtistAlbumStats(ctx, u.ID)
	mean := func(v []int) float64 { // the API's meanRating rounding (BP-RATE-01); v is never empty here
		t := 0
		for _, x := range v {
			t += x
		}
		return *catalog.MeanRating(t, len(v))
	}
	median := func(v []int) float64 {
		c := append([]int(nil), v...)
		sort.Ints(c)
		if len(c)%2 == 1 {
			return float64(c[len(c)/2])
		}
		return float64(c[len(c)/2-1]+c[len(c)/2]) / 2
	}
	var fav []bar
	for _, x := range agg {
		b := bar{Label: x.Name, Link: "/artists/" + x.ID}
		switch by {
		case "plays":
			b.N = float64(x.Plays)
		case "mean", "median":
			if len(x.Ratings) == 0 {
				continue
			}
			if by == "mean" {
				b.N = mean(x.Ratings)
			} else {
				b.N = median(x.Ratings)
			}
			b.Value = strconv.FormatFloat(b.N, 'f', 1, 64)
			b.Sub = fmt.Sprintf("%d rated", len(x.Ratings))
		}
		fav = append(fav, b)
	}
	sort.SliceStable(fav, func(i, j int) bool {
		if fav[i].N != fav[j].N {
			return fav[i].N > fav[j].N
		}
		return fav[i].Label < fav[j].Label
	})
	if len(fav) > 10 {
		fav = fav[:10]
	}
	d["Fav"] = bars(fav)
	// Best rated artists: at least two rated albums, by mean.
	var best []bar
	for _, x := range agg {
		if len(x.Ratings) >= 2 {
			best = append(best, bar{Label: x.Name, Link: "/artists/" + x.ID, N: mean(x.Ratings),
				Value: strconv.FormatFloat(mean(x.Ratings), 'f', 1, 64), Sub: fmt.Sprintf("mean %.1f · median %s · %d rated", mean(x.Ratings),
					strconv.FormatFloat(median(x.Ratings), 'f', -1, 64), len(x.Ratings))})
		}
	}
	sort.SliceStable(best, func(i, j int) bool {
		return best[i].N > best[j].N || best[i].N == best[j].N && best[i].Label < best[j].Label
	})
	if len(best) > 10 {
		best = best[:10]
	}
	d["Best"] = best
	// Most played albums.
	ids := s.Cat.MostPlayedAlbumIDs(ctx, u.ID, 6)
	d["Top"] = s.albumObjects(ctx, u.ID, ids)
	// Audio quality.
	var qb []bar
	for _, f := range s.Cat.FormatCounts(ctx) {
		l := f.Codec
		if f.BitDepth > 0 {
			l += fmt.Sprintf(" %d-bit", f.BitDepth)
		}
		if f.SampleRate > 0 {
			l += fmt.Sprintf(" / %s kHz", strconv.FormatFloat(float64(f.SampleRate)/1000, 'f', -1, 64))
		}
		qb = append(qb, bar{Label: l, N: float64(f.N), Sub: "tracks"})
	}
	d["Quality"] = bars(qb)
	// Albums by media (sidecar "media").
	var mb []bar
	for _, c := range s.Cat.MediaCounts(ctx) {
		b := bar{Label: c.Name, N: float64(c.N), Link: "/?q=" + url.QueryEscape("media:"+quoteTag(c.Name))}
		if c.Name == "" {
			b.Label, b.Link = "Not in the sidecar", ""
		}
		mb = append(mb, b)
	}
	d["Media"] = bars(mb)
	s.page(w, r, u, "stats", "Statistics", "stats", d)
}
