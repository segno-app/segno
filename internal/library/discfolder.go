package library

import (
	"regexp"
	"strconv"
)

// discMarker matches "CD 1", "cd1", "Disc_2", "Disk-3", also inside a longer name ("Album CD2") (REQ-TAG-07).
var discMarker = regexp.MustCompile(`(?i)\b(?:cd|dis[ck])[\s_.-]*(\d+)`)

// DiscMarker returns the disc number named by a disc marker in text, or 0.
func DiscMarker(text string) int {
	m := discMarker.FindStringSubmatch(text)
	if m == nil {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// IsDiscFolder reports whether a subdirectory name carries a disc marker, so a parent without audio files of its own
// is still its album directory (requirements §1.2).
func IsDiscFolder(name string) bool { return DiscMarker(name) > 0 }
