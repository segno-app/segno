package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"testing"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

func tinyPNG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	for y := range 2 {
		for x := range 2 {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type stubArtSource struct {
	seen []string
}

func (p *stubArtSource) Fetch(_ context.Context, req ArtRequest) ([]byte, error) {
	p.seen = append(p.seen, req.Album)
	return nil, nil
}
func (p *stubArtSource) Problem() string { return "" }

// BP-COV-05: replacing or removing an uploaded cover restarts the previous cover's grace period.
func TestSetUploadTouchesReplacedCover(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := st.W.Exec("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, " +
		"name_key, artist_key, doc, created_at, updated_at, changed_seq, song_count) " +
		"VALUES('al_1', 'main', 'al_1', 'First', 'first', x'00', 'F', x'00', '', '', '{}', 1, 1, 1, 1)"); err != nil {
		t.Fatal(err)
	}
	w := &Artwork{St: st, DataDir: dataDir, Now: time.Now}
	if err := w.SetUpload(ctx, "album", "al_1", tinyPNG(t, color.RGBA{200, 10, 10, 255})); err != nil {
		t.Fatal(err)
	}
	var firstID, firstExt string
	if err := st.R.QueryRow("SELECT a.upload_cover_id, c.ext FROM albums a JOIN covers c ON c.id = a.upload_cover_id WHERE a.id = 'al_1'").Scan(&firstID, &firstExt); err != nil {
		t.Fatal(err)
	}
	firstPath := library.CoverPath(dataDir, firstID, firstExt)
	oldTime := time.Now().Add(-40 * 24 * time.Hour)
	if err := os.Chtimes(firstPath, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}
	if err := w.SetUpload(ctx, "album", "al_1", nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(firstPath)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(info.ModTime()) > time.Minute {
		t.Fatalf("old upload cover mtime not refreshed: %v", info.ModTime())
	}
}

// One pending album whose folder is missing must not starve artwork lookups for older albums.
func TestArtworkSkipsMissingFolderAlbum(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	root := t.TempDir()
	st, err := store.Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := os.MkdirAll(filepath.Join(root, "al_old"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct {
		id, name string
		created  int64
	}{
		{"al_old", "Older Album", 100},
		{"al_missing", "Missing Folder Album", 200},
	} {
		if _, err := st.W.Exec("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, "+
			"name_key, artist_key, doc, created_at, updated_at, changed_seq, song_count) "+
			"VALUES(?, 'main', ?, ?, ?, x'00', 'A', x'00', '', '', '{\"artistName\":\"Artist\"}', ?, ?, 1, 1)",
			row.id, row.id, row.name, row.name, row.created, row.created); err != nil {
			t.Fatal(err)
		}
	}
	stub := &stubArtSource{}
	w := &Artwork{St: st, DataDir: dataDir, Root: root, Providers: Providers{Album: []Provider{{Name: "stub", Source: stub}}}, Now: time.Now}
	did, err := w.album(ctx)
	if err != nil || !did {
		t.Fatalf("album() = %v, %v; want true, nil", did, err)
	}
	if len(stub.seen) != 1 || stub.seen[0] != "Older Album" {
		t.Fatalf("seen = %v; want [Older Album]", stub.seen)
	}
}
