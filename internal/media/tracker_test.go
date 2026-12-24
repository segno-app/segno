package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"segno/internal/library"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 300, 300))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	img.Set(1, 1, color.RGBA{1, 2, 3, 255})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// The tracker source: the key goes to the tracker only, ids pick the action, no id or no image is "none", a tracker
// failure and a refused key are errors.
func TestTrackerFetch(t *testing.T) {
	anyAddr(t)
	pic := testPNG(t)
	var leakAtCDN atomic.Bool // the key or a signature reached another host
	cdn := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if q := r.URL.Query(); r.Header.Get("Authorization") != "" || q.Has("h") || q.Has("e") || q.Has("u") {
			leakAtCDN.Store(true)
		}
		switch r.URL.Path {
		case "/moved.jpg": // imgur's http address answers 301; followed
			http.Redirect(w, r, "/p.png", http.StatusMovedPermanently)
			return
		case "/loop.jpg": // more than 3 redirects: "none"
			http.Redirect(w, r, "/loop.jpg", http.StatusFound)
			return
		case "/gone.jpg":
			http.NotFound(w, r)
			return
		case "/page.jpg":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>removed</html>"))
			return
		case "/down.jpg":
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Write(pic)
	}))
	defer cdn.Close()
	var sigs, rotated atomic.Int32 // imgauth answers; rotated: the host forgets the signatures up to this one
	tr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/i/away.png" { // a signed address that redirects: not followed, nothing travels
			http.Redirect(w, r, cdn.URL+"/p.png", http.StatusFound)
			return
		}
		if r.URL.Path == "/i/drop.png" { // the connection drops: the client's error must not carry the signed address
			c, _, _ := w.(http.Hijacker).Hijack()
			c.Close()
			return
		}
		if r.URL.Path == "/i/img.png" { // the tracker's own images: the signature, not the key
			q := r.URL.Query()
			n, _ := strconv.Atoi(strings.TrimPrefix(q.Get("h"), "sig"))
			if r.Header.Get("Authorization") != "" || q.Get("u") != "42" || q.Get("a") != "1" || n == 0 || int32(n) <= rotated.Load() {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(pic)
			return
		}
		if r.Header.Get("Authorization") != "k3y" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/ajax.php":
		default:
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		switch q.Get("action") + " " + q.Get("id") {
		case "imgauth ":
			n := sigs.Add(1)
			w.Write([]byte(`{"status":"success","response":{"h":"sig` + strconv.Itoa(int(n)) + `","e":` +
				strconv.FormatInt(time.Now().Add(6*time.Minute).Unix(), 10) + `,"u":42}}`))
		case "torrentgroup 7":
			w.Write([]byte(`{"status":"success","response":{"group":{"wikiImage":"/i/img.png?a=1&amp;b=2"}}}`))
		case "torrentgroup 4":
			w.Write([]byte(`{"status":"success","response":{"group":{"wikiImage":"/i/away.png"}}}`))
		case "torrentgroup 5":
			w.Write([]byte(`{"status":"success","response":{"group":{"wikiImage":"/i/drop.png"}}}`))
		case "artist 8":
			w.Write([]byte(`{"status":"success","response":{"image":"` + cdn.URL + `/p.png"}}`))
		case "artist 10", "artist 11", "artist 12", "artist 13", "artist 14":
			img := map[string]string{"10": "moved", "11": "gone", "12": "page", "13": "down", "14": "loop"}[q.Get("id")]
			w.Write([]byte(`{"status":"success","response":{"image":"` + cdn.URL + `/` + img + `.jpg"}}`))
		case "artist 9":
			w.Write([]byte(`{"status":"success","response":{"image":""}}`))
		default:
			w.Write([]byte(`{"status":"failure","error":"bad id parameter"}`))
		}
	}))
	defer tr.Close()

	src := NewTracker(tr.URL, "k3y")
	src.Gap = 0
	out := filepath.Join(t.TempDir(), "out")
	for _, c := range []struct {
		req   ArtRequest
		found bool
		err   string
	}{
		{ArtRequest{Kind: "album", AlbumID: "7"}, true, ""},
		{ArtRequest{Kind: "artist", ArtistID: "8"}, true, ""},
		{ArtRequest{Kind: "artist", ArtistID: "9"}, false, ""},
		{ArtRequest{Kind: "artist", ArtistID: "10"}, true, ""},  // moved once: followed
		{ArtRequest{Kind: "artist", ArtistID: "14"}, false, ""}, // redirect loop, gone or not an image: "none"
		{ArtRequest{Kind: "artist", ArtistID: "11"}, false, ""},
		{ArtRequest{Kind: "artist", ArtistID: "12"}, false, ""},
		{ArtRequest{Kind: "artist", ArtistID: "13"}, false, "HTTP 502"}, // the host is down: an error
		{ArtRequest{Kind: "album", AlbumID: "4"}, false, ""},            // the tracker's image redirects: "none", not followed
		{ArtRequest{Kind: "album"}, false, ""},
		{ArtRequest{Kind: "album", AlbumID: "6"}, false, "bad id parameter"},
	} {
		os.Remove(out)
		found, err := fetchTo(src, c.req, out)
		if found != c.found || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%v: found %v err %v", c.req, found, err)
		}
		if found {
			if got, _ := os.ReadFile(out); !bytes.Equal(got, pic) {
				t.Errorf("%v: image not written", c.req)
			}
		}
	}
	if n := sigs.Load(); n != 1 {
		t.Errorf("imgauth asked %d times, want 1 (the signature is kept)", n)
	}
	// The host refuses the kept signature: one new imgauth, then the image.
	rotated.Store(sigs.Load())
	if found, err := fetchTo(src, ArtRequest{Kind: "album", AlbumID: "7"}, out); !found || err != nil || sigs.Load() != 2 {
		t.Errorf("refused signature: %v %v, imgauth %d", found, err, sigs.Load())
	}
	// A signature about to expire is asked again before the image.
	src.sigMu.Lock()
	src.sig.expires = time.Now().Add(sigMargin / 2)
	src.sigMu.Unlock()
	if found, err := fetchTo(src, ArtRequest{Kind: "album", AlbumID: "7"}, out); !found || err != nil || sigs.Load() != 3 {
		t.Errorf("expiring signature: %v %v, imgauth %d", found, err, sigs.Load())
	}
	// Refused twice: an error that names no signature.
	rotated.Store(1 << 30)
	if _, err := fetchTo(src, ArtRequest{Kind: "album", AlbumID: "7"}, out); err == nil ||
		!strings.Contains(err.Error(), "signature was refused") || strings.Contains(err.Error(), "h=sig") || sigs.Load() != 4 {
		t.Errorf("refused twice: %v, imgauth %d (want one more)", err, sigs.Load())
	}
	rotated.Store(0)
	if _, err := fetchTo(src, ArtRequest{Kind: "album", AlbumID: "5"}, out); err == nil || strings.Contains(err.Error(), "h=") ||
		strings.Contains(err.Error(), "e=") || strings.Contains(err.Error(), "u=42") ||
		!strings.Contains(err.Error(), "/i/drop.png") {
		t.Errorf("dropped connection: %v", err)
	}
	if leakAtCDN.Load() {
		t.Errorf("the API key or a signature went to another host")
	}
	if _, err := fetchTo(NewTracker(tr.URL, "wrong"), ArtRequest{Kind: "album", AlbumID: "7"}, out); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("wrong key: %v", err)
	}
	if p := NewTracker(tr.URL, "").Problem(); !strings.Contains(p, TrackerKeyEnv) {
		t.Errorf("problem without key: %q", p)
	}
}

type fakeSource struct{ data []byte }

func (f fakeSource) Fetch(_ context.Context, _ ArtRequest) ([]byte, error) { return f.data, nil }
func (fakeSource) Problem() string                                         { return "" }

// A source's image becomes a checked candidate.
func TestArtworkRunsSource(t *testing.T) {
	w := &Artwork{DataDir: t.TempDir()}
	c, err := w.run(context.Background(), Provider{Name: "t", Source: fakeSource{testPNG(t)}}, ArtRequest{Kind: "album"}, 0)
	if err != nil || c == nil || c.cover.Width != 300 {
		t.Fatalf("found: %+v %v", c, err)
	}
	if c, err := w.run(context.Background(), Provider{Name: "t", Source: fakeSource{}}, ArtRequest{Kind: "album"}, 0); c != nil || err != nil {
		t.Fatalf("none: %v %v", c, err)
	}
	if p := (Providers{Album: []Provider{{Name: "tracker", Source: NewTracker("http://x", "")}}}).Problems(); len(p) != 2 ||
		!strings.Contains(p[0], TrackerKeyEnv) {
		t.Errorf("problems: %v", p)
	}
}

// The torrent answer becomes a segno.json the scanner reads: group as album, the remaster as edition, entities decoded.
func TestTrackerSidecar(t *testing.T) {
	tr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "k" || r.URL.Query().Get("action") != "torrent" || r.URL.Query().Get("id") != "321" {
			w.Write([]byte(`{"status":"failure","error":"bad parameters"}`))
			return
		}
		w.Write([]byte(`{"status":"success","response":{"group":{"id":42,"name":"Rock &amp; Roll","year":1969,"releaseType":1,
"recordLabel":"Fantasy","catalogueNumber":"F-1","tags":["rock","swamp.rock"],"musicInfo":{"artists":[{"id":7,"name":"A &amp; B"}],
"with":[],"composers":[],"conductor":[],"dj":[],"producer":[],"remixedBy":[],"arranger":[]}},
"torrent":{"id":321,"media":"CD","remastered":true,"remasterYear":1987,"remasterTitle":"West German","remasterRecordLabel":"Fantasy",
"remasterCatalogueNumber":"FCD 8393-2","infoHash":"AB","filePath":"x","scene":false,"username":"u"}}}`))
	}))
	defer tr.Close()
	src := NewTracker(tr.URL, "k")
	src.Gap = 0
	data, err := src.Sidecar(context.Background(), "321")
	if err != nil {
		t.Fatal(err)
	}
	o, warnings, err := library.ParseSidecar(data)
	if err != nil || len(warnings) != 0 {
		t.Fatalf("%v %v\n%s", err, warnings, data)
	}
	if o.AlbumID != "42" || o.Info.Name != "Rock & Roll" || o.Info.Year != 1969 || len(o.Info.Artists) != 1 || o.Info.Artists[0].Name != "A & B" ||
		o.Info.EditionYear != 1987 || o.Info.EditionTitle != "West German" || o.Info.Media != "CD" || o.Info.EditionCatalogNumber != "FCD 8393-2" {
		t.Errorf("%+v\n%s", o.Info, data)
	}
	if _, err := src.Sidecar(context.Background(), "322"); err == nil || !strings.Contains(err.Error(), "bad parameters") {
		t.Errorf("failure: %v", err)
	}
}

// SEGNO_LOG_LEVEL=debug: one line per web request, without the key or the image signature.
func TestNetLog(t *testing.T) {
	pic := testPNG(t)
	expiry := strconv.FormatInt(time.Now().Add(6*time.Minute).Unix(), 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "imgauth":
			w.Write([]byte(`{"status":"success","response":{"h":"h3mac","e":` + expiry + `,"u":"u7ser"}}`))
		case "torrentgroup":
			w.Write([]byte(`{"status":"success","response":{"group":{"wikiImage":"/i/x.jpg"}}}`))
		case "":
			w.Header().Set("Content-Type", "image/png")
			w.Write(pic)
		default:
			w.Write([]byte(`{"status":"success","response":{"name":"X"}}`))
		}
	}))
	defer srv.Close()
	var buf bytes.Buffer
	NetLog = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	defer func() { NetLog = nil }()
	src := NewTracker(srv.URL, "s3cret")
	src.Gap = 0
	if _, err := src.ArtistName(context.Background(), "5"); err != nil {
		t.Fatal(err)
	}
	if data, err := src.Fetch(context.Background(), ArtRequest{Kind: "album", AlbumID: "7"}); err != nil || data == nil {
		t.Fatalf("signed image: %v", err)
	}
	if out := buf.String(); !strings.Contains(out, "web request") || !strings.Contains(out, "action=artist") ||
		!strings.Contains(out, "e=…&h=…&u=…") || strings.Contains(out, "s3cret") || strings.Contains(out, "h3mac") ||
		strings.Contains(out, "u7ser") || strings.Contains(out, expiry) {
		t.Errorf("log: %s", out)
	}
}

// fetchTo runs src and writes its image to out (tests): found reports whether it had one.
func fetchTo(src ArtSource, req ArtRequest, out string) (bool, error) {
	data, err := src.Fetch(context.Background(), req)
	if err != nil || data == nil {
		return false, err
	}
	return true, os.WriteFile(out, data, 0o640)
}

// Requests of several jobs keep the gap between them too.
func TestTrackerGapAcrossJobs(t *testing.T) {
	var mu sync.Mutex
	var at []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
		w.Write([]byte(`{"status":"success","response":{"image":""}}`))
	}))
	defer srv.Close()
	src := NewTracker(srv.URL, "k")
	src.Gap = 100 * time.Millisecond
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := src.Fetch(context.Background(), ArtRequest{Kind: "artist", ArtistID: "8"}); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if len(at) != 4 {
		t.Fatalf("%d requests", len(at))
	}
	for i := 1; i < len(at); i++ {
		if d := at[i].Sub(at[i-1]); d < src.Gap/2 { // half: the arrival times wobble
			t.Errorf("request %d came %v after the one before", i, d)
		}
	}
}

// A tracker that is down at imgauth is asked again at the next image.
func TestTrackerImgauthRetriesAfterOutage(t *testing.T) {
	var down atomic.Bool
	down.Store(true)
	pic := testPNG(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "imgauth":
			if down.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte(`{"status":"success","response":{"h":"x","e":` +
				strconv.FormatInt(time.Now().Add(6*time.Minute).Unix(), 10) + `,"u":1}}`))
		case "artist":
			w.Write([]byte(`{"status":"success","response":{"image":"/i/img.png"}}`))
		default:
			w.Header().Set("Content-Type", "image/png")
			w.Write(pic)
		}
	}))
	defer srv.Close()
	src := NewTracker(srv.URL, "k")
	src.Gap = 0
	req := ArtRequest{Kind: "artist", ArtistID: "8"}
	if _, err := src.Fetch(context.Background(), req); err == nil || !strings.Contains(err.Error(), "imgauth") {
		t.Fatalf("while the tracker is down: %v", err)
	}
	down.Store(false)
	if data, err := src.Fetch(context.Background(), req); err != nil || !bytes.Equal(data, pic) {
		t.Fatalf("after the outage: %d bytes, %v", len(data), err)
	}
}

// Jobs that need a signature at once send one imgauth, also when it takes longer than the gap; jobs that all have
// the same signature refused send one more.
func TestTrackerOneImgauthAtATime(t *testing.T) {
	var asked, valid atomic.Int32 // valid: the signature number the host accepts
	valid.Store(1)
	pic := testPNG(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("action") {
		case "imgauth":
			n := asked.Add(1)
			time.Sleep(50 * time.Millisecond)
			w.Write([]byte(`{"status":"success","response":{"h":"` + strconv.Itoa(int(n)) + `","e":` +
				strconv.FormatInt(time.Now().Add(6*time.Minute).Unix(), 10) + `,"u":1}}`))
		case "artist":
			w.Write([]byte(`{"status":"success","response":{"image":"/i/img.png"}}`))
		default:
			if r.URL.Query().Get("h") != strconv.Itoa(int(valid.Load())) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			w.Header().Set("Content-Type", "image/png")
			w.Write(pic)
		}
	}))
	defer srv.Close()
	src := NewTracker(srv.URL, "k")
	src.Gap = 0
	run := func() {
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				if _, err := src.Fetch(context.Background(), ArtRequest{Kind: "artist", ArtistID: "8"}); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	run()
	if n := asked.Load(); n != 1 {
		t.Errorf("imgauth asked %d times", n)
	}
	valid.Store(2) // the host refuses signature 1 from now on
	run()
	if n := asked.Load(); n != 2 {
		t.Errorf("after one refusal for all: imgauth asked %d times, want 2", n)
	}
}
