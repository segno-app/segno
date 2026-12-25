package media

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strconv"
)

// Window colours (contract §6.9, BP-ACC-04): segno-window-colors, the colours of a whole window painted from a cover.
// Input: the cover's original decoded to sRGB and fitted into 192 px, of that the middle square. This code is the
// reference for every client.

// WindowColorsVersion is the algorithm version of segno-window-colors. Any change to what it gives raises it.
const WindowColorsVersion = 1

// windowSide is the longest side of the picture the colours are counted in: another size has other colours.
const windowSide = 192

// windowDecodeArgs are the ImageMagick arguments of the decode; their hash is part of window_colors_for.
var (
	windowDecodeArgs        = "-profile %s -colorspace sRGB -filter Lanczos -resize " + strconv.Itoa(windowSide) + "x" + strconv.Itoa(windowSide) + "> -alpha on -depth 8"
	windowDecodeArgsVersion = argsVersion(windowDecodeArgs)
)

// WindowColors are the colours of a window: Scheme is "dark" or "light", the others are "#RRGGBB".
type WindowColors struct {
	Scheme string `json:"scheme"`
	Ground string `json:"ground"`
	Ink    string `json:"ink"`
	Accent string `json:"accent"`
}

// WindowColorsObject is the contract's WindowColors object (§6.9).
type WindowColorsObject struct {
	Algorithm string `json:"algorithm"`
	Version   int    `json:"version"`
	CoverID   string `json:"coverId,omitempty"` // absent only on the fallback of GET /server
	WindowColors
}

// NewWindowColorsObject is c's object for the cover ("" for none).
func NewWindowColorsObject(coverID string, c WindowColors) WindowColorsObject {
	return WindowColorsObject{"segno-window-colors", WindowColorsVersion, coverID, c}
}

// FallbackWindowColors is for windows without a cover (GET /server windowColors.fallback): a nearly black ground and the
// brand accent's text colour.
func FallbackWindowColors() WindowColorsObject {
	return NewWindowColorsObject("", WindowColors{"dark", "#16171A", "#F2F2F5", "#68BEC7"})
}

// ComputeWindowColors runs the whole pipeline on a cover's original bytes and returns the object as JSON.
func (r *Renderer) ComputeWindowColors(ctx context.Context, coverID, mime string, data []byte) (string, error) {
	rgba, w, h, err := r.decodeRGBA(ctx, mime, data, windowDecodeArgs)
	if err != nil {
		return "", err
	}
	c, err := WindowColorsOf(middleSquare(rgba, w, h))
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(NewWindowColorsObject(coverID, c))
	return string(b), err
}

// middleSquare is the middle square of a w × h RGBA8 picture.
func middleSquare(rgba []byte, w, h int) []byte {
	side := min(w, h)
	x, y := (w-side)/2, (h-side)/2
	out := make([]byte, 0, side*side*4)
	for row := y; row < y+side; row++ {
		out = append(out, rgba[(row*w+x)*4:(row*w+x+side)*4]...)
	}
	return out
}

// WindowColorsOf picks the colours from premultiplied RGBA8 pixels (§6.9). Pixels that are more than half transparent do
// not count; without any other there are no colours.
func WindowColorsOf(rgba []byte) (WindowColors, error) {
	type bin struct {
		sum [3]float64
		n   int
	}
	bins := make([]bin, 4096)
	total := 0
	for o := 0; o+3 < len(rgba); o += 4 {
		a := int(rgba[o+3])
		if a < 128 {
			continue
		}
		var c [3]int
		for k := range c {
			c[k] = min((int(rgba[o+k])*255+a/2)/a, 255)
		}
		b := &bins[c[0]>>4<<8|c[1]>>4<<4|c[2]>>4]
		for k := range c {
			b.sum[k] += float64(c[k]) / 255
		}
		b.n++
		total++
	}
	if total == 0 {
		return WindowColors{}, errors.New("no opaque pixels")
	}
	mean := func(b bin) (c [3]float64) {
		for k := range c {
			c[k] = b.sum[k] / float64(b.n)
		}
		return c
	}
	fullest := 0 // the first of equally full ones
	for i := range bins {
		if bins[i].n > bins[fullest].n {
			fullest = i
		}
	}

	main, white, black := mean(bins[fullest]), [3]float64{1, 1, 1}, [3]float64{}
	scheme, ground, ink := "light", mix(main, black, 0.045), mix(black, main, 0.1)
	if contrast(main, white) > contrast(main, black) {
		step := 0.02
		if relativeLuminance(main) < 0.02 {
			step = 0.035
		}
		scheme, ground, ink = "dark", mix(main, white, step), mix(white, main, 0.05)
	}

	accent, best := ink, 0.0
	for _, b := range bins {
		if b.n == 0 || b.n < total/70 {
			continue
		}
		c := mean(b)
		k := contrast(c, ground)
		if k < 1.7 {
			continue
		}
		chroma := max(c[0], c[1], c[2]) - min(c[0], c[1], c[2])
		if score := math.Pow(float64(b.n), 0.35) * min(k, 4) * (0.15 + chroma); score > best {
			accent, best = c, score
		}
	}
	for i := 0; i < 12 && contrast(accent, ground) < 3; i++ {
		accent = mix(accent, ink, 0.12)
	}
	return WindowColors{scheme, rgbHex(ground), rgbHex(ink), rgbHex(accent)}, nil
}

// contrast is the WCAG 2 contrast of two gamma-encoded sRGB colours, 1 to 21.
func contrast(a, b [3]float64) float64 {
	la, lb := relativeLuminance(a), relativeLuminance(b)
	return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
}

// mix is a + (b − a) · t per channel.
func mix(a, b [3]float64, t float64) (c [3]float64) {
	for k := range c {
		c[k] = a[k] + (b[k]-a[k])*t
	}
	return c
}
