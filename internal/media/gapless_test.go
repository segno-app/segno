package media

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"segno/internal/library"
	"segno/internal/synthlib"
)

// TestGapless checks gapless transcoding (ADR-07): FLAC at 44.1, 48 and 96 kHz with awkward sample counts → Ogg Opus
// with exactly ceil(n × 48000 / rate) samples, checked twice: the Ogg end trim (granule − pre-skip, what players use)
// and the sample count ffmpeg decodes.
func TestGapless(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, tc := range []struct {
		rate, channels int
		samples        int64
	}{
		{44100, 2, 44100*3 + 1},  // 3 s + 1 sample: 132301 × 48000 / 44100 is not an integer
		{44100, 2, 16},           // the shortest FLAC block
		{44100, 1, 588*7 + 13},   // mono
		{48000, 2, 48000*2 + 17}, // no resampling
		{96000, 2, 96000*2 + 1},  // odd count at 96 kHz → .5 rounds up
		{88200, 2, 12345},
		{44100, 6, 44100 + 7}, // 5.1 → stereo downmix
	} {
		name := fmt.Sprintf("%dHz_%dch_%d", tc.rate, tc.channels, tc.samples)
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(dir, name+".flac")
			if err := synthlib.WriteFLAC(ctx, src, synthlib.Track{SampleRate: tc.rate, Channels: tc.channels, Samples: tc.samples}); err != nil {
				t.Fatal(err)
			}
			si, err := library.ReadStreamInfo(src)
			if err != nil {
				t.Fatal(err)
			}
			if si.TotalSamples != tc.samples || si.SampleRate != tc.rate {
				t.Fatalf("generated FLAC has %d samples at %d Hz", si.TotalSamples, si.SampleRate)
			}
			want := OpusSamples(si.TotalSamples, si.SampleRate)

			dst := filepath.Join(dir, name+".opus")
			args := OpusArgs(OpusJob{Input: src, SampleRate: si.SampleRate, Channels: si.Channels, Samples: si.TotalSamples,
				Bitrate: 128000, Title: "t", Artist: "a", Album: "b"}, dst)
			if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
				t.Fatalf("transcode: %v: %s", err, out)
			}

			f, err := os.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if got, err := OggOpusLength(f); err != nil || got != want {
				t.Errorf("Ogg length = %d (%v), want %d", got, err, want)
			}

			pcm, err := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-v", "error", "-i", dst,
				"-f", "s16le", "-ac", "1", "-ar", "48000", "-").Output()
			if err != nil {
				t.Fatal(err)
			}
			if got := int64(len(pcm) / 2); got != want {
				t.Errorf("decoded %d samples, want %d", got, want)
			}
		})
	}
}

// TestOpusDeterministic: the same input and arguments give the same bytes, so a transcode key names one file (ADR-07).
func TestOpusDeterministic(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	src := filepath.Join(dir, "in.flac")
	if err := synthlib.WriteFLAC(ctx, src, synthlib.Track{SampleRate: 44100, Samples: 30000}); err != nil {
		t.Fatal(err)
	}
	var outs [2][]byte
	for i := range outs {
		dst := filepath.Join(dir, fmt.Sprintf("%d.opus", i))
		args := OpusArgs(OpusJob{Input: src, SampleRate: 44100, Channels: 2, Samples: 30000, Bitrate: 96000}, dst)
		if out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		outs[i], _ = os.ReadFile(dst)
	}
	if !bytes.Equal(outs[0], outs[1]) {
		t.Fatal("two transcodes of the same input differ")
	}
}

func TestOpusSamples(t *testing.T) {
	for _, tc := range []struct {
		n    int64
		rate int
		want int64
	}{{44100, 44100, 48000}, {1, 44100, 2}, {96001, 96000, 48001}, {0, 44100, 0}, {147, 44100, 160}} {
		if got := OpusSamples(tc.n, tc.rate); got != tc.want {
			t.Errorf("OpusSamples(%d, %d) = %d, want %d", tc.n, tc.rate, got, tc.want)
		}
	}
}
