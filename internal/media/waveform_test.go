package media

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"
)

// The PcmWaveform algorithm of contract §6.6 on hand-made PCM.
func TestWaveformBuckets(t *testing.T) {
	make2 := func() []byte {
		w := NewWaveform(400_000, 1000, 2) // F = 400 frames, 2 frames per bar
		var s []float32
		for i := 0; i < 400; i++ {
			v := float32(0.5)
			if i >= 200 {
				v = 1
			}
			s = append(s, v, -v) // both channels count, no phase cancellation
		}
		s = append(s, float32(math.NaN()), 7) // past F: bar 199; NaN → 0, 7 → 1
		w.Add(s)
		return w.Blob()
	}
	b := make2()
	if !bytes.Equal(b, make2()) {
		t.Fatal("identical PCM must give identical bytes")
	}
	if len(b) != WaveformBytes || binary.BigEndian.Uint32(b) != 2 || binary.BigEndian.Uint32(b[4:]) != 200 {
		t.Fatal("header")
	}
	bar := func(i int) float32 { return math.Float32frombits(binary.BigEndian.Uint32(b[8+4*i:])) }
	if bar(0) != 0.5 || bar(99) != 0.5 || bar(100) != 1 {
		t.Fatalf("bars %v %v %v", bar(0), bar(99), bar(100))
	}
	// Bar 199: 2 frames at 1.0 (4 samples) plus NaN→0 and 7→1: sqrt(5/6), normalised by the peak 1.
	if want := float32(math.Sqrt(5.0 / 6)); bar(199) != want {
		t.Fatalf("bar 199 = %v, want %v", bar(199), want)
	}
}
