package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/config"
	"segno/internal/library"
	"segno/internal/media"
	"segno/internal/playback"
	"segno/internal/push"
	"segno/internal/store"
	"segno/internal/synthlib"
)

// End-to-end tests over HTTP against a synthetic library (sign in, sync, browse, play originals,
// idle feed poll 304, broken sidecar visible in the scan record). They need ffmpeg.

type apiEnv struct {
	t       *testing.T
	h       http.Handler
	token   string
	root    string
	st      *store.Store
	sc      *library.Scanner
	mgr     *library.Manager
	trans   *media.Transcoder
	play    *playback.Service
	hub     *push.Hub
	derived *media.Derived
	art     *media.Artwork
	srv     *Server
	now     time.Time
}

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	if testing.Short() {
		t.Skip("needs ffmpeg")
	}
	ctx := context.Background()
	data, root := t.TempDir(), t.TempDir()
	if err := synthlib.Build(ctx, root, synthlib.Basic()); err != nil {
		t.Fatal(err)
	}
	// A cover for Alpha/First.
	cover := pngBytes()
	os.WriteFile(filepath.Join(root, "Alpha/First/cover.png"), cover, 0o644)
	st, err := store.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &apiEnv{t: t, root: root, st: st, now: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
	clock := func() time.Time { return e.now }
	auth.BcryptCost = 4 // tests only; the race detector makes cost 12 slow
	a := &auth.Auth{St: st, Now: clock}
	if err := a.EnsureAdmin(ctx, "alice", "secret-password"); err != nil {
		t.Fatal(err)
	}
	inbox := t.TempDir()
	cfg := &config.Config{ServerName: "Test", DataDir: data, Inbox: inbox, InboxSettleSeconds: 30,
		Libraries: []config.Library{{ID: "main", Name: "Music", Path: root}}}
	e.sc = &library.Scanner{St: st, Root: library.Root{ID: "main", Path: root}, DataDir: data, Now: clock}
	e.mgr = library.NewManager(e.sc, nil)
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	e.srv = s
	s.Now, s.Version, s.ServerID, s.Config = clock, "0.1.0", "6f0c2c8e-6c4b-4d0e-9b8a-2d1f3a9c7e11", cfg
	s.Auth, s.Cat, s.Scans = a, &catalog.Catalog{St: st, Now: clock, CoverSizes: media.CoverSizes}, e.mgr
	s.Inbox = library.NewInbox(st, inbox, e.sc.Root, nil, nil) // never started: nothing is imported
	tools := media.CheckTools(ctx, nil)
	if s.Covers, err = media.NewRenderer(tools.Magick.Path, tools.Magick.Version, data); err != nil {
		t.Fatal(err)
	}
	s.Covers.Version = "rend0001" // fixed, so the golden GET /server does not depend on the ImageMagick build
	settings, err := media.EncoderSettings(ctx, tools.FFmpeg.Path, data)
	if err != nil {
		t.Fatal(err)
	}
	tctx, cancelT := context.WithCancel(ctx)
	t.Cleanup(cancelT)
	if s.Trans, err = media.NewTranscoder(tctx, tools.FFmpeg.Path, filepath.Join(data, "transcodes"), settings, "", 1<<30, nil); err != nil {
		t.Fatal(err)
	}
	e.trans = s.Trans
	e.hub = push.NewHub(1, s.ServerID, nil)
	e.hub.Now = clock
	e.play = playback.NewService(st, e.hub, nil)
	e.play.Now = clock
	e.play.Cat = s.Cat
	s.Cat.ResumeFeed = playback.FeedPoints // the feed's resume items (BP-CONN-28)
	s.Play, s.Push = e.play, e.hub
	s.Trans.OnDone = s.TranscodeDone
	e.derived = media.NewDerived(st, tools.FFmpeg.Path, tools.FFprobe.Path, s.Covers, root, nil)
	e.derived.OnReady = s.DerivedReady
	// The test library's covers come from a small album provider that hands over the album folder's cover.*.
	e.art = media.NewArtwork(st, data, root, media.Providers{Album: []media.Provider{{Name: "main", Source: folderCover{}}}}, nil)
	e.art.Pause = 0
	e.art.Now = clock
	s.Artwork = e.art
	s.Derived = e.derived
	e.h = e.waitHandlers(s.Handler())
	e.scanAll()
	var login struct{ Token string }
	e.do("POST", "/api/v1/auth/login", `{"username":"alice","password":"secret-password",
		"device":{"id":"0d3c0000-0000-4000-8000-000000000001"}}`,
		200, &login, "Segno-Device", playerHeader("Pixel", "android", "segno-android"))
	e.token = login.Token
	return e
}

// playerHeader is the Segno-Device header of an app (§7.9.17): the kind a phone or a Mac without a model reports;
// android, macos and test apps are players.
func playerHeader(name, platform, app string) string {
	kind := map[string]string{"android": "phone", "macos": "desktop"}[platform]
	if kind == "" {
		kind = "other"
	}
	player := "0" // a script (platform script) is no player
	if platform == "android" || platform == "macos" || platform == "test" {
		player = "1"
	}
	return "name=" + url.PathEscape(name) + "; platform=" + platform + "; app=" + app + "; appVersion=1.1.0; kind=" + kind +
		"; player=" + player
}

// waitHandlers makes the test's end wait for every handler goroutine. A hijacked events socket is no longer tracked by
// httptest.Server.Close, and its handler keeps running after the client has hung up: it publishes the device's presence
// (a query, in grace a write) and, if the test's cleanup has already closed the store, SQLite's last connection removes
// segno.db-wal and -shm while t.TempDir's RemoveAll runs ("directory not empty"). Cleanups run last
// in, first out: this one is registered after the store's, so it runs before the store closes, and after the clients'
// own cleanups (registered later) have hung up.
func (e *apiEnv) waitHandlers(h http.Handler) http.Handler {
	var wg sync.WaitGroup
	e.t.Cleanup(func() {
		done := make(chan struct{})
		go func() { wg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			e.t.Error("a request handler is still running 10 s after the test's clients hung up")
		}
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wg.Add(1)
		defer wg.Done()
		h.ServeHTTP(w, r)
	})
}

// scanAll runs one scan through the manager, synchronously.
// expect records that the test, acting as Segno, changes the folder top on purpose: the library is Segno's own
// (REQ-FS-01), and anything gone that Segno did not record halts it.
func (e *apiEnv) expect(top string) {
	e.t.Helper()
	if err := library.ExpectChange(context.Background(), e.st, "main", top, e.now.UnixMilli()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *apiEnv) scanAll() {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() { e.mgr.Run(ctx); close(done) }()
	e.mgr.Request(ctx, library.Request{}, library.TriggerManual)
	for e.mgr.Scanning() {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	if e.art != nil {
		drain(e.t, e.art)
	}
	e.now = e.now.Add(time.Second)
}

// folderCover is a test album provider: the first cover.* in the album folder.
type folderCover struct{}

func (folderCover) Problem() string { return "" }

func (folderCover) Fetch(_ context.Context, req media.ArtRequest) ([]byte, error) {
	m, _ := filepath.Glob(filepath.Join(req.Path, "cover.*"))
	for _, f := range m {
		if data, err := os.ReadFile(f); err == nil {
			return data, nil
		}
	}
	return nil, nil
}

func (e *apiEnv) req(method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	if e.token != "" {
		r.Header.Set("Authorization", "Bearer "+e.token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	w := httptest.NewRecorder()
	e.h.ServeHTTP(w, r)
	return w
}

func (e *apiEnv) do(method, path, body string, status int, out any, hdr ...string) *httptest.ResponseRecorder {
	e.t.Helper()
	w := e.req(method, path, body, hdr...)
	if w.Code != status {
		e.t.Fatalf("%s %s: status %d, want %d: %s", method, path, w.Code, status, w.Body.String())
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			e.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
	return w
}

// song reads a live song's object (as the API serializes it) into out; false when there is none.
func (e *apiEnv) song(id string, out any) bool {
	e.t.Helper()
	so, err := e.srv.Cat.Song(context.Background(), "u_1", id)
	if errors.Is(err, catalog.ErrNotFound) {
		return false
	}
	if err != nil {
		e.t.Fatal(err)
	}
	b, _ := json.Marshal(so)
	if err := json.Unmarshal(b, out); err != nil {
		e.t.Fatal(err)
	}
	return true
}

// userID is the test user's id.
func (e *apiEnv) userID() string {
	e.t.Helper()
	var id string
	if err := e.st.R.QueryRow("SELECT id FROM users WHERE name = 'alice'").Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// hasResume reports whether the test user has a resume point of the album.
func (e *apiEnv) hasResume(album string) bool {
	e.t.Helper()
	_, err := e.play.GetResume(context.Background(), e.userID(), album)
	if err != nil && !errors.Is(err, playback.ErrNotFound) {
		e.t.Fatal(err)
	}
	return err == nil
}

type feedPage struct {
	Phase   string
	Changes []struct {
		Op, Type, ID string
		Data         json.RawMessage
	}
	Cursor  string
	HasMore bool
}

// sync pages the feed from cursor until caught up and returns the final cursor and every change seen.
func (e *apiEnv) sync(cursor string, limit string) (string, []string) {
	var seen []string
	for i := 0; i < 100; i++ {
		var p feedPage
		path := "/api/v1/library/changes?limit=" + limit
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		e.do("GET", path, "", 200, &p)
		for _, c := range p.Changes {
			seen = append(seen, c.Op+" "+c.Type+" "+c.ID)
		}
		cursor = p.Cursor
		if p.Phase == "changes" && !p.HasMore {
			return cursor, seen
		}
	}
	e.t.Fatal("feed did not converge")
	return "", nil
}

func TestAPIAuth(t *testing.T) {
	e := newAPI(t)
	tok := e.token
	e.token = ""
	w := e.do("GET", "/api/v1/me", "", 401, nil)
	if w.Header().Get("WWW-Authenticate") != "Bearer" {
		t.Error("no WWW-Authenticate")
	}
	e.do("POST", "/api/v1/auth/login", `{"username":"bob","password":"x","device":{"id":"d"}}`, 401, nil)
	e.do("POST", "/api/v1/auth/login", `{"username":"alice","password":"wrong","device":{"id":"d"}}`, 401, nil)
	e.token = tok
	var me struct {
		Name      string
		IsAdmin   bool
		Libraries []catalog.Ref
	}
	e.do("GET", "/api/v1/me", "", 200, &me)
	if me.Name != "alice" || !me.IsAdmin || len(me.Libraries) != 1 {
		t.Errorf("me = %+v", me)
	}
	e.do("POST", "/api/v1/auth/logout", "", 204, nil)
	e.do("GET", "/api/v1/me", "", 401, nil)
}

func TestAPIServerGolden(t *testing.T) {
	e := newAPI(t)
	r := httptest.NewRequest("GET", "/api/v1/server", nil)
	r.Header.Set("Authorization", "Bearer "+e.token)
	checkGolden(t, e.h, r, "server_m4")
	r = httptest.NewRequest("GET", "/api/v1/server", nil)
	checkGolden(t, e.h, r, "error_unauthorized")
}

func TestAPIFeed(t *testing.T) {
	e := newAPI(t)
	// Snapshot in small pages; the client index is exact at phase changes + hasMore false.
	cursor, seen := e.sync("", "3")
	counts := map[string]int{}
	for _, s := range seen {
		counts[strings.Fields(s)[1]]++
	}
	if counts["artist"] != 7 || counts["album"] != 5 || counts["song"] != 8 {
		t.Errorf("snapshot counts = %v", counts)
	}
	// A snapshot page's ETag must not answer 304 for the next page (§2.7).
	w0 := e.req("GET", "/api/v1/library/changes?limit=1", "")
	var page1 feedPage
	json.Unmarshal(w0.Body.Bytes(), &page1)
	if w := e.req("GET", "/api/v1/library/changes?limit=1&cursor="+page1.Cursor, "", "If-None-Match", w0.Header().Get("ETag")); w.Code != 200 {
		t.Errorf("mid-snapshot page with If-None-Match: %d", w.Code)
	}
	// An idle poll with the head ETag answers 304.
	w := e.req("GET", "/api/v1/library/changes?cursor="+cursor, "")
	etag := w.Header().Get("ETag")
	if w.Code != 200 || etag == "" {
		t.Fatalf("idle poll: %d %q", w.Code, etag)
	}
	if w := e.req("GET", "/api/v1/library/changes?cursor="+cursor, "", "If-None-Match", etag); w.Code != 304 {
		t.Errorf("idle poll with If-None-Match: %d", w.Code)
	}

	// A rating is a userdata change; generation does not move.
	var lib struct{ Generation string }
	e.do("GET", "/api/v1/library", "", 200, &lib)
	var albums catalog.Page
	e.do("GET", "/api/v1/albums?sort=name", "", 200, &albums)
	first := albums.Items[0].(map[string]any)["id"].(string)
	artist := albums.Items[0].(map[string]any)["artists"].([]any)[0].(map[string]any)["id"].(string)
	e.do("PUT", "/api/v1/albums/"+first+"/rating", `{"rating":4}`, 200, nil)
	cursor, seen = e.sync(cursor, "500")
	// The album's artist comes too, as user data: its meanRating moved (BP-RATE-01).
	if len(seen) != 2 || seen[0] != "upsert userdata album:"+first || seen[1] != "upsert userdata artist:"+artist {
		t.Errorf("after rating: %v", seen)
	}
	var lib2 struct{ Generation string }
	e.do("GET", "/api/v1/library", "", 200, &lib2)
	if lib2.Generation != lib.Generation {
		t.Errorf("rating moved generation")
	}

	// Removing an album deletes its songs and the album in the feed, and moves generation.
	e.expect("Zeta")
	os.RemoveAll(filepath.Join(e.root, "Zeta"))
	e.scanAll()
	cursor, seen = e.sync(cursor, "500")
	joined := strings.Join(seen, "\n")
	if strings.Count(joined, "delete song") != 1 || strings.Count(joined, "delete album") != 1 ||
		strings.Count(joined, "delete artist") != 1 {
		t.Errorf("after removal: %v", seen)
	}
	e.do("GET", "/api/v1/library", "", 200, &lib2)
	if lib2.Generation == lib.Generation {
		t.Errorf("removal did not move generation")
	}

	// The same files come back within 30 days: the old ids return as upserts (requirements §1.2).
	var removed []string
	for _, c := range seen {
		if strings.HasPrefix(c, "delete song ") {
			removed = append(removed, strings.TrimPrefix(c, "delete song "))
		}
	}
	synthlib.Build(context.Background(), e.root, synthlib.Basic()[4:])
	e.scanAll()
	cursor, seen = e.sync(cursor, "1") // page size 1: hasMore within the changes phase
	if !strings.Contains(strings.Join(seen, "\n"), "upsert song "+removed[0]) {
		t.Errorf("revived song %s not upserted: %v", removed[0], seen)
	}

	// A restored backup has another epoch: the old cursor answers reset.
	e.st.W.Exec("UPDATE meta SET value = 'other' WHERE key = 'feed_epoch'")
	var p feedPage
	e.do("GET", "/api/v1/library/changes?cursor="+cursor, "", 200, &p)
	if len(p.Changes) != 1 || p.Changes[0].Op != "reset" {
		t.Errorf("after restore: %+v", p)
	}
	// A cursor older than the pruned tombstones answers 410.
	e.st.W.Exec("UPDATE meta SET value = '999999' WHERE key = 'pruned_through_seq'")
	e.do("GET", "/api/v1/library/changes?cursor="+p.Cursor, "", 410, nil)
}

func TestAPIBrowse(t *testing.T) {
	e := newAPI(t)
	var page catalog.Page
	e.do("GET", "/api/v1/albums?letter=F&fields=name,songCount", "", 200, &page)
	if page.Total != 2 || len(page.Items) != 2 {
		t.Fatalf("letter F = %+v", page)
	}
	if m := page.Items[0].(map[string]any); m["name"] != "First" || m["artistName"] != nil || m["id"] == nil {
		t.Errorf("fields= = %v", m)
	}
	var obj struct {
		Album catalog.Album
		Songs []catalog.Song
	}
	id := page.Items[0].(map[string]any)["id"].(string)
	e.do("GET", "/api/v1/albums/"+id+"?include=songs", "", 200, &obj)
	if obj.Album.SongCount != 2 || len(obj.Songs) != 2 || obj.Songs[0].Title != "One" || obj.Album.Cover == nil {
		t.Fatalf("album = %+v songs %d", obj.Album, len(obj.Songs))
	}
	if obj.Songs[0].File.ContentHash == "" || obj.Songs[0].SampleCount == nil || *obj.Songs[0].SampleCount != 22050 {
		t.Errorf("song file = %+v", obj.Songs[0].File)
	}
	if b, _ := json.Marshal(obj.Songs[0]); strings.Contains(string(b), "Alpha/First") {
		t.Error("song JSON leaks the file path")
	}
	var artist struct {
		Artist catalog.Artist
		Albums []catalog.Album
	}
	e.do("GET", "/api/v1/artists/"+obj.Album.Artists[0].ID+"?include=albums", "", 200, &artist)
	if artist.Artist.Name != "Alpha" || artist.Artist.AlbumCount != 1 || len(artist.Albums) != 1 {
		t.Errorf("artist = %+v", artist)
	}

	before := treeState(t, e.root)
	defer func() {
		// REQ-FS-01: scanning, streaming and covers never change anything inside the library root.
		e.scanAll()
		if after := treeState(t, e.root); after != before {
			t.Errorf("library root changed:\n%s\n---\n%s", before, after)
		}
	}()

	// Stream the original with a Range.
	so := obj.Songs[0]
	var problem struct{ Code string }
	w := e.do("GET", "/api/v1/songs/"+so.ID+"/stream", "", 416, &problem, "Range", "bytes=99999999999-")
	if problem.Code != "range_not_satisfiable" || w.Header().Get("Content-Type") != "application/problem+json" ||
		!strings.HasPrefix(w.Header().Get("Content-Range"), "bytes */") || w.Header().Get("Segno-Total-Length") != "" ||
		w.Header().Get("Segno-Server-Time") == "" {
		t.Fatalf("416: %v %s", w.Header(), w.Body)
	}
	w = e.do("GET", "/api/v1/songs/"+so.ID+"/stream", "", 206, nil, "Range", "bytes=0-3")
	if w.Body.String() != "fLaC" || w.Header().Get("ETag") != `"`+so.File.ContentHash+`"` ||
		w.Header().Get("Segno-Transcode-State") != "original" || w.Header().Get("Content-Type") != "audio/flac" {
		t.Errorf("stream: %q %v", w.Body.String(), w.Header())
	}
	w = e.do("GET", "/api/v1/songs/"+so.ID+"/download", "", 200, nil)
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") {
		t.Error("download without Content-Disposition")
	}
	// A file that changed since the scan: 503 and a rescan.
	p := filepath.Join(e.root, "Alpha/First/01 One.flac")
	fi, _ := os.Stat(p)
	os.Chtimes(p, time.Now(), time.Now().Add(time.Hour))
	if w := e.req("GET", "/api/v1/songs/"+so.ID+"/stream", ""); w.Code != 503 || w.Header().Get("Retry-After") == "" {
		t.Errorf("changed file: %d", w.Code)
	}
	os.Chtimes(p, fi.ModTime(), fi.ModTime())

	// The cover's original bytes.
	w = e.do("GET", "/api/v1/covers/"+obj.Album.Cover.ID+"?size=original", "", 200, nil)
	if !bytes.Equal(w.Body.Bytes(), pngBytes()) || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("cover bytes or headers wrong: %v", w.Header())
	}
	for _, bad := range []string{"0", "-5", "x", "1.5"} {
		e.do("GET", "/api/v1/covers/"+obj.Album.Cover.ID+"?size="+bad, "", 400, nil)
	}
	// Renditions (BP-COV-04, BP-COV-07): WebP only, sizes 192/472/960/1440; a 1x1 source is never upscaled.
	w = e.do("GET", "/api/v1/covers/"+obj.Album.Cover.ID+"?size=192", "", 200, nil)
	// Without the renderer version in the URL a rendition is revalidated daily; with it (v=, GET /server
	// covers.version) it is cached for good, so a new renderer reaches clients that cached the old one.
	if w.Header().Get("Content-Type") != "image/webp" || !bytes.Contains(w.Body.Bytes()[:16], []byte("WEBP")) ||
		w.Header().Get("Cache-Control") != "private, max-age=86400" || w.Header().Get("Vary") != "" {
		t.Errorf("192 rendition: %v", w.Header())
	}
	var srvInfo struct{ Covers struct{ Version string } }
	e.do("GET", "/api/v1/server", "", 200, &srvInfo)
	if srvInfo.Covers.Version == "" {
		t.Fatal("GET /server without covers.version")
	}
	w = e.do("GET", "/api/v1/covers/"+obj.Album.Cover.ID+"?size=192&v="+srvInfo.Covers.Version, "", 200, nil)
	if !strings.Contains(w.Header().Get("Cache-Control"), "immutable") || !strings.Contains(w.Header().Get("ETag"), "") {
		t.Errorf("versioned rendition: %v", w.Header())
	}
	tag192 := w.Header().Get("ETag")
	e.do("GET", "/api/v1/covers/"+obj.Album.Cover.ID+"?size=192", "", 304, nil, "If-None-Match", tag192)
	// Other sizes are served as the next offered size, the largest above it; no Accept negotiation.
	tags := map[string]string{}
	for _, n := range []string{"1", "64", "128", "288", "472", "600", "960", "1024", "1440", "5000"} {
		w = e.do("GET", "/api/v1/covers/"+obj.Album.Cover.ID+"?size="+n, "", 200, nil, "Accept", "image/jpeg")
		if w.Header().Get("Content-Type") != "image/webp" {
			t.Errorf("size %s: %v", n, w.Header())
		}
		tags[n] = w.Header().Get("ETag")
	}
	if tags["1"] != tag192 || tags["64"] != tag192 || tags["128"] != tag192 || tags["288"] != tags["472"] ||
		tags["600"] != tags["960"] || tags["960"] == tags["472"] || tags["960"] == tags["1440"] ||
		tags["1024"] != tags["1440"] || tags["5000"] != tags["1440"] || tags["472"] == tag192 || tags["1440"] == tags["472"] {
		t.Errorf("snapped sizes: %v (192 %s)", tags, tag192)
	}
	dir := filepath.Join(e.sc.DataDir, "cache", "covers", obj.Album.Cover.ID)
	if got, _ := filepath.Glob(filepath.Join(dir, "*")); len(got) != 4 {
		t.Errorf("renditions on disk: %v, want one per offered size", got)
	}
}

// A broken sidecar shows up in GET /scans/{id}.
func TestAPIScanErrors(t *testing.T) {
	e := newAPI(t)
	var list struct{ Items []library.ScanRecord }
	e.do("GET", "/api/v1/admin/scans", "", 200, &list)
	if len(list.Items) == 0 {
		t.Fatal("no scans")
	}
	var rec library.ScanRecord
	e.do("GET", "/api/v1/admin/scans/"+list.Items[0].ID, "", 200, &rec)
	if rec.State != "done" || rec.FilesSeen != 8 || len(rec.Errors) != 1 || rec.Errors[0].Path != "Zeta/Broken/segno.json" {
		t.Errorf("scan = %+v", rec)
	}
	var started library.ScanRecord
	e.do("POST", "/api/v1/admin/scans", `{"full":true}`, 202, &started)
	if started.State != "queued" || !started.Full {
		t.Errorf("started = %+v", started)
	}
	e.do("POST", "/api/v1/admin/scans", `{"full":false}`, 200, nil) // covered by the queued full scan
	e.do("POST", "/api/v1/admin/scans", `{"libraryId":"nope"}`, 400, nil)
}

func pngBytes() []byte {
	// A 2x1 PNG (a valid one: ImageMagick checks the CRCs).
	img := image.NewRGBA(image.Rect(0, 0, 2, 1))
	img.Set(0, 0, color.RGBA{200, 30, 30, 255})
	img.Set(1, 0, color.RGBA{30, 30, 200, 255})
	var b bytes.Buffer
	png.Encode(&b, img)
	return b.Bytes()
}

// treeState lists every entry below root with its mode, size, mtime and SHA-256.
func treeState(t *testing.T, root string) string {
	var b strings.Builder
	filepath.Walk(root, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		sum := ""
		if fi.Mode().IsRegular() {
			data, _ := os.ReadFile(p)
			h := sha256.Sum256(data)
			sum = hex.EncodeToString(h[:])
		}
		fmt.Fprintf(&b, "%s %v %d %d %s\n", p, fi.Mode(), fi.Size(), fi.ModTime().UnixNano(), sum)
		return nil
	})
	return b.String()
}

// cache/ is rebuildable and may be deleted while the server runs (ADR-03): covers and transcodes still work.
func TestAPICacheDeleted(t *testing.T) {
	e := newAPI(t)
	ids := e.songIDs("First")
	var so catalog.Song
	e.song(ids[0], &so)
	if err := os.RemoveAll(filepath.Join(e.sc.DataDir, "cache")); err != nil {
		t.Fatal(err)
	}
	e.do("GET", "/api/v1/covers/"+so.Cover.ID+"?size=192", "", 200, nil)
	e.do("GET", "/api/v1/songs/"+ids[0]+"/stream?format=opus", "", 200, nil)
}
