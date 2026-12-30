package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Accent colours (contract §6.7, REQ-ACC-01): segno-artwork-accent. This code is the reference for every
// client; the golden selection vectors (Appendix A) pin Select. Input: ImageMagick decodes the original once to
// 192×192 sRGB (shared with WindowColors, ICC honoured) and Go box-downsamples to 32×32.

// AccentVersion is the algorithm version of segno-artwork-accent: 2 adds the palette (BP-ACC-02, palette.go); the
// colour and kind are v1's. Any change to what the selector or the palette gives raises it: the worker finds the accents to
// compute anew by this number only.
const AccentVersion = 2

// Pixel is ArtworkPixel: un-premultiplied sRGB components and alpha in [0, 1].
type Pixel struct{ R, G, B, A float64 }

// Accent is the selector's result: Kind and the sRGB colour (unrounded).
type Accent struct {
	Kind    string
	R, G, B float64
}

// Hex is the colour rounded to 8 bits, "#RRGGBB".
func (a Accent) Hex() string {
	c := func(v float64) int { return int(math.Round(min(max(v, 0), 1) * 255)) }
	return fmt.Sprintf("#%02X%02X%02X", c(a.R), c(a.G), c(a.B))
}

// brandFallback is ArtworkColor.fallback (the client uses its own brand colour for kind brand).
var brandFallback = Accent{"brand", 43.0 / 255, 122.0 / 255, 130.0 / 255}

// downsample32 box-downsamples premultiplied RGBA8 (width × height) to 32×32 premultiplied RGBA8 (4096 bytes).
func downsample32(rgba []byte, width, height int) []byte {
	out := make([]byte, 32*32*4)
	for ty := range 32 {
		y0 := ty * height / 32
		y1 := max((ty+1)*height/32, y0+1)
		for tx := range 32 {
			x0 := tx * width / 32
			x1 := max((tx+1)*width/32, x0+1)
			var sum [4]int
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					o := (y*width + x) * 4
					for c := range 4 {
						sum[c] += int(rgba[o+c])
					}
				}
			}
			n := (y1 - y0) * (x1 - x0)
			o := (ty*32 + tx) * 4
			for c := range 4 {
				out[o+c] = byte((sum[c] + n/2) / n)
			}
		}
	}
	return out
}

// Sample is the byte-to-pixel part of ArtworkAccentExtraction.accent: 32×32 premultiplied RGBA8 → 1024 pixels.
func Sample(bytes []byte) ([]Pixel, error) {
	if len(bytes) != 32*32*4 {
		return nil, errors.New("expected 32×32 RGBA8 bytes")
	}
	px := make([]Pixel, 0, 1024)
	for o := 0; o < len(bytes); o += 4 {
		alpha := float64(bytes[o+3]) / 255
		if alpha <= 0 {
			px = append(px, Pixel{})
			continue
		}
		ch := func(i int) float64 { return min(1, float64(bytes[o+i])/255/alpha) }
		px = append(px, Pixel{ch(0), ch(1), ch(2), alpha})
	}
	return px, nil
}

type perceptual struct{ lightness, a, b, chroma, hue, alpha, visibility float64 }

func rgbToOKLab(r, g, b float64) (l, a, bb float64) {
	red, green, blue := linearized(r), linearized(g), linearized(b)
	lr := math.Cbrt(0.4122214708*red + 0.5363325363*green + 0.0514459929*blue)
	mr := math.Cbrt(0.2119034982*red + 0.6806995451*green + 0.1073969566*blue)
	sr := math.Cbrt(0.0883024619*red + 0.2817188376*green + 0.6299787005*blue)
	return 0.2104542553*lr + 0.7936177850*mr - 0.0040720468*sr,
		1.9779984951*lr - 2.4285922050*mr + 0.4505937099*sr,
		0.0259040371*lr + 0.7827717662*mr - 0.8086757660*sr
}

func oklabToLinearRGB(lightness, a, b float64) (r, g, bb float64) {
	lr := lightness + 0.3963377774*a + 0.2158037573*b
	mr := lightness - 0.1055613458*a - 0.0638541728*b
	sr := lightness - 0.0894841775*a - 1.2914855480*b
	l, m, s := lr*lr*lr, mr*mr*mr, sr*sr*sr
	return 4.0767416621*l - 3.3077115913*m + 0.2309699292*s,
		-1.2684380046*l + 2.6097574011*m - 0.3413193965*s,
		-0.0041960863*l - 0.7034186147*m + 1.7076147010*s
}

func toPerceptual(p Pixel) (perceptual, bool) {
	if !(p.A > 0.01) {
		return perceptual{}, false
	}
	lightness, a, b := rgbToOKLab(p.R, p.G, p.B)
	chroma := math.Hypot(a, b)
	hue := math.Atan2(b, a) * 180 / math.Pi
	if hue < 0 {
		hue += 360
	}
	visibility := smoothstep(0.05, 0.18, lightness) * (1 - smoothstep(0.88, 0.98, lightness))
	return perceptual{lightness, a, b, chroma, hue, p.A, visibility}, true
}

type weighted struct{ value, weight float64 }

// weightedQuantile: Swift's sort is stable, so equal values keep their input order.
func weightedQuantile(values []weighted, q float64) float64 {
	ordered := make([]weighted, 0, len(values))
	for _, v := range values {
		if v.weight > 0 {
			ordered = append(ordered, v)
		}
	}
	if len(ordered) == 0 {
		return 0
	}
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].value < ordered[j].value })
	total := 0.0
	for _, v := range ordered {
		total += v.weight
	}
	target := total * min(max(q, 0), 1)
	cumulative := 0.0
	for _, v := range ordered {
		cumulative += v.weight
		if cumulative >= target {
			return v.value
		}
	}
	return ordered[len(ordered)-1].value
}

// Select is ArtworkAccentSelector.select.
func Select(source []Pixel) Accent {
	var pixels []perceptual
	for _, p := range source {
		if pp, ok := toPerceptual(p); ok {
			pixels = append(pixels, pp)
		}
	}
	if len(pixels) == 0 {
		return brandFallback
	}
	visibleArea := 0.0
	for _, p := range pixels {
		visibleArea += p.alpha * p.visibility
	}
	if !(visibleArea > 0) {
		return brandFallback
	}
	chromatic := 0.0
	for _, p := range pixels {
		if p.chroma >= 0.035 {
			chromatic += p.alpha * p.visibility
		}
	}
	chromaticCoverage := chromatic / visibleArea

	const bins = 36
	var histogram [bins]float64
	for _, p := range pixels {
		if p.chroma >= 0.025 && p.visibility > 0 {
			i := min(int(p.hue/360*bins), bins-1)
			histogram[i] += p.alpha * p.visibility * min(p.chroma/0.12, 1)
		}
	}
	kernel := [5]float64{0.25, 0.60, 1.0, 0.60, 0.25}
	var smoothed [bins]float64
	for i := range smoothed {
		sum := 0.0
		for k := range kernel {
			sum += histogram[(i+k-2+bins)%bins] * kernel[k]
		}
		smoothed[i] = sum
	}
	win := 0 // Swift's max(by:) keeps the first of equal maxima
	for i := 1; i < bins; i++ {
		if smoothed[win] < smoothed[i] {
			win = i
		}
	}
	center := (float64(win) + 0.5) * 360 / bins
	var family []perceptual
	support := 0.0
	for _, p := range pixels {
		if p.chroma >= 0.025 && circularDistance(p.hue, center) <= 30 {
			family = append(family, p)
			support += p.alpha * p.visibility
		}
	}
	familySupport := support / visibleArea

	if chromaticCoverage >= 0.12 && familySupport >= 0.12 && len(family) > 0 {
		var x, y float64
		ls := make([]weighted, len(family))
		cs := make([]weighted, len(family))
		for i, p := range family {
			w := p.alpha * p.visibility * min(p.chroma/0.12, 1)
			x += math.Cos(p.hue*math.Pi/180) * w
			y += math.Sin(p.hue*math.Pi/180) * w
			ls[i] = weighted{p.lightness, w}
			cs[i] = weighted{p.chroma, w}
		}
		hue := math.Atan2(y, x) * 180 / math.Pi
		if hue < 0 {
			hue += 360
		}
		l, c := weightedQuantile(ls, 0.50), weightedQuantile(cs, 0.60)
		col, ok := convertedColor(min(max(l, 0.48), 0.62), min(max(c, 0.07), 0.16), hue)
		if !ok {
			return brandFallback
		}
		col.Kind = "chromatic"
		return col
	}

	ws := make([]weighted, len(pixels))
	total, sumA, sumB := 0.0, 0.0, 0.0
	for i, p := range pixels {
		w := p.alpha * max(p.visibility, 0.15)
		ws[i] = weighted{p.lightness, w}
		total += w
	}
	if !(total > 0) {
		return brandFallback
	}
	l := weightedQuantile(ws, 0.50)
	for i, p := range pixels {
		sumA += p.a * ws[i].weight
	}
	for i, p := range pixels {
		sumB += p.b * ws[i].weight
	}
	avgA, avgB := sumA/total, sumB/total
	avgChroma := math.Hypot(avgA, avgB)
	hue := math.Atan2(avgB, avgA) * 180 / math.Pi
	if hue < 0 {
		hue += 360
	}
	tinted := avgChroma >= 0.012 || chromaticCoverage >= 0.08
	limit := 0.020
	if tinted {
		limit = 0.045
	}
	col, ok := convertedColor(min(max(l, 0.48), 0.62), min(avgChroma, limit), hue)
	if !ok {
		return brandFallback
	}
	col.Kind = "neutral"
	if tinted {
		col.Kind = "tintedNeutral"
	}
	return col
}

func convertedColor(lightness, chroma, hue float64) (Accent, bool) {
	rad := hue * math.Pi / 180
	components := func(scale float64) (float64, float64, float64) {
		r, g, b := oklabToLinearRGB(lightness, math.Cos(rad)*chroma*scale, math.Sin(rad)*chroma*scale)
		return encoded(r), encoded(g), encoded(b)
	}
	low, high := 0.0, 1.0
	r, g, b := components(0)
	for range 18 {
		scale := (low + high) / 2
		cr, cg, cb := components(scale)
		if cr >= 0 && cr <= 1 && cg >= 0 && cg <= 1 && cb >= 0 && cb <= 1 {
			r, g, b = cr, cg, cb
			low = scale
		} else {
			high = scale
		}
	}
	if math.IsNaN(r) || math.IsInf(r, 0) || math.IsNaN(g) || math.IsInf(g, 0) || math.IsNaN(b) || math.IsInf(b, 0) {
		return Accent{}, false
	}
	return Accent{R: min(max(r, 0), 1), G: min(max(g, 0), 1), B: min(max(b, 0), 1)}, true
}

func smoothstep(lower, upper, v float64) float64 {
	u := min(max((v-lower)/(upper-lower), 0), 1)
	return u * u * (3 - 2*u)
}

func circularDistance(a, b float64) float64 {
	d := math.Mod(math.Abs(a-b), 360)
	return min(d, 360-d)
}

func linearized(c float64) float64 {
	if c <= 0.04045 {
		return c / 12.92
	}
	return math.Pow((c+0.055)/1.055, 2.4)
}

func encoded(c float64) float64 {
	if c <= 0.0031308 {
		return 12.92 * c
	}
	return 1.055*math.Pow(c, 1/2.4) - 0.055
}

// colorDecodeArgs are the single ImageMagick decode shared by both accent and window colours (192 px Lanczos sRGB).
// Its hash is part of accent_for and window_colors_for, so changing it recomputes stale entries.
var (
	colorDecodeArgs        = "-profile %s -colorspace sRGB -filter Lanczos -resize " + strconv.Itoa(windowSide) + "x" + strconv.Itoa(windowSide) + "> -alpha on -depth 8"
	colorDecodeArgsVersion = argsVersion(colorDecodeArgs)
)

func argsVersion(args string) string {
	s := sha256.Sum256([]byte(args))
	return hex.EncodeToString(s[:4])
}

// DecodeRGBA decodes an image (its source bytes, of type mime) with ImageMagick to 192 px sRGB, ICC profile honoured,
// and returns premultiplied RGBA8 in memory-row order.
func (r *Renderer) DecodeRGBA(ctx context.Context, mime string, data []byte) ([]byte, int, int, error) {
	return r.decodeRGBA(ctx, mime, data, colorDecodeArgs)
}

// decodeRGBA is DecodeRGBA with the ImageMagick arguments dargs (%s is the profile path).
func (r *Renderer) decodeRGBA(ctx context.Context, mime string, data []byte, dargs string) ([]byte, int, int, error) {
	coder := map[string]string{"image/jpeg": "jpeg", "image/png": "png", "image/webp": "webp"}[mime]
	if coder == "" {
		return nil, 0, 0, fmt.Errorf("unsupported type %s", mime)
	}
	if err := r.ensureProfile(); err != nil {
		return nil, 0, 0, err
	}
	r.sem <- struct{}{} // shares the renditions' limit of one ImageMagick per CPU
	defer func() { <-r.sem }()
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	args := append([]string{"-n", "10", r.Magick}, magickLimits...)
	args = append(append(args, coder+":-"), strings.Fields(fmt.Sprintf(dargs, r.profile))...)
	cmd := exec.CommandContext(ctx, "nice", append(args, "pam:-")...)
	cmd.Stdin = bytes.NewReader(data)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, 0, 0, fmt.Errorf("magick: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	w, h, depth, pixels, err := parsePAM(out)
	if err != nil {
		return nil, 0, 0, err
	}
	rgba := make([]byte, w*h*4)
	for i := 0; i < w*h; i++ {
		var c [4]byte
		c[3] = 255
		copy(c[:], pixels[i*depth:i*depth+min(depth, 4)])
		if depth == 3 {
			c[3] = 255
		}
		a := int(c[3])
		for k := 0; k < 3; k++ {
			rgba[i*4+k] = byte((int(c[k])*a + 127) / 255) // premultiply as CG does
		}
		rgba[i*4+3] = c[3]
	}
	return rgba, w, h, nil
}

func parsePAM(b []byte) (w, h, depth int, pixels []byte, err error) {
	pos, maxval := 0, 0
	next := func() (string, bool) {
		i := bytes.IndexByte(b[pos:], '\n')
		if i < 0 {
			return "", false
		}
		line := string(b[pos : pos+i])
		pos += i + 1
		return strings.TrimSpace(line), true
	}
	if line, ok := next(); !ok || line != "P7" {
		return 0, 0, 0, nil, errors.New("not a PAM image")
	}
	for {
		line, ok := next()
		if !ok {
			return 0, 0, 0, nil, errors.New("PAM header")
		}
		if line == "ENDHDR" {
			break
		}
		f := strings.Fields(line)
		if len(f) == 2 {
			n, _ := strconv.Atoi(f[1])
			switch f[0] {
			case "WIDTH":
				w = n
			case "HEIGHT":
				h = n
			case "DEPTH":
				depth = n
			case "MAXVAL":
				maxval = n
			}
		}
	}
	if w <= 0 || h <= 0 || depth < 3 || depth > 4 || maxval != 255 || len(b)-pos < w*h*depth {
		return 0, 0, 0, nil, fmt.Errorf("PAM %dx%d depth %d maxval %d", w, h, depth, maxval)
	}
	return w, h, depth, b[pos : pos+w*h*depth], nil
}

// accentFromRGBA computes an Accent from premultiplied RGBA8 pixels (width × height).
func accentFromRGBA(rgba []byte, w, h int) (Accent, error) {
	if w <= 0 || h <= 0 || w*h*4 != len(rgba) {
		return Accent{}, errors.New("expected contiguous RGBA pixels with positive dimensions")
	}
	px, err := Sample(downsample32(rgba, w, h))
	if err != nil {
		return Accent{}, err
	}
	return Select(px), nil
}

// ComputeAccent runs the whole pipeline (§6.7) on a cover's original bytes.
func (r *Renderer) ComputeAccent(ctx context.Context, mime string, data []byte) (Accent, error) {
	rgba, w, h, err := r.DecodeRGBA(ctx, mime, data)
	if err != nil {
		return Accent{}, err
	}
	return accentFromRGBA(rgba, w, h)
}
