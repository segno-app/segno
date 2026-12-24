package httpapi

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"segno/internal/library"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
	"segno/internal/media"
	"segno/internal/synthlib"
)

// Artwork providers (REQ-ART-01…04) and the admin page (ADR-09).

func squarePNG(t *testing.T, side int, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, side, side))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// fakeSource is a test provider: it logs each request (one JSON line in dir/name.log) and answers what dir/name.status
// says, with dir/name.png; provider() writes both, so calling it again changes the answer of a configured provider.
type fakeSource struct{ base string }

func (f fakeSource) Problem() string { return "" }

func (f fakeSource) Fetch(_ context.Context, req media.ArtRequest) ([]byte, error) {
	b, _ := json.Marshal(req)
	lf, _ := os.OpenFile(f.base+".log", os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	lf.Write(append(b, '\n'))
	lf.Close()
	status, _ := os.ReadFile(f.base + ".status")
	switch string(status) {
	case "fail":
		return nil, errors.New("boom")
	case "found":
		return os.ReadFile(f.base + ".png")
	}
	return nil, nil
}

func provider(t *testing.T, dir, name, status string, image []byte) media.ArtSource {
	base := filepath.Join(dir, name)
	if image != nil {
		os.WriteFile(base+".png", image, 0o644)
	}
	os.WriteFile(base+".status", []byte(status), 0o644)
	return fakeSource{base}
}

// mainOf is one main provider (tests).
func mainOf(src media.ArtSource) []media.Provider {
	return []media.Provider{{Name: "main", Source: src}}
}

func calls(dir, name string) int {
	b, _ := os.ReadFile(filepath.Join(dir, name+".log"))
	return strings.Count(string(b), "\n")
}

func drain(t *testing.T, a *media.Artwork) {
	t.Helper()
	for i := 0; i < 50; i++ {
		did, err := a.Once(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			return
		}
	}
	t.Fatal("artwork did not settle")
}

func TestAdminPage(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	jar := &cookieJar{}
	client := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path string, form url.Values, origin string) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	if res, _ := client.Get(srv.URL + "/"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("unauthenticated /admin: %d", res.StatusCode)
	}
	creds := url.Values{"username": {"alice"}, "password": {"secret-password"}}
	if res := post("/login", creds, "http://evil.example"); res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin login: %d", res.StatusCode)
	}
	res := post("/login", creds, srv.URL)
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" {
		t.Fatalf("login: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	ck := res.Cookies()[0]
	if !ck.HttpOnly || ck.SameSite != http.SameSiteStrictMode || ck.Path != "/" || ck.MaxAge != 30*24*3600 {
		t.Fatalf("cookie %+v", ck)
	}
	jar.c = ck
	// The sign-in is remembered: renewed after a day of no use, refused after 30 days.
	day := int64(24 * 3600 * 1000)
	seen := func(ago int64) {
		e.st.W.Exec("UPDATE devices SET last_seen_at = ? WHERE id = ?", e.now.UnixMilli()-ago, webDeviceOf(t, e, "alice"))
	}
	seen(2 * day)
	if res, _ := client.Get(srv.URL + "/overview"); res.StatusCode != 200 || len(res.Cookies()) != 1 || res.Cookies()[0].MaxAge != 30*24*3600 {
		t.Fatalf("renewal: %d %v", res.StatusCode, res.Cookies())
	}
	if res, _ := client.Get(srv.URL + "/overview"); res.StatusCode != 200 || len(res.Cookies()) != 0 {
		t.Fatalf("no renewal within a day: %d %v", res.StatusCode, res.Cookies())
	}
	// Used every day, never a day apart: still renewed, on the first use of each day.
	now, renewed := e.now, 0
	for range 6 {
		e.now = e.now.Add(20 * time.Hour)
		if res, _ := client.Get(srv.URL + "/overview"); res.StatusCode == 200 && len(res.Cookies()) == 1 {
			renewed++
		}
	}
	if renewed != 5 {
		t.Fatalf("renewed %d times in 5 days of daily use", renewed)
	}
	e.now = now
	seen(31 * day)
	if res, _ := client.Get(srv.URL + "/overview"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("idle 31 days: %d", res.StatusCode)
	}
	seen(0)
	if res, _ := client.Get(srv.URL + "/overview"); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("idle token not revoked: %d", res.StatusCode)
	}
	res = post("/login", creds, srv.URL)
	jar.c = res.Cookies()[0]
	for _, path := range []string{"/", "/overview", "/scans/1"} {
		res, err := client.Get(srv.URL + path)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("GET %s: %v %d", path, err, res.StatusCode)
		}
		res.Body.Close()
	}
	if res := post("/artwork/refetch", url.Values{"kind": {"album"}, "id": {"x"}}, ""); res.StatusCode != http.StatusForbidden {
		t.Fatalf("POST without Origin: %d", res.StatusCode)
	}
}

type cookieJar struct{ c *http.Cookie }

func (j *cookieJar) SetCookies(*url.URL, []*http.Cookie) {}
func (j *cookieJar) Cookies(u *url.URL) []*http.Cookie {
	if j.c == nil || !strings.HasPrefix(u.Path, "/") {
		return nil
	}
	return []*http.Cookie{j.c}
}

// REQ-OPS-02: a provider image gone from artwork/ is decided again at start.
func TestArtworkReconcile(t *testing.T) {
	e := newAPI(t)
	dir := t.TempDir()
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Artist: mainOf(provider(t, dir, "artists", "found", squarePNG(t, 500, color.RGBA{1, 2, 200, 255})))}, nil)
	art.Pause = 0
	e.resetArt()
	drain(t, art)
	var id, ext string
	e.st.R.QueryRow("SELECT c.id, c.ext FROM artists ar JOIN covers c ON c.id = ar.art_cover_id WHERE ar.name = 'Beta'").Scan(&id, &ext)
	if id == "" {
		t.Fatal("Beta has no provider image")
	}
	os.Remove(filepath.Join(e.sc.DataDir, "artwork", "albums", id+"."+ext))
	if err := art.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	var state *string
	e.st.R.QueryRow("SELECT art_state FROM artists WHERE name = 'Beta'").Scan(&state)
	if state != nil {
		t.Fatalf("state %q after the file went missing", *state)
	}
	drain(t, art)
	e.st.R.QueryRow("SELECT art_state FROM artists WHERE name = 'Beta'").Scan(&state)
	if state == nil || *state != "found" {
		t.Fatal("not fetched again")
	}
}

// Admin page: re-fetch and upload through the forms.
func TestAdminArtworkForms(t *testing.T) {
	e := newAPI(t)
	dir := t.TempDir()
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Artist: mainOf(provider(t, dir, "none", "none", nil))}, nil)
	art.Pause = 0
	e.srv.Artwork = art
	e.resetArt()
	drain(t, art)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	var beta string
	e.st.R.QueryRow("SELECT id FROM artists WHERE name = 'Beta'").Scan(&beta)
	if res := c.post("/artwork/refetch", url.Values{"kind": {"artist"}, "id": {beta}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("refetch %d", res.StatusCode)
	}
	drain(t, art)
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mw.WriteField("kind", "artist")
	mw.WriteField("id", beta)
	fw, _ := mw.CreateFormFile("image", "x.png")
	fw.Write(squarePNG(t, 80, color.RGBA{5, 5, 5, 255}))
	mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/artwork/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", srv.URL)
	res, err := c.Do(req)
	if err != nil || res.StatusCode != http.StatusSeeOther || !strings.Contains(res.Header.Get("Location"), "replaced") {
		t.Fatalf("upload %v %d %s", err, res.StatusCode, res.Header.Get("Location"))
	}
	var a struct{ Artist catalog.Artist }
	e.do("GET", "/api/v1/artists/"+beta, "", 200, &a)
	if a.Artist.Cover == nil || a.Artist.Cover.Original.Width != 80 {
		t.Fatalf("artist cover %+v", a.Artist.Cover)
	}
	if calls(dir, "none") < 2 {
		t.Fatal("re-fetch did not ask again")
	}
	// A large replacement image (over the API's 2 MB body limit) goes through.
	big := image.NewRGBA(image.Rect(0, 0, 1100, 1100))
	crand.Read(big.Pix) // noise does not compress
	for i := 3; i < len(big.Pix); i += 4 {
		big.Pix[i] = 255
	}
	var bigPNG bytes.Buffer
	png.Encode(&bigPNG, big)
	if bigPNG.Len() < 3<<20 {
		t.Fatalf("test image only %d bytes", bigPNG.Len())
	}
	body.Reset()
	mw = multipart.NewWriter(&body)
	mw.WriteField("kind", "artist")
	mw.WriteField("id", beta)
	fw, _ = mw.CreateFormFile("image", "big.png")
	fw.Write(bigPNG.Bytes())
	mw.Close()
	req, _ = http.NewRequest("POST", srv.URL+"/artwork/upload", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", srv.URL)
	if res, err := c.Do(req); err != nil || !strings.Contains(res.Header.Get("Location"), "replaced") {
		t.Fatalf("big upload: %v %s", err, res.Header.Get("Location"))
	}
	for _, p := range []string{"/artists/" + beta, "/covers/" + a.Artist.Cover.ID + "?size=original"} {
		res, err := c.Get(srv.URL + p)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("GET %s: %v %d", p, err, res.StatusCode)
		}
		res.Body.Close()
	}
}

// scanFull runs one full scan through the manager, synchronously.
func (e *apiEnv) scanFull() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { e.mgr.Run(ctx); close(done) }()
	e.mgr.Request(ctx, library.Request{Full: true}, library.TriggerManual)
	for e.mgr.Scanning() {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	e.now = e.now.Add(time.Second)
}

type admin struct {
	*http.Client
	t   *testing.T
	url string
}

// post sends a form like the browser on this server; the body is closed (form keeps it).
func (a *admin) post(path string, f url.Values) *http.Response {
	res := a.form(path, f)
	res.Body.Close()
	return res
}

func (a *admin) form(path string, f url.Values) *http.Response {
	req, _ := http.NewRequest("POST", a.url+path, strings.NewReader(f.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", a.url)
	res, err := a.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	return res
}

// adminClient signs in to the admin page and keeps the cookie.
func adminClient(t *testing.T, srv *httptest.Server) *admin {
	jar := &cookieJar{}
	a := &admin{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, t, srv.URL}
	res := a.post("/login", url.Values{"username": {"alice"}, "password": {"secret-password"}})
	if res.StatusCode != http.StatusSeeOther || len(res.Cookies()) == 0 {
		t.Fatalf("admin login %d", res.StatusCode)
	}
	jar.c = res.Cookies()[0]
	return a
}

// Track credits do not create artists except on compilations; the artist views show album artists
// unless role=all; a song shows its album's artist, not the tagged credit.
func TestNoFictionalArtists(t *testing.T) {
	e := newAPI(t)
	credit := func(title, track string) map[string]string {
		return map[string]string{"ARTIST": "Alpha & Guest Star", "ALBUMARTIST": "Alpha", "ALBUM": "First", "TITLE": title,
			"TRACKNUMBER": track, "DATE": "2001"}
	}
	if err := synthlib.Build(context.Background(), e.root, []synthlib.Album{{Dir: "Alpha/First", Tracks: []synthlib.Track{
		{File: "01 One.flac", Tags: credit("One", "1"), Frequency: 220},
		{File: "02 Two.flac", Tags: credit("Two", "2"), Frequency: 230}}}}); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	var n int
	e.st.R.QueryRow("SELECT count(*) FROM artists WHERE name = 'Alpha & Guest Star' AND removed_at IS NULL").Scan(&n)
	if n != 0 {
		t.Fatal("a track credit became an artist")
	}
	ids := e.songIDs("First")
	var so catalog.Song
	e.song(ids[0], &so)
	if so.ArtistName != "Alpha" || len(so.Artists) != 1 || so.Artists[0].Name != "Alpha" {
		t.Fatalf("song credit %q, artists %+v", so.ArtistName, so.Artists)
	}
	names := func(path string) string {
		var page struct{ Items []catalog.Artist }
		e.do("GET", path, "", 200, &page)
		var out []string
		for _, a := range page.Items {
			out = append(out, a.Name)
		}
		return strings.Join(out, ",")
	}
	// Compilations/Mix keeps Gamma and Delta as artists, but they have no albums of their own.
	if got := names("/api/v1/artists?limit=100"); strings.Contains(got, "Gamma") || !strings.Contains(got, "Alpha") {
		t.Fatalf("default artist list: %s", got)
	}
	if got := names("/api/v1/artists?limit=100&role=all"); !strings.Contains(got, "Gamma") {
		t.Fatalf("role=all: %s", got)
	}
	var res struct{ Artists, Songs struct{ Total int } }
	e.do("GET", "/api/v1/search?q=gamma", "", 200, &res)
	if res.Artists.Total != 0 || res.Songs.Total == 0 {
		t.Fatalf("search gamma: %+v", res)
	}
	e.do("GET", "/api/v1/artists?role=x", "", 400, nil)
}

// The tracker provider needs the sidecar ids: artist requests carry artistId and albumIds, album requests albumId and
// artistIds.
func TestProviderRequestIDs(t *testing.T) {
	e := newAPI(t)
	os.WriteFile(filepath.Join(e.root, "Alpha/First/segno.json"), []byte(`{"version": 1, "album": {"id": 77, "name": "First",
		"credits": {"artists": [{"id": 5, "name": "Alpha"}]}}}`), 0o644)
	e.scanAll()
	dir := t.TempDir()
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album:  mainOf(provider(t, dir, "albums", "none", nil)),
		Artist: mainOf(provider(t, dir, "artists", "none", nil))}, nil)
	art.Pause = 0
	e.resetArt()
	drain(t, art)
	a, _ := os.ReadFile(filepath.Join(dir, "artists.log"))
	b, _ := os.ReadFile(filepath.Join(dir, "albums.log"))
	if !strings.Contains(string(a), `"albumIds":["77"]`) || !strings.Contains(string(a), `"artistId":"5"`) {
		t.Errorf("artist request without the sidecar ids:\n%s", a)
	}
	if !strings.Contains(string(b), `"albumId":"77"`) || !strings.Contains(string(b), `"artistIds":["5"]`) {
		t.Errorf("album request without the sidecar ids:\n%s", b)
	}
}

// resetArt makes every album and artist pending again, for a test that brings its own providers.
func (e *apiEnv) resetArt() {
	e.st.W.Exec("UPDATE albums SET art_state = NULL")
	e.st.W.Exec("UPDATE artists SET art_state = NULL")
}

// Artwork is external: albums are asked once when new (a changed album keeps its artwork), album
// artists once (not Various Artists); "none" and errors are final until a re-fetch; uploads win; nothing is written
// into the library; results reach the feed; without a provider an item is "skipped" and asked once one is configured.
func TestArtworkExternal(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	dir := t.TempDir()
	e.art = nil // this test brings its own providers; scans must not decide anything
	e.resetArt()
	none := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{}, nil)
	none.Pause = 0
	drain(t, none)
	var skipped int
	e.st.R.QueryRow("SELECT count(*) FROM albums WHERE art_state = 'skipped'").Scan(&skipped)
	if skipped == 0 {
		t.Fatal("without a provider nothing is skipped")
	}

	big := squarePNG(t, 1200, color.RGBA{200, 10, 10, 255})
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album:  mainOf(provider(t, dir, "albums", "found", big)),
		Artist: mainOf(provider(t, dir, "artists", "none", nil)),
	}, nil)
	art.Pause = 0
	if err := art.ProvidersChanged(ctx); err != nil {
		t.Fatal(err)
	}
	cursor, _ := e.sync("", "500")
	before := treeState(t, e.root)
	drain(t, art)
	if treeState(t, e.root) != before {
		t.Fatal("artwork requests changed the library (REQ-FS-01)")
	}
	var albums, artists int
	e.st.R.QueryRow("SELECT count(*) FROM albums WHERE removed_at IS NULL").Scan(&albums)
	e.st.R.QueryRow("SELECT count(*) FROM artists WHERE removed_at IS NULL AND album_count > 0 AND key != 'various artists'").Scan(&artists)
	if calls(dir, "albums") != albums || calls(dir, "artists") != artists {
		t.Fatalf("asked %d albums (of %d), %d artists (of %d)", calls(dir, "albums"), albums, calls(dir, "artists"), artists)
	}
	if log, _ := os.ReadFile(filepath.Join(dir, "artists.log")); strings.Contains(string(log), "Various Artists") ||
		strings.Contains(string(log), `"albumPaths"`) {
		t.Fatalf("artist requests:\n%s", log)
	}
	var page struct{ Items []catalog.Album }
	e.do("GET", "/api/v1/albums?limit=100", "", 200, &page)
	for _, a := range page.Items {
		if a.Cover == nil || a.Cover.Original.Width != 1200 {
			t.Fatalf("album %s: cover %+v", a.Name, a.Cover)
		}
	}
	if _, seen := e.sync(cursor, "500"); !strings.Contains(strings.Join(seen, "\n"), "upsert album ") ||
		!strings.Contains(strings.Join(seen, "\n"), "upsert song ") {
		t.Error("covers are not in the feed (albums and their songs)")
	}

	// Rescans, a daily run, a restart with the same providers: nobody is asked again.
	n := calls(dir, "albums") + calls(dir, "artists")
	e.scanFull()
	art.ProvidersChanged(ctx)
	drain(t, art)
	if calls(dir, "albums")+calls(dir, "artists") != n {
		t.Fatal("asked again without a change")
	}
	// A changed album (a new image file, a new track tag) keeps its artwork: nobody is asked.
	os.WriteFile(filepath.Join(e.root, "Beta/Double/folder.jpg"), squarePNG(t, 10, color.RGBA{1, 1, 1, 255}), 0o644)
	e.scanAll()
	drain(t, art)
	if calls(dir, "albums") != albums || calls(dir, "artists") != artists {
		t.Fatalf("after a changed album: %d album and %d artist requests", calls(dir, "albums"), calls(dir, "artists"))
	}
	// A re-fetch asks again; an upload wins over the provider's image.
	var double string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Beta/Double'").Scan(&double)
	art.Refetch(ctx, "album", double)
	drain(t, art)
	if calls(dir, "albums") != albums+1 {
		t.Fatal("re-fetch did not ask")
	}
	art.SetUpload(ctx, "album", double, squarePNG(t, 64, color.RGBA{9, 9, 9, 255}))
	var one struct{ Album catalog.Album }
	e.do("GET", "/api/v1/albums/"+double, "", 200, &one)
	if one.Album.Cover.Original.Width != 64 {
		t.Fatalf("upload not served: %+v", one.Album.Cover)
	}

	// An error keeps the album's image and is final; a re-fetch asks again.
	var first string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Alpha/First'").Scan(&first)
	broken := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album: mainOf(provider(t, dir, "broken", "fail", nil))}, nil)
	broken.Pause = 0
	broken.Refetch(ctx, "album", first)
	drain(t, broken)
	drain(t, broken)
	var state string
	var width int
	e.st.R.QueryRow("SELECT a.art_state, c.width FROM albums a JOIN covers c ON c.id = a.art_cover_id WHERE a.id = ?", first).Scan(&state, &width)
	if state != "error" || width != 1200 || calls(dir, "broken") != 1 {
		t.Fatalf("after an error: %s, %d px, %d calls", state, width, calls(dir, "broken"))
	}
	broken.Refetch(ctx, "album", first)
	drain(t, broken)
	if calls(dir, "broken") != 2 {
		t.Fatal("re-fetch did not ask")
	}
	// Without a provider, a re-fetch is "skipped" and keeps the image; "none" clears it.
	none.Refetch(ctx, "album", first)
	drain(t, none)
	e.st.R.QueryRow("SELECT a.art_state, coalesce(c.width, 0) FROM albums a LEFT JOIN covers c ON c.id = a.art_cover_id WHERE a.id = ?", first).Scan(&state, &width)
	if state != "skipped" || width != 1200 {
		t.Fatalf("skipped: %s, %d px", state, width)
	}
	nothing := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album: mainOf(provider(t, dir, "nothing", "none", nil))}, nil)
	nothing.Pause = 0
	nothing.Refetch(ctx, "album", first)
	drain(t, nothing)
	e.st.R.QueryRow("SELECT a.art_state, coalesce(c.width, 0) FROM albums a LEFT JOIN covers c ON c.id = a.art_cover_id WHERE a.id = ?", first).Scan(&state, &width)
	if state != "none" || width != 0 {
		t.Fatalf("none: %s, %d px", state, width)
	}
}

// An album whose folder is gone is not asked (no final error); a missing artwork/ directory fails the start instead of
// dropping every image. New albums are asked at once: the inbox imports only settled folders.
func TestArtworkSafety(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	dir := t.TempDir()
	e.art = nil
	e.resetArt()
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album: mainOf(provider(t, dir, "albums", "found", squarePNG(t, 300, color.RGBA{3, 3, 3, 255})))}, nil)
	art.Pause = 0
	var albums int
	e.st.R.QueryRow("SELECT count(*) FROM albums WHERE removed_at IS NULL").Scan(&albums)
	moved := filepath.Join(t.TempDir(), "moved")
	if err := os.Rename(filepath.Join(e.root, "Beta"), moved); err != nil {
		t.Fatal(err)
	}
	drain(t, art)
	var pending int
	e.st.R.QueryRow("SELECT count(*) FROM albums WHERE removed_at IS NULL AND art_state IS NULL").Scan(&pending)
	if pending == 0 || calls(dir, "albums") >= albums {
		t.Fatalf("albums without a folder were asked: %d pending, %d calls", pending, calls(dir, "albums"))
	}
	os.Rename(moved, filepath.Join(e.root, "Beta"))
	drain(t, art)
	os.RemoveAll(filepath.Join(e.sc.DataDir, "artwork"))
	if err := art.Reconcile(ctx); err == nil || !strings.Contains(err.Error(), "artwork directory missing") {
		t.Fatalf("reconcile without artwork/: %v", err)
	}
}

// Every main provider is asked and the best image wins (its provider recorded); a placeholder counts as nothing;
// fallbacks only run when no main delivered a usable image.
func TestArtworkSeveralProviders(t *testing.T) {
	magick, err := exec.LookPath("magick")
	if err != nil {
		t.Skip("no ImageMagick")
	}
	e := newAPI(t)
	ctx := context.Background()
	dir := t.TempDir()
	e.art = nil
	e.resetArt()
	grey := func(side int) []byte { return squarePNG(t, side, color.RGBA{220, 220, 220, 255}) } // a flat light grey = placeholder
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album: []media.Provider{
			{Name: "small", Source: provider(t, dir, "small", "found", squarePNG(t, 300, color.RGBA{200, 30, 30, 255}))},
			{Name: "big", Source: provider(t, dir, "big", "found", squarePNG(t, 900, color.RGBA{30, 30, 200, 255}))},
			{Name: "fb", Source: provider(t, dir, "fb", "found", squarePNG(t, 1200, color.RGBA{30, 200, 30, 255})), Fallback: true},
		},
		Artist: []media.Provider{
			{Name: "deezer", Source: provider(t, dir, "deezer", "found", grey(500))},
			{Name: "mine", Source: provider(t, dir, "mine", "found", squarePNG(t, 400, color.RGBA{120, 60, 10, 255})), Fallback: true},
		},
	}, nil)
	art.Pause, art.Magick = 0, magick
	drain(t, art)
	var src string
	var width int
	e.st.R.QueryRow("SELECT a.art_source, c.width FROM albums a JOIN covers c ON c.id = a.art_cover_id WHERE a.dir = 'Alpha/First'").Scan(&src, &width)
	if src != "big" || width != 900 {
		t.Fatalf("album: %s %d px, want big 900", src, width)
	}
	if calls(dir, "fb") != 0 {
		t.Fatal("the fallback was asked although a main delivered")
	}
	e.st.R.QueryRow("SELECT ar.art_source, c.width FROM artists ar JOIN covers c ON c.id = ar.art_cover_id WHERE ar.name = 'Beta'").Scan(&src, &width)
	if src != "mine" || width != 400 {
		t.Fatalf("artist: %s %d px, want the fallback's 400 px (deezer's was a placeholder)", src, width)
	}
	_ = ctx
}

// "Find artwork": every provider is asked in the background, the page shows the candidates, the pick becomes the
// upload and the search is removed.
func TestFindArtwork(t *testing.T) {
	e := newAPI(t)
	dir := t.TempDir()
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album: []media.Provider{
			{Name: "one", Source: provider(t, dir, "one", "found", squarePNG(t, 300, color.RGBA{200, 30, 30, 255}))},
			{Name: "two", Source: provider(t, dir, "two", "found", squarePNG(t, 500, color.RGBA{30, 30, 200, 255})), Fallback: true},
			{Name: "three", Source: provider(t, dir, "three", "none", nil)},
		}}, nil)
	art.Pause = 0
	e.srv.Artwork = art
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	var albumID string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Alpha/First'").Scan(&albumID)
	if res := c.post("/artwork/find", url.Values{"kind": {"album"}, "id": {albumID}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("find %d", res.StatusCode)
	}
	var s *media.Search
	for i := 0; i < 100; i++ {
		if s, _ = art.LoadSearch("album", albumID); s != nil && s.Done {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if s == nil || !s.Done || len(s.Candidates) != 3 {
		t.Fatalf("search %+v", s)
	}
	code, body := c.get("/artwork/choose?kind=album&id=" + albumID)
	if code != 200 || !strings.Contains(body, "Use this") || !strings.Contains(body, "found nothing") || !strings.Contains(body, "</html>") {
		t.Fatalf("choose page %d", code)
	}
	if code, _ := c.get("/artwork/candidate?kind=album&id=" + albumID + "&file=../../segno.db"); code != http.StatusNotFound {
		t.Fatalf("candidate path traversal: %d", code)
	}
	var file string
	for _, fc := range s.Candidates {
		if fc.Provider == "two" {
			file = fc.File
		}
	}
	if code, _ := c.get("/artwork/candidate?kind=album&id=" + albumID + "&file=" + file); code != 200 {
		t.Fatalf("candidate image %d", code)
	}
	c.post("/artwork/pick", url.Values{"kind": {"album"}, "id": {albumID}, "file": {file}})
	var w int
	e.st.R.QueryRow("SELECT c.width FROM albums a JOIN covers c ON c.id = a.upload_cover_id WHERE a.id = ?", albumID).Scan(&w)
	if w != 500 {
		t.Fatalf("picked image not stored as the upload: %d px", w)
	}
	if s, _ := art.LoadSearch("album", albumID); s != nil {
		t.Fatal("search not removed after the pick")
	}
}

// State rules: a main that fails and a fallback that finds nothing is an error (asked again by "re-fetch all
// missing"); a main that fails and a fallback that finds is found.
func TestArtworkProviderErrors(t *testing.T) {
	e := newAPI(t)
	dir := t.TempDir()
	e.art = nil
	e.resetArt()
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album: []media.Provider{
			{Name: "broken", Source: provider(t, dir, "broken", "fail", nil)},
			{Name: "empty", Source: provider(t, dir, "empty", "none", nil), Fallback: true},
		},
		Artist: []media.Provider{
			{Name: "broken", Source: provider(t, dir, "broken2", "fail", nil)},
			{Name: "fb", Source: provider(t, dir, "fb", "found", squarePNG(t, 300, color.RGBA{90, 40, 10, 255})), Fallback: true},
		},
	}, nil)
	art.Pause = 0
	drain(t, art)
	var st, src string
	e.st.R.QueryRow("SELECT art_state FROM albums WHERE dir = 'Alpha/First'").Scan(&st)
	if st != "error" {
		t.Fatalf("album state %q, want error", st)
	}
	e.st.R.QueryRow("SELECT art_state, art_source FROM artists WHERE name = 'Beta'").Scan(&st, &src)
	if st != "found" || src != "fb" {
		t.Fatalf("artist %q from %q, want found from fb", st, src)
	} // The admin page names the failing provider with its message (a missing tool must be visible).
	errs := art.ProviderErrors()
	if len(errs) != 2 || errs[0] != "album artwork provider broken failed: boom" ||
		!strings.HasPrefix(errs[1], "artist artwork provider broken failed:") {
		t.Fatalf("provider errors %q", errs)
	}
	if e := art.ProviderError("album", "broken"); e != "boom" || art.ProviderError("album", "empty") != "" {
		t.Fatalf("album broken: %q", e)
	}
	// A later answer from "Find artwork" clears the error too, without a restart.
	provider(t, dir, "broken", "found", squarePNG(t, 300, color.RGBA{10, 90, 40, 255}))
	var albumID string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Alpha/First'").Scan(&albumID)
	if err := art.Find(context.Background(), "album", albumID); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 100; i++ {
		if s, _ := art.LoadSearch("album", albumID); s != nil && s.Done {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if e := art.ProviderError("album", "broken"); e != "" {
		t.Fatalf("error still shown after the provider answered in a search: %q", e)
	}
}
