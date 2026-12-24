package media

import (
	"fmt"
	"math"
	"strconv"
)

// Accent palette (contract §6.7, BP-ACC-02, segno-artwork-accent v2): everything a client paints from a cover's colour,
// so the apps cannot drift. Input is the accent rounded to 8-bit hex (the served "color") and its kind; the palette is a pure
// function of the two. onAccent goes by color, and grey covers take a near-white fill (BP-ACC-03).

// Palette is the v2 fields of an Accent object.
type Palette struct {
	Raw         string   `json:"raw"`
	Text        string   `json:"text"`
	OnAccent    string   `json:"onAccent"`
	WashOpacity float64  `json:"washOpacity"`
	Backdrop    Backdrop `json:"backdrop"`
}

// Backdrop is the backdrop glow's colour and strength factor.
type Backdrop struct {
	Color    string  `json:"color"`
	Strength float64 `json:"strength"`
}

// Palette constants (the reference formula, steps 2–8).
const (
	rawMinL, rawMaxL = 0.62, 0.70
	rawMaxC          = 0.13
	textL, textMaxC  = 0.75, 0.11
	textChromaFactor = 1.1
	gamutStep        = 0.002
	onAccentLight    = "#FFFFFF"
	washOpacity      = 0.16
	// BP-ACC-03, the Android app's AccentRoles.kt: grey covers fill at
	// OKLab L 0.88 (chroma cap 0.10), text at L 0.77 (cap 0.12); the glyph is black at 82 % alpha when the fill's
	// relative luminance is above 0.46, else white.
	greyFillL, greyFillMaxC = 0.88, 0.10
	greyTextL, greyTextMaxC = 0.77, 0.12
	onAccentDarkMinY        = 0.46
	onAccentDarkAlpha       = 0.82
)

// PaletteOf computes the palette of an accent colour (#RRGGBB) of kind (chromatic, tintedNeutral, neutral; brand and
// anything else count as chromatic, as the brand colour does in the reference). BP-ACC-03: onAccent goes by the colour
// the Android app filled its buttons with (color, not raw), and grey covers (neutral, tintedNeutral) take its near-white
// fill and light grey text.
func PaletteOf(hex, kind string) (Palette, error) {
	rgb, err := parseHex(hex)
	if err != nil {
		return Palette{}, err
	}
	l, c, h := rgbToOKLCH(rgb)
	fill, raw, text := rgb, [3]float64{}, [3]float64{} // fill: what the Android app painted its buttons with
	if kind == "neutral" || kind == "tintedNeutral" {
		fill = inGamut(greyFillL, min(c, greyFillMaxC), h)
		raw, text = fill, inGamut(greyTextL, min(c, greyTextMaxC), h)
	} else {
		rawL, rawC := min(max(l, rawMinL), rawMaxL), min(c, rawMaxC)
		raw, text = inGamut(rawL, rawC, h), inGamut(textL, min(textChromaFactor*rawC, textMaxC), h)
	}
	glow, k := backdropClamp(rgb, kind)
	return Palette{rgbHex(raw), rgbHex(text), onAccent(fill, raw), washOpacity, Backdrop{rgbHex(glow), k}}, nil
}

// onAccent is the Android app's glyph on fill: white, or black at 82 % alpha when the fill's relative luminance is above
// 0.46, served as the opaque colour that gives on raw, the fill the clients paint it on.
func onAccent(fill, raw [3]float64) string {
	if relativeLuminance(fill) <= onAccentDarkMinY {
		return onAccentLight
	}
	a := 1 - onAccentDarkAlpha
	return rgbHex([3]float64{raw[0] * a, raw[1] * a, raw[2] * a})
}

// relativeLuminance is the WCAG relative luminance of a gamma-encoded sRGB colour.
func relativeLuminance(c [3]float64) float64 {
	return 0.2126*linearized(c[0]) + 0.7152*linearized(c[1]) + 0.0722*linearized(c[2])
}

// backdropClamp tones the backdrop down in HSB, hue kept: the glow colour and its strength.
func backdropClamp(rgb [3]float64, kind string) ([3]float64, float64) {
	h, s, v := rgbToHSV(rgb)
	if kind == "chromatic" && s < 0.12 {
		kind = "neutral"
	}
	var k float64
	switch kind {
	case "tintedNeutral":
		s, v, k = min(s, 0.22), 0.60, 0.7
	case "neutral":
		s, v, k = min(s, 0.04), 0.60, 0.5 // min keeps a pure grey grey (no invented hue)
	default: // chromatic and the brand colour
		k = 1.0
		if v < 0.25 {
			k = 0.6
		}
		s, v = min(s, 0.55), min(max(v, 0.50), 0.70)
	}
	return hsvToRGB(h, s, v), k
}

func parseHex(s string) ([3]float64, error) {
	var out [3]float64
	if len(s) != 7 || s[0] != '#' {
		return out, fmt.Errorf("colour %q: want #RRGGBB", s)
	}
	for i := range out {
		n, err := strconv.ParseUint(s[1+2*i:3+2*i], 16, 8)
		if err != nil {
			return out, fmt.Errorf("colour %q: %v", s, err)
		}
		out[i] = float64(n) / 255
	}
	return out, nil
}

// rgbHex rounds to 8 bits per channel (Python's round: half to even, as the reference).
func rgbHex(c [3]float64) string {
	b := func(v float64) int { return int(math.RoundToEven(min(max(v, 0), 1) * 255)) }
	return fmt.Sprintf("#%02X%02X%02X", b(c[0]), b(c[1]), b(c[2]))
}

func rgbToOKLCH(rgb [3]float64) (l, c, h float64) {
	r, g, b := linearized(rgb[0]), linearized(rgb[1]), linearized(rgb[2])
	lc := math.Cbrt(0.4122214708*r + 0.5363325363*g + 0.0514459929*b)
	mc := math.Cbrt(0.2119034982*r + 0.6806995451*g + 0.1073969566*b)
	sc := math.Cbrt(0.0883024619*r + 0.2817188376*g + 0.6299787005*b)
	l = 0.2104542553*lc + 0.7936177850*mc - 0.0040720468*sc
	a := 1.9779984951*lc - 2.4285922050*mc + 0.4505937099*sc
	bb := 0.0259040371*lc + 0.7827717662*mc - 0.8086757660*sc
	h = math.Mod(math.Atan2(bb, a)*180/math.Pi+360, 360)
	return l, math.Hypot(a, bb), h
}

// oklchToRGB returns the gamma-encoded sRGB colour (negative linear values as 0) and whether the linear colour is
// inside sRGB (with the reference's 1e-4 tolerance).
func oklchToRGB(l, c, h float64) ([3]float64, bool) {
	a, b := c*math.Cos(h*math.Pi/180), c*math.Sin(h*math.Pi/180)
	lc := l + 0.3963377774*a + 0.2158037573*b
	mc := l - 0.1055613458*a - 0.0638541728*b
	sc := l - 0.0894841775*a - 1.2914855480*b
	lc, mc, sc = lc*lc*lc, mc*mc*mc, sc*sc*sc
	lin := [3]float64{
		4.0767416621*lc - 3.3077115913*mc + 0.2309699292*sc,
		-1.2684380046*lc + 2.6097574011*mc - 0.3413193965*sc,
		-0.0041960863*lc - 0.7034186147*mc + 1.7076147010*sc,
	}
	var out [3]float64
	ok := true
	for i, v := range lin {
		if v > 0 {
			out[i] = encoded(v)
		}
		ok = ok && v >= -1e-4 && v <= 1+1e-4
	}
	return out, ok
}

// inGamut lowers the chroma in steps (lightness and hue kept) until the colour fits sRGB (step 4).
func inGamut(l, c, h float64) [3]float64 {
	for ; c > 0; c -= gamutStep {
		if rgb, ok := oklchToRGB(l, c, h); ok {
			return rgb
		}
	}
	rgb, _ := oklchToRGB(l, 0, h)
	return rgb
}

func rgbToHSV(c [3]float64) (h, s, v float64) {
	r, g, b := c[0], c[1], c[2]
	mx, mn := max(r, g, b), min(r, g, b)
	v = mx
	if mx == mn {
		return 0, 0, v
	}
	s = (mx - mn) / mx
	rc, gc, bc := (mx-r)/(mx-mn), (mx-g)/(mx-mn), (mx-b)/(mx-mn)
	switch {
	case r == mx:
		h = bc - gc
	case g == mx:
		h = 2 + rc - bc
	default:
		h = 4 + gc - rc
	}
	// Python's (h/6.0) % 1.0, exactly: math.Mod(h/6+1, 1) differs in the last bit
	if h = h / 6; h < 0 {
		h += 1
	}
	return h, s, v
}

// hsvToRGB is Python's colorsys.hsv_to_rgb (h in [0, 1)).
func hsvToRGB(h, s, v float64) [3]float64 {
	if s == 0 {
		return [3]float64{v, v, v}
	}
	i := int(h * 6)
	// The float64 conversions stop Go fusing multiply-adds (FMA on arm64): the clamps put channels on .5 rounding
	// boundaries, so one ulp would change the hex between an ARM and an x86 machine.
	f := float64(h*6) - float64(i)
	p, q, t := v*(1-s), v*(1-float64(s*f)), v*(1-float64(s*(1-f)))
	switch i % 6 {
	case 0:
		return [3]float64{v, t, p}
	case 1:
		return [3]float64{q, v, p}
	case 2:
		return [3]float64{p, v, t}
	case 3:
		return [3]float64{p, q, v}
	case 4:
		return [3]float64{t, p, v}
	}
	return [3]float64{v, p, q}
}
