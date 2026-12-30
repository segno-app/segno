package library

import (
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// DiscInput is what disc numbering (REQ-TAG-07) needs to know about one audio file of an album.
type DiscInput struct {
	Dir      string // directory relative to the album directory ("." = the album directory itself)
	DirName  string // base name of that directory
	DiscTag  string // DISCNUMBER (after the sidecar)
	AlbumTag string // ALBUM (after the sidecar, before the disc marker is removed)
	Track    int    // leading number of TRACKNUMBER, 0 = none
}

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

var leadingNumber = regexp.MustCompile(`^\s*(\d+)`)

// LeadingNumber returns the leading number of s ("02/10" -> 2), or 0.
func LeadingNumber(s string) int {
	m := leadingNumber.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// discTagNumber reads a DISCNUMBER value: its leading number, else a disc marker in it ("1/2" -> 1, "Disc 2" -> 2).
func discTagNumber(s string) int {
	if n := LeadingNumber(s); n > 0 {
		return n
	}
	return DiscMarker(s)
}

// AssignDiscs numbers the discs of one album by the first REQ-TAG-07 rule that gives a consistent numbering.
// It returns one disc number per file and a warning ("" if none).
func AssignDiscs(files []DiscInput) ([]int, string) {
	dirs := map[string]bool{}
	for _, f := range files {
		dirs[f.Dir] = true
	}
	multiDir := len(dirs) > 1
	numbers := func(pick func(DiscInput) int) []int {
		out := make([]int, len(files))
		for i, f := range files {
			out[i] = pick(f)
		}
		return out
	}

	// (1) DISCNUMBER tags.
	if n := numbers(func(f DiscInput) int { return discTagNumber(f.DiscTag) }); consistent(files, n, multiDir) {
		return n, ""
	}
	if multiDir {
		// (2) the disc marker in the directory name.
		if n := numbers(func(f DiscInput) int { return DiscMarker(f.DirName) }); consistent(files, n, true) {
			return n, ""
		}
	} else if uniqueTracks(files) {
		// (3) one directory, no track number used twice: one disc.
		return numbers(func(DiscInput) int { return 1 }), ""
	}
	// (4) the disc marker in the ALBUM tag.
	if n := numbers(func(f DiscInput) int { return DiscMarker(f.AlbumTag) }); consistent(files, n, multiDir) {
		return n, ""
	}
	// (5) last resort: group by directory, or in one directory by ALBUM tag, numbered in alphabetical order.
	keep := numbers(func(f DiscInput) int {
		if n := discTagNumber(f.DiscTag); n > 0 {
			return n
		}
		return 1
	})
	group := func(f DiscInput) string { return f.Dir }
	how := "directories"
	if !multiDir {
		group = func(f DiscInput) string { return f.AlbumTag }
		how = "ALBUM tags"
		for _, f := range files {
			if strings.TrimSpace(f.AlbumTag) == "" {
				return keep, "discs: cannot tell discs apart (one directory, no ALBUM tags, repeated track numbers); numbers kept"
			}
		}
	}
	names := map[string]bool{}
	for _, f := range files {
		names[group(f)] = true
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Slice(sorted, func(i, j int) bool {
		a, b := strings.ToLower(sorted[i]), strings.ToLower(sorted[j])
		if a != b {
			return a < b
		}
		return sorted[i] < sorted[j]
	})
	index := map[string]int{}
	for i, n := range sorted {
		index[n] = i + 1
	}
	n := numbers(func(f DiscInput) int { return index[group(f)] })
	if !consistent(files, n, false) {
		return keep, "discs: disc and track numbers clash; numbers kept"
	}
	return n, "discs: numbered alphabetically by " + how
}

// consistent: every file has a disc >= 1, no two files share disc + track (files without a track number never clash),
// and with several directories each directory is one disc and the directories' discs are exactly 1..N.
func consistent(files []DiscInput, discs []int, multiDir bool) bool {
	type dt struct{ d, t int }
	seen := map[dt]bool{}
	dirDisc := map[string]int{}
	for i, f := range files {
		d := discs[i]
		if d < 1 {
			return false
		}
		if f.Track > 0 {
			if seen[dt{d, f.Track}] {
				return false
			}
			seen[dt{d, f.Track}] = true
		}
		if multiDir {
			if prev, ok := dirDisc[f.Dir]; ok && prev != d {
				return false
			}
			dirDisc[f.Dir] = d
		}
	}
	if multiDir {
		vals := make([]int, 0, len(dirDisc))
		for _, d := range dirDisc {
			vals = append(vals, d)
		}
		sort.Ints(vals)
		for i, d := range vals {
			if d != i+1 {
				return false
			}
		}
	}
	return true
}

func uniqueTracks(files []DiscInput) bool {
	seen := map[int]bool{}
	for _, f := range files {
		if f.Track > 0 {
			if seen[f.Track] {
				return false
			}
			seen[f.Track] = true
		}
	}
	return true
}

var discMarkerWithBrackets = regexp.MustCompile(`(?i)[\s_.:-]*[(\[]?\s*\b(?:cd|dis[ck])[\s_.-]*\d+\s*[)\]]?`)

// StripDiscMarker removes a disc marker with its brackets and separators from an album name ("Album (CD 1)",
// "Album - Disc 1", "Album CD1" -> "Album"; requirements §1.2).
func StripDiscMarker(name string) string {
	s := discMarkerWithBrackets.ReplaceAllString(name, "")
	s = strings.TrimRight(strings.TrimSpace(s), " -_.:")
	if s == "" {
		return strings.TrimSpace(name)
	}
	return s
}
