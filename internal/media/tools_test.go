package media

import (
	"context"
	"testing"
)

func TestParseVersion(t *testing.T) {
	for _, tc := range []struct {
		tool, out, version string
		ok                 bool
	}{
		{"ffmpeg", "ffmpeg version 7.1.5-0+deb13u1 Copyright (c) 2000-2025", "7.1.5", true},
		{"ffmpeg", "ffmpeg version 9.0.2 Copyright (c) 2000-2026", "9.0.2", true},
		{"ffmpeg", "ffmpeg version 6.1.1-3ubuntu5 Copyright", "6.1.1", false},
		{"ffmpeg", "ffmpeg version n7.1 Copyright", "7.1", true},
		{"magick", "Version: ImageMagick 7.1.1-43 Q16 x86_64 https://imagemagick.org", "7.1.1", true},
		{"magick", "Version: ImageMagick 7.1.0-62 Q16", "7.1.0", false},
		{"magick", "Version: ImageMagick 6.9.11-60 Q16", "6.9.11", false},
		{"rsgain", "\x1b[1;32mrsgain\x1b[0m 3.6 - using:", "3.6", true},
		{"rsgain", "rsgain 3.5.1 - using:", "3.5.1", false},
		{"rsgain", "rsgain 10.0", "10.0", true},
	} {
		v, problem := parseVersion(tc.tool, tc.out)
		if v != tc.version || (problem == "") != tc.ok {
			t.Errorf("%s %q: got %q, %q", tc.tool, tc.out, v, problem)
		}
	}
}

// TestCheckToolsInstalled runs against the real tools; on the dev Mac and in the CI container they are all installed.
func TestCheckToolsInstalled(t *testing.T) {
	tools := CheckTools(context.Background(), nil)
	for _, tool := range []Tool{tools.FFmpeg, tools.FFprobe, tools.Magick, tools.Rsgain} {
		if !tool.OK() {
			t.Errorf("%s: %s", tool.Name, tool.Err)
		}
	}
	if missing := CheckTools(context.Background(), map[string]string{"rsgain": "/nonexistent/rsgain"}).Rsgain; missing.OK() {
		t.Error("missing rsgain reported as OK")
	}
}
