package library

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"go.senan.xyz/taglib"
)

// FileData is everything the scanner reads from one audio file: tags, stream properties, size, mtime and hash. Reading
// happens before the write transaction opens (ADR-04). go-taglib mounts the file's directory read-only (REQ-FS-01).
type FileData struct {
	Rel         string // path relative to the library root, slash-separated
	Size        int64
	MTime       int64               // Unix nanoseconds
	Tags        map[string][]string // embedded tags, lower-case keys
	Format      string              // TagLib's format: flac, mpeg, mp4, ogg, wav, aiff, wavpack, …
	Codec       string              // contract codec name
	DurationMs  int64
	SampleCount int64 // exact PCM frames for FLAC, else 0
	SampleRate  int
	Channels    int
	BitDepth    int
	Hash        string // SHA-256 of the bytes, hex
}

// ReadFile reads one audio file. prevHash is reused when size and mtime are unchanged (BP-SCAN-02: a file is
// re-hashed only when its size or mtime changed).
func ReadFile(abs, rel string, fi os.FileInfo, prev *FileData) (*FileData, error) {
	d := &FileData{Rel: rel, Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
	raw, err := taglib.ReadTags(abs)
	if err != nil {
		return nil, err
	}
	d.Tags = make(map[string][]string, len(raw))
	for k, v := range raw {
		d.Tags[strings.ToLower(k)] = v
	}
	p, err := taglib.ReadProperties(abs)
	if err != nil {
		return nil, err
	}
	d.Format = p.Format
	d.Codec = codecName(p.Format, p.InnerCodec, rel)
	d.DurationMs = p.Length.Milliseconds()
	d.SampleRate, d.Channels, d.BitDepth = int(p.SampleRate), int(p.Channels), int(p.BitDepth)
	if d.Format == "flac" || strings.EqualFold(filepath.Ext(rel), ".flac") {
		if si, err := ReadStreamInfo(abs); err == nil && si.TotalSamples > 0 && si.SampleRate > 0 {
			d.SampleCount = si.TotalSamples
			d.SampleRate, d.Channels, d.BitDepth = si.SampleRate, si.Channels, si.BitsPerSample
			d.DurationMs = int64(math.Round(float64(si.TotalSamples) * 1000 / float64(si.SampleRate)))
		}
	}
	if prev != nil && prev.Size == d.Size && prev.MTime == d.MTime && prev.Hash != "" {
		d.Hash = prev.Hash
	} else if d.Hash, err = hashFile(abs); err != nil {
		return nil, err
	}
	return d, nil
}

func hashFile(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func codecName(format, inner, rel string) string {
	switch format {
	case "flac":
		return "flac"
	case "mpeg":
		return "mp3"
	case "mp4":
		if inner != "" {
			return inner
		}
		return "aac"
	case "ogg":
		if inner != "" {
			return inner
		}
		return "vorbis"
	case "wav", "aiff":
		return "pcm"
	case "":
		return strings.TrimPrefix(strings.ToLower(filepath.Ext(rel)), ".")
	}
	return format
}

var contentTypes = map[string]string{"flac": "audio/flac", "mp3": "audio/mpeg", "m4a": "audio/mp4", "mp4": "audio/mp4",
	"aac": "audio/aac", "ogg": "audio/ogg", "oga": "audio/ogg", "opus": "audio/ogg; codecs=opus", "wav": "audio/wav",
	"aif": "audio/aiff", "aiff": "audio/aiff", "wv": "audio/x-wavpack", "ape": "audio/x-ape", "mpc": "audio/x-musepack",
	"dsf": "audio/x-dsf", "wma": "audio/x-ms-wma"}

// ContentType returns the MIME type for a file suffix (no dot).
func ContentType(suffix string) string {
	if t, ok := contentTypes[suffix]; ok {
		return t
	}
	return "application/octet-stream"
}

// gainDb parses "-6.54 dB".
func gainDb(s string) *float64 {
	s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), "dB"))
	if v, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		return &v
	}
	return nil
}

// r128Db converts an Opus R128 gain (Q7.8, relative to -23 LUFS) to ReplayGain dB (+5 dB, BP-TAG-04).
func r128Db(s string) *float64 {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		v := float64(n)/256 + 5
		return &v
	}
	return nil
}
