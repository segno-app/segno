package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Cover renditions (contract §6.5, BP-COV-04): square-fitted (longest side = size, never upscaled), sRGB, WebP q80,
// by ImageMagick 7. A rendition is rendered from the source on its first request and kept on disk
// (covers/<id>/<size>.<renderer>.webp), instead of rendering every size of every cover after the scan: only the
// requested size, each straight from the source.

// CoverSizes are the rendition sizes offered (GET /server covers.sizes). A size added here needs no backfill: existing
// covers render it on its first request like any other rendition. A request for another size is served the next larger
// one (SnapCoverSize). 960 (BP-COV-07): the Mac's 380–400 pt detail heroes at 2× without decoding 1440.
var CoverSizes = []int{192, 472, 960, 1440}

// SnapCoverSize maps a requested size > 0 to the smallest offered size at least as large, or the largest one.
func SnapCoverSize(n int) int {
	for _, z := range CoverSizes {
		if n <= z {
			return z
		}
	}
	return CoverSizes[len(CoverSizes)-1]
}

// Renderer renders cover renditions with ImageMagick.
type Renderer struct {
	Magick  string // path of magick
	DataDir string
	// Version identifies the renderer (ImageMagick version and the arguments); it is part of the ETag and the file name,
	// so an ImageMagick upgrade renders new files.
	Version string

	profile string
	sem     chan struct{}
	mu      sync.Mutex
	running map[string]*renderJob
	failed  map[string]failure // renditions magick could not make, not retried for failRetry
}

type failure struct {
	err error
	at  time.Time
}

// failRetry is how long a failed rendition answers with its error instead of running magick again.
const failRetry = 10 * time.Minute

type renderJob struct {
	done chan struct{}
	err  error
}

// magickLimits go first on every ImageMagick command (BP-SEC-02): beyond them it works on disk, then fails.
var magickLimits = []string{"-limit", "memory", "512MiB", "-limit", "disk", "2GiB"}

// renderArgs: a source with transparency keeps it (WebP with alpha, so Segno's playlist pictures and
// transparent uploads are not flattened onto white); an opaque source has no alpha channel and stays plain lossy WebP.
// Part of the renderer version, so renditions flattened before are rendered again.
const renderArgs = "-auto-orient -profile %s -colorspace sRGB -resize %dx%d> -strip -quality 80 -define webp:alpha-quality=90"

// NewRenderer writes the sRGB target profile into the data directory and returns a renderer for magick (version as
// printed by the tool check).
func NewRenderer(magick, magickVersion, dataDir string) (*Renderer, error) {
	dir := filepath.Join(dataDir, "cache", "covers")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	profile := filepath.Join(dir, "srgb.icc")
	if err := os.WriteFile(profile, SRGBProfile(), 0o640); err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(magickVersion + "\x00" + renderArgs + "\x00webp"))
	return &Renderer{Magick: magick, DataDir: dataDir, Version: hex.EncodeToString(sum[:4]), profile: profile,
		sem: make(chan struct{}, max(2, runtime.NumCPU())), running: map[string]*renderJob{}, failed: map[string]failure{}}, nil
}

// ETag of a rendition: hash(cover id = source bytes, size, renderer version) (contract §6.5).
func (r *Renderer) ETag(coverID string, size int) string {
	sum := sha256.Sum256([]byte(coverID + "/" + strconv.Itoa(size) + "/webp/" + r.Version))
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// Path is where a rendition lives.
func (r *Renderer) Path(coverID string, size int) string {
	return filepath.Join(r.DataDir, "cache", "covers", coverID, fmt.Sprintf("%d.%s.webp", size, r.Version))
}

// Render returns the path of the rendition, rendering it from src (the source bytes, of type mime) if it does not exist
// yet. One render per rendition at a time (single-flight), at most one per CPU at once.
func (r *Renderer) Render(ctx context.Context, coverID, mime string, src func() ([]byte, error), size int) (string, error) {
	out := r.Path(coverID, size)
	if _, err := os.Stat(out); err == nil {
		return out, nil
	}
	r.mu.Lock()
	if f, ok := r.failed[out]; ok && time.Since(f.at) < failRetry {
		r.mu.Unlock()
		return "", f.err
	}
	j := r.running[out]
	if j == nil {
		j = &renderJob{done: make(chan struct{})}
		r.running[out] = j
		r.mu.Unlock()
		go func() {
			j.err = r.render(coverID, mime, src, size, out)
			r.mu.Lock()
			delete(r.running, out)
			if j.err != nil {
				r.failed[out] = failure{j.err, time.Now()}
			}
			r.mu.Unlock()
			close(j.done)
		}()
	} else {
		r.mu.Unlock()
	}
	select {
	case <-j.done:
		return out, j.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (r *Renderer) render(coverID, mime string, src func() ([]byte, error), size int, out string) error {
	r.sem <- struct{}{}
	defer func() { <-r.sem }()
	if err := r.ensureProfile(); err != nil {
		return err
	}
	data, err := src()
	if err != nil {
		return err
	}
	coder := map[string]string{"image/jpeg": "jpeg", "image/png": "png", "image/webp": "webp"}[mime]
	if coder == "" {
		return fmt.Errorf("cover %s: unsupported type %s", coverID, mime)
	}
	args := append(append([]string{"10", r.Magick}, magickLimits...), coder+":-")
	args = append(args, strings.Fields(fmt.Sprintf(renderArgs, r.profile, size, size))...)
	args = append(args, "webp:-")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nice", append([]string{"-n"}, args...)...)
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	img, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("magick: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o750); err != nil {
		return err
	}
	tmp := out + ".tmp"
	if err := os.WriteFile(tmp, img, 0o640); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}

// ensureProfile recreates the sRGB target profile when cache/ was deleted (ADR-03: it may be at any time).
func (r *Renderer) ensureProfile() error {
	if _, err := os.Stat(r.profile); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(r.profile), 0o750); err != nil {
		return err
	}
	return os.WriteFile(r.profile, SRGBProfile(), 0o640)
}
