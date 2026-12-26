package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"segno/internal/app"
	"sort"
	"strconv"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/media"
)

// Library pages of the web interface: Albums (landing), Artists, Artist, Album.

func (s *Pages) albumObjects(ctx context.Context, user string, ids []string) []*catalog.Album {
	objs, err := s.Cat.Objects(ctx, "album", user, ids)
	if err != nil {
		return nil
	}
	out := make([]*catalog.Album, 0, len(objs))
	for _, o := range objs {
		if a, ok := o.(*catalog.Album); ok {
			out = append(out, a)
		}
	}
	return out
}

func quoteTag(v string) string {
	if strings.ContainsAny(v, " \t") {
		return `"` + strings.ReplaceAll(v, `"`, "") + `"`
	}
	return v
}

// searchTags are the web page's search filters: media:cd, label:"century media", genre:thrash, tag:american (the same
// list: genres are the album's tags, BP-TAG-06), year:1969 or year:1960-1969.
var searchTags = regexp.MustCompile(`(?i)\b(media|label|genre|tag|year):("[^"]*"|\S+)`)

type typeChip struct {
	Key, Label string
	N          int
}

type albumGroup struct {
	Label, Sub string
	Items      []*catalog.Album
}

// webAlbums is the landing page: the library's albums, grouped by when they were added (default), by letter or by
// release year; type chips filter by release type; q searches.
func (s *Pages) webAlbums(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	q := r.URL.Query()
	sortBy, typ := q.Get("sort"), q.Get("type")
	if sortBy != "az" && sortBy != "year" {
		sortBy = "added"
	}
	d := map[string]any{"Sort": sortBy, "Type": typ, "Inbox": s.Config.Inbox}
	t, _ := s.Cat.Totals(ctx, u.ID)
	d["Summary"] = fmt.Sprintf("%d albums · %d artists · %d tracks · %s · %s", t.Albums, t.Artists, t.Tracks, fmtHours(t.DurationMs),
		fmtBytes(t.SizeBytes))

	if term := strings.TrimSpace(q.Get("q")); term != "" && searchTags.MatchString(term) {
		// Search tags: media:cd, label:"century media", genre:…, year:1969 or 1960-1969; the rest of the
		// text matches album or artist names.
		var aq catalog.AlbumQuery
		rest := term
		for _, m := range searchTags.FindAllStringSubmatch(term, -1) {
			rest = strings.Replace(rest, m[0], " ", 1)
			v := strings.Trim(m[2], `"`)
			switch strings.ToLower(m[1]) {
			case "media":
				aq.Media = v
			case "label":
				aq.Label = v
			case "genre":
				aq.Genre = v
			case "tag":
				aq.Tag = v
			case "year":
				lo, hi, _ := strings.Cut(v, "-")
				if hi == "" {
					hi = lo
				}
				aq.YearFrom, aq.YearTo = lo, hi
			}
		}
		aq.Words = strings.Fields(rest)
		ids := s.Cat.FindAlbumIDs(ctx, aq)
		d["Found"] = s.albumObjects(ctx, u.ID, ids)
		s.page(w, r, u, "albums", "Search", "albums", d)
		return
	}
	if term := strings.TrimSpace(q.Get("q")); term != "" {
		res, err := s.Cat.Search(ctx, u.ID, url.Values{"q": {term}, "types": {"artist,album,song"}, "limit": {"48"}})
		if err == nil {
			d["Artists"] = searchItems[*catalog.Artist](res["artist"])
			d["Found"] = searchItems[*catalog.Album](res["album"])
			d["Songs"] = searchItems[*catalog.Song](res["song"])
		}
		s.page(w, r, u, "albums", "Search", "albums", d)
		return
	}
	// Type chips with counts.
	var chips []typeChip
	for _, c := range s.Cat.ReleaseTypeCounts(ctx, false) {
		chips = append(chips, typeChip{Key: c.Name, N: c.N, Label: releaseTypeLabel(c.Name, true)})
	}
	d["Types"] = chips
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit <= 0 {
		limit = 240
	}
	ids := s.Cat.AlbumIDsBy(ctx, typ, sortBy, limit)
	list := s.albumObjects(ctx, u.ID, ids)
	var groups []*albumGroup
	add := func(label, sub string, a *catalog.Album) {
		if len(groups) == 0 || groups[len(groups)-1].Label != label {
			groups = append(groups, &albumGroup{Label: label, Sub: sub})
		}
		g := groups[len(groups)-1]
		g.Items = append(g.Items, a)
	}
	now := time.Now()
	monday := now.AddDate(0, 0, -int((now.Weekday()+6)%7))
	weekStart := time.Date(monday.Year(), monday.Month(), monday.Day(), 0, 0, 0, 0, now.Location())
	for _, a := range list {
		switch sortBy {
		case "added":
			t, _ := time.Parse("2006-01-02T15:04:05.000Z", a.CreatedAt)
			t = t.Local()
			if !t.Before(weekStart) {
				add("This week", "Added since "+weekStart.Format("Mon, Jan 2"), a)
			} else {
				add(t.Format("January 2006"), "", a)
			}
		case "az":
			l := "#"
			if r := []rune(strings.ToUpper(a.SortName)); len(r) > 0 && r[0] >= 'A' && r[0] <= 'Z' {
				l = string(r[0])
			}
			add(l, "", a)
		case "year":
			l := "Unknown year"
			if a.Year != nil {
				l = strconv.Itoa(*a.Year/10*10) + "s"
			}
			add(l, "", a)
		}
	}
	for _, g := range groups {
		if g.Sub == "" {
			g.Sub = fmt.Sprintf("%d albums", len(g.Items))
		} else {
			g.Sub += fmt.Sprintf(" · %d albums", len(g.Items))
		}
	}
	d["Groups"] = groups
	if len(ids) == limit {
		d["More"] = limit * 2
	}
	s.page(w, r, u, "albums", "", "albums", d)
}

type artistRowW struct {
	ID, Name, Aliases, Latest string
	Cover                     *catalog.Cover
	Albums, Other, Plays      int
	Rating                    float64
	Rated                     int
}

// webArtists lists the album artists with their counts, plays and mean album rating.
func (s *Pages) webArtists(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	letter, filter := r.URL.Query().Get("letter"), strings.TrimSpace(r.URL.Query().Get("f"))
	rows, err := s.Cat.ArtistRows(ctx, u.ID, letter, filter)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	var list []*artistRowW
	var ids []string
	for _, x := range rows {
		a := &artistRowW{ID: x.ID, Name: x.Name, Albums: x.Albums, Other: x.Other, Plays: x.Plays, Rating: x.Rating}
		if x.Latest > 0 {
			a.Latest = fmtDay(x.Latest)
		}
		if x.Aliases != "" {
			a.Aliases = "also as " + strings.ReplaceAll(x.Aliases, ",", ", ")
		}
		list = append(list, a)
		ids = append(ids, a.ID)
	}
	// Images through the catalog (upload or provider), so the page shows what the clients show.
	if objs, err := s.Cat.Objects(ctx, "artist", u.ID, ids); err == nil {
		byID := map[string]*catalog.Artist{}
		for _, o := range objs {
			if a, ok := o.(*catalog.Artist); ok {
				byID[a.ID] = a
			}
		}
		for _, a := range list {
			if o := byID[a.ID]; o != nil {
				a.Cover = o.Cover
			}
		}
	}
	t, _ := s.Cat.Totals(ctx, u.ID)
	s.page(w, r, u, "artists", "Artists", "artists", map[string]any{"Rows": list, "Letters": s.Cat.ArtistLetters(ctx), "Letter": letter,
		"F": filter, "Guests": t.Guests})
}

type discSection struct {
	Label string
	Rows  []*catalog.Album
}

// webArtist is an artist's page: image, theme colour, aliases, stats and one table per release type.
func (s *Pages) webArtist(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	ar, albums, err := s.Cat.Artist(ctx, u.ID, r.PathValue("id"), true)
	if err != nil || ar == nil {
		http.NotFound(w, r)
		return
	}
	aliases := s.Cat.ArtistAliases(ctx, ar.ID, ar.Name)
	order := []string{"album", "ep", "single", "live", "compilation"}
	secs := map[string]*discSection{}
	var plays int
	var dur int64
	for _, a := range albums {
		key := "album" // no release type in the tags or sidecar: an album
		if a.AppearsOn != nil && *a.AppearsOn {
			key = "appears"
		} else if len(a.ReleaseTypes) > 0 {
			key = a.ReleaseTypes[0]
		}
		if secs[key] == nil {
			label := releaseTypeLabel(key, true)
			if key == "appears" {
				label = "Appears on"
			}
			secs[key] = &discSection{Label: label}
		}
		secs[key].Rows = append(secs[key].Rows, a)
		if key != "appears" {
			plays += a.PlayCount
			dur += a.DurationMs
		}
	}
	var sections []*discSection
	for _, k := range order {
		if s := secs[k]; s != nil {
			sections = append(sections, s)
			delete(secs, k)
		}
	}
	var rest []string
	for k := range secs {
		if k != "appears" {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		sections = append(sections, secs[k])
	}
	if s := secs["appears"]; s != nil {
		sections = append(sections, s)
	}
	for _, sec := range sections {
		sort.SliceStable(sec.Rows, func(i, j int) bool { return yearOf(sec.Rows[i]) < yearOf(sec.Rows[j]) })
	}
	mean := "" // the API's meanRating over ratedCount albums (BP-RATE-01)
	if ar.MeanRating != nil {
		mean = strconv.FormatFloat(*ar.MeanRating, 'f', 1, 64)
	}
	own := 0
	for _, a := range albums {
		if a.AppearsOn == nil || !*a.AppearsOn {
			own++
		}
	}
	coverInfo := ""
	if ar.Cover != nil {
		coverInfo = fmt.Sprintf("%d × %d · %s", ar.Cover.Original.Width, ar.Cover.Original.Height, s.Cat.CoverSource(ctx, "artist", ar.ID)) +
			s.scoreInfo(ctx, ar.Cover.ID)
	}
	s.page(w, r, u, "artist", ar.Name, "artists", map[string]any{"Artist": ar, "Aliases": aliases, "Sections": sections,
		"Plays": plays, "Rated": ar.RatedCount, "Mean": mean, "Dur": dur, "Own": own, "Accent": accentHex(ar.Accent), "CoverInfo": coverInfo})
}

// scoreInfo is " · score 187 (small, scan)" for a stored image's quality ("" while it is not scored).
func (s *Pages) scoreInfo(ctx context.Context, coverID string) string {
	q, ok := s.Cat.CoverQuality(ctx, coverID)
	if !ok || !q.Score.Valid {
		return ""
	}
	out := fmt.Sprintf(" · score %d", int(q.Score.Float64))
	if r := media.QualityReasons(q.Width, q.Height, q.Eff, q.JPEGQuality, q.Halftone); len(r) > 0 {
		out += " (" + strings.Join(r, ", ") + ")"
	}
	return out
}

func yearOf(a *catalog.Album) int {
	if a.OriginalReleaseDate != nil && a.OriginalReleaseDate.Year > 0 {
		return a.OriginalReleaseDate.Year
	}
	if a.Year != nil {
		return *a.Year
	}
	return 9999
}

type fact struct {
	K, V, S string
	Mono    bool   // S is an id or a catalogue number
	Link    string // V links to a search
}

type discBlock struct {
	Disc   int
	Title  string
	Tracks []trackRow
}

// webAlbum is an album's page: tinted header, facts, tracklist, sidecar, delete.
func (s *Pages) webAlbum(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	al, songs, err := s.Cat.Album(ctx, u.ID, r.PathValue("id"), true)
	if err != nil || al == nil {
		http.NotFound(w, r)
		return
	}
	dir, extID := s.Cat.AlbumFolder(ctx, al.ID)
	// The header shows label, media and format as one short line; everything else goes in the collapsed Details box
	// (album page).
	var facts []fact
	var head albumHead
	if al.Media != nil {
		head.Media, head.MediaIcon = *al.Media, mediaIcon(*al.Media)
		head.MediaLink = "/?q=" + url.QueryEscape("media:"+quoteTag(*al.Media))
	}

	// The edition of this copy (sidecar edition.title/edition.year); the label and catalogue number are the edition's.
	labelSub := ""
	if al.RecordLabel != nil {
		labelSub = *al.RecordLabel
	}
	if al.CatalogNumber != nil {
		labelSub = strings.TrimSpace(labelSub + " · " + *al.CatalogNumber)
		labelSub = strings.TrimPrefix(labelSub, "· ")
	}
	if e := al.Edition; e != nil && (e.Title != nil || e.Year != nil) {
		v, sub := "", labelSub
		switch {
		case e.Title != nil && e.Year != nil:
			v, sub = *e.Title, strings.TrimSuffix(strconv.Itoa(*e.Year)+" · "+labelSub, " · ")
		case e.Title != nil:
			v = *e.Title
		default:
			v = strconv.Itoa(*e.Year) + " edition"
		}
		facts = append(facts, fact{K: "Edition", V: v, S: sub, Mono: sub != ""})
	} else if al.RecordLabel != nil {
		sub := ""
		if al.CatalogNumber != nil {
			sub = "Cat. " + *al.CatalogNumber
		}
		facts = append(facts, fact{K: "Label", V: *al.RecordLabel, S: sub, Mono: true, Link: "/?q=" + url.QueryEscape("label:"+quoteTag(*al.RecordLabel))})
	}
	// Added: when the album first came into the library; a replaced copy keeps that date and shows when
	// the current copy arrived. No "via Inbox": the inbox is the only way in.
	added := fact{K: "Added", V: fmtDay(al.CreatedAt)}
	if copyAt := s.Cat.CopySince(ctx, al.ID); copyAt > 0 {
		added.S = "this copy since " + fmtDay(copyAt)
	}
	facts = append(facts, added)
	if len(songs) > 0 {
		f := songs[0].File
		v := strings.ToUpper(f.Codec)
		if f.BitDepth > 0 {
			v += fmt.Sprintf(" %d-bit", f.BitDepth)
		}
		if f.SampleRate > 0 {
			v += fmt.Sprintf(" / %s kHz", strings.TrimSuffix(strings.TrimSuffix(strconv.FormatFloat(float64(f.SampleRate)/1000, 'f', 1, 64), "0"), "."))
		}
		sub := ""
		if f.Channels == 1 {
			sub = "mono"
		} else if f.Channels == 2 {
			sub = "stereo"
		} else if f.Channels > 2 {
			sub = fmt.Sprintf("%d channels", f.Channels)
		}
		// The album's average bit rate (size over playing time), not the first track's.
		if al.DurationMs > 0 && al.SizeBytes > 0 {
			sub = strings.TrimPrefix(sub+fmt.Sprintf(" · ~%d kbps", al.SizeBytes*8/al.DurationMs), " · ")
		}
		facts = append(facts, fact{K: "Format", V: v, S: sub})
		facts = append(facts, fact{K: "Size", V: fmtBytes(al.SizeBytes)})
		if g := al.ReplayGain; g != nil && g.AlbumGainDb != nil {
			facts = append(facts, fact{K: "ReplayGain", V: fmt.Sprintf("%.1f dB", *g.AlbumGainDb)})
		}
	}
	if dir != "" && u.IsAdmin { // the folder and its sidecar are the admin's
		facts = append(facts, fact{K: "Folder", V: dir, Mono: true})
	}
	// Genres: the album's tags are the genres (BP-TAG-06), one list of header chips, each a genre: search link.
	for _, g := range al.Genres {
		head.Genres = append(head.Genres, fact{V: g, Link: "/?q=" + url.QueryEscape("genre:"+quoteTag(g))})
	}
	// The tracklist shows hidden tracks too, dimmed (contract §4.4).
	tracks, err := s.albumTrackRows(ctx, u.ID, al)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	var discs []*discBlock
	var hiddenN int
	for _, t := range tracks {
		d := 1
		if t.Disc != nil {
			d = *t.Disc
		}
		if len(discs) == 0 || discs[len(discs)-1].Disc != d {
			b := &discBlock{Disc: d}
			if t.DiscSubtitle != nil {
				b.Title = *t.DiscSubtitle
			}
			for _, di := range al.Discs {
				if di.Disc == d && di.Title != nil {
					b.Title = *di.Title
				}
			}
			discs = append(discs, b)
		}
		discs[len(discs)-1].Tracks = append(discs[len(discs)-1].Tracks, t)
		if t.Hidden {
			hiddenN++
		}
	}
	var sidecar string
	if root := s.RootPath(al.LibraryID); root != "" && u.IsAdmin {
		if abs, ok := app.Confined(root, path.Join(dir, "segno.json")); ok {
			if fi, err := os.Stat(abs); err == nil && fi.Size() < 1<<20 {
				if b, err := os.ReadFile(abs); err == nil {
					sidecar = string(b)
				}
			}
		}
	}
	coverInfo := ""
	if al.Cover != nil {
		coverInfo = fmt.Sprintf("%d × %d · %s", al.Cover.Original.Width, al.Cover.Original.Height, s.Cat.CoverSource(ctx, "album", al.ID)) +
			s.scoreInfo(ctx, al.Cover.ID)
	}
	kind := "Album"
	if len(al.ReleaseTypes) > 0 {
		kind = releaseTypeLabel(al.ReleaseTypes[0], false)
	}
	s.page(w, r, u, "album", al.Name, "albums", map[string]any{"Album": al, "Discs": discs, "Multi": len(discs) > 1,
		"Facts": facts, "Dir": dir, "ExtID": extID, "Sidecar": sidecar, "Accent": accentHex(al.Accent), "CoverInfo": coverInfo,
		"Head": head, "Kind": kind, "TrashDays": 30, "HiddenN": hiddenN,
		"Choose": u.IsAdmin && r.URL.Query().Get("choose") != ""})
}

// albumHead is the short line under the album's rating: label, media, format and genres.
type albumHead struct {
	Media, MediaIcon, MediaLink string
	Genres                      []fact // V, Link
}

// mediaIcon picks the icon for a media tag: cd, vinyl, tape, web or "" (text only).
func mediaIcon(m string) string {
	m = strings.ToLower(m)
	switch {
	case strings.Contains(m, "vinyl") || strings.Contains(m, "lp"):
		return "vinyl"
	case strings.Contains(m, "cd") || strings.Contains(m, "sacd"):
		return "cd"
	case strings.Contains(m, "cassette") || strings.Contains(m, "tape"):
		return "tape"
	case strings.Contains(m, "web") || strings.Contains(m, "digital") || strings.Contains(m, "file"):
		return "web"
	}
	return ""
}
