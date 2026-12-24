package media

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// TestGaplessAAC: an AAC (M4A) source gives an Opus output of exactly ceil(n × 48000 / rate) samples. Debian's ffmpeg
// 7.1 does not trim AAC end padding by itself (4–11 ms too long without MP4Samples).
func TestGaplessAAC(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for _, tc := range []struct {
		samples int64
		exact   bool // movie timescale = sample rate; ffmpeg's default (1000) rounds the edit to milliseconds
	}{{441001, true}, {352807, true}, {529213, false}} {
		name := fmt.Sprintf("%d_%v", tc.samples, tc.exact)
		t.Run(name, func(t *testing.T) {
			src := filepath.Join(dir, name+".m4a")
			args := []string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100",
				"-af", fmt.Sprintf("atrim=end_sample=%d", tc.samples), "-ac", "2", "-c:a", "aac", "-b:a", "128k"}
			if tc.exact {
				args = append(args, "-movie_timescale", "44100")
			}
			if out, err := exec.CommandContext(ctx, "ffmpeg", append(args, src)...).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			n, err := MP4Samples(src, 44100)
			if err != nil {
				t.Fatal(err)
			}
			if d := n - tc.samples; tc.exact && d != 0 || d < -23 || d > 23 {
				t.Fatalf("MP4Samples = %d, want %d", n, tc.samples)
			}
			dst := filepath.Join(dir, name+".opus")
			if out, err := exec.CommandContext(ctx, "ffmpeg", OpusArgs(OpusJob{Input: src, SampleRate: 44100, Channels: 2,
				Samples: n, Bitrate: 128000}, dst)...).CombinedOutput(); err != nil {
				t.Fatalf("transcode: %v: %s", err, out)
			}
			f, err := os.Open(dst)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if got, err := OggOpusLength(f); err != nil || got != OpusSamples(n, 44100) {
				t.Errorf("Ogg length = %d (%v), want %d", got, err, OpusSamples(n, 44100))
			}
		})
	}
}

// TestMP4SamplesITunSMPB: the iTunSMPB original length wins over the edit list.
func TestMP4SamplesITunSMPB(t *testing.T) {
	box := func(typ string, parts ...[]byte) []byte {
		var p []byte
		for _, x := range parts {
			p = append(p, x...)
		}
		b := binary.BigEndian.AppendUint32(nil, uint32(8+len(p)))
		return append(append(b, typ...), p...)
	}
	u32 := func(vs ...uint32) []byte {
		var b []byte
		for _, v := range vs {
			b = binary.BigEndian.AppendUint32(b, v)
		}
		return b
	}
	hdhd := u32(0, 0, 0, 44100, 441000+2112+1024) // version/flags, created, modified, timescale, duration
	trak := box("trak",
		box("edts", box("elst", u32(0, 1, 441000, 2112, 1<<16))),
		box("mdia", box("mdhd", hdhd), box("hdlr", u32(0, 0), []byte("soun"))))
	smpb := " 00000000 00000840 000001CA 000000000006BAA9 00000000"
	ilst := box("ilst", box("----", box("mean", u32(0), []byte("com.apple.iTunes")), box("name", u32(0), []byte("iTunSMPB")),
		box("data", u32(1, 0), []byte(smpb))))
	moov := box("moov", box("mvhd", u32(0, 0, 0, 1000, 10000)), trak,
		box("udta", box("meta", u32(0), box("hdlr", u32(0, 0), []byte("mdir")), ilst)))
	p := filepath.Join(t.TempDir(), "a.m4a")
	if err := os.WriteFile(p, append(box("ftyp", []byte("M4A "), u32(0)), moov...), 0o600); err != nil {
		t.Fatal(err)
	}
	if n, err := MP4Samples(p, 44100); err != nil || n != 0x6BAA9 {
		t.Fatalf("MP4Samples = %d (%v), want %d", n, err, 0x6BAA9)
	}
}
