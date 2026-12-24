// Package synthlib builds synthetic music libraries for tests (ADR-12): short FLAC files made with ffmpeg, with chosen
// tags, plus sidecars (segno.json). Tests never use real music.
//
// It lives under internal/ rather than testdata/ because the go tool does not build packages inside testdata.
package synthlib

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

// Track is one audio file to generate.
type Track struct {
	File       string            // file name inside the album directory, e.g. "01 Intro.flac" or "CD2/01 x.flac"
	Tags       map[string]string // Vorbis comment name -> value; multi-value tags as several values joined by "\x00"
	SampleRate int               // default 44100
	Channels   int               // default 2
	Samples    int64             // per channel; default SampleRate/2 (0.5 s)
	Frequency  int               // sine frequency, default 440; vary it to make files with different content
}

// Album is one directory.
type Album struct {
	Dir        string // path relative to the library root
	Tracks     []Track
	Sidecar    map[string]any    // written as the sidecar when not nil
	RawSidecar []byte            // written verbatim as the sidecar when not nil (for broken files)
	Files      map[string][]byte // extra files (cover.jpg, junk) relative to Dir
}

// Build writes the albums below root. It needs ffmpeg on PATH.
func Build(ctx context.Context, root string, albums []Album) error {
	for _, a := range albums {
		dir := filepath.Join(root, a.Dir)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		for _, t := range a.Tracks {
			if err := WriteFLAC(ctx, filepath.Join(dir, t.File), t); err != nil {
				return err
			}
		}
		name := "segno.json"
		if a.Sidecar != nil {
			b, err := json.MarshalIndent(a.Sidecar, "", "  ")
			if err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
				return err
			}
		}
		if a.RawSidecar != nil {
			if err := os.WriteFile(filepath.Join(dir, name), a.RawSidecar, 0o644); err != nil {
				return err
			}
		}
		for name, body := range a.Files {
			p := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(p, body, 0o644); err != nil {
				return err
			}
		}
	}
	return nil
}

// WriteFLAC generates one FLAC file with an exact sample count.
func WriteFLAC(ctx context.Context, path string, t Track) error {
	if t.SampleRate == 0 {
		t.SampleRate = 44100
	}
	if t.Channels == 0 {
		t.Channels = 2
	}
	if t.Samples == 0 {
		t.Samples = int64(t.SampleRate / 2)
	}
	if t.Frequency == 0 {
		t.Frequency = 440
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	src := fmt.Sprintf("sine=frequency=%d:sample_rate=%d", t.Frequency, t.SampleRate)
	args := []string{"-nostdin", "-v", "error", "-y", "-f", "lavfi", "-i", src,
		"-af", fmt.Sprintf("atrim=end_sample=%d", t.Samples),
		"-ac", fmt.Sprint(t.Channels), "-ar", fmt.Sprint(t.SampleRate), "-sample_fmt", "s16",
		"-map_metadata", "-1", "-bitexact"}
	keys := make([]string, 0, len(t.Tags))
	for k := range t.Tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		// ffmpeg writes one Vorbis comment per -metadata key; multi-value tags get "; "-joined (enough for tests that
		// need multi-value tags through sidecars; embedded multi-value tests can write FLACs with metaflac later).
		args = append(args, "-metadata", k+"="+strings.ReplaceAll(t.Tags[k], "\x00", "; "))
	}
	args = append(args, "-c:a", "flac", path)
	out, err := exec.CommandContext(ctx, "ffmpeg", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("ffmpeg %s: %v: %s", path, err, out)
	}
	return nil
}

// Basic returns a small library covering the common shapes: a plain album, a multi-disc album with disc folders, a
// compilation, an album with a sidecar, and an album with a broken sidecar.
func Basic() []Album {
	tags := func(artist, album, title string, track int) map[string]string {
		return map[string]string{"ARTIST": artist, "ALBUMARTIST": artist, "ALBUM": album, "TITLE": title,
			"TRACKNUMBER": fmt.Sprint(track), "DATE": "2001"}
	}
	return []Album{
		{Dir: "Alpha/First", Tracks: []Track{
			{File: "01 One.flac", Tags: tags("Alpha", "First", "One", 1), Frequency: 220},
			{File: "02 Two.flac", Tags: tags("Alpha", "First", "Two", 2), Frequency: 230},
		}},
		{Dir: "Beta/Double", Tracks: []Track{
			{File: "CD1/01 A.flac", Tags: with(tags("Beta", "Double", "A", 1), "DISCNUMBER", "1"), Frequency: 300},
			{File: "CD2/01 B.flac", Tags: with(tags("Beta", "Double", "B", 1), "DISCNUMBER", "2"), Frequency: 310},
		}},
		{Dir: "Compilations/Mix", Tracks: []Track{
			{File: "01 x.flac", Tags: with(tags("Gamma", "Mix", "X", 1), "ALBUMARTIST", "Various Artists"), Frequency: 400},
			{File: "02 y.flac", Tags: with(tags("Delta", "Mix", "Y", 2), "ALBUMARTIST", "Various Artists"), Frequency: 410},
		}},
		{Dir: "Epsilon/Fixed", Tracks: []Track{
			{File: "01 wrong.flac", Tags: tags("Epsilon", "Fixd", "Wrong", 1), Frequency: 500},
		}, Sidecar: map[string]any{"version": 1, "album": map[string]any{"name": "Fixed", "id": "epsilon-fixed"}}},
		{Dir: "Zeta/Broken", Tracks: []Track{
			{File: "01 z.flac", Tags: tags("Zeta", "Broken", "Z", 1), Frequency: 600},
		}, RawSidecar: []byte(`{"version": 1, "album": {`)},
	}
}

func with(m map[string]string, k, v string) map[string]string {
	m[k] = v
	return m
}
