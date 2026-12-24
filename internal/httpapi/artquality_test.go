package httpapi

import (
	"context"
	"image/color"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"segno/internal/media"
)

// "Low quality": the score of a chosen image is stored, images without one (uploads, imports) are
// scored by the background pass, and the album and artist pages show the score with its reasons (small, scan, …).
func TestLowQualityArtwork(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	dir := t.TempDir()
	e.art = nil
	e.resetArt()
	magick, _ := exec.LookPath("magick") // without it only the nominal score (size, aspect) is stored
	art := media.NewArtwork(e.st, e.sc.DataDir, e.root, media.Providers{
		Album:  []media.Provider{{Name: "big", Source: provider(t, dir, "big", "found", squarePNG(t, 900, color.RGBA{30, 30, 200, 255}))}},
		Artist: []media.Provider{{Name: "tiny", Source: provider(t, dir, "tiny", "found", squarePNG(t, 200, color.RGBA{120, 60, 10, 255}))}},
	}, nil)
	art.Pause, art.Magick = 0, magick
	drain(t, art)
	// An upload has no score until the background pass.
	var albumID string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Alpha/First'").Scan(&albumID)
	if err := art.SetUpload(ctx, "album", albumID, squarePNG(t, 120, color.RGBA{90, 90, 10, 255})); err != nil {
		t.Fatal(err)
	}
	var unscored int
	e.st.R.QueryRow("SELECT count(*) FROM albums a JOIN covers c ON c.id = a.upload_cover_id WHERE a.id = ? AND c.score_for IS NULL", albumID).Scan(&unscored)
	if unscored != 1 {
		t.Fatal("an upload should wait for the background pass")
	}
	for i := 0; ; i++ {
		did, err := art.ScoreOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if !did {
			break
		}
		if i > 50 {
			t.Fatal("scoring does not finish")
		}
	}
	var left int
	e.st.R.QueryRow("SELECT count(*) FROM covers c WHERE c.score_for IS NULL AND (EXISTS (SELECT 1 FROM albums a WHERE coalesce(a.upload_cover_id, a.art_cover_id) = c.id) " +
		"OR EXISTS (SELECT 1 FROM artists ar WHERE coalesce(ar.upload_cover_id, ar.art_cover_id) = c.id))").Scan(&left)
	if left != 0 {
		t.Fatalf("%d served images not scored", left)
	}
	var score float64
	e.st.R.QueryRow("SELECT c.score FROM albums a JOIN covers c ON c.id = a.upload_cover_id WHERE a.id = ?", albumID).Scan(&score)
	if score <= 0 || score >= 150 {
		t.Fatalf("120 px upload scored %v", score)
	}

	e.srv.Artwork = art
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	// The measurement shows in the picture menu of the album and artist pages.
	code, body := c.get("/albums/" + albumID)
	if code != 200 || !strings.Contains(body, "score ") || !strings.Contains(body, "small") {
		t.Fatalf("album page %d: no score or reason for the 120 px upload", code)
	}
	var double string
	e.st.R.QueryRow("SELECT id FROM albums WHERE dir = 'Beta/Double'").Scan(&double)
	if _, body := c.get("/albums/" + double); strings.Contains(body, "scan)") {
		t.Fatal("a flat test image shown as a scan")
	}
	// A print scan: a halftone peak at any size (set directly; the measurement itself is tested in media).
	if _, err := e.st.W.Exec("UPDATE covers SET halftone = ? WHERE id = (SELECT art_cover_id FROM albums WHERE id = ?)", media.HalftoneScan+1, double); err != nil {
		t.Fatal(err)
	}
	if _, body := c.get("/albums/" + double); !strings.Contains(body, "scan)") {
		t.Fatal("the 900 px scan is not marked as a scan")
	}
}
