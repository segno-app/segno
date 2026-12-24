package library

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // DecodeConfig only: cover dimensions
	_ "image/png"
	"net/http"
	"os"
	"path/filepath"

	_ "golang.org/x/image/webp" // dimensions of WebP covers
)

// Cover is a stored cover source (BP-COV-05).
type Cover struct {
	ID            string
	Ext, MIME     string
	Width, Height int
}

// Image limits (BP-SEC-02).
const (
	maxImageBytes  = 50 << 20
	maxImagePixels = 100_000_000
)

var mimeExt = map[string]string{"image/jpeg": "jpg", "image/png": "png", "image/webp": "webp"}

// StoreCover checks image bytes, derives the cover id from them and copies them to
// <dataDir>/covers/<id>/original.<ext> unless that file exists. Only the data directory is written (REQ-FS-01).
func StoreCover(dataDir string, data []byte) (Cover, error) {
	c, err := CheckCover(data)
	if err != nil {
		return c, err
	}
	p := CoverPath(dataDir, c.ID, c.Ext)
	if _, err := os.Stat(p); err == nil {
		return c, nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		return Cover{}, err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o640); err != nil {
		return Cover{}, err
	}
	return c, os.Rename(tmp, p)
}

// CheckCover checks image bytes (type, size, BP-SEC-02 limits) and derives the cover id from them.
func CheckCover(data []byte) (Cover, error) {
	if len(data) > maxImageBytes {
		return Cover{}, fmt.Errorf("image larger than %d bytes", maxImageBytes)
	}
	mime := http.DetectContentType(data)
	ext, ok := mimeExt[mime]
	if !ok {
		return Cover{}, fmt.Errorf("not a JPEG, PNG or WebP image (%s)", mime)
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return Cover{}, fmt.Errorf("image header: %v", err)
	}
	if cfg.Width*cfg.Height > maxImagePixels {
		return Cover{}, errors.New("image larger than 100 megapixels")
	}
	sum := sha256.Sum256(data)
	return Cover{ID: "cv_" + hex.EncodeToString(sum[:16]), Ext: ext, MIME: mime, Width: cfg.Width, Height: cfg.Height}, nil
}

// AlbumCover is the SQL expression of an album's served cover id (alias a): the admin upload (REQ-ART-04), else the
// album provider's image (REQ-ART-01). ArtistCover is the same for an artist (alias ar).
const (
	AlbumCover  = "coalesce(a.upload_cover_id, a.art_cover_id)"
	ArtistCover = "coalesce(ar.upload_cover_id, ar.art_cover_id)"
)

// CoverPath is where a cover's source bytes live in the data directory: artwork/ holds what cannot be rebuilt from
// the cache (ADR-03 layout), and is backed up.
func CoverPath(dataDir, id, ext string) string {
	return filepath.Join(dataDir, "artwork", "albums", id+"."+ext)
}

// CacheDir is the rebuildable part of the data directory (renditions, transcodes); never backed up.
func CacheDir(dataDir string) string { return filepath.Join(dataDir, "cache") }
