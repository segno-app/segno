package media

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"segno/internal/synthlib"
)

func newTestTranscoder(t *testing.T) (*Transcoder, Source) {
	t.Helper()
	if testing.Short() {
		t.Skip("needs ffmpeg")
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	dir := t.TempDir()
	src := filepath.Join(dir, "long.flac")
	const samples = 44100 * 360 // six minutes: long enough that a transcode is still running while we look at it
	if err := synthlib.WriteFLAC(ctx, src, synthlib.Track{SampleRate: 44100, Samples: samples}); err != nil {
		t.Fatal(err)
	}
	settings, err := EncoderSettings(ctx, "ffmpeg", dir)
	if err != nil {
		t.Fatal(err)
	}
	tr, err := NewTranscoder(ctx, "ffmpeg", filepath.Join(dir, "transcodes"), settings, "", 1<<30, nil)
	if err != nil {
		t.Fatal(err)
	}
	job := OpusJob{Input: src, SampleRate: 44100, Channels: 2, Samples: samples, Bitrate: 128000}
	return tr, Source{Key: tr.Key("hash", 128000, 0, "", "", ""), Job: job, DurationMs: 360000}
}

// slowWriter reads like a client on a slow network.
type slowWriter struct{ bytes.Buffer }

func (w *slowWriter) Write(b []byte) (int, error) {
	time.Sleep(time.Millisecond)
	return w.Buffer.Write(b)
}

// Two readers of one running transcode get the same bytes as the cached file; ffmpeg does not wait for them (BP-TX-04).
func TestTranscodeTwoReaders(t *testing.T) {
	tr, src := newTestTranscoder(t)
	ctx := context.Background()
	a, err := tr.Stream(ctx, src)
	if err != nil || a == nil {
		t.Fatalf("first stream: %v %v", a, err)
	}
	b, err := tr.Stream(ctx, src)
	if err != nil || b == nil || b.j != a.j {
		t.Fatalf("second stream did not attach to the running job: %v", err)
	}
	if running, _, _ := tr.Running(src.Key); !running {
		t.Fatal("not running")
	}
	var wa, wb slowWriter
	done := make(chan error, 1)
	go func() { done <- b.Copy(ctx, &wb, func() {}); b.Close() }()
	if err := a.Copy(ctx, &wa, func() {}); err != nil {
		t.Fatal(err)
	}
	a.Close()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	f, release, ok := tr.OpenComplete(src.Key)
	if !ok {
		t.Fatal("no complete file")
	}
	defer release()
	full, _ := io.ReadAll(f)
	if !bytes.Equal(wa.Bytes(), full) || !bytes.Equal(wb.Bytes(), full) {
		t.Errorf("readers got %d and %d bytes, file has %d", wa.Len(), wb.Len(), len(full))
	}
	if n, err := OggOpusLength(bytes.NewReader(full)); err != nil || n != OpusSamples(44100*360, 44100) {
		t.Errorf("length %d (%v)", n, err)
	}
	if tl, err := tr.Stream(ctx, src); tl != nil || err != nil {
		t.Errorf("a complete key must not start a job: %v %v", tl, err)
	}
	if entries, _ := os.ReadDir(tr.Dir); len(entries) != 1 {
		t.Errorf("transcodes/ holds %d entries, want only the complete file", len(entries))
	}
}

// Both stream slots busy: a job without readers is cancelled for a new request; with readers, the request waits and
// gets ErrBusy (ADR-07).
func TestTranscodeSlots(t *testing.T) {
	tr, src := newTestTranscoder(t)
	StreamWait = 300 * time.Millisecond
	defer func() { StreamWait = 10 * time.Second }()
	ctx := context.Background()
	src1, src2, src3 := src, src, src
	src1.Key, src2.Key, src3.Key = "k1", "k2", "k3"
	a, err := tr.Stream(ctx, src1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := tr.Stream(ctx, src2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Stream(ctx, src3); err != ErrBusy {
		t.Fatalf("third stream with both slots read: %v, want ErrBusy", err)
	}
	aj := a.j
	a.Close() // k1 has no reader now
	c, err := tr.Stream(ctx, src3)
	if err != nil || c == nil {
		t.Fatalf("third stream after a reader left: %v", err)
	}
	<-aj.done
	if aj.err == nil {
		t.Error("the reader-less job was not cancelled")
	}
	if _, ok := tr.Size("k1"); ok {
		t.Error("a cancelled job left a complete file")
	}
	b.Close()
	c.Close()
	// The cancelled job's part file is gone.
	time.Sleep(50 * time.Millisecond)
	entries, _ := os.ReadDir(tr.Dir)
	for _, e := range entries {
		if filepath.Ext(e.Name()) == ".part" && len(e.Name()) > 2 && e.Name()[:2] == "k1" {
			t.Errorf("leftover %s", e.Name())
		}
	}
}

// The cache is trimmed to its limit, least recently used first, never a file being served (BP-TX-05).
func TestTranscodeTrim(t *testing.T) {
	tr, _ := newTestTranscoder(t)
	for i, k := range []string{"old", "served", "new"} {
		p := tr.final(k)
		os.WriteFile(p, make([]byte, 1000), 0o640)
		ts := time.Now().Add(time.Duration(i-10) * time.Minute)
		os.Chtimes(p, ts, ts)
	}
	f, release, _ := tr.OpenComplete("served") // also marks it recently used
	defer release()
	_ = f
	old := time.Now().Add(-time.Hour)
	os.Chtimes(tr.final("served"), old, old) // oldest, but open
	tr.LimitBytes = 2000
	tr.trim()
	_, okOld := tr.Size("old")
	_, okServed := tr.Size("served")
	_, okNew := tr.Size("new")
	if okOld || !okServed || !okNew {
		t.Errorf("after trim: old %v served %v new %v", okOld, okServed, okNew)
	}
}

func TestPickBitrate(t *testing.T) {
	for in, want := range map[string]int{"": 128000, "128000": 128000, "130000": 128000, "1000": 64000, "999999": 192000} {
		if got, err := PickBitrate(in); err != nil || got != want {
			t.Errorf("PickBitrate(%q) = %d, %v", in, got, err)
		}
	}
}

// A failed ffmpeg run reaches the reader as an error, never as a clean end (the handler then aborts the response).
func TestTranscodeFailure(t *testing.T) {
	tr, src := newTestTranscoder(t)
	ctx := context.Background()
	src.Job.Input = filepath.Join(t.TempDir(), "gone.flac")
	tl, err := tr.Stream(ctx, src)
	if err != nil || tl == nil {
		t.Fatalf("stream: %v", err)
	}
	defer tl.Close()
	if err := tl.Copy(ctx, io.Discard, func() {}); err == nil {
		t.Error("a failed transcode ended cleanly")
	}
	if _, ok := tr.Size(src.Key); ok {
		t.Error("a failed transcode left a complete file")
	}
	src.Job.OffsetMs = 1000
	out, err := tr.OffsetStream(ctx, src.Job)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, out); err == nil {
		t.Error("a failed offset transcode ended cleanly")
	}
	out.Close()
}
