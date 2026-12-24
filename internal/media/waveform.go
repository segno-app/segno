package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os/exec"
	"segno/internal/library"
	"strconv"
	"strings"
	"time"
)

// Waveforms (contract §6.6): the Android app's PcmWaveform over the original decoded to float PCM by ffmpeg, as the v2 blob.

const (
	WaveformVersion = library.WaveformVersion
	WaveformBars    = 200
	WaveformBytes   = 8 + 4*WaveformBars
)

// Waveform accumulates interleaved float PCM into 200 RMS buckets (§6.6 steps 2–5).
type Waveform struct {
	frames   int64 // F
	channels int
	energy   [WaveformBars]float64
	count    [WaveformBars]int64
	frame    int64 // index of the next frame
	sample   int   // channel of the next sample within the frame
}

// NewWaveform: F = max(1, floor(durationUs × sampleRate / 1e6)).
func NewWaveform(durationUs int64, sampleRate, channels int) *Waveform {
	f := max(int64(1), int64(math.Floor(float64(durationUs)*float64(sampleRate)/1e6)))
	return &Waveform{frames: f, channels: max(channels, 1)}
}

// Add feeds interleaved samples.
func (w *Waveform) Add(samples []float32) {
	for _, s := range samples {
		b := min(w.frame*WaveformBars/w.frames, WaveformBars-1)
		v := float64(s)
		if math.IsNaN(v) || math.IsInf(v, 0) {
			v = 0
		}
		v = min(max(v, -1), 1)
		w.energy[b] += float64(v * v) // the conversion keeps Go from fusing multiply-add (identical bytes on every CPU)
		w.count[b]++
		w.sample++
		if w.sample == w.channels {
			w.sample = 0
			w.frame++
		}
	}
}

// Blob is the 808-byte v2 encoding (§6.6 step 6: linear, normalised to the loudest bar).
func (w *Waveform) Blob() []byte {
	var rms [WaveformBars]float32
	var peak float32
	for b := range rms {
		if w.count[b] > 0 {
			rms[b] = float32(math.Sqrt(w.energy[b] / float64(w.count[b])))
		}
		peak = max(peak, rms[b])
	}
	out := make([]byte, WaveformBytes)
	binary.BigEndian.PutUint32(out[0:], WaveformVersion)
	binary.BigEndian.PutUint32(out[4:], WaveformBars)
	for b, v := range rms {
		if peak > 0 {
			v = min(max(v/peak, 0), 1)
		}
		binary.BigEndian.PutUint32(out[8+4*b:], math.Float32bits(v))
	}
	return out
}

// ErrUndecodable means ffmpeg could not decode the file (missing in a waveform batch, contract §6.6).
var ErrUndecodable = errors.New("undecodable")

// probeStream reads the decoded stream's sample rate and channel count and the container duration (µs, 0 if
// unknown) with ffprobe: the tags can differ from what ffmpeg decodes (DSD, HE-AAC).
func probeStream(ctx context.Context, ffprobe, path string) (rate, channels int, durationUs int64, err error) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "a:0", "-show_entries",
		"stream=sample_rate,channels:format=duration", "-of", "default=noprint_wrappers=1", path).Output()
	if err != nil {
		return 0, 0, 0, fmt.Errorf("%w: ffprobe: %v", ErrUndecodable, err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		k, v, _ := strings.Cut(strings.TrimSpace(line), "=")
		switch k {
		case "sample_rate":
			rate, _ = strconv.Atoi(v)
		case "channels":
			channels, _ = strconv.Atoi(v)
		case "duration":
			if f, err := strconv.ParseFloat(v, 64); err == nil {
				durationUs = int64(f * 1e6)
			}
		}
	}
	return rate, channels, durationUs, nil
}

// ComputeWaveform decodes path with ffmpeg to big-endian float32 at its native rate and channel count and returns the
// blob. F comes from the container's declared duration: for FLAC the exact sample count (sampleCount, at tagRate, as
// Android's extractor gives it), else ffprobe's duration, else fallbackMs.
func ComputeWaveform(ctx context.Context, ffmpeg, ffprobe, path string, sampleCount *int64, tagRate int, fallbackMs int64) ([]byte, error) {
	sampleRate, channels, durationUs, err := probeStream(ctx, ffprobe, path)
	if err != nil {
		return nil, err
	}
	if sampleRate <= 0 || channels <= 0 {
		return nil, fmt.Errorf("%w: no sample rate or channels", ErrUndecodable)
	}
	switch {
	case sampleCount != nil && tagRate == sampleRate:
		durationUs = *sampleCount * 1_000_000 / int64(sampleRate)
	case durationUs <= 0:
		durationUs = fallbackMs * 1000
	}
	ctx, cancel := context.WithTimeout(ctx, max(5*time.Minute, 2*time.Duration(durationUs)*time.Microsecond))
	defer cancel()
	cmd := exec.CommandContext(ctx, "nice", "-n", "10", ffmpeg, "-nostdin", "-v", "error", "-i", path, "-map", "0:a:0",
		"-f", "f32be", "-acodec", "pcm_f32be", "-")
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	w := NewWaveform(durationUs, sampleRate, channels)
	buf := make([]byte, 1<<16) // a multiple of 4: io.ReadFull never splits a sample except at the end
	samples := make([]float32, len(buf)/4)
	for {
		n, rerr := io.ReadFull(out, buf)
		k := n / 4
		for i := 0; i < k; i++ {
			samples[i] = math.Float32frombits(binary.BigEndian.Uint32(buf[4*i:]))
		}
		w.Add(samples[:k])
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			cmd.Process.Kill()
			cmd.Wait()
			return nil, rerr
		}
	}
	if err := cmd.Wait(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: ffmpeg: %v: %s", ErrUndecodable, err, strings.TrimSpace(stderr.String()))
	}
	if w.frame == 0 {
		return nil, fmt.Errorf("%w: no audio", ErrUndecodable)
	}
	return w.Blob(), nil
}
