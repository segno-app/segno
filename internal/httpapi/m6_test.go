package httpapi

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"image/color"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"segno/internal/config"

	"segno/internal/catalog"
	"segno/internal/devkind"
	"segno/internal/media"
	"segno/internal/playback"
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
	// Queues and playlists show and can be deleted.
	ctx := context.Background()
	var uid string
	e.st.R.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid)
	songs := e.songIDs("Double")
	plName, qName := "Road trip", "Kitchen"
	pl, err := e.srv.Cat.CreatePlaylist(ctx, uid, devkind.WebDeviceOf(uid), catalog.PlaylistInput{Name: &plName, SongIDs: &songs})
	if err != nil {
		t.Fatal(err)
	}
	// Only Segno makes queues (Segno Connect): a load from the web, which cannot play (409 no_player), still makes it.
	if _, _, err := e.srv.Play.Command(ctx, uid, devkind.WebDeviceOf(uid), playback.CommandInput{Action: "load", SongIDs: &songs, Name: &qName}); err != nil {
		var ec *playback.ErrCode
		if !errors.As(err, &ec) || ec.Code != "no_player" {
			t.Fatal(err)
		}
	}
	live, err := e.srv.Play.Live(ctx, uid, devkind.WebDeviceOf(uid))
	if err != nil || live.Queue == nil {
		t.Fatal(err)
	}
	q := live.Queue
	for path, want := range map[string]string{"/playlists?show=" + pl.ID: "Road trip", "/queues?show=" + q.ID: "Double"} {
		if code, body := c.get(path); code != 200 || !strings.Contains(body, want) || !strings.Contains(body, "</html>") {
			t.Errorf("%s: %d, want %q\n%s", path, code, want, body[max(0, len(body)-1500):])
		}
	}
	// Once another queue is live, its items are the same list with a neutral cursor, not clickable.
	if _, _, err := e.srv.Play.Command(ctx, uid, devkind.WebDeviceOf(uid), playback.CommandInput{Action: "new"}); err != nil {
		t.Fatal(err)
	}
	// Playlists page: one folding card per playlist, icon buttons, no mosaics.
	if _, body := c.get("/playlists?show=" + pl.ID); !strings.Contains(body, `<details class="box qcard" data-show="`+pl.ID+`" open>`) ||
		!strings.Contains(body, `class="pltile"`) || !strings.Contains(body, `title="Play (make live)"`) || !strings.Contains(body, `title="Set picture"`) ||
		strings.Contains(body, "mosaic") || strings.Contains(body, ">Tracks<") {
		t.Errorf("playlists page:\n%s", body)
	}
	// Other queues: folding cards with an album strip; ?open=<id> opens one.
	// The queue display (ADR-14): one strip cover per album run (no ring with one run), the caption, the current row only.
	if _, body := c.get("/queues?open=" + q.ID); !strings.Contains(body, `<div class="trow static solo cur"`) ||
		strings.Contains(body, `<button class="trow`) || !strings.Contains(body, `title="Make live"`) ||
		!strings.Contains(body, `<details class="box qcard" data-open="`+q.ID+`" open>`) || !strings.Contains(body, `class="qs-al resume"`) ||
		!strings.Contains(body, `class="qs-cap">2 songs · Web page · just now`) || strings.Contains(body, "played") {
		t.Errorf("other queue's items:\n%s", body)
	}
	// Set and remove a picture (REQ-PL-01 exception): version bump and feed upsert each time.
	var form bytes.Buffer
	mw := multipart.NewWriter(&form)
	mw.WriteField("id", pl.ID)
	fw, _ := mw.CreateFormFile("image", "p.png")
	fw.Write(squarePNG(t, 60, color.RGBA{200, 10, 10, 255}))
	mw.Close()
	req, _ := http.NewRequest("POST", srv.URL+"/playlists/cover", &form)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", srv.URL)
	if res, err := c.Do(req); err != nil || !strings.Contains(res.Header.Get("Location"), "Picture+set") {
		t.Fatalf("set picture: %v %v", err, res.Header.Get("Location"))
	}
	got, _, _ := e.srv.Cat.Playlist(ctx, uid, pl.ID, false)
	if got.Cover == nil || got.Version != pl.Version+1 {
		t.Fatalf("after set: cover %v version %d", got.Cover, got.Version)
	}
	if _, page := c.get("/playlists"); !strings.Contains(page, "Remove picture") {
		t.Error("no Remove picture button")
	}
	if res := c.post("/playlists/cover", url.Values{"id": {pl.ID}, "remove": {"1"}}); !strings.Contains(res.Header.Get("Location"), "removed") {
		t.Fatalf("remove picture: %s", res.Header.Get("Location"))
	}
	got, _, _ = e.srv.Cat.Playlist(ctx, uid, pl.ID, false)
	if got.Cover != nil || got.Version != pl.Version+2 {
		t.Fatalf("after remove: cover %v version %d", got.Cover, got.Version)
	}
	pl = got
	c.post("/playlists/delete", url.Values{"id": {pl.ID}, "version": {strconv.FormatInt(pl.Version, 10)}})
	c.post("/queues/delete", url.Values{"id": {q.ID}, "version": {strconv.FormatInt(q.Version, 10)}})
	if _, body := c.get("/playlists"); strings.Contains(body, "Road trip") {
		t.Error("playlist not deleted")
	}
	if _, body := c.get("/queues"); strings.Contains(body, "Kitchen") {
		t.Error("queue not deleted")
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
		if !strings.Contains(body, `<link rel="icon" href="/static/segno.svg"`) {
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
