package media

import (
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Tool is one external program found at start (REQ-TOOL-01).
type Tool struct {
	Name    string // "ffmpeg", "magick", "rsgain"
	Path    string // resolved path, "" if missing
	Version string // as printed by the tool
	Err     string // why it is unusable, "" if fine
}

// OK reports whether the tool is usable.
func (t Tool) OK() bool { return t.Path != "" && t.Err == "" }

// Tools is the result of the start-up check.
type Tools struct {
	FFmpeg, FFprobe, Magick, Rsgain Tool
}

// Minimum versions = what Debian 13 ships (REQ-TOOL-01).
var minVersion = map[string][]int{"ffmpeg": {7, 1}, "ffprobe": {7, 1}, "magick": {7, 1, 1}, "rsgain": {3, 6}}

var versionRe = map[string]*regexp.Regexp{
	"ffmpeg":  regexp.MustCompile(`ffmpeg version n?(\d+(?:\.\d+)*)`),
	"ffprobe": regexp.MustCompile(`ffprobe version n?(\d+(?:\.\d+)*)`),
	"magick":  regexp.MustCompile(`Version: ImageMagick (\d+\.\d+\.\d+)(?:-\d+)?`),
	"rsgain":  regexp.MustCompile(`rsgain (\d+(?:\.\d+)*)`),
}

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m")

// CheckTools resolves and version-checks the tools. paths maps a tool name to an explicit path from the config; empty
// means PATH lookup. Failing tools are reported, not fatal; the caller decides (missing ffmpeg = refuse to start).
func CheckTools(ctx context.Context, paths map[string]string) Tools {
	return Tools{
		FFmpeg:  checkTool(ctx, "ffmpeg", paths["ffmpeg"], "-version"),
		FFprobe: checkTool(ctx, "ffprobe", paths["ffprobe"], "-version"),
		Magick:  checkTool(ctx, "magick", paths["magick"], "-version"),
		Rsgain:  checkTool(ctx, "rsgain", paths["rsgain"], "--version"),
	}
}

func checkTool(ctx context.Context, name, path, arg string) Tool {
	t := Tool{Name: name}
	if path == "" {
		path = name
	}
	p, err := exec.LookPath(path)
	if err != nil {
		t.Err = "not found"
		return t
	}
	t.Path = p
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, p, arg).CombinedOutput()
	if err != nil {
		t.Err = fmt.Sprintf("%s %s: %v", name, arg, err)
		return t
	}
	t.Version, t.Err = parseVersion(name, string(out))
	if t.Err == "" && name == "ffmpeg" {
		// libopus' version is not printed by ffmpeg; the encoder-settings hash (ADR-07) catches changes in it.
		enc, err := exec.CommandContext(ctx, p, "-hide_banner", "-encoders").Output()
		if err != nil || !strings.Contains(string(enc), "libopus") {
			t.Err = "ffmpeg has no libopus encoder"
		}
	}
	return t
}

// parseVersion extracts the version from the tool's output and checks the minimum.
func parseVersion(name, out string) (version, problem string) {
	m := versionRe[name].FindStringSubmatch(ansi.ReplaceAllString(out, ""))
	if m == nil {
		return "", "cannot read version"
	}
	if !atLeast(m[1], minVersion[name]) {
		return m[1], fmt.Sprintf("version %s is older than %s", m[1], joinInts(minVersion[name]))
	}
	return m[1], ""
}

func atLeast(v string, min []int) bool {
	parts := strings.Split(v, ".")
	for i, want := range min {
		got := 0
		if i < len(parts) {
			got, _ = strconv.Atoi(parts[i])
		}
		if got != want {
			return got > want
		}
	}
	return true
}

func joinInts(v []int) string {
	s := make([]string, len(v))
	for i, n := range v {
		s[i] = strconv.Itoa(n)
	}
	return strings.Join(s, ".")
}
