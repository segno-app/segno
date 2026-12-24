package synthlib

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"segno/internal/library"
)

func TestBuildBasic(t *testing.T) {
	root := t.TempDir()
	if err := Build(context.Background(), root, Basic()); err != nil {
		t.Fatal(err)
	}
	si, err := library.ReadStreamInfo(filepath.Join(root, "Beta/Double/CD2/01 B.flac"))
	if err != nil {
		t.Fatal(err)
	}
	if si.SampleRate != 44100 || si.Channels != 2 || si.BitsPerSample != 16 || si.TotalSamples != 22050 {
		t.Fatalf("streaminfo %+v", si)
	}
	for _, p := range []string{"Epsilon/Fixed/segno.json", "Zeta/Broken/segno.json"} {
		if _, err := os.Stat(filepath.Join(root, p)); err != nil {
			t.Error(err)
		}
	}
}
