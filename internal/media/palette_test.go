package media

import (
	"math"
	"regexp"
	"testing"
)

// Golden rows of the palette and three backdrop checks (BP-ACC-02); onAccent goes by the luminance of color, also for
// grey covers (BP-ACC-03).
func TestPaletteGolden(t *testing.T) {
	const white = "#FFFFFF"
	for _, g := range []struct {
		color, kind, raw, text, onAccent, backdrop string
		k                                          float64
	}{
		{"#9B8354", "chromatic", "#9B8354", "#C6AA75", white, "#9B8354", 1.0},
		{"#C74A47", "chromatic", "#C8635E", "#EC928B", white, "#B25350", 1.0},
		{"#356381", "chromatic", "#5E8CAC", "#80B5DA", white, "#3A6581", 1.0},
		{"#595E67", "tintedNeutral", "#D2D8E2", "#AFB4BF", "#262729", "#848C99", 0.7}, // grey: the Android app's fill
		{"#5D5D5D", "neutral", "#D7D7D7", "#B4B4B4", "#272727", "#999999", 0.5},
		{"#D0D0D0", "neutral", "#D7D7D7", "#B4B4B4", "#272727", "#999999", 0.5},
		{"#808080", "chromatic", "#868686", "#AEAEAE", white, "#999999", 0.5},     // only the backdrop counts it neutral
		{"#2B7A82", "brand", "#47949C", "#68BEC7", white, "#3A7B82", 1.0},         // the brand fallback counts as chromatic
		{"#E8D44A", "chromatic", "#B0A02E", "#BDB059", "#201D08", "#B2A650", 1.0}, // black 82 % on raw
		{"#E6AA3C", "chromatic", "#CA932E", "#D4A558", white, "#B29050", 1.0},     // luminance 0.4590: white
		{"#E6AB3C", "chromatic", "#C9942D", "#D3A658", "#241B08", "#B29050", 1.0}, // luminance 0.4628: dark
		{"#729423", "chromatic", "", "", white, "#7C9443", 1.0},
		{"#565E6B", "tintedNeutral", "", "", "#25272A", "#7B8699", 0.7},
		{"#AE6D9B", "chromatic", "", "", white, "#AE6D9B", 1.0},
		{"#000333", "chromatic", "", "", white, "#393D80", 0.6}, // on a rounding boundary: must stay bit-exact
	} {
		p, err := PaletteOf(g.color, g.kind)
		if err != nil {
			t.Fatal(err)
		}
		if g.raw != "" && (p.Raw != g.raw || p.Text != g.text) {
			t.Errorf("%s %s: raw %s text %s, want %s %s", g.color, g.kind, p.Raw, p.Text, g.raw, g.text)
		}
		if p.Backdrop.Color != g.backdrop || p.Backdrop.Strength != g.k {
			t.Errorf("%s %s: backdrop %+v, want %s %v", g.color, g.kind, p.Backdrop, g.backdrop, g.k)
		}
		if p.OnAccent != g.onAccent || p.WashOpacity != 0.16 {
			t.Errorf("%s: onAccent %s wash %v", g.color, p.OnAccent, p.WashOpacity)
		}
	}
	if _, err := PaletteOf("#12345", "neutral"); err == nil {
		t.Error("a bad colour is not an error")
	}
}

// Every output is valid hex, text contrast on the window base #090B0D is at least 7:1, and grey inputs stay grey
// (R = G = B ± 1), over the whole sRGB cube in steps of 5 (a superset of every accent the selector can give).
func TestPaletteSweep(t *testing.T) {
	hex := regexp.MustCompile(`^#[0-9A-F]{6}$`)
	base, _ := parseHex("#090B0D")
	worst := 100.0
	for r := 0; r <= 255; r += 5 {
		for g := 0; g <= 255; g += 5 {
			for b := 0; b <= 255; b += 5 {
				in := rgbHex([3]float64{float64(r) / 255, float64(g) / 255, float64(b) / 255})
				for _, kind := range []string{"chromatic", "tintedNeutral", "neutral"} {
					p, err := PaletteOf(in, kind)
					if err != nil {
						t.Fatal(err)
					}
					for _, c := range []string{p.Raw, p.Text, p.OnAccent, p.Backdrop.Color} {
						if !hex.MatchString(c) {
							t.Fatalf("%s %s: bad hex %q", in, kind, c)
						}
					}
					text, _ := parseHex(p.Text)
					worst = min(worst, contrast(text, base))
					if r == g && g == b {
						for _, c := range []string{p.Raw, p.Text, p.Backdrop.Color} {
							if !grey(c) {
								t.Errorf("grey %s %s gives %s (%+v)", in, kind, c, p)
							}
						}
					}
				}
			}
		}
	}
	if worst < 7 {
		t.Errorf("worst text contrast on #090B0D %.2f:1, want >= 7:1", worst)
	}
	t.Logf("worst text contrast %.2f:1", worst)
}

func grey(c string) bool {
	v, _ := parseHex(c)
	return math.Abs(v[0]-v[1])*255 <= 1.01 && math.Abs(v[1]-v[2])*255 <= 1.01 && math.Abs(v[0]-v[2])*255 <= 1.01
}

func contrast(a, b [3]float64) float64 {
	la, lb := relativeLuminance(a), relativeLuminance(b)
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}
