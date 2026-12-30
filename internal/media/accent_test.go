package media

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Golden accent vectors (contract Appendix A).

const goldenDir = "../../testdata/accent-golden"

type goldenFixture struct {
	ID      string
	Cg32    string
	Reduced string
	Accent  struct {
		Kind             string
		Red, Green, Blue float64
		Hex              string
	}
}

func loadGolden(t *testing.T) []goldenFixture {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(goldenDir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct{ Fixtures []goldenFixture }
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	if len(m.Fixtures) < 44 {
		t.Fatalf("%d fixtures", len(m.Fixtures))
	}
	return m.Fixtures
}

// Check A: cg32 → sampler → selector gives the kind exactly and each channel within 1e-9.
func TestAccentGoldenSelection(t *testing.T) {
	for _, f := range loadGolden(t) {
		raw, err := os.ReadFile(filepath.Join(goldenDir, f.Cg32))
		if err != nil {
			t.Fatal(err)
		}
		px, err := Sample(raw)
		if err != nil {
			t.Fatal(err)
		}
		got := Select(px)
		w := f.Accent
		if got.Kind != w.Kind || math.Abs(got.R-w.Red) > 1e-9 || math.Abs(got.G-w.Green) > 1e-9 || math.Abs(got.B-w.Blue) > 1e-9 ||
			(w.Hex != "" && got.Hex() != w.Hex) {
			t.Errorf("%s: got %s %v %v %v %s, want %s %v %v %v %s", f.ID, got.Kind, got.R, got.G, got.B, got.Hex(), w.Kind,
				w.Red, w.Green, w.Blue, w.Hex)
		}
	}
}

// End to end on the fixture covers through ImageMagick (192 px shared decode + 32×32 box downsample):
// the kind and colour must match in at least 90 % (REQ-ACC-01's bar).
func TestAccentGoldenEndToEnd(t *testing.T) {
	tools := CheckTools(context.Background(), nil)
	if !tools.Magick.OK() {
		t.Skip("no ImageMagick")
	}
	r, err := NewRenderer(tools.Magick.Path, tools.Magick.Version, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Fixtures []struct {
			ID, Source string
			Accent     struct {
				Kind             string
				Hex              string
				Red, Green, Blue float64
			}
		}
	}
	b, _ := os.ReadFile(filepath.Join(goldenDir, "manifest.json"))
	json.Unmarshal(b, &m)
	n, same := 0, 0
	for _, f := range m.Fixtures {
		if f.Source == "" {
			continue
		}
		data, err := os.ReadFile(filepath.Join(goldenDir, f.Source))
		if err != nil {
			t.Fatal(err)
		}
		mime := "image/jpeg"
		if strings.HasSuffix(f.Source, ".png") {
			mime = "image/png"
		}
		got, err := r.ComputeAccent(context.Background(), mime, data)
		if err != nil {
			t.Fatalf("%s: %v", f.ID, err)
		}
		n++
		w := f.Accent
		// "The same accent": the same kind and each channel within 0.05 (13/255), which is not visible as a different
		// colour; exact bytes are not expected because the server decodes at full size, the vectors at a reduced size.
		if got.Kind == w.Kind && math.Abs(got.R-w.Red) <= 0.05 && math.Abs(got.G-w.Green) <= 0.05 && math.Abs(got.B-w.Blue) <= 0.05 {
			same++
		} else {
			t.Logf("%s: %s %s, reference %s %s", f.ID, got.Kind, got.Hex(), w.Kind, w.Hex)
		}
	}
	t.Logf("%d of %d covers give the reference accent", same, n)
	if n == 0 || same*10 < n*9 {
		t.Fatalf("only %d of %d match", same, n)
	}
}
