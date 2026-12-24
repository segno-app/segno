package media

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestNameKeys(t *testing.T) {
	for in, want := range map[string]string{"Mötley Crüe": "motleycrue", "Simon & Garfunkel": "simonandgarfunkel",
		"米津玄師": "米津玄師", "!!!": "!!!", "AC/DC": "acdc"} {
		if got := nameKey(in); got != want {
			t.Errorf("nameKey(%q) = %q, want %q", in, got, want)
		}
	}
	if got := titleKey("Master Of Puppets (Remastered) [Deluxe]"); got != "masterofpuppets" {
		t.Errorf("titleKey: %q", got)
	}
}

// local: the largest cover-named image wins, hidden files and other images do not count, disc folders are looked at
// only when the album folder has no audio of its own.
func TestLocalSource(t *testing.T) {
	dir := t.TempDir()
	write := func(rel string, n int) {
		p := filepath.Join(dir, rel)
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, bytes.Repeat([]byte{byte(n)}, n), 0o644)
	}
	write("Album/CD1/01.flac", 10)
	write("Album/CD1/folder.jpg", 300)
	write("Album/cover.png", 200)
	write("Album/._cover.jpg", 900)
	write("Album/scan.jpg", 800)
	write("Album/front.jpg", 1) // larger than any image Segno takes: not read (BP-SEC-02)
	if err := os.Truncate(filepath.Join(dir, "Album/front.jpg"), maxProviderImage+1); err != nil {
		t.Fatal(err)
	}
	write("Single/01.flac", 10)
	write("Single/sub/cover.jpg", 500)
	out := filepath.Join(t.TempDir(), "out")
	src := LocalSource{}
	if found, err := fetchTo(src, ArtRequest{Kind: "album", Path: filepath.Join(dir, "Album")}, out); !found || err != nil {
		t.Fatal(found, err)
	}
	if b, _ := os.ReadFile(out); len(b) != 300 {
		t.Errorf("picked %d bytes, want the 300-byte folder.jpg", len(b))
	}
	if found, err := fetchTo(src, ArtRequest{Kind: "album", Path: filepath.Join(dir, "Single")}, out); found || err != nil {
		t.Errorf("a cover below a folder with audio was taken: %v %v", found, err)
	}
}

// deezer: strict artist match with album overlap; album covers by artist and title; misses are "none".
func TestDeezerSource(t *testing.T) {
	anyAddr(t)
	pic := testPNG(t)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/search/artist" && r.URL.Query().Get("q") == "Alpha":
			w.Write([]byte(`{"data":[{"id":1,"name":"Alpha","picture_xl":"` + srv.URL + `/img/1"},{"id":2,"name":"ALPHA","picture_xl":"` + srv.URL + `/img/2"},{"id":3,"name":"Alphaville"}]}`))
		case r.URL.Path == "/artist/1/albums":
			w.Write([]byte(`{"data":[{"title":"Other"}]}`))
		case r.URL.Path == "/artist/2/albums":
			w.Write([]byte(`{"data":[{"title":"First (Remastered)"}]}`))
		case r.URL.Path == "/search/album":
			w.Write([]byte(`{"data":[{"title":"First","cover_xl":"` + srv.URL + `/img/3","artist":{"name":"Beta"}},{"title":"First (Live)","cover_xl":"` + srv.URL + `/img/5","artist":{"name":"Alpha"}},{"title":"First","cover_xl":"` + srv.URL + `/img/4","artist":{"name":"Alpha"}}]}`))
		case strings.HasPrefix(r.URL.Path, "/img/"):
			w.Header().Set("X-Img", r.URL.Path)
			w.Write(pic)
		case r.URL.Path == "/search/artist":
			w.Write([]byte(`{"error":{"type":"DataException","message":"no data","code":800}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	d := Deezer{API: srv.URL}
	out := filepath.Join(t.TempDir(), "out")
	if found, err := fetchTo(d, ArtRequest{Kind: "artist", Name: "Alpha", Albums: []string{"First"}}, out); !found || err != nil {
		t.Fatalf("artist: %v %v", found, err)
	}
	if found, err := fetchTo(d, ArtRequest{Kind: "artist", Name: "Alpha", Albums: []string{"Nothing"}}, out); found || err != nil {
		t.Errorf("no album in common: %v %v", found, err)
	}
	if found, err := fetchTo(d, ArtRequest{Kind: "artist", Name: "Nobody"}, out); found || err != nil {
		t.Errorf("no data: %v %v", found, err)
	}
	if found, err := fetchTo(d, ArtRequest{Kind: "album", Artist: "Alpha", Album: "First"}, out); !found || err != nil {
		t.Errorf("album: %v %v", found, err)
	}
	// The live edition is skipped for a studio album (img/4 wins), taken for a live one (img/5 comes first).
	for _, c := range []struct {
		req  ArtRequest
		want string
	}{{ArtRequest{Kind: "album", Artist: "Alpha", Album: "First"}, "/img/4"},
		{ArtRequest{Kind: "album", Artist: "Alpha", Album: "First", Live: true}, "/img/5"},
		{ArtRequest{Kind: "album", Artist: "Alpha", Album: "First (Live)"}, "/img/5"}} {
		if pic, err := d.findAlbum(t.Context(), c.req); err != nil || !strings.HasSuffix(pic, c.want) {
			t.Errorf("%+v: %q %v, want %s", c.req, pic, err, c.want)
		}
	}
}

func TestLiveEdition(t *testing.T) {
	studio := ArtRequest{Album: "First"}
	for title, want := range map[string]bool{"First (Live)": true, "First [Live at Wembley 1986]": true,
		"First (Remastered)": false, "First (Deluxe) [LIVE]": true, "Alive (Remastered)": false, "First": false} {
		if got := liveEdition(studio, title); got != want {
			t.Errorf("liveEdition(%q) = %v, want %v", title, got, want)
		}
	}
	if liveEdition(ArtRequest{Album: "First", Live: true}, "First (Live)") {
		t.Error("a live album takes live editions")
	}
}

func TestITunesSource(t *testing.T) {
	anyAddr(t)
	pic := testPNG(t)
	var asked string
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/search" {
			w.Write([]byte(`{"results":[{"artistName":"Alpha","collectionName":"First - Single","artworkUrl100":"x"},
{"artistName":"Alpha","collectionName":"First (Live)","artworkUrl100":"` + srv.URL + `/live/100x100bb.jpg"},
{"artistName":"Alpha","collectionName":"First","artworkUrl100":"` + srv.URL + `/a/100x100bb.jpg"}]}`))
			return
		}
		asked = r.URL.Path
		w.Write(pic)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "out")
	found, err := fetchTo(ITunes{API: srv.URL}, ArtRequest{Kind: "album", Artist: "Alpha", Album: "First"}, out)
	if !found || err != nil || asked != "/a/3000x3000bb.jpg" {
		t.Errorf("%v %v %q", found, err, asked)
	}
}

// local without a cover file: the picture embedded in the first audio file (ffmpeg).
func TestLocalSourceEmbedded(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("needs ffmpeg")
	}
	dir := t.TempDir()
	png := filepath.Join(t.TempDir(), "p.png")
	os.WriteFile(png, testPNG(t), 0o644)
	if out, err := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "sine=duration=1", "-i", png, "-map", "0:a", "-map", "1:v",
		"-c:v", "copy", "-disposition:v", "attached_pic", filepath.Join(dir, "01.flac")).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	out := filepath.Join(t.TempDir(), "out")
	found, err := fetchTo(LocalSource{FFmpeg: ffmpeg}, ArtRequest{Kind: "album", Path: dir}, out)
	if b, _ := os.ReadFile(out); !found || err != nil || !bytes.Equal(b, testPNG(t)) {
		t.Errorf("%v %v %d bytes", found, err, len(b))
	}
}

// An embedded picture past the image limit ends the program that writes it (BP-SEC-02).
func TestCappedBuffer(t *testing.T) {
	c := &cappedBuffer{max: 4}
	if _, err := c.Write([]byte("abc")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("de")); err == nil || c.Len() != 3 {
		t.Fatalf("past the limit: %v, %d bytes kept", err, c.Len())
	}
}
