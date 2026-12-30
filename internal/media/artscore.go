package media

import (
	"bytes"
	"context"
	"fmt"
	"math"
	"math/cmplx"
	"os/exec"
	"sort"
	"strconv"
	"strings"
)

// Artwork candidate scoring: several providers deliver a candidate each; Segno keeps the best. The measurement:
// effective resolution from the spectral cliff of a <= 2048 px copy (fake upscales lose), a halftone peak on a 512 px
// native crop (booklet scans lose), and a placeholder test on a 64x64 copy (Deezer's grey "no picture" icon is not a
// picture).
// One magick decode per candidate, no new dependency.

type ArtQuality struct {
	W, H, JPEGQ            int
	Eff                    float64 // effective short edge (px), <= nominal
	Halftone               float64 // log10 peak-to-ring-median of the native-resolution spectrum
	Placeholder            bool
	Border                 string // sides with a scan border, e.g. "l,r"; "" for none (BP-COV-06)
	ModeLuma               float64
	ChromaP95, Mode2, Edge float64
}

func artPNM(b []byte) (w, h, ch int, data, rest []byte, err error) {
	var f []string
	i := 0
	for len(f) < 4 {
		for i < len(b) && (b[i] == ' ' || b[i] == '\n' || b[i] == '\r' || b[i] == '\t') {
			i++
		}
		if i < len(b) && b[i] == '#' {
			for i < len(b) && b[i] != '\n' {
				i++
			}
			continue
		}
		j := i
		for j < len(b) && !(b[j] == ' ' || b[j] == '\n' || b[j] == '\r' || b[j] == '\t') {
			j++
		}
		if j == i {
			return 0, 0, 0, nil, nil, fmt.Errorf("short header")
		}
		f = append(f, string(b[i:j]))
		i = j
	}
	i++
	ch = map[string]int{"P5": 1, "P6": 3}[f[0]]
	w, _ = strconv.Atoi(f[1])
	h, _ = strconv.Atoi(f[2])
	n := w * h * ch
	if ch == 0 || len(b)-i < n {
		return 0, 0, 0, nil, nil, fmt.Errorf("bad pnm")
	}
	return w, h, ch, b[i : i+n], b[i+n:], nil
}

func artLuma(d []byte, ch int) []float64 {
	n := len(d) / ch
	y := make([]float64, n)
	for i := 0; i < n; i++ {
		if ch == 1 {
			y[i] = float64(d[i])
		} else {
			y[i] = 0.2126*float64(d[3*i]) + 0.7152*float64(d[3*i+1]) + 0.0722*float64(d[3*i+2])
		}
	}
	return y
}

func artFFT(a []complex128) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for size := 2; size <= n; size <<= 1 {
		wl := cmplx.Exp(complex(0, -2*math.Pi/float64(size)))
		for i := 0; i < n; i += size {
			w := complex(1, 0)
			for k := 0; k < size/2; k++ {
				u, v := a[i+k], a[i+k+size/2]*w
				a[i+k], a[i+k+size/2] = u+v, u-v
				w *= wl
			}
		}
	}
}

// power: 2D power spectrum of the m×m tile at (ox, oy), Hann-windowed, mean removed; accumulated into acc.
func artPower(p []float64, w, ox, oy, m int, acc []float64, a, col []complex128, win []float64) {
	mean := 0.0
	for y := 0; y < m; y++ {
		for x := 0; x < m; x++ {
			mean += p[(oy+y)*w+ox+x]
		}
	}
	mean /= float64(m * m)
	for y := 0; y < m; y++ {
		for x := 0; x < m; x++ {
			a[y*m+x] = complex((p[(oy+y)*w+ox+x]-mean)*win[x]*win[y], 0)
		}
	}
	for y := 0; y < m; y++ {
		artFFT(a[y*m : (y+1)*m])
	}
	for x := 0; x < m; x++ {
		for y := 0; y < m; y++ {
			col[y] = a[y*m+x]
		}
		artFFT(col)
		for y := 0; y < m; y++ {
			c := col[y]
			acc[y*m+x] += real(c)*real(c) + imag(c)*imag(c)
		}
	}
}

func artHann(m int) []float64 {
	win := make([]float64, m)
	for i := range win {
		win[i] = 0.5 - 0.5*math.Cos(2*math.Pi*(float64(i)+0.5)/float64(m))
	}
	return win
}

func artRadius(x, y, m int) (u, v, r int) {
	u, v = x, y
	if u > m/2 {
		u -= m
	}
	if v > m/2 {
		v -= m
	}
	return u, v, int(math.Round(math.Hypot(float64(u), float64(v))))
}

// spectrum: Welch average of m×m tiles (m = 256, or less for small images); radial mean power.
func artSpectrum(p []float64, w, h int) ([]float64, int) {
	m := 256
	for m > min(w, h) {
		m /= 2
	}
	acc := make([]float64, m*m)
	a, col, win := make([]complex128, m*m), make([]complex128, m), artHann(m)
	nx, ny := w/m, h/m
	for ty := 0; ty < ny; ty++ {
		for tx := 0; tx < nx; tx++ {
			artPower(p, w, (w-nx*m)/2+tx*m, (h-ny*m)/2+ty*m, m, acc, a, col, win)
		}
	}
	P, cnt := make([]float64, m/2+1), make([]float64, m/2+1)
	for y := 0; y < m; y++ {
		for x := 0; x < m; x++ {
			if _, _, r := artRadius(x, y, m); r <= m/2 {
				P[r] += acc[y*m+x]
				cnt[r]++
			}
		}
	}
	for r := range P {
		P[r] /= cnt[r]
	}
	return P, m
}

// effective: the frequency where the spectrum falls off a cliff (more than 1.5 decades below the power one octave
// lower), as a short edge in buffer pixels; n when there is no cliff.
func artEffective(P []float64, m, n int) float64 {
	sm := func(i int) float64 {
		s, c := 0.0, 0.0
		for k := max(1, i-3); k <= min(m/2, i+3); k++ {
			s += P[k]
			c++
		}
		return s/c + 1e-12
	}
	// An upscale of a small image ends in a flat floor (8-bit quantisation, interpolation): both i and i/2 can sit in
	// it, which reads as "no cliff". Start below the floor when it covers more than the top 15 % of the bands.
	// Only a floor far below the low frequencies (quantisation level) counts; grain and noise sit higher.
	start, top := m/2, math.Log10(sm(m/2))
	for start > 8 && math.Abs(math.Log10(sm(start-1))-top) < 0.15 {
		start--
	}
	if start > m/2*85/100 || math.Log10(sm(8))-top < 3 {
		start = m / 2
	}
	for i := start; i > 8; i-- {
		if math.Log10(sm(i))-math.Log10(sm(i/2)) > -1.5 {
			if f := float64(i) / float64(m); f < 0.45 {
				return 2 * f * float64(n)
			}
			return float64(n)
		}
	}
	return 16 / float64(m) * float64(n)
}

// halftone: strongest isolated peak of the native-resolution crop (off the axes and the 8-px JPEG grid).
func artHalftone(p []float64, w, h int) float64 {
	m := 512
	for m > min(w, h) {
		m /= 2
	}
	acc := make([]float64, m*m)
	artPower(p, w, (w-m)/2, (h-m)/2, m, acc, make([]complex128, m*m), make([]complex128, m), artHann(m))
	rings := make([][]float64, m/2+1)
	for y := 0; y < m; y++ {
		for x := 0; x < m; x++ {
			if _, _, r := artRadius(x, y, m); r <= m/2 {
				rings[r] = append(rings[r], acc[y*m+x])
			}
		}
	}
	med := make([]float64, len(rings))
	for r, ps := range rings {
		if len(ps) > 0 {
			sort.Float64s(ps)
			med[r] = ps[len(ps)/2]
		}
	}
	best, g := 1.0, m/8
	for y := 0; y < m; y++ {
		for x := 0; x < m; x++ {
			u, v, r := artRadius(x, y, m)
			f := float64(r) / float64(m)
			u, v = max(u, -u), max(v, -v)
			if f < 0.08 || f > 0.47 || u <= 2 || v <= 2 || (u%g <= 1 || u%g >= g-1) && (v%g <= 1 || v%g >= g-1) {
				continue
			}
			best = max(best, acc[y*m+x]/(med[r]+1e-12))
		}
	}
	return math.Log10(best)
}

// AssessArt measures one candidate image: metadata, a 512 px native centre crop (halftone), and a <= 2048 px copy
// (effective resolution, placeholder, scan border), all from one ImageMagick decode.
func AssessArt(ctx context.Context, magick, file string) (ArtQuality, error) {
	var q ArtQuality
	args := append([]string{magick}, magickLimits...)
	args = append(args, file+"[0]",
		"-format", "%w|%h|%Q|%m|%[orientation]\n", "-write", "info:-",
		"-auto-orient", "-colorspace", "sRGB", "-background", "white", "-alpha", "remove", "-alpha", "off",
		"(", "+clone", "-gravity", "center", "-crop", "512x512+0+0", "+repage", "-colorspace", "gray", "-type", "Grayscale", ")",
		"(", "-clone", "0", "-resize", "2048x2048^>", "-type", "TrueColor", ")",
		"-delete", "0", "-depth", "8", "-format", "", "pnm:-")
	if nice, err := exec.LookPath("nice"); err == nil { // in the background, like the cover renditions
		args = append([]string{nice, "-n", "10"}, args...)
	}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return q, fmt.Errorf("%v %s", err, errb.String())
	}
	infoLine, pnmData, ok := bytes.Cut(out.Bytes(), []byte{'\n'})
	if !ok {
		return q, fmt.Errorf("missing metadata header")
	}
	cw, chh, cc, cd, rest, err := artPNM(pnmData)
	if err != nil {
		return q, err
	}
	bw, bh, bc, bd, _, err := artPNM(rest)
	if err != nil {
		return q, err
	}
	// Tiny images (a few pixels on a side) are not artwork, and the measurements need room (a 4x4 image
	// would panic).
	if min(cw, chh, bw, bh) < 16 {
		return q, fmt.Errorf("image too small to judge (%dx%d)", bw, bh)
	}
	f := strings.Split(string(infoLine), "|")
	if len(f) < 5 {
		return q, fmt.Errorf("bad metadata header %q", infoLine)
	}
	q.W, _ = strconv.Atoi(f[0])
	q.H, _ = strconv.Atoi(f[1])
	if f[3] == "JPEG" {
		q.JPEGQ, _ = strconv.Atoi(f[2])
	}
	if o := f[4]; o == "LeftTop" || o == "RightTop" || o == "RightBottom" || o == "LeftBottom" {
		q.W, q.H = q.H, q.W
	}
	y := artLuma(bd, bc)
	n := min(bw, bh)
	P, m := artSpectrum(y, bw, bh)
	// a cliff at f cycles per buffer pixel = detail of an image 2·f·n pixels wide; no cliff = the nominal size.
	q.Eff = float64(min(q.W, q.H))
	if e := artEffective(P, m, n); e < float64(n) {
		q.Eff = min(q.Eff, e)
	}
	q.Halftone = artHalftone(artLuma(cd, cc), cw, chh)
	artPlaceholder(bd, bc, bw, bh, &q)
	q.Border = artBorder(bd, bc, bw, bh)
	return q, nil
}

// placeholder features on a 64×64 box-downsampled copy.
func artPlaceholder(d []byte, ch, w, h int, q *ArtQuality) {
	const s = 64
	var sum [s * s][3]float64
	var cnt [s * s]float64
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			k := (y*s/h)*s + x*s/w // images under 64 px: cells left empty are skipped below
			for c := 0; c < 3; c++ {
				sum[k][c] += float64(d[(y*w+x)*ch+min(c, ch-1)])
			}
			cnt[k]++
		}
	}
	var hist [64]float64
	lum := make([]float64, s*s)
	cr := make([]float64, s*s)
	for k := range sum {
		if cnt[k] == 0 {
			sum[k], cnt[k] = sum[max(k-1, 0)], max(cnt[max(k-1, 0)], 1)
		}
		r, g, b := sum[k][0]/cnt[k], sum[k][1]/cnt[k], sum[k][2]/cnt[k]
		cr[k] = max(r, g, b) - min(r, g, b)
		lum[k] = 0.2126*r + 0.7152*g + 0.0722*b
		hist[min(63, int(lum[k]/4))]++
	}
	sort.Float64s(cr)
	q.ChromaP95 = cr[int(0.95*float64(len(cr)-1))]
	cov := func(k int) float64 {
		c := 0.0
		for d := -1; d <= 1; d++ {
			if k+d >= 0 && k+d < 64 {
				c += hist[k+d]
			}
		}
		return c
	}
	b1 := 0
	for k := range hist {
		if cov(k) > cov(b1) {
			b1 = k
		}
	}
	c2 := 0.0
	for k := range hist {
		if k < b1-2 || k > b1+2 {
			c2 = max(c2, cov(k))
		}
	}
	q.Mode2 = (cov(b1) + c2) / float64(s*s)
	e := 0
	for y := 0; y < s-1; y++ {
		for x := 0; x < s-1; x++ {
			i := y*s + x
			if math.Abs(lum[i+1]-lum[i]) > 6 || math.Abs(lum[i+s]-lum[i]) > 6 {
				e++
			}
		}
	}
	q.Edge = float64(e) / float64((s-1)*(s-1))
	q.ModeLuma = float64(b1*4 + 2)
	q.Placeholder = q.ChromaP95 <= 16 && q.Mode2 >= 0.85 && q.Edge <= 0.15 && q.ModeLuma >= 160
}

// Score ranks candidates of the same item: coverfetch's resolution reward on the effective short edge, aspect and
// JPEG quality, times 0.65 for a halftone scan and BorderFactor (0.6) for a scan border
// (BP-COV-06). Placeholders score 0. Only meaningful between candidates.
//
// The reward stops at ScoreCap px of effective short edge (scans are detected, so a
// clean 1400 px cover beats a clean 1000 px one on score). The effective resolution is measured on a <= 2048 px copy,
// so an upscale is only caught below that; an unmeasured image (no ImageMagick, or too big to measure) keeps the
// 1000 px cap. The halftone factor is 0.65 so a 2000 px scan still loses to a clean 600 px cover.
func (q ArtQuality) Score() float64 {
	if q.Placeholder || q.W <= 0 || q.H <= 0 {
		return 0
	}
	short, long := float64(min(q.W, q.H)), float64(max(q.W, q.H))
	e := min(short, 1000)
	if q.Eff > 0 {
		e = min(short, q.Eff, ScoreCap)
	}
	s := 400 * e / (e + 500) * (short / long) * (short / long)
	if q.JPEGQ > 0 && q.JPEGQ < 80 {
		s *= 1 - 0.1*float64(80-q.JPEGQ)/80
	}
	if q.Halftone >= HalftoneScan {
		s *= 0.65
	}
	if q.Border != "" {
		s *= BorderFactor
	}
	return s
}
