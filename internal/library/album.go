package library

import (
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Credit is an artist as credited on an album or song.
type Credit struct {
	Name  string
	MBID  string
	ExtID string // the id from a sidecar (album.id)
}

// Date is the contract's partial date {year, month?, day?}.
type Date struct {
	Year  int `json:"year"`
	Month int `json:"month,omitempty"`
	Day   int `json:"day,omitempty"`
}

// AlbumGain and SongGain are the contract's replayGain objects (members null when unknown).
type AlbumGain struct {
	AlbumGainDb *float64 `json:"albumGainDb"`
	AlbumPeak   *float64 `json:"albumPeak"`
}
type SongGain struct {
	TrackGainDb *float64 `json:"trackGainDb"`
	TrackPeak   *float64 `json:"trackPeak"`
	AlbumGainDb *float64 `json:"albumGainDb"`
	AlbumPeak   *float64 `json:"albumPeak"`
}

// AlbumDoc holds the Album fields (contract §4.5) that are stored as JSON, not as columns.
type AlbumDoc struct {
	ArtistName          string     `json:"artistName"`
	IsCompilation       bool       `json:"isCompilation"`
	ReleaseDate         *Date      `json:"releaseDate"`
	OriginalReleaseDate *Date      `json:"originalReleaseDate"`
	Genres              []string   `json:"genres"` // the sidecar's genre tags, else the files' GENRE (BP-TAG-06)
	Tags                []string   `json:"tags"`   // the same list, for the clients
	ReleaseTypes        []string   `json:"releaseTypes"`
	RecordLabel         *string    `json:"recordLabel"`
	CatalogNumber       *string    `json:"catalogNumber"`
	ReplayGain          *AlbumGain `json:"replayGain"`
	// From the sidecar: the media of this copy ("CD", "Vinyl", "WEB") and the edition
	// it is (sidecar edition.title, edition.year); recordLabel and catalogNumber are already the edition's.
	Media   *string       `json:"media"`
	Edition *AlbumEdition `json:"edition"`
}

// AlbumEdition is the edition of an album copy (contract §4.5, additive).
type AlbumEdition struct {
	Title *string `json:"title"`
	Year  *int    `json:"year"`
}

// FileDoc is the Song file object (contract §4.5).
type FileDoc struct {
	Suffix      string `json:"suffix"`
	ContentType string `json:"contentType"`
	Codec       string `json:"codec"`
	BitRate     int64  `json:"bitRate"`
	BitDepth    int    `json:"bitDepth"`
	SampleRate  int    `json:"sampleRate"`
	Channels    int    `json:"channels"`
	SizeBytes   int64  `json:"sizeBytes"`
	ContentHash string `json:"contentHash"`
}

// compilation reports whether the album is a compilation (the tag, a release type, or Various Artists as album
// artist): only there do track credits become artists of their own.
func (a *AlbumModel) compilation() bool {
	return a.Doc.IsCompilation || len(a.Artists) == 1 && ArtistKey(a.Artists[0].Name) == "various artists"
}

// WaveformVersion is the waveform algorithm and blob version (contract §6.6, v2); shared by media and catalog.
const WaveformVersion = 2

// SongDoc holds the Song fields stored as JSON.
type SongDoc struct {
	SortTitle       string   `json:"sortTitle"`
	ArtistName      string   `json:"artistName"`
	AlbumArtistName string   `json:"albumArtistName"`
	DiscSubtitle    *string  `json:"discSubtitle"`
	SampleCount     *int64   `json:"sampleCount"`
	Genres          []string `json:"genres"` // the album's
	Tags            []string `json:"tags"`   // the album's
	File            FileDoc  `json:"file"`
	ReplayGain      SongGain `json:"replayGain"`
}

// AlbumModel is an album as the tags and sidecars describe it, before identity is decided.
type AlbumModel struct {
	Name, SortName   string
	NameKey          string
	ArtistKey        string // normalised album-artist list
	MBID, ExtID      string
	Year             int // 0 = unknown
	ReleaseSort      string
	Artists, With    []Credit
	ArtistSortName   string
	Doc              AlbumDoc
	SidecarArtistIDs bool // album artists come from the sidecar (match by ExtID first)
}

// SongModel is one audio file of the album, with its tags resolved.
type SongModel struct {
	File       *FileData
	Title      string
	TitleKey   string
	Disc       int
	Track      int // 0 = none
	MBTrackID  string
	Year       int
	Artists    []Credit
	Doc        SongDoc
	PathNoExt  string
	discInput  DiscInput
	albumTag   string
	albumArt   []string
	albumArtMB []string
	tags       map[string][]string
}

// UnitInput is what Analyze needs: the unit, its read files and its parsed sidecars (by directory).
type UnitInput struct {
	Unit     Unit
	Files    []*FileData         // read audio files of the unit (unreadable ones already reported)
	Sidecars map[string]*Sidecar // directory rel -> the sidecar that applies there (valid ones only)
}

// Analyze resolves the tags of a unit into an album and its songs (REQ-TAG-04…07, requirements §1.2). It returns
// warnings (text) for the scan record.
func Analyze(in UnitInput) (AlbumModel, []SongModel, []string) {
	var warnings []string
	albumOv := in.Sidecars[in.Unit.Dir]
	var info *AlbumInfo
	extID := ""
	if albumOv != nil {
		info, extID = albumOv.Info, albumOv.AlbumID
	}
	// A subdirectory's sidecar can carry the description when the album directory has none.
	for _, d := range in.Unit.Dirs {
		if ov := in.Sidecars[d.Rel]; ov != nil {
			if info == nil && ov.Info != nil {
				info = ov.Info
			}
			if extID == "" {
				extID = ov.AlbumID
			}
		}
	}

	songs := make([]SongModel, 0, len(in.Files))
	for _, f := range in.Files {
		songs = append(songs, songFromTags(f, f.Tags, in.Unit.Dir)) // song data comes only from the file tags
	}
	sort.Slice(songs, func(i, j int) bool { return songs[i].File.Rel < songs[j].File.Rel })

	discs, w := AssignDiscs(discInputs(songs))
	if w != "" {
		warnings = append(warnings, w)
	}
	for i := range songs {
		songs[i].Disc = discs[i]
	}

	a := AlbumModel{ExtID: extID}
	// Name: the description's, else the most common ALBUM tag without disc marker (requirements §1.2).
	names := make([]string, 0, len(songs))
	for _, s := range songs {
		if s.albumTag != "" {
			names = append(names, StripDiscMarker(s.albumTag))
		}
	}
	a.Name = mostCommonName(names)
	if a.Name == "" {
		a.Name = "[Unknown Album]"
	}

	// Album artists: the albumartist(s) tag if any file has it, else the shared track artist, else Various Artists.
	var artistSort string
	if lists := albumArtistLists(songs); len(lists) > 0 {
		best := mostCommonList(lists)
		for _, s := range songs {
			if strings.Join(s.albumArt, "\x00") == best {
				for i, n := range s.albumArt {
					c := Credit{Name: n}
					if i < len(s.albumArtMB) && len(s.albumArtMB) == len(s.albumArt) {
						c.MBID = s.albumArtMB[i]
					}
					a.Artists = append(a.Artists, c)
				}
				a.Doc.ArtistName = first(s.Doc.AlbumArtistName, strings.Join(s.albumArt, " & "))
				break
			}
		}
	} else if shared := sharedArtists(songs); shared != nil {
		a.Artists = shared
		a.Doc.ArtistName = songs[0].Doc.ArtistName
	} else {
		a.Artists = []Credit{{Name: "Various Artists"}}
		a.Doc.ArtistName = "Various Artists"
	}
	for _, s := range songs {
		if v := s.firstTag("albumartistsort"); v != "" && artistSort == "" {
			artistSort = v
		}
	}

	// Album-level tags: most common value over the songs.
	pick := func(key string) string { return mostCommonTag(songs, key) }
	a.MBID = pick("musicbrainz_albumid")
	a.Doc.ReleaseDate = ParseDate(first(pick("releasedate"), pick("date")))
	a.Doc.OriginalReleaseDate = ParseDate(pick("originaldate"))
	if a.Doc.ReleaseDate != nil {
		a.Year = a.Doc.ReleaseDate.Year
	}
	// GENRE and RELEASETYPE are multi-value; a value joined into one text ("album;demo") is split on ";" (BP-TAG-06,
	// BP-TAG-08). The sidecar's tags and releaseType win over them (below, REQ-TAG-06).
	a.Doc.Tags = unionTags(songs, func(s SongModel) []string { return splitJoined(s.Tags("genre")) })
	a.Doc.ReleaseTypes = unionTags(songs, func(s SongModel) []string { return splitJoined(s.Tags("releasetype")) })
	a.Doc.IsCompilation = isTrue(pick("compilation"))
	if v := pick("label"); v != "" {
		a.Doc.RecordLabel = &v
	}
	if v := pick("catalognumber"); v != "" {
		a.Doc.CatalogNumber = &v
	}
	for _, s := range songs {
		if s.Doc.ReplayGain.AlbumGainDb != nil {
			a.Doc.ReplayGain = &AlbumGain{s.Doc.ReplayGain.AlbumGainDb, s.Doc.ReplayGain.AlbumPeak}
			break
		}
	}

	// The sidecar's album description wins over the tags for the album (REQ-TAG-06).
	if info != nil {
		if info.Name != "" {
			a.Name = info.Name
		}
		if len(info.Artists) > 0 {
			a.Artists = nil
			names := make([]string, 0, len(info.Artists))
			for _, r := range info.Artists {
				a.Artists = append(a.Artists, Credit{Name: r.Name, ExtID: r.ID})
				names = append(names, r.Name)
			}
			a.Doc.ArtistName = strings.Join(names, " & ")
			a.SidecarArtistIDs = true
			artistSort = ""
		}
		for _, r := range info.With {
			a.With = append(a.With, Credit{Name: r.Name, ExtID: r.ID})
		}
		// year is the original release year and drives year, releaseDate and originalReleaseDate, so "Recent Releases"
		// sorts by the original release; edition.year is served as the edition.
		if info.Year > 0 {
			a.Year = info.Year
			for _, d := range []**Date{&a.Doc.ReleaseDate, &a.Doc.OriginalReleaseDate} {
				if *d == nil || (*d).Year != info.Year {
					*d = &Date{Year: info.Year}
				}
			}
		}
		if len(info.ReleaseTypes) > 0 {
			a.Doc.ReleaseTypes = info.ReleaseTypes
			various := false
			for _, rt := range info.ReleaseTypes {
				rt = strings.TrimSpace(rt)
				if strings.EqualFold(rt, "Compilation") || strings.EqualFold(rt, "Soundtrack") {
					a.Doc.IsCompilation, various = true, true
				}
			}
			// A described compilation or soundtrack is by Various Artists, even when credits.artists
			// lists every track artist: one shared Various Artists artist, the songs keep their track artists. Tag
			// signals (COMPILATION=1, RELEASETYPE) keep the tagged album artist ("Best of X" by X).
			if various {
				a.Artists = []Credit{{Name: "Various Artists"}}
				a.Doc.ArtistName = "Various Artists"
				a.SidecarArtistIDs = false
				artistSort = ""
			}
		}
		if len(info.Tags) > 0 {
			a.Doc.Tags = info.Tags
		}
		if info.Media != "" {
			a.Doc.Media = &info.Media
		}
		if info.EditionTitle != "" || info.EditionYear > 0 {
			e := &AlbumEdition{}
			if info.EditionTitle != "" {
				e.Title = &info.EditionTitle
			}
			if info.EditionYear > 0 {
				e.Year = &info.EditionYear
			}
			a.Doc.Edition = e
		}
		// The label and catalogue number are the edition's: they describe the copy in the folder.
		if info.EditionRecordLabel != "" {
			a.Doc.RecordLabel = &info.EditionRecordLabel
		}
		if info.EditionCatalogNumber != "" {
			a.Doc.CatalogNumber = &info.EditionCatalogNumber
		}
	}
	if a.Year == 0 {
		for _, s := range songs {
			if s.Year > 0 {
				a.Year = s.Year
				break
			}
		}
	}
	a.SortName = SortName(first(pick("albumsort"), a.Name))
	if info != nil && info.Name != "" {
		a.SortName = SortName(a.Name)
	}
	a.ArtistSortName = SortName(first(artistSort, a.Doc.ArtistName))
	a.NameKey = Normalize(a.Name)
	keys := make([]string, len(a.Artists))
	for i, c := range a.Artists {
		keys[i] = ArtistKey(c.Name)
	}
	a.ArtistKey = strings.Join(keys, "\x1f")
	a.ReleaseSort = releaseSort(a.Doc.ReleaseDate, a.Doc.OriginalReleaseDate, a.Year)
	tags := []string{}
	for _, g := range a.Doc.Tags {
		if g = GenreName(g); g != "" && !containsFold(tags, g) {
			tags = append(tags, g)
		}
	}
	a.Doc.Tags = tags
	a.Doc.Genres = slices.Clone(tags) // genres are the tags
	// Release types in lower case, trimmed, each once, so every client groups discographies the same way
	// ("Album" and "album" are one type).
	seen := map[string]bool{}
	types := []string{}
	for _, rt := range a.Doc.ReleaseTypes {
		rt = strings.ToLower(strings.TrimSpace(rt))
		if rt != "" && !seen[rt] {
			seen[rt] = true
			types = append(types, rt)
		}
	}
	a.Doc.ReleaseTypes = types
	// A song shows its album's artists, spelled as the album says (consistent names over the tagged
	// credit text); only compilations keep their track artists.
	comp := a.compilation()
	a.Doc.IsCompilation = comp // served isCompilation is the same test (Various Artists as album artist counts)
	for i := range songs {
		songs[i].Doc.Genres = slices.Clone(a.Doc.Genres) // a song's genres and tags are its album's
		songs[i].Doc.Tags = slices.Clone(a.Doc.Tags)
		songs[i].Doc.AlbumArtistName = a.Doc.ArtistName
		if !comp {
			songs[i].Doc.ArtistName = a.Doc.ArtistName
		}
	}
	return a, songs, warnings
}

func songFromTags(f *FileData, tags map[string][]string, unitDir string) SongModel {
	s := SongModel{File: f, Doc: SongDoc{Genres: []string{}}}
	s.Doc.File = FileDoc{Codec: f.Codec, BitDepth: f.BitDepth, SampleRate: f.SampleRate, Channels: f.Channels,
		SizeBytes: f.Size, ContentHash: f.Hash}
	s.Doc.File.Suffix = strings.TrimPrefix(strings.ToLower(path.Ext(f.Rel)), ".")
	s.Doc.File.ContentType = ContentType(s.Doc.File.Suffix)
	if f.DurationMs > 0 {
		s.Doc.File.BitRate = f.Size * 8 * 1000 / f.DurationMs
	}
	if f.SampleCount > 0 {
		n := f.SampleCount
		s.Doc.SampleCount = &n
	}
	s.PathNoExt = strings.TrimSuffix(f.Rel, path.Ext(f.Rel))
	s.albumTagsInit(tags)
	get := func(k string) string { return firstValue(tags[k]) }
	base := path.Base(f.Rel)
	s.Title = first(get("title"), strings.TrimSuffix(base, path.Ext(base)))
	s.TitleKey = TitleKey(s.Title)
	s.Doc.SortTitle = SortName(first(get("titlesort"), s.Title))
	s.Track = LeadingNumber(get("tracknumber"))
	s.MBTrackID = get("musicbrainz_trackid")
	if d := ParseDate(first(get("date"), get("releasedate"))); d != nil {
		s.Year = d.Year
	}
	names := nonEmpty(tags["artists"])
	if len(names) == 0 {
		names = nonEmpty(tags["artist"][:min(len(tags["artist"]), 1)])
	}
	mbids := nonEmpty(tags["musicbrainz_artistid"])
	for i, n := range names {
		c := Credit{Name: n}
		if len(mbids) == len(names) {
			c.MBID = mbids[i]
		}
		s.Artists = append(s.Artists, c)
	}
	s.Doc.ArtistName = first(get("artist"), strings.Join(names, " & "))
	if s.Doc.ArtistName == "" {
		s.Doc.ArtistName = "[Unknown Artist]"
		s.Artists = []Credit{{Name: "[Unknown Artist]"}}
	}
	if v := get("discsubtitle"); v != "" {
		s.Doc.DiscSubtitle = &v
	}
	s.Doc.ReplayGain = SongGain{gainDb(get("replaygain_track_gain")), gainDb(get("replaygain_track_peak")),
		gainDb(get("replaygain_album_gain")), gainDb(get("replaygain_album_peak"))}
	if s.Doc.ReplayGain.TrackGainDb == nil && get("r128_track_gain") != "" {
		s.Doc.ReplayGain.TrackGainDb = r128Db(get("r128_track_gain"))
	}
	if s.Doc.ReplayGain.AlbumGainDb == nil && get("r128_album_gain") != "" {
		s.Doc.ReplayGain.AlbumGainDb = r128Db(get("r128_album_gain"))
	}
	dir := path.Dir(f.Rel)
	relDir := "."
	if dir != unitDir {
		relDir = strings.TrimPrefix(dir, unitDir+"/")
		if unitDir == "." {
			relDir = dir
		}
	}
	s.discInput = DiscInput{Dir: relDir, DirName: path.Base(dir), DiscTag: get("discnumber"), AlbumTag: s.albumTag,
		Track: s.Track}
	return s
}

// tags kept on the song model for album-level resolution.
func (s *SongModel) albumTagsInit(tags map[string][]string) {
	s.albumTag = firstValue(tags["album"])
	s.albumArt = nonEmpty(tags["albumartists"])
	if len(s.albumArt) == 0 {
		s.albumArt = nonEmpty(tags["albumartist"][:min(len(tags["albumartist"]), 1)])
	}
	s.albumArtMB = nonEmpty(tags["musicbrainz_albumartistid"])
	s.Doc.AlbumArtistName = firstValue(tags["albumartist"])
	s.tags = tags
}

// Tags returns the song's merged tag values for key.
func (s SongModel) Tags(key string) []string { return s.tags[key] }

func (s SongModel) firstTag(key string) string { return firstValue(s.tags[key]) }

func discInputs(songs []SongModel) []DiscInput {
	out := make([]DiscInput, len(songs))
	for i, s := range songs {
		out[i] = s.discInput
	}
	return out
}

func albumArtistLists(songs []SongModel) []string {
	var lists []string
	for _, s := range songs {
		if len(s.albumArt) > 0 {
			lists = append(lists, strings.Join(s.albumArt, "\x00"))
		}
	}
	return lists
}

// sharedArtists returns the track artists if every song has the same ones, else nil.
func sharedArtists(songs []SongModel) []Credit {
	if len(songs) == 0 {
		return nil
	}
	key := func(cs []Credit) string {
		k := make([]string, len(cs))
		for i, c := range cs {
			k[i] = ArtistKey(c.Name)
		}
		return strings.Join(k, "\x00")
	}
	want := key(songs[0].Artists)
	for _, s := range songs[1:] {
		if key(s.Artists) != want {
			return nil
		}
	}
	return songs[0].Artists
}

// mostCommonName: the most common value; on a tie the longest common prefix of the tied values trimmed of
// separators, else the alphabetically first (requirements §1.2).
func mostCommonName(values []string) string {
	if len(values) == 0 {
		return ""
	}
	count := map[string]int{}
	best := 0
	for _, v := range values {
		count[v]++
		best = max(best, count[v])
	}
	var tied []string
	for v, n := range count {
		if n == best {
			tied = append(tied, v)
		}
	}
	sort.Strings(tied)
	if len(tied) == 1 {
		return tied[0]
	}
	prefix := tied[0]
	for _, t := range tied[1:] {
		for !strings.HasPrefix(t, prefix) {
			prefix = prefix[:len(prefix)-1]
		}
	}
	if p := strings.TrimRight(strings.TrimSpace(prefix), " -_.:([,"); p != "" {
		return p
	}
	return tied[0]
}

func mostCommonList(values []string) string {
	count := map[string]int{}
	best, bestV := 0, ""
	for _, v := range values {
		count[v]++
		if count[v] > best || (count[v] == best && v < bestV) {
			best, bestV = count[v], v
		}
	}
	return bestV
}

func mostCommonTag(songs []SongModel, key string) string {
	var vals []string
	for _, s := range songs {
		if v := s.firstTag(key); v != "" {
			vals = append(vals, v)
		}
	}
	return mostCommonList(vals)
}

// splitJoined splits each value on ";" (never on "/": "mixtape/street" is one MusicBrainz type), trimmed, empty parts
// dropped.
func splitJoined(values []string) []string {
	var out []string
	for _, v := range values {
		for _, p := range strings.Split(v, ";") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

func unionTags(songs []SongModel, get func(SongModel) []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range songs {
		for _, v := range get(s) {
			if k := Normalize(v); k != "" && !seen[k] {
				seen[k] = true
				out = append(out, strings.TrimSpace(v))
			}
		}
	}
	return out
}

var dateRe = regexp.MustCompile(`^\s*(\d{4})(?:-(\d{2}))?(?:-(\d{2}))?`)

// ParseDate reads YYYY, YYYY-MM or YYYY-MM-DD (a longer value keeps its date prefix).
func ParseDate(s string) *Date {
	m := dateRe.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	d := &Date{}
	d.Year, _ = strconv.Atoi(m[1])
	d.Month, _ = strconv.Atoi(m[2])
	d.Day, _ = strconv.Atoi(m[3])
	if d.Year == 0 {
		return nil
	}
	if d.Month < 1 || d.Month > 12 {
		d.Month, d.Day = 0, 0
	}
	if d.Day < 1 || d.Day > 31 {
		d.Day = 0
	}
	return d
}

func releaseSort(rel, orig *Date, year int) string {
	d := rel
	if d == nil {
		d = orig
	}
	if d == nil {
		if year == 0 {
			return ""
		}
		d = &Date{Year: year}
	}
	return strconv.Itoa(d.Year*10000 + d.Month*100 + d.Day)
}

func isTrue(s string) bool {
	s = strings.ToLower(strings.TrimSpace(s))
	return s == "1" || s == "true" || s == "yes"
}

func first(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func firstValue(v []string) string {
	if len(v) == 0 {
		return ""
	}
	return strings.TrimSpace(v[0])
}

func nonEmpty(v []string) []string {
	var out []string
	for _, s := range v {
		if s = strings.TrimSpace(s); s != "" {
			out = append(out, s)
		}
	}
	return out
}

// GenreName capitalises a genre ("heavy metal" -> "Heavy Metal", "j-pop" -> "J-Pop"). Words that already
// have a capital letter ("AOR", "UK Garage") and words starting with a digit ("2010s") stay as they are.
func GenreName(g string) string {
	words := strings.Fields(g)
	for i, w := range words {
		parts := strings.Split(w, "-")
		for j, p := range parts {
			if p == "" || strings.ToLower(p) != p {
				continue
			}
			r := []rune(p)
			r[0] = unicode.ToUpper(r[0])
			parts[j] = string(r)
		}
		words[i] = strings.Join(parts, "-")
	}
	return strings.Join(words, " ")
}

func containsFold(list []string, v string) bool {
	for _, x := range list {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}
