package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os/exec"
	"testing"
)

type area struct {
	c color.NRGBA
	n int
}

// painted is a picture of these areas as premultiplied RGBA8.
func painted(areas ...area) (out []byte) {
	for _, a := range areas {
		p := color.RGBAModel.Convert(a.c).(color.RGBA)
		for range a.n {
			out = append(out, p.R, p.G, p.B, p.A)
		}
	}
	return out
}

func rgb(v uint32) color.NRGBA { return color.NRGBA{uint8(v >> 16), uint8(v >> 8), uint8(v), 255} }

// BP-ACC-04: the colours of pictures with known areas.
func TestWindowColorsGolden(t *testing.T) {
	clear := color.NRGBA{255, 0, 0, 100}
	for name, g := range map[string]struct {
		px   []byte
		want WindowColors
	}{
		// One colour: the accent is the ink.
		"grey":  {painted(area{rgb(0x808080), 1000}), WindowColors{"light", "#7A7A7A", "#0D0D0D", "#0D0D0D"}},
		"black": {painted(area{rgb(0x000000), 1000}), WindowColors{"dark", "#090909", "#F2F2F2", "#F2F2F2"}},
		"white": {painted(area{rgb(0xFFFFFF), 1000}), WindowColors{"light", "#F4F4F4", "#1A1A1A", "#1A1A1A"}},
		// The vivid orange wins over the more frequent grey.
		"vivid": {painted(area{rgb(0x1A242E), 700}, area{rgb(0x909090), 200}, area{rgb(0xE0763C), 100}),
			WindowColors{"dark", "#222C35", "#F4F4F5", "#E0763C"}},
		// 13 pixels of 1000 are under 1/70 (14), so the orange does not count.
		"too few": {painted(area{rgb(0x1A242E), 987}, area{rgb(0xE0763C), 13}),
			WindowColors{"dark", "#222C35", "#F4F4F5", "#F4F4F5"}},
		// Pixels more than half transparent do not count, whatever their number.
		"transparent": {painted(area{clear, 5000}, area{rgb(0xFFFFFF), 1000}), WindowColors{"light", "#F4F4F4", "#1A1A1A", "#1A1A1A"}},
	} {
		got, err := WindowColorsOf(g.px)
		if err != nil || got != g.want {
			t.Errorf("%s: %+v %v, want %+v", name, got, err, g.want)
		}
	}
	// An accent too close to the ground is mixed with the ink until it has 3 : 1.
	got, _ := WindowColorsOf(painted(area{rgb(0x202020), 800}, area{rgb(0xA04040), 200}))
	a, _ := parseHex(got.Accent)
	g, _ := parseHex(got.Ground)
	if k := contrast(a, g); k < 2.95 || k > 4 || got.Accent == got.Ink {
		t.Errorf("accent %s on %s: contrast %.2f", got.Accent, got.Ground, k)
	}
	if _, err := WindowColorsOf(painted(area{clear, 10})); err == nil {
		t.Error("a transparent picture has colours")
	}
}

// Only the middle square counts: the green side strips of a wide picture do not.
func TestWindowColorsPipeline(t *testing.T) {
	magick, err := exec.LookPath("magick")
	if err != nil {
		t.Skip("no ImageMagick 7")
	}
	r, err := NewRenderer(magick, "test", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	im := image.NewNRGBA(image.Rect(0, 0, 1200, 300))
	for y := range 300 {
		for x := range 1200 {
			c := rgb(0x20C020)
			if x >= 400 && x < 800 {
				c = rgb(0xFFFFFF)
			}
			im.Set(x, y, c)
		}
	}
	var b bytes.Buffer
	png.Encode(&b, im)
	js, err := r.ComputeWindowColors(context.Background(), "cv_1", "image/png", b.Bytes())
	want := `{"algorithm":"segno-window-colors","version":1,"coverId":"cv_1","scheme":"light","ground":"#F4F4F4","ink":"#1A1A1A","accent":"#1A1A1A"}`
	if err != nil || js != want {
		t.Fatalf("%s %v", js, err)
	}
	if _, err := r.ComputeWindowColors(context.Background(), "cv_2", "image/png", []byte("no picture")); err == nil {
		t.Fatal("no error for a broken picture")
	}
}
