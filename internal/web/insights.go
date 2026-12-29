package web

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"segno/internal/app"
	"sort"
	"strconv"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/library"
	"segno/internal/playback"
)

// Web interface: Queues, Playlists (a page like Queues), Statistics.

type queueCard struct {
	Q                 *playback.Queue
	Title             string // the item at the cursor (no queue names, contract §7.9.15)
	Track             string
	SongID, AlbumID   string // links to the album at the current track
	AlbumName, Artist string
	ArtistID          string
	Cover             *catalog.Cover
	DurMs, PosMs      int64
	Device, Upd       string
	Year              int
	Accent            string // the album's accent colour, for the live card's tint
	Leased, Playing   bool
	Open              bool  // the other queue whose items are open (?show=)
	Finished          bool  // the live queue played to its end (queue.finished): the card's finished state
	TotalMs           int64 // the items' total length (the live card's footer)
	// The queue display (the Mac app's display): the cover strip, the resume run's title, the caption and
	// the grouped track list.
	Strip      strip
	QTitle     string
	Caption    caption
	List       []listEntry
	DJ         bool   // a DJ queue (§10.1)
	HolderKind string // the playing device's kind (the current row's glyph)
	Empty      bool
	LiveCard   bool // the live queue's card: rows jump
}

func (s *Pages) songsByID(r *http.Request, user string, ids []string) map[string]*catalog.Song {
	out := map[string]*catalog.Song{}
	objs, err := s.Cat.Objects(r.Context(), "song", user, ids)
	if err != nil {
		return out
	}
	for _, o := range objs {
		if so, ok := o.(*catalog.Song); ok {
			out[so.ID] = so
		}
	}
	return out
}

// webQueues is the Queues page (contract §7.9.14): the live queue as a card with the remote on top, its items
// with "Play from here", then the other queues with "Make live". A DJ queue shows only as the live card.
func (s *Pages) webQueues(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	live, err := s.Play.Live(ctx, u.ID, webDevice(u))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	qs, err := s.Play.List(ctx, u.ID, webDevice(u), true, true)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	show := r.URL.Query().Get("show")
	platforms := map[string]string{}
	for _, d := range live.Devices {
		platforms[d.DeviceID] = d.Kind
	}
	var liveCard *queueCard
	var cards []*queueCard
	for _, q := range qs {
		isLive := live.Queue != nil && live.Queue.ID == q.ID
		if q.Station != "" && !isLive {
			continue // a DJ queue shows only while it is live (as GET /queues hides it)
		}
		active := (*playback.ActivePlayer)(nil)
		if isLive {
			active = live.ActivePlayer
		}
		c := &queueCard{Q: q, Leased: active != nil, Playing: active != nil && q.State == "playing"}
		ts := q.UpdatedAt
		if q.PlayedAt != nil {
			ts = *q.PlayedAt
		}
		c.Upd = s.ago(ts)
		if active != nil {
			c.Device = active.DeviceName
		} else if q.PlayedBy != nil {
			c.Device = q.PlayedBy.DeviceName
		}
		var ids []string
		if q.CurrentSongID != nil {
			ids = append(ids, *q.CurrentSongID)
		}
		if q.Items != nil { // every queue's items: each card folds them open and shut
			ids = append(ids, *q.Items...)
		}
		songs := s.songsByID(r, u.ID, ids)
		c.Title = queueTitle(q, songs)
		if q.CurrentSongID != nil {
			if so := songs[*q.CurrentSongID]; so != nil {
				c.Track, c.Cover = so.Title, so.Cover
				c.SongID, c.AlbumID, c.AlbumName, c.Artist = so.ID, so.AlbumID, so.AlbumName, so.ArtistName
				if len(so.Artists) > 0 {
					c.ArtistID = so.Artists[0].ID
				}
				c.DurMs, c.PosMs = so.DurationMs, q.PositionMsAt
				if so.Year != nil {
					c.Year = *so.Year
				}
			}
		}
		c.Open = show == q.ID || r.URL.Query().Get("open") == q.ID
		var ordered []*catalog.Song
		if q.Items != nil {
			for _, id := range *q.Items {
				ordered = append(ordered, songs[id])
			}
		}
		c.Strip = makeStrip(ordered, q.CurrentIndex, q.Finished)
		c.QTitle = queueTitleFor(c.Strip)
		c.Caption = queueCaption(q, active, platforms, s.Now())
		c.List = trackList(ordered, q.CurrentIndex, q.Finished)
		c.DJ = q.Station != ""
		c.Empty = q.ItemCount == 0
		c.LiveCard = isLive
		if active != nil {
			c.HolderKind = platforms[active.DeviceID]
		}
		if q.Items != nil {
			for _, id := range *q.Items {
				if so := songs[id]; so != nil {
					c.TotalMs += so.DurationMs
				}
			}
		}
		if isLive {
			if c.AlbumID != "" {
				if objs, err := s.Cat.Objects(ctx, "album", u.ID, []string{c.AlbumID}); err == nil && len(objs) == 1 {
					if a, ok := objs[0].(*catalog.Album); ok {
						c.Accent = accentHex(a.Accent)
					}
				}
			}
			liveCard = c
			continue
		}
		cards = append(cards, c)
	}
	mode, station := s.Play.EndOfQueue(ctx, u.ID)
	if mode == "stop" {
		station = ""
	}
	devName := ""
	for _, d := range live.Devices {
		if d.DeviceID == r.URL.Query().Get("device") {
			devName = d.DeviceName
		}
	}
	errText := ""
	if code := r.URL.Query().Get("error"); code != "" {
		errText = errorText(code, devName)
	}
	items := r.URL.Query().Get("items") // hide | show; without it the list is open, shut for a finished live queue
	if liveCard != nil {
		liveCard.Finished = liveCard.Q.Finished
	}
	itemsOpen := items == "show" || (items != "hide" && !(liveCard != nil && liveCard.Finished))
	endLabel := "Stop"
	for _, st := range playback.Stations {
		if st.ID == station {
			endLabel = "Continue with " + st.Name
		}
	}
	outputs := outputRows(s, live)
	s.page(w, r, u, "queues", "Queues", "queues", map[string]any{"ItemsOpen": itemsOpen, "EndLabel": endLabel, "Live": liveCard, "Cards": cards,
		"Output": r.URL.Query().Get("output") == "no_player", "Error": errText, "Reason": outputReason(outputs),
		"Stations": playback.Stations, "EndStation": station, "Chip": liveChip(live), "Outputs": outputs,
		"PlayTip": playTip(live), "Count": len(cards) + boolInt(liveCard != nil)})
}

func (s *Pages) adminDeleteQueue(w http.ResponseWriter, r *http.Request, u auth.User) {
	v, _ := strconv.ParseInt(r.PostFormValue("version"), 10, 64)
	msg, bad := "Queue deleted.", false
	if err := s.Play.Delete(r.Context(), u.ID, webDevice(u), r.PostFormValue("id"), v, false); err != nil {
		msg, bad = "Not deleted: "+err.Error(), true
		if c, ok := err.(*playback.ErrConflict); ok && c.Code == "lease_held" {
			msg = "Not deleted: a device is playing it. Stop playback there first."
		}
	}
	s.back(w, r, "/queues", msg, bad)
}

type playlistRow struct {
	ID, Name, Comment, Owner, Updated string
	Public, Mine                      bool
	Tracks                            int
	Dur                               int64
	Version                           int64
	Cover                             string // uploaded cover
	Picture                           string // what the card shows: the upload, else Segno's picture (no mosaics)
	Transparent                       bool   // Picture is Segno's transparent Shelf/Fan: drawn straight on the card, no tile
	Songs                             []*catalog.Song
}

func (s *Pages) webPlaylists(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	show := r.URL.Query().Get("show")
	prows, err := s.Cat.PlaylistRows(ctx, u.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	var list []*playlistRow
	for _, x := range prows {
		list = append(list, &playlistRow{ID: x.ID, Name: x.Name, Comment: x.Comment, Owner: x.Owner, Public: x.Public, Mine: x.Mine,
			Version: int64(x.Version), Updated: fmtDay(x.Updated), Cover: x.Cover, Tracks: x.Tracks, Dur: x.DurationMs})
		if p := list[len(list)-1]; p.Cover != "" {
			p.Picture = p.Cover
		} else {
			p.Picture = x.GenCover
			p.Transparent = x.GenGenerated // the Cover object's generated flag (contract §7.9.15)
		}
	}
	for _, p := range list { // every playlist's tracks: each card folds them open (the Queues pattern)
		if _, songs, err := s.Cat.Playlist(ctx, u.ID, p.ID, true); err == nil {
			p.Songs = songs
		}
	}
	s.page(w, r, u, "playlists", "Playlists", "playlists", map[string]any{"Rows": list, "Show": show})
}

func (s *Pages) adminDeletePlaylist(w http.ResponseWriter, r *http.Request, u auth.User) {
	v, _ := strconv.ParseInt(r.PostFormValue("version"), 10, 64)
	msg, bad := "Playlist deleted.", false
	if err := s.Cat.DeletePlaylist(r.Context(), u.ID, webDevice(u), r.PostFormValue("id"), v); err != nil {
		msg, bad = "Not deleted: "+err.Error(), true
	}
	s.back(w, r, "/playlists", msg, bad)
}

// adminPlaylistCover sets (JPEG or PNG, at most 10 MB) or, with remove=1, clears the picture of a playlist of
// the user's own: the one exception to "no playlist editing on the admin page" (REQ-PL-01).
func (s *Pages) adminPlaylistCover(w http.ResponseWriter, r *http.Request, u auth.User) {
	msg := "Choose a JPEG or PNG image."
	if err := r.ParseMultipartForm(1 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) { // remove: a plain form
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			msg = "Image too large (at most 10 MB)."
		}
		s.back(w, r, "/playlists", msg, true)
		return
	}
	ctx, id := r.Context(), r.FormValue("id")
	var err error
	if r.FormValue("remove") == "1" {
		msg = "Picture removed."
		_, err = s.Cat.ClearPlaylistCover(ctx, u.ID, webDevice(u), id)
	} else if f, _, ferr := r.FormFile("image"); ferr == nil {
		data, rerr := io.ReadAll(io.LimitReader(f, app.CoverUploadBytes+1))
		f.Close()
		cv, cerr := library.CheckCover(data)
		switch {
		case rerr != nil || len(data) > app.CoverUploadBytes:
			s.back(w, r, "/playlists", "Image too large (at most 10 MB).", true)
			return
		case cerr != nil || (cv.MIME != "image/jpeg" && cv.MIME != "image/png"):
			s.back(w, r, "/playlists", msg, true)
			return
		}
		msg = "Picture set."
		if _, err = s.Cat.SetPlaylistCover(ctx, u.ID, webDevice(u), id, cv, data); err == nil && s.Derived != nil {
			s.Derived.Wake() // its accent
		}
	} else {
		s.back(w, r, "/playlists", msg, true)
		return
	}
	if err != nil {
		s.back(w, r, "/playlists", "Not changed: "+err.Error(), true)
		return
	}
	s.back(w, r, "/playlists", msg, false)
}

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
