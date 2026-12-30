package media

import (
	"context"
	"os/exec"
	"path/filepath"
	"testing"
)

// Artwork scoring: a clean image beats its fake upscale and its halftone print; a grey silhouette is a placeholder, a
// colourful image is not (the calibration of the measurement itself is not tested here).
func TestAssessArt(t *testing.T) {
	magick, err := exec.LookPath("magick")
	if err != nil {
		t.Skip("no ImageMagick")
	}
	ctx := context.Background()
	dir := t.TempDir()
	mk := func(name string, args ...string) string {
		p := filepath.Join(dir, name)
		if out, err := exec.Command(magick, append(args, p)...).CombinedOutput(); err != nil {
			t.Fatalf("%s: %v %s", name, err, out)
		}
		return p
	}
	// A detailed "cover": plasma noise is rich in fine detail at every scale.
	clean := mk("clean.png", "-seed", "7", "-size", "800x800", "plasma:fractal", "-blur", "0x0.6")
	up := mk("up.png", clean, "-resize", "200x200", "-resize", "2400x2400")
	halftone := mk("ht.png", clean, "-resize", "2400x2400", "-colorspace", "gray", "-ordered-dither", "h8x8o")
	noisy := mk("noisy.png", clean, "-attenuate", "0.6", "+noise", "Gaussian")
	// Above 1000 px: a clean 1600 px cover beats its 1000 px version, an 800 px image blown
	// up to 1600 px does not.
	big := mk("big.png", "-seed", "7", "-size", "1600x1600", "plasma:fractal", "-blur", "0x0.6")
	k1000 := mk("k1000.png", big, "-resize", "1000x1000")
	up1600 := mk("up1600.png", big, "-resize", "800x800", "-resize", "1600x1600")
	tiny := mk("tiny.png", "-size", "4x4", "xc:red")
	if _, err := AssessArt(ctx, magick, tiny); err == nil {
		t.Error("a 4x4 image was judged")
	}
	ph := mk("ph.png", "-size", "600x600", "xc:#e6e6e6", "-fill", "#bdbdbd", "-draw", "circle 300,230 300,330", "-draw", "ellipse 300,520 170,140 180,360")
	score := map[string]ArtQuality{}
	for name, p := range map[string]string{"clean": clean, "up": up, "halftone": halftone, "ph": ph, "noisy": noisy,
		"big": big, "k1000": k1000, "up1600": up1600} {
		q, err := AssessArt(ctx, magick, p)
		if err != nil {
			t.Fatal(name, err)
		}
		score[name] = q
		t.Logf("%s: %dx%d eff %.0f halftone %.2f placeholder %v score %.1f", name, q.W, q.H, q.Eff, q.Halftone, q.Placeholder, q.Score())
	}
	if score["up"].Score() >= score["clean"].Score() {
		t.Error("a 200 px image blown up to 2400 px beats the clean 800 px one")
	}
	if score["halftone"].Score() >= score["clean"].Score() {
		t.Error("a halftone print beats the clean image")
	}
	if score["big"].Score() <= score["k1000"].Score() {
		t.Error("a clean 1600 px image does not beat its 1000 px version")
	}
	if score["up1600"].Score() >= score["k1000"].Score() {
		t.Error("an 800 px image blown up to 1600 px beats the clean 1000 px one")
	}
	if score["noisy"].Eff < 600 {
		t.Errorf("grain read as an upscale: eff %.0f", score["noisy"].Eff)
	}
	if !score["ph"].Placeholder || score["clean"].Placeholder {
		t.Errorf("placeholder: silhouette %v, clean %v", score["ph"].Placeholder, score["clean"].Placeholder)
	}
	// Single-invocation info:- header also reports JPEG quality accurately.
	jpg := mk("q65.jpg", clean, "-quality", "65")
	jq, err := AssessArt(ctx, magick, jpg)
	if err != nil || jq.W != 800 || jq.H != 800 || jq.JPEGQ != 65 {
		t.Errorf("jpeg q65: got %+v err %v", jq, err)
	}
}

// The cap: measured images score up to ScoreCap px, unmeasured ones up to 1000 px; a halftone scan at
// the cap stays below a clean 600 px image.
func TestArtScoreCap(t *testing.T) {
	sq := func(n int, eff, ht float64) float64 { return ArtQuality{W: n, H: n, Eff: eff, Halftone: ht}.Score() }
	if !(sq(1400, 1400, 0) > sq(1000, 1000, 0) && sq(2000, 2000, 0) > sq(1400, 1400, 0)) {
		t.Error("larger clean images do not score higher above 1000 px")
	}
	if sq(4000, 4000, 0) != sq(ScoreCap, ScoreCap, 0) {
		t.Error("no cap at ScoreCap")
	}
	if sq(4000, 0, 0) != sq(1000, 1000, 0) {
		t.Error("an unmeasured image scores above 1000 px")
	}
	if sq(4000, 4000, HalftoneScan) >= sq(600, 600, 0) {
		t.Error("a halftone scan beats a clean 600 px image")
	}
}

// Scan borders (BP-COV-06) on synthetic RGB buffers: a thin sliver and thin bands on one to three sides are borders
// (on the right sides); an even frame on all four sides, a band wider than 3 % (both designs) and a plain image are
// not. Sizes above 1000 px go through the downsample; widths are given at 1000 px.
func TestArtBorder(t *testing.T) {
	// "artwork": a smooth diagonal colour gradient with mid-tone values (no flat edge rows).
	art := func(x, y int) [3]byte { return [3]byte{byte(60 + (x+y)/20), byte(90 + x/12), byte(140 - y/12)} }
	type px func(x, y, w, h int) [3]byte
	frame := func(px1000 int, sides string) px {
		return func(x, y, w, h int) [3]byte {
			n := px1000 * max(w, h) / 1000
			in := map[byte]bool{'t': y < n, 'b': y >= h-n, 'l': x < n, 'r': x >= w-n}
			for _, s := range []byte(sides) {
				if in[s] {
					return [3]byte{245, 245, 245}
				}
			}
			return art(x*1000/max(w, h), y*1000/max(w, h))
		}
	}
	// a 2 px gradient sliver on the right side (not flat: it runs dark to light along the side)
	sliver := func(x, y, w, h int) [3]byte {
		if x >= w-2*max(w, h)/1000 {
			v := byte(200 + y*50/h)
			return [3]byte{v, v, v}
		}
		return art(x*1000/max(w, h), y*1000/max(w, h))
	}
	for _, c := range []struct {
		name string
		w, h int
		px   px
		want string
	}{
		{"plain", 1000, 1000, frame(0, ""), ""},
		{"sliver right", 1000, 1000, sliver, "r"},
		{"sliver right, 2048 px", 2048, 2048, sliver, "r"},
		{"band left", 1000, 1000, frame(20, "l"), "l"},
		{"band left, 2000x3000", 2000, 3000, frame(20, "l"), "l"},
		{"bands top and bottom", 1000, 1000, frame(20, "tb"), "t,b"},
		{"bands on three sides at 3 %", 1000, 1000, frame(30, "tbl"), "t,b,l"},
		{"bands on three sides at 3.1 % (design)", 1000, 1000, frame(31, "tbl"), ""},
		{"even frame (design)", 1000, 1000, frame(20, "tblr"), ""},
		{"thin line all round", 1000, 1000, frame(3, "tblr"), "t,b,l,r"},
	} {
		d := make([]byte, c.w*c.h*3)
		for y := 0; y < c.h; y++ {
			for x := 0; x < c.w; x++ {
				p := c.px(x, y, c.w, c.h)
				copy(d[(y*c.w+x)*3:], p[:])
			}
		}
		if got := artBorder(d, 3, c.w, c.h); got != c.want {
			t.Errorf("%s: border %q, want %q", c.name, got, c.want)
		}
	}
}

// The border factor: a bordered cover loses to a clean one of the same size and to the Devin Townsend "Physicist"
// case (iTunes 1500 px with a border vs tracker 736 px clean, the reason for 0.6), and a 1000 px one with a border
// still stays above lowScore.
func TestArtScoreBorder(t *testing.T) {
	clean := ArtQuality{W: 1400, H: 1400, Eff: 1400}
	bordered := clean
	bordered.Border = "l,r"
	if got, want := bordered.Score(), clean.Score()*BorderFactor; got != want {
		t.Errorf("bordered score %.1f, want %.1f", got, want)
	}
	itunes := ArtQuality{W: 1500, H: 1500, Eff: 1500, Border: "r"}
	if tracker := (ArtQuality{W: 736, H: 736, Eff: 736}); itunes.Score() >= tracker.Score() {
		t.Errorf("bordered 1500 px scores %.0f, not below clean 736 px %.0f", itunes.Score(), tracker.Score())
	}
	if big := (ArtQuality{W: 1000, H: 1000, Eff: 1000, Border: "t"}); big.Score() < lowScore {
		t.Errorf("a 1000 px cover with a border scores %.0f, below lowScore", big.Score())
	}
}

// lowScore is the score below which an image counts as low quality. A sharp square image of 300 px scores 150, 500 px
// 200, 830 px and more 250.
const lowScore = 150
