package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"segno/internal/catalog"
	"segno/internal/config"
	"segno/internal/media"
	"segno/internal/synthlib"
)

func (a *admin) get(path string) (int, string) {
	res, err := a.Get(a.url + path)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// The library pages render, and an album downloads as a zip whose files carry Segno's tags while the
// library files stay unchanged (REQ-FS-01).
func TestLibraryPagesAndDownload(t *testing.T) {
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe")
	}
	e := newAPI(t)
	e.srv.Tools = media.CheckTools(context.Background(), nil)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	before := treeState(t, e.root)
	var albumID, artistID string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Beta/Double'").Scan(&albumID)
	e.st.R.QueryRow("SELECT id FROM artists WHERE name = 'Beta'").Scan(&artistID)
	for path, want := range map[string]string{
		"/":                    "Library",
		"/?sort=az":            "Double",
		"/?sort=year":          "Double",
		"/?q=double":           "Double",
		"/artists":             "Beta",
		"/artists?letter=B":    "Beta",
		"/artists/" + artistID: "Double",
		"/albums/" + albumID:   "Download zip",
		"/inbox":               "Nothing waiting",
		"/trash":               "The trash is empty",
		"/devices":             "After every queue",
		"/static/segno.css":    "--accent",
	} {
		code, body := c.get(path)
		if code != 200 || !strings.Contains(body, want) {
			t.Errorf("%s: %d, want %q in the page", path, code, want)
		}
		if !strings.HasSuffix(path, ".css") && !strings.Contains(body, "</html>") {
			t.Errorf("%s: page cut short (template error)", path)
		}
	}
	// Retired admin pages are gone (404).
	for _, path := range []string{"/queues", "/playlists"} {
		if code, _ := c.get(path); code != http.StatusNotFound {
			t.Errorf("retired %s: %d, want 404", path, code)
		}
	}

	// The inbox, the trash and the delete flow.
	inbox := e.srv.Inbox.Dir
	os.MkdirAll(filepath.Join(inbox, "Some Album"), 0o755)
	os.WriteFile(filepath.Join(inbox, "Some Album", "01.flac"), []byte("x"), 0o644)
	for path, want := range map[string]string{"/inbox": "Some Album", "/trash": "The trash is empty", "/overview": "settling"} {
		if code, body := c.get(path); code != 200 || !strings.Contains(body, want) || !strings.Contains(body, "</html>") {
			t.Errorf("managed %s: %d, want %q", path, code, want)
		}
	}
	// A halted library shows the problems at the top of every page.
	e.st.W.Exec("INSERT INTO libraries(id) VALUES('main') ON CONFLICT DO NOTHING")
	e.st.W.Exec(`UPDATE libraries SET halted = '[{"path":"al_gone","reason":"album folder is gone, but Segno did not move it"}]' WHERE id = 'main'`)
	for _, path := range []string{"/", "/overview"} {
		if code, body := c.get(path); code != 200 || !strings.Contains(body, "The library is halted") || !strings.Contains(body, "al_gone") ||
			!strings.Contains(body, "</html>") {
			t.Errorf("halted %s: %d", path, code)
		}
	}
	e.st.W.Exec("UPDATE libraries SET halted = NULL")
	os.RemoveAll(filepath.Join(inbox, "Some Album"))
	if code, _ := c.get("/albums/al_nope"); code != http.StatusNotFound {
		t.Errorf("unknown album %d", code)
	}
	// A PNG cover goes into the zip as it is stored, as folder.png.
	coverPNG := squarePNG(t, 64, color.RGBA{9, 9, 9, 255})
	if err := e.art.SetUpload(context.Background(), "album", albumID, coverPNG); err != nil {
		t.Fatal(err)
	}
	res, err := c.Get(srv.URL + "/albums/" + albumID + "/download")
	if err != nil || res.StatusCode != 200 || res.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("download %v %d", err, res.StatusCode)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	dir := t.TempDir()
	folder := false
	for _, f := range zr.File {
		if strings.HasPrefix(f.Name, "folder.") {
			rc, _ := f.Open()
			b, _ := io.ReadAll(rc)
			rc.Close()
			folder = f.Name == "folder.png" && bytes.Equal(b, coverPNG)
			continue
		}
		names = append(names, f.Name)
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		p := filepath.Join(dir, filepath.Base(f.Name))
		os.WriteFile(p, b, 0o644)
		out, _ := exec.Command(ffprobe, "-v", "error", "-show_entries", "format_tags=album,album_artist,title,disc", "-of", "default=nw=1", p).Output()
		tags := strings.ToLower(string(out))
		if !strings.Contains(tags, "album=double") || !strings.Contains(tags, "album_artist=beta") {
			t.Errorf("%s tags:\n%s", f.Name, out)
		}
	}
	var hasCover int
	e.st.R.QueryRow("SELECT count(*) FROM albums WHERE id = ? AND coalesce(upload_cover_id, art_cover_id) IS NOT NULL", albumID).Scan(&hasCover)
	t.Logf("album cover: %d, folder image: %v", hasCover, folder)
	if folder != (hasCover == 1) {
		t.Errorf("folder image in the zip: %v, album has a cover: %v", folder, hasCover == 1)
	}
	if strings.Join(names, ",") != "CD1/01 - A.flac,CD2/01 - B.flac" {
		t.Errorf("zip entries %v", names)
	}
	if treeState(t, e.root) != before {
		t.Fatal("the download changed the library")
	}
	if entries, _ := os.ReadDir(filepath.Join(e.sc.DataDir, "cache", "downloads")); len(entries) != 0 {
		t.Errorf("temporary copies left: %d", len(entries))
	}
}

// A soundtrack described by its segno.json (releaseType 3) is by Various Artists in the API and on the
// admin pages, not by the joined list of its track artists; isCompilation says so, and a Various Artists album from
// tags is a compilation too.
func TestDescribedSoundtrackIsVariousArtists(t *testing.T) {
	e := newAPI(t)
	if err := synthlib.Build(context.Background(), e.root, []synthlib.Album{{Dir: "OST/Film", Tracks: []synthlib.Track{
		{File: "01 a.flac", Tags: map[string]string{"ARTIST": "Composer", "ALBUMARTIST": "Composer & Singer", "ALBUM": "Film", "TITLE": "A", "TRACKNUMBER": "1"}, Frequency: 700},
		{File: "02 b.flac", Tags: map[string]string{"ARTIST": "Singer", "ALBUMARTIST": "Composer & Singer", "ALBUM": "Film", "TITLE": "B", "TRACKNUMBER": "2"}, Frequency: 710},
	}, Sidecar: map[string]any{"version": 1, "album": map[string]any{"name": "Film", "releaseType": 3,
		"credits": map[string]any{"artists": []any{map[string]any{"id": 1, "name": "Composer"}, map[string]any{"id": 2, "name": "Singer"}}}}}}}); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	for dir, want := range map[string]string{"OST/Film": "soundtrack", "Compilations/Mix": ""} {
		var id string
		e.st.R.QueryRow("SELECT id FROM albums WHERE dir = ?", dir).Scan(&id)
		var obj struct {
			Album catalog.Album
			Songs []catalog.Song
		}
		e.do("GET", "/api/v1/albums/"+id+"?include=songs", "", 200, &obj)
		al := obj.Album
		if al.ArtistName != "Various Artists" || !al.IsCompilation || len(al.Artists) != 1 || al.Artists[0].Name != "Various Artists" ||
			len(al.Credit) != 1 || al.Credit[0].Text != "Various Artists" || (want != "" && (len(al.ReleaseTypes) != 1 || al.ReleaseTypes[0] != want)) {
			t.Errorf("%s: %+v", dir, al)
		}
		for _, so := range obj.Songs {
			if so.AlbumArtistName != "Various Artists" || so.ArtistName == "Various Artists" || strings.Contains(so.ArtistName, "&") {
				t.Errorf("%s song %q: artist %q, album artist %q", dir, so.Title, so.ArtistName, so.AlbumArtistName)
			}
		}
	}
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	var id string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'OST/Film'").Scan(&id)
	for _, path := range []string{"/albums/" + id, "/?q=film"} {
		if code, body := c.get(path); code != 200 || !strings.Contains(body, "Various Artists") || strings.Contains(body, "Composer &amp; Singer") {
			t.Errorf("%s: %d, Various Artists shown %v", path, code, strings.Contains(body, "Various Artists"))
		}
	}
}

// The web UI has a favicon (the sidebar logo), served without a login, linked from every page.
func TestFavicon(t *testing.T) {
	e := newAPI(t)
	e.token = "" // no login of any kind
	for path, want := range map[string]string{"/static/segno.svg": "image/svg+xml", "/favicon.ico": "image/x-icon",
		"/static/apple-touch-icon.png": "image/png"} {
		res := e.req("GET", path, "")
		if res.Code != 200 || res.Header().Get("Content-Type") != want || res.Body.Len() == 0 {
			t.Errorf("%s: %d %q", path, res.Code, res.Header().Get("Content-Type"))
		}
	}
	login := e.req("GET", "/login", "")
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	_, overview := adminClient(t, srv).get("/overview")
	for name, body := range map[string]string{"login": login.Body.String(), "overview": overview} {
		if !strings.Contains(body, `<link rel="icon" href="/static/segno.svg`) {
			t.Errorf("%s page has no icon link", name)
		}
	}
}

// The overview page shows a configured built-in provider (builtin = "tracker").
func TestOverviewBuiltinProvider(t *testing.T) {
	e := newAPI(t)
	e.srv.Config.Tracker.URL = "https://tracker.example"
	e.srv.Config.Artwork.Album.Providers = []config.ArtworkProvider{{Builtin: "tracker", Role: "main"}}
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	t.Setenv("SEGNO_TRACKER_API_KEY", "")
	if _, body := adminClient(t, srv).get("/overview"); !strings.Contains(body, "SEGNO_TRACKER_API_KEY missing") {
		t.Errorf("no key: overview does not say so")
	}
	t.Setenv("SEGNO_TRACKER_API_KEY", "k")
	if _, body := adminClient(t, srv).get("/overview"); !strings.Contains(body, ">Built in</span>") ||
		!strings.Contains(body, "<small class=\"muted\">https://tracker.example") { // status and details on two lines
		t.Errorf("with key: overview does not show the tracker")
	}
}

func TestWebEndOfQueueSetting(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	web := adminClient(t, srv)
	var uid string
	e.st.R.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid)
	mode := func() string {
		m, st := e.play.EndOfQueue(t.Context(), uid)
		return m + ":" + st
	}
	if m := mode(); m != "stop:" {
		t.Fatalf("default %s", m)
	}
	l := web.post("/settings/end-of-queue", url.Values{"end": {"nonsense"}}).Header.Get("Location")
	if !strings.HasPrefix(l, "/devices?") || !strings.Contains(l, "bad=1") || !strings.Contains(l, "Not+saved") || mode() != "stop:" {
		t.Fatalf("unknown station: %s, mode %s", l, mode())
	}
	l = web.post("/settings/end-of-queue", url.Values{"end": {"calm"}}).Header.Get("Location")
	if !strings.HasPrefix(l, "/devices?") || mode() != "station:calm" {
		t.Fatalf("station: %s %s", l, mode())
	}
	if code, body := web.get("/devices"); code != 200 || !strings.Contains(body, `<option value="calm" selected>`) {
		t.Fatalf("devices page did not show selected station: %d", code)
	}
	l = web.post("/settings/end-of-queue", url.Values{"end": {"stop"}}).Header.Get("Location")
	if !strings.HasPrefix(l, "/devices?") || mode() != "stop:" || !strings.Contains(l, "Saved") {
		t.Fatalf("stop: %s %s", l, mode())
	}

	// Unauthenticated POST redirects to login; cross-origin POST is forbidden.
	anon := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, _ := http.NewRequest("POST", srv.URL+"/settings/end-of-queue", strings.NewReader("end=calm"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	if res, err := anon.Do(req); err != nil || res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(res.Header.Get("Location"), "/login") {
		t.Fatalf("unauthenticated POST: %v %v", err, res)
	}
	req, _ = http.NewRequest("POST", srv.URL+"/settings/end-of-queue", strings.NewReader("end=calm"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "https://evil.example")
	if res, err := web.Do(req); err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST: %v %v", err, res)
	}

	// Non-admin user updates their own setting without affecting alice's.
	bob, err := e.srv.Auth.AddUser(t.Context(), "bob", "bob-password-1", false)
	if err != nil {
		t.Fatal(err)
	}
	jar := &cookieJar{}
	bobWeb := &admin{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, t, srv.URL}
	res := bobWeb.post("/login", url.Values{"username": {"bob"}, "password": {"bob-password-1"}})
	jar.c = res.Cookies()[0]
	if l := bobWeb.post("/settings/end-of-queue", url.Values{"end": {"energy"}}).Header.Get("Location"); !strings.HasPrefix(l, "/devices?") || !strings.Contains(l, "Saved") {
		t.Fatalf("bob POST: %s", l)
	}
	if bm, bst := e.play.EndOfQueue(t.Context(), bob.ID); bm != "station" || bst != "energy" {
		t.Fatalf("bob setting: %s:%s", bm, bst)
	}
	if m := mode(); m != "stop:" {
		t.Fatalf("alice setting changed by bob: %s", m)
	}
	if code, body := bobWeb.get("/devices"); code != 200 || !strings.Contains(body, `<option value="energy" selected>`) {
		t.Fatalf("bob devices page: %d", code)
	}
}
