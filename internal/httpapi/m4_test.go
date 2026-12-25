package httpapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
	"segno/internal/media"
)

// Waveforms on request by batch (pending, then 808 bytes, media.ready), Song.waveform and waveformsReady in the
// objects.
func TestAPIWaveforms(t *testing.T) {
	e := newAPI(t)
	ids := e.songIDs("First")
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	pixel := e.device(srv.URL, "33333333-0000-4000-8000-000000000003", "Pad")
	ev := pixel.connect("")
	ev.next("hello")

	type wfBatch struct {
		Items            map[string]struct{ ETag, Data string }
		Pending, Missing []string
	}
	batch := func(songIDs ...string) (out wfBatch) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"songIds": songIDs})
		e.do("POST", "/api/v1/batch/waveforms", string(body), 200, &out)
		return
	}
	// The device that asked gets media.ready.
	if first := pixel.must(200, "POST", "/api/v1/batch/waveforms", `{"songIds":["`+ids[0]+`"]}`); len(first["pending"].([]any)) != 1 {
		t.Fatalf("first batch %+v", first)
	}
	ctx := context.Background()
	if did, err := e.derived.WaveformOnce(ctx); !did || err != nil {
		t.Fatalf("worker %v %v", did, err)
	}
	if m := ev.next("media.ready"); data(m)["kind"] != "waveform" || data(m)["ids"].([]any)[0] != ids[0] {
		t.Fatalf("media.ready %v", m)
	}
	// Batch: one ready, one pending, one unknown.
	got := batch(ids[0], ids[1], "so_nope")
	b, _ := base64.StdEncoding.DecodeString(got.Items[ids[0]].Data)
	if len(got.Pending) != 1 || got.Pending[0] != ids[1] || len(got.Missing) != 1 {
		t.Fatalf("batch %+v", got)
	}
	if len(b) != 808 || binary.BigEndian.Uint32(b) != 2 || binary.BigEndian.Uint32(b[4:]) != 200 {
		t.Fatalf("blob %d bytes", len(b))
	}
	peak := float32(0)
	for i := 0; i < 200; i++ {
		v := math.Float32frombits(binary.BigEndian.Uint32(b[8+4*i:]))
		if !(v >= 0 && v <= 1) {
			t.Fatalf("bar %d = %v", i, v)
		}
		peak = max(peak, v)
	}
	if peak != 1 {
		t.Fatalf("peak %v", peak)
	}

	var so catalog.Song
	e.song(ids[0], &so)
	if so.Waveform == nil || so.Waveform.ETag != got.Items[ids[0]].ETag {
		t.Fatalf("Song.waveform %+v", so.Waveform)
	}
	var al struct{ Album catalog.Album }
	e.do("GET", "/api/v1/albums/"+so.AlbumID, "", 200, &al)
	if al.Album.WaveformsReady != 1 {
		t.Fatalf("waveformsReady %d", al.Album.WaveformsReady)
	}
}

func TestAPIAccents(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	for i := 0; i < 20; i++ {
		did, err := e.derived.CoverColorsOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	var page struct{ Items []catalog.Album }
	e.do("GET", "/api/v1/albums?limit=100", "", 200, &page)
	var withCover *catalog.Album
	for i, a := range page.Items {
		if a.Cover != nil {
			withCover = &page.Items[i]
		}
	}
	if withCover == nil || len(withCover.Accent) == 0 {
		t.Fatalf("no accent on the album with a cover: %+v", withCover)
	}
	var acc struct {
		Algorithm string
		Version   int
		CoverID   string
		Kind      string
		Color     string
		RGB       []float64
		media.Palette
	}
	json.Unmarshal(withCover.Accent, &acc)
	if acc.Algorithm != "segno-artwork-accent" || acc.Version != 2 || acc.CoverID != withCover.Cover.ID || len(acc.RGB) != 3 ||
		len(acc.Color) != 7 {
		t.Fatalf("accent %+v", acc)
	}
	// v2 (BP-ACC-02): the palette of the colour and kind
	if want, _ := media.PaletteOf(acc.Color, acc.Kind); acc.Palette != want {
		t.Fatalf("palette %+v, want %+v", acc.Palette, want)
	}
	var one map[string]any
	e.do("GET", "/api/v1/covers/"+withCover.Cover.ID+"/accent", "", 200, &one)
	if one["color"] != acc.Color {
		t.Fatalf("GET accent %v", one)
	}
	e.do("GET", "/api/v1/covers/cv_nope/accent", "", 404, nil)

	// An accent of an older algorithm version is computed anew by the worker, and the feed tells (BP-ACC-02).
	if _, err := e.st.W.Exec("UPDATE covers SET accent = '{}', accent_for = 'old' WHERE id = ?", withCover.Cover.ID); err != nil {
		t.Fatal(err)
	}
	cursor, _ := e.sync("", "500")
	if did, err := e.derived.CoverColorsOnce(ctx); err != nil || !did {
		t.Fatalf("the worker skipped an old accent: %v %v", did, err)
	}
	if _, seen := e.sync(cursor, "500"); !strings.Contains(strings.Join(seen, "\n"), "upsert album "+withCover.ID) {
		t.Fatalf("no album upsert after the new accent: %v", seen)
	}
	var again map[string]any
	e.do("GET", "/api/v1/covers/"+withCover.Cover.ID+"/accent", "", 200, &again)
	if again["version"] != float64(media.AccentVersion) || again["raw"] == nil {
		t.Fatalf("accent after the worker %v", again)
	}
	// GET /server: the brand fallback for objects without a cover
	var srv struct {
		Accents struct{ Fallback map[string]any }
	}
	e.do("GET", "/api/v1/server", "", 200, &srv)
	if f := srv.Accents.Fallback; f["kind"] != "brand" || f["color"] != "#2B7A82" || f["raw"] != "#47949C" || f["coverId"] != nil {
		t.Fatalf("fallback %v", f)
	}
}

// BP-ACC-04: window colours beside the accent on albums and by cover id. A database from before them keeps its accents,
// and each object comes once in the feed when they are computed.
func TestAPIWindowColors(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	work := func() (n int) {
		t.Helper()
		for {
			did, err := e.derived.CoverColorsOnce(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !did {
				return n
			}
			if n++; n > 100 {
				t.Fatal("the worker does not come to an end")
			}
		}
	}
	album := func() *catalog.Album {
		t.Helper()
		var page struct{ Items []catalog.Album }
		e.do("GET", "/api/v1/albums?limit=100", "", 200, &page)
		for i, a := range page.Items {
			if a.Cover != nil {
				return &page.Items[i]
			}
		}
		t.Fatal("no album with a cover")
		return nil
	}
	if al := album(); string(al.WindowColors) != "null" && len(al.WindowColors) != 0 {
		t.Fatalf("window colours before they are computed: %s", al.WindowColors)
	}
	work()
	al := album()
	var got media.WindowColorsObject
	json.Unmarshal(al.WindowColors, &got)
	if got.Algorithm != "segno-window-colors" || got.Version != media.WindowColorsVersion || got.CoverID != al.Cover.ID ||
		got.Scheme != "dark" && got.Scheme != "light" || len(got.Ground) != 7 || len(got.Ink) != 7 || len(got.Accent) != 7 {
		t.Fatalf("window colours %s", al.WindowColors)
	}
	var one media.WindowColorsObject
	e.do("GET", "/api/v1/covers/"+al.Cover.ID+"/window-colors", "", 200, &one)
	if one != got {
		t.Fatalf("GET window-colors %+v, on the album %+v", one, got)
	}
	e.do("GET", "/api/v1/covers/cv_nope/window-colors", "", 404, nil)

	if _, err := e.st.W.Exec("UPDATE covers SET accent = '{\"kept\":1}', window_colors = NULL, window_colors_for = NULL WHERE id = ?",
		al.Cover.ID); err != nil {
		t.Fatal(err)
	}
	cursor, _ := e.sync("", "500")
	if n := work(); n != 1 {
		t.Fatalf("%d covers computed, want 1", n)
	}
	if again := album(); string(again.Accent) != `{"kept":1}` || string(again.WindowColors) != string(al.WindowColors) {
		t.Fatalf("accent %s, window colours %s", again.Accent, again.WindowColors)
	}
	if _, seen := e.sync(cursor, "500"); strings.Count(strings.Join(seen, "\n"), "upsert album "+al.ID) != 1 {
		t.Fatalf("want one album upsert: %v", seen)
	}

	// The same image uploaded as a playlist picture has the same id in the other table: it gets its colours as well.
	if _, err := e.st.W.Exec("INSERT INTO uploaded_covers(id, mime, width, height, data, created_at) SELECT id, mime, width, height, ?, 0 "+
		"FROM covers WHERE id = ?", e.do("GET", "/api/v1/covers/"+al.Cover.ID+"?size=original", "", 200, nil).Body.Bytes(), al.Cover.ID); err != nil {
		t.Fatal(err)
	}
	if n := work(); n != 1 {
		t.Fatalf("%d uploaded covers computed, want 1", n)
	}
	var uploaded string
	if err := e.st.R.QueryRow("SELECT window_colors FROM uploaded_covers WHERE id = ?", al.Cover.ID).Scan(&uploaded); err != nil ||
		uploaded != string(al.WindowColors) {
		t.Fatalf("uploaded: %s %v, want %s", uploaded, err, al.WindowColors)
	}

	var srv struct {
		Features     map[string]int
		WindowColors struct{ Fallback map[string]any }
	}
	e.do("GET", "/api/v1/server", "", 200, &srv)
	if f := srv.WindowColors.Fallback; srv.Features["windowColors"] != 1 || f["scheme"] != "dark" || f["ground"] == nil || f["coverId"] != nil {
		t.Fatalf("features %v, fallback %v", srv.Features, f)
	}
}

// Results reach the change feed as upserts without a generation change; the background pass takes every album, newest
// first; an undecodable song is missing in the batch.
func TestAPIDerivedFeedAndScheduling(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	var lib struct{ Generation string }
	e.do("GET", "/api/v1/library", "", 200, &lib)
	cursor, _ := e.sync("", "500")
	for {
		did, err := e.derived.CoverColorsOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
	}
	_, seen := e.sync(cursor, "500")
	if !strings.Contains(strings.Join(seen, "\n"), "upsert album ") {
		t.Fatalf("no album upsert after its accent: %v", seen)
	}
	var lib2 struct{ Generation string }
	e.do("GET", "/api/v1/library", "", 200, &lib2)
	if lib2.Generation != lib.Generation {
		t.Fatal("derived data changed the generation")
	}

	// A file gone after the scan cannot be decoded.
	ids := e.songIDs("First")
	var rel string
	e.st.R.QueryRow("SELECT path FROM songs WHERE id = ?", ids[1]).Scan(&rel)
	e.expect("Alpha")
	if err := os.Remove(filepath.Join(e.root, rel)); err != nil {
		t.Fatal(err)
	}
	e.do("POST", "/api/v1/batch/waveforms", `{"songIds":["`+ids[1]+`"]}`, 200, nil) // pending
	e.derived.WaveformOnce(ctx)
	var batch struct{ Missing []string }
	e.do("POST", "/api/v1/batch/waveforms", `{"songIds":["`+ids[1]+`"]}`, 200, &batch)
	if len(batch.Missing) != 1 {
		t.Fatalf("batch %+v", batch)
	}
	// Nothing requested: the background pass computes albums anyway (every album, newest first). Checked
	// after the request above, so it cannot have computed that song first (which album is newest depends on file times).
	if did, err := e.derived.WaveformOnce(ctx); !did || err != nil {
		t.Fatalf("no background waveforms: %v %v", did, err)
	}
	// A new album is the newest: the background pass takes it next.
	if err := os.CopyFS(filepath.Join(e.root, "Later"), os.DirFS(filepath.Join(e.root, "Alpha/First"))); err != nil {
		t.Fatal(err)
	}
	e.now = e.now.Add(time.Minute)
	e.scanAll()
	if did, err := e.derived.WaveformOnce(ctx); !did || err != nil {
		t.Fatalf("new album not computed: %v %v", did, err)
	}
	var ready int
	e.st.R.QueryRow("SELECT count(*) FROM songs s JOIN albums a ON a.id = s.album_id WHERE a.dir = 'Later' AND s.wf IS NOT NULL").Scan(&ready)
	if ready == 0 {
		t.Fatal("no waveform for the new album")
	}

	many, _ := json.Marshal(map[string]any{"songIds": make([]string, WaveformBatch+1)})
	e.do("POST", "/api/v1/batch/waveforms", string(many), 413, nil)
}
