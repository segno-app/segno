package media

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// Sized renditions keep a source's transparency (transparent playlist pictures and uploads are not
// flattened onto white); an opaque source stays an opaque rendition.
func TestRenditionKeepsAlpha(t *testing.T) {
	tools := CheckTools(context.Background(), nil)
	if !tools.Magick.OK() {
		t.Skip("no ImageMagick")
	}
	dir := t.TempDir()
	r, err := NewRenderer(tools.Magick.Path, tools.Magick.Version, dir)
	if err != nil {
		t.Fatal(err)
	}
	src := func(args ...string) []byte {
		out, err := exec.Command(tools.Magick.Path, append(args, "png:-")...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	// A red square in the middle of a transparent canvas, and an opaque one.
	clear := src("-size", "600x600", "xc:none", "-fill", "red", "-draw", "rectangle 200,200 400,400")
	opaque := src("-size", "600x600", "xc:red")
	corner := func(path string) string {
		out, err := exec.Command(tools.Magick.Path, path, "-format", "%[fx:p{0,0}.a]", "info:").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out))
	}
	for _, c := range []struct {
		id    string
		data  []byte
		alpha string
	}{{"pg_clear", clear, "0"}, {"up_clear", clear, "0"}, {"up_opaque", opaque, "1"}} {
		for _, size := range []int{192, 472} {
			path, err := r.Render(context.Background(), c.id, "image/png", func() ([]byte, error) { return c.data, nil }, size)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := os.ReadFile(path)
			if string(b[8:12]) != "WEBP" {
				t.Fatalf("%s %d: not WebP", c.id, size)
			}
			if a := corner(path); a != c.alpha {
				t.Errorf("%s %d: corner alpha %s, want %s", c.id, size, a, c.alpha)
			}
		}
	}
}

// The rendition ETag holds the renderer version: a new renderer (other arguments or ImageMagick) misses conditional
// requests for renditions made by the old one.
func TestRenditionETagVersion(t *testing.T) {
	a, b := &Renderer{Version: "aaaa"}, &Renderer{Version: "bbbb"}
	if a.ETag("cv_1", 192) == b.ETag("cv_1", 192) || a.ETag("cv_1", 192) == a.ETag("cv_1", 472) {
		t.Fatal("rendition ETag ignores the renderer version or the size")
	}
}
