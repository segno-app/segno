package media

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"segno/internal/config"
	"segno/internal/library"
)

// Built-in providers: builtin = "local" (album covers in the folder or embedded), "deezer" (artist pictures and album
// covers), "itunes" (album covers; with deezer the web fallback that sacad was).

// LocalSource: the largest cover.*, folder.*, front.* or album.* (jpg, jpeg, png, webp) in the
// album folder (and its disc folders when the audio is only there), else the picture embedded in the first audio
// file (ffmpeg). Hidden files are ignored; the folder is only read (REQ-FS-01).
type LocalSource struct {
	FFmpeg string // "" = no embedded pictures
}

var (
	imageExt   = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}
	coverNames = map[string]bool{"cover": true, "folder": true, "front": true, "album": true}
)

func (LocalSource) Problem() string { return "" }

func (l LocalSource) Fetch(ctx context.Context, req ArtRequest) ([]byte, error) {
	dir := req.Path
	if req.Kind != "album" || dir == "" {
		return nil, nil
	}
	dirs, err := localAlbumDirs(dir)
	if err != nil {
		return nil, err
	}
	type file struct {
		path string
		size int64
	}
	var covers []file
	var audio []string
	for _, d := range dirs {
		entries, err := os.ReadDir(d)
		if err != nil {
			return nil, err
		}
		for _, e := range entries { // ReadDir is sorted by name
			name := e.Name()
			if strings.HasPrefix(name, ".") || !e.Type().IsRegular() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(name))
			base := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
			if coverNames[base] && imageExt[ext] {
				if info, err := e.Info(); err == nil && info.Size() <= maxProviderImage {
					covers = append(covers, file{filepath.Join(d, name), info.Size()})
				}
			} else if library.IsAudio(name) { // the scanner's list
				audio = append(audio, filepath.Join(d, name))
			}
		}
	}
	sort.SliceStable(covers, func(i, j int) bool { return covers[i].size > covers[j].size }) // the largest readable one
	for _, c := range covers {
		if data, err := os.ReadFile(c.path); err == nil {
			return data, nil
		}
	}
	if l.FFmpeg == "" || len(audio) == 0 {
		return nil, nil
	}
	// The first video stream (the attached picture) of the first audio file, copied to stdout.
	cmd := exec.CommandContext(ctx, l.FFmpeg, "-v", "error", "-nostdin", "-i", audio[0], "-an", "-map", "0:v:0", "-c", "copy",
		"-frames:v", "1", "-f", "image2pipe", "-")
	pic := &cappedBuffer{max: maxProviderImage}
	cmd.Stdout = pic
	if err := cmd.Run(); err != nil || pic.Len() == 0 {
		return nil, nil // no picture in the file, or one that is too large
	}
	return pic.Bytes(), nil
}

// cappedBuffer takes at most max bytes; a write past them fails, which ends the program writing to it.
type cappedBuffer struct {
	buf bytes.Buffer
	max int
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.buf.Len()+len(p) > c.max {
		return 0, errors.New("too large")
	}
	return c.buf.Write(p)
}

func (c *cappedBuffer) Len() int      { return c.buf.Len() }
func (c *cappedBuffer) Bytes() []byte { return c.buf.Bytes() }

// localAlbumDirs is the album folder, plus its direct subfolders when the audio is only there (disc folders). A folder
// that holds audio itself is the whole album: nothing below it is looked at, so another album's cover is never taken.
func localAlbumDirs(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var subs []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".") {
			continue
		}
		if e.Type().IsRegular() && library.IsAudio(e.Name()) {
			return []string{dir}, nil
		}
		if e.IsDir() {
			subs = append(subs, filepath.Join(dir, e.Name()))
		}
	}
	return append([]string{dir}, subs...), nil
}

// webGet fetches one address for a web source: 404/410 is a miss (nil, nil), other non-200 answers are errors.
func webGet(ctx context.Context, client *http.Client, addr string, limit int64) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, addr, nil)
	if err != nil {
		return nil, err
	}
	r.Header.Set("User-Agent", "segno-artwork/1")
	resp, err := client.Do(r)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d from %s", resp.StatusCode, r.URL.Host)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("larger than %d bytes", limit)
	}
	return data, nil
}

// nameKey is a name for comparing (the Deezer script's key): ASCII-folded letters and digits, "&" as "and"; for
// names without any (米津玄師, "!!!") the case-folded name without spaces and punctuation.
func nameKey(s string) string {
	var b strings.Builder
	for _, r := range norm.NFKD.String(strings.ReplaceAll(strings.ToLower(s), "&", " and ")) {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	for _, r := range strings.ToLower(norm.NFKC.String(s)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	if b.Len() > 0 {
		return b.String()
	}
	return strings.TrimSpace(s)
}

var editionNote = regexp.MustCompile(`\s*[(\[][^)\]]*[)\]]`)

var liveWord = regexp.MustCompile(`(?i)\blive\b`)

// liveEdition: a web candidate is a live edition of a studio album. titleKey drops edition notes, so "First (Live)" and
// "First [Live at Wembley]" match "First"; such a candidate is skipped unless our album is a live release or its own
// title has a live note too. An album without a release type counts as not live.
func liveEdition(req ArtRequest, title string) bool {
	return !req.Live && liveNote(title) && !liveNote(req.Album)
}

func liveNote(title string) bool {
	for _, n := range editionNote.FindAllString(title, -1) {
		if liveWord.MatchString(n) {
			return true
		}
	}
	return false
}

// titleKey is an album title without edition notes: "Master Of Puppets (Remastered)" -> "masterofpuppets".
func titleKey(s string) string {
	if k := nameKey(editionNote.ReplaceAllString(s, "")); k != "" {
		return k
	}
	return nameKey(s)
}

// Deezer: for artists strict matching (the same normalised name, or an alias; with album names a candidate
// needs a title in common, the most overlap wins, a tie is "none") and, for albums, Deezer's album search (same
// artist and title keys; cover_xl, 1000 px). No API key. Deezer's "no picture" addresses are dropped.
type Deezer struct {
	API    string // https://api.deezer.com unless set (tests)
	Client *http.Client
}

func (Deezer) Problem() string { return "" }

func (d Deezer) api() string {
	if d.API != "" {
		return d.API
	}
	return "https://api.deezer.com"
}

func (d Deezer) client() *http.Client {
	if d.Client != nil {
		return d.Client
	}
	return webClient
}

// get is one API call; a miss (404 or Deezer's "no data") is a nil answer.
func (d Deezer) get(ctx context.Context, path string, v any) (bool, error) {
	data, err := webGet(ctx, d.client(), d.api()+path, 4<<20)
	if err != nil || data == nil {
		return false, err
	}
	var e struct {
		Error *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
			Code    int    `json:"code"`
		} `json:"error"`
	}
	json.Unmarshal(data, &e)
	if e.Error != nil {
		if e.Error.Code == 800 || e.Error.Type == "DataException" {
			return false, nil
		}
		return false, fmt.Errorf("deezer %s: %s", path, e.Error.Message)
	}
	return true, json.Unmarshal(data, v)
}

type deezerArtist struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	PictureXL  string `json:"picture_xl"`
	PictureBig string `json:"picture_big"`
}

func (d Deezer) Fetch(ctx context.Context, req ArtRequest) ([]byte, error) {
	var pic string
	switch req.Kind {
	case "artist":
		for _, name := range append([]string{req.Name}, req.Aliases...) {
			a, err := d.findArtist(ctx, name, req.Albums)
			if err != nil {
				return nil, err
			}
			if a != nil {
				pic = a.PictureXL
				if pic == "" {
					pic = a.PictureBig
				}
				break
			}
		}
		if strings.Contains(pic, "/artist//") {
			pic = "" // Deezer's "no picture" placeholder
		}
	case "album":
		var err error
		if pic, err = d.findAlbum(ctx, req); err != nil {
			return nil, err
		}
		if strings.Contains(pic, "/cover//") {
			pic = ""
		}
	}
	if pic == "" {
		return nil, nil
	}
	return webGet(ctx, d.client(), pic, maxProviderImage)
}

func (d Deezer) findArtist(ctx context.Context, name string, albums []string) (*deezerArtist, error) {
	want := nameKey(name)
	if want == "" {
		return nil, nil
	}
	var res struct {
		Data []deezerArtist `json:"data"`
	}
	if ok, err := d.get(ctx, "/search/artist?limit=25&q="+url.QueryEscape(name), &res); !ok || err != nil {
		return nil, err
	}
	var exact []deezerArtist
	for _, a := range res.Data {
		if nameKey(a.Name) == want {
			exact = append(exact, a)
		}
	}
	if len(albums) == 0 {
		if len(exact) == 1 {
			return &exact[0], nil
		}
		return nil, nil
	}
	ours := map[string]bool{}
	for _, a := range albums {
		if k := titleKey(a); k != "" {
			ours[k] = true
		}
	}
	var best *deezerArtist
	bestN, tie := 0, false
	for i := range exact[:min(len(exact), 5)] {
		var theirs struct {
			Data []struct {
				Title string `json:"title"`
			} `json:"data"`
		}
		if _, err := d.get(ctx, fmt.Sprintf("/artist/%d/albums?limit=200", exact[i].ID), &theirs); err != nil {
			return nil, err
		}
		seen, n := map[string]bool{}, 0
		for _, al := range theirs.Data {
			if k := titleKey(al.Title); ours[k] && !seen[k] {
				seen[k] = true
				n++
			}
		}
		if n > bestN {
			best, bestN, tie = &exact[i], n, false
		} else if n == bestN && n > 0 {
			tie = true
		}
	}
	if tie {
		return nil, nil
	}
	return best, nil
}

func (d Deezer) findAlbum(ctx context.Context, req ArtRequest) (string, error) {
	artist, album := req.Artist, req.Album
	wantA, wantT := nameKey(artist), titleKey(album)
	if wantA == "" || wantT == "" {
		return "", nil
	}
	var res struct {
		Data []struct {
			Title   string `json:"title"`
			CoverXL string `json:"cover_xl"`
			Artist  struct {
				Name string `json:"name"`
			} `json:"artist"`
		} `json:"data"`
	}
	q := fmt.Sprintf(`artist:"%s" album:"%s"`, artist, album)
	if ok, err := d.get(ctx, "/search/album?limit=25&q="+url.QueryEscape(q), &res); !ok || err != nil {
		return "", err
	}
	for _, a := range res.Data {
		if nameKey(a.Artist.Name) == wantA && titleKey(a.Title) == wantT && a.CoverXL != "" && !liveEdition(req, a.Title) {
			return a.CoverXL, nil
		}
	}
	return "", nil
}

// ITunes is Apple's search API for album covers (no key): same artist and title keys; the 100 px artwork address
// asked at 3000 px (Apple serves the largest it has up to that).
type ITunes struct {
	API    string // https://itunes.apple.com unless set (tests)
	Client *http.Client
}

func (ITunes) Problem() string { return "" }

var itunesSize = regexp.MustCompile(`/\d+x\d+bb\.`)

func (it ITunes) Fetch(ctx context.Context, req ArtRequest) ([]byte, error) {
	if req.Kind != "album" {
		return nil, nil
	}
	artist, album := req.Artist, req.Album
	wantA, wantT := nameKey(artist), titleKey(album)
	if wantA == "" || wantT == "" {
		return nil, nil
	}
	api, client := it.API, it.Client
	if api == "" {
		api = "https://itunes.apple.com"
	}
	if client == nil {
		client = webClient
	}
	data, err := webGet(ctx, client, api+"/search?media=music&entity=album&limit=25&term="+url.QueryEscape(artist+" "+album), 4<<20)
	if err != nil || data == nil {
		return nil, err
	}
	var res struct {
		Results []struct {
			ArtistName     string `json:"artistName"`
			CollectionName string `json:"collectionName"`
			Artwork        string `json:"artworkUrl100"`
		} `json:"results"`
	}
	if err := json.Unmarshal(data, &res); err != nil {
		return nil, fmt.Errorf("itunes: answer is not JSON: %v", err)
	}
	for _, r := range res.Results {
		if nameKey(r.ArtistName) != wantA || titleKey(r.CollectionName) != wantT || r.Artwork == "" ||
			liveEdition(req, r.CollectionName) {
			continue
		}
		return webGet(ctx, client, itunesSize.ReplaceAllString(r.Artwork, "/3000x3000bb."), maxProviderImage)
	}
	return nil, nil
}

// TrackerFrom is the configured tracker ([tracker] url, API key from /etc/segno/env), nil without one. main makes
// one and shares it (artwork of both kinds and the inbox's sidecars), so its request gap and image signature hold for
// all.
func TrackerFrom(c *config.Config) *Tracker {
	if c.Tracker.URL == "" {
		return nil
	}
	return NewTracker(c.Tracker.URL, os.Getenv(TrackerKeyEnv))
}

// ProvidersFrom turns the config's provider lists into the worker's; builtin = "tracker" uses tr (nil: a new one,
// for the admin page's problem list), "local" ffmpeg for embedded pictures.
func ProvidersFrom(c *config.Config, tr *Tracker, ffmpeg string) Providers {
	conv := func(k config.ArtworkKind) []Provider {
		var out []Provider
		for _, p := range k.Providers {
			pr := Provider{Name: p.Builtin, Fallback: p.Role == "fallback"} // Pause nil: the worker's (2 s)
			switch p.Builtin {
			case "tracker":
				if tr == nil {
					tr = TrackerFrom(c)
				}
				pr.Source = tr
			case "local":
				pr.Source = LocalSource{FFmpeg: ffmpeg}
				none := time.Duration(0)
				pr.Pause = &none // only local files: no pause needed
			case "deezer":
				pr.Source = Deezer{}
			case "itunes":
				pr.Source = ITunes{}
			}
			out = append(out, pr)
		}
		return out
	}
	return Providers{Album: conv(c.Artwork.Album), Artist: conv(c.Artwork.Artist)}
}
