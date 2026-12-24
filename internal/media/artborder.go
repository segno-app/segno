package media

import (
	"math"
	"sort"
	"strings"
)

// Scan borders (BP-COV-06): rips and scans often keep a thin strip of the scanner bed or the booklet's
// edge. Two tests on the <= 2048 px copy AssessArt decodes anyway, box-downsampled to <= 1000 px (checked on
// about 2,200 album covers):
//   - a sliver: an outer strip of 1..10 rows of the <= 1000 px copy that differs sharply from the artwork next to it
//     along most of the side, even when the strip itself is a gradient;
//   - a band: a run of flat rows in the edge colour that ends in a straight edge (searched up to 12 % deep).
//
// A sliver on any side (on all four too: a thin line all round counts), or bands up to 3 % wide on one to three sides,
// is a scan border. Bands on all four sides are an even design frame and do not count, nor is a band wider than 3 %
// (among those covers scan bands are <= 2.8 %, and design frames on two or three sides are 4-7 % wide). Album covers only: artist images are not calibrated.

type artRGB [3]float64

func artDist(a, b artRGB) float64 {
	return math.Sqrt((a[0]-b[0])*(a[0]-b[0]) + (a[1]-b[1])*(a[1]-b[1]) + (a[2]-b[2])*(a[2]-b[2]))
}

// artDownsample: the RGB buffer box-downsampled so the long side is at most n (never upscaled).
func artDownsample(d []byte, ch, w, h, n int) ([]artRGB, int, int) {
	tw, th := w, h
	if max(w, h) > n {
		s := float64(n) / float64(max(w, h))
		tw, th = max(1, int(math.Round(float64(w)*s))), max(1, int(math.Round(float64(h)*s)))
	}
	out := make([]artRGB, tw*th)
	for ty := 0; ty < th; ty++ {
		y0, y1 := ty*h/th, max((ty+1)*h/th, ty*h/th+1)
		for tx := 0; tx < tw; tx++ {
			x0, x1 := tx*w/tw, max((tx+1)*w/tw, tx*w/tw+1)
			var s artRGB
			for y := y0; y < y1; y++ {
				for x := x0; x < x1; x++ {
					for c := 0; c < 3; c++ {
						s[c] += float64(d[(y*w+x)*ch+min(c, ch-1)])
					}
				}
			}
			k := float64((y1 - y0) * (x1 - x0))
			out[ty*tw+tx] = artRGB{s[0] / k, s[1] / k, s[2] / k}
		}
	}
	return out, tw, th
}

// artSide: the image seen from one side (t, b, l, r): row(i) is the line i pixels in from that edge, depth the number
// of such lines.
type artSide struct {
	img  []artRGB
	w, h int
	side byte
}

func (s artSide) depth() int {
	if s.side == 't' || s.side == 'b' {
		return s.h
	}
	return s.w
}

// row i from the edge, cut to the part between lo and hi (fractions of its length).
func (s artSide) row(i int, lo, hi float64) []artRGB {
	m := s.w
	if s.side == 'l' || s.side == 'r' {
		m = s.h
	}
	a, b := int(float64(m)*lo), int(float64(m)*hi)
	out := make([]artRGB, 0, b-a)
	for j := a; j < b; j++ {
		var x, y int
		switch s.side {
		case 't':
			x, y = j, i
		case 'b':
			x, y = j, s.h-1-i
		case 'l':
			x, y = i, j
		case 'r':
			x, y = s.w-1-i, j
		}
		out = append(out, s.img[y*s.w+x])
	}
	return out
}

func artMedian(v []float64) float64 {
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

func artMedianRGB(row []artRGB) artRGB {
	var m artRGB
	v := make([]float64, len(row))
	for c := 0; c < 3; c++ {
		for i, p := range row {
			v[i] = p[c]
		}
		m[c] = artMedian(v)
	}
	return m
}

// artP90: the 90th percentile (linear, as numpy).
func artP90(v []float64) float64 {
	sort.Float64s(v)
	x := 0.9 * float64(len(v)-1)
	i := int(x)
	if i+1 >= len(v) {
		return v[len(v)-1]
	}
	return v[i] + (x-float64(i))*(v[i+1]-v[i])
}

// artBand: a run of flat rows close to the edge colour that stops along a straight line (detect_frames.py), as a
// fraction of the depth; 0 for none.
func artBand(s artSide) float64 {
	n := s.depth()
	ref := artMedianRGB(s.row(0, 0.03, 0.97))
	k := 0
	for i := 0; i < int(float64(n)*0.12); i++ {
		row := s.row(i, 0.03, 0.97)
		med := artMedianRGB(row)
		d := make([]float64, len(row))
		for j, p := range row {
			d[j] = artDist(p, med)
		}
		if artP90(d) > 16 || artDist(med, ref) > 30 {
			break
		}
		k = i + 1
	}
	if k == 0 {
		return 0
	}
	next := s.row(min(k+2, n-1), 0.03, 0.97)
	off := 0
	for _, p := range next {
		if artDist(p, ref) > 45 {
			off++
		}
	}
	if float64(off) >= 0.6*float64(len(next)) {
		return float64(k) / float64(n)
	}
	return 0
}

// artSliver: an outer strip of 1..10 rows whose last row differs sharply from the row after the next (the blur row
// skipped) along most of the side, with the strip's rows alike (detect_slivers.py).
func artSliver(s artSide) bool {
	if s.depth() < 12 {
		return false
	}
	frac := func(a, b []artRGB, far bool) float64 {
		c := 0
		for j := range a {
			if (artDist(a[j], b[j]) > 60) == far {
				c++
			}
		}
		return float64(c) / float64(len(a))
	}
	first := s.row(0, 0.05, 0.95)
	for k := 1; k <= 10; k++ {
		last := s.row(k-1, 0.05, 0.95)
		inner := 1.0
		if k > 1 {
			inner = frac(first, last, false)
		}
		if frac(last, s.row(k+1, 0.05, 0.95), true) >= 0.7 && inner >= 0.7 {
			return true
		}
	}
	return false
}

// artBorder measures the RGB buffer: the sides with a scan border ("" when it has none), e.g. "l,r".
func artBorder(d []byte, ch, w, h int) string {
	img, tw, th := artDownsample(d, ch, w, h, 1000)
	if min(tw, th) < 12 { // the callers skip strips anyway (aspect over 3:1)
		return ""
	}
	var slivers, bands []string
	wide := false
	for _, side := range []byte("tblr") {
		s := artSide{img, tw, th, side}
		if artSliver(s) {
			slivers = append(slivers, string(side))
		}
		if b := artBand(s); b > 0 {
			bands = append(bands, string(side))
			wide = wide || b > 0.03
		}
	}
	if len(slivers) > 0 {
		return strings.Join(slivers, ",")
	}
	if len(bands) >= 1 && len(bands) <= 3 && !wide {
		return strings.Join(bands, ",")
	}
	return ""
}
