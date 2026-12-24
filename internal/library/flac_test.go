package library

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"segno/internal/synthlib"
)

func TestReadStreamInfoID3Prefix(t *testing.T) {
	dir := t.TempDir()
	plain := filepath.Join(dir, "a.flac")
	if err := synthlib.WriteFLAC(context.Background(), plain, synthlib.Track{SampleRate: 48000, Samples: 1234}); err != nil {
		t.Fatal(err)
	}
	body, _ := os.ReadFile(plain)
	// ID3v2.4 header with a 300-byte (syncsafe 0x02 0x2c) tag of zeros before "fLaC".
	id3 := append([]byte{'I', 'D', '3', 4, 0, 0, 0, 0, 0x02, 0x2c}, make([]byte, 300)...)
	prefixed := filepath.Join(dir, "b.flac")
	if err := os.WriteFile(prefixed, append(id3, body...), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{plain, prefixed} {
		si, err := ReadStreamInfo(p)
		if err != nil || si.TotalSamples != 1234 || si.SampleRate != 48000 {
			t.Errorf("%s: %+v %v", filepath.Base(p), si, err)
		}
	}
}
