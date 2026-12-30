package library

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

// SidecarFile is the per-directory sidecar file (REQ-TAG-04).
const SidecarFile = "segno.json"

// IsSidecarName reports whether name is the sidecar file name.
func IsSidecarName(name string) bool { return name == SidecarFile }

// FindSidecar returns the sidecar of dir if it is a regular file, else "".
func FindSidecar(dir string) string {
	p := filepath.Join(dir, SidecarFile)
	if fi, err := os.Lstat(p); err == nil && fi.Mode().IsRegular() {
		return p
	}
	return ""
}

// MaxSidecarBytes is the size limit of a sidecar (BP-SEC-02).
const MaxSidecarBytes = 1 << 20

// Sidecar is a parsed sidecar file (REQ-TAG-04): the album description beside the music files.
type Sidecar struct {
	Version int
	AlbumID string     // album.id (REQ-TAG-02), "" if absent
	Info    *AlbumInfo // never nil
}

// AlbumInfo is the album description (REQ-TAG-04). Empty fields mean "not given": the tags decide.
type AlbumInfo struct {
	Name         string
	Artists      []ArtistRef // album artists (credits.artists)
	With         []ArtistRef // guests (credits.with): the album appears on their pages, they are not album artists
	Year         int         // the original release year
	ReleaseTypes []string
	Tags         []string // album.tags (served as tags)
	// The edition this copy is (album.edition): Year stays the original release year.
	EditionYear          int    // served as edition.year
	EditionTitle         string // served as edition.title
	EditionRecordLabel   string // served as recordLabel
	EditionCatalogNumber string // served as catalogNumber
	Media                string // served as media
}

// ArtistRef is an artist with the sidecar's own id (a free string; numbers are kept as their decimal string).
type ArtistRef struct {
	ID, Name string
}

// releaseTypeNames maps the numeric release types (the tracker's numbering) to names (served in lower case).
var releaseTypeNames = map[string]string{"1": "Album", "3": "Soundtrack", "5": "EP", "6": "Anthology",
	"7": "Compilation", "9": "Single", "11": "Live", "13": "Remix", "14": "Bootleg", "15": "Interview", "17": "Demo",
	"18": "Concert Recording", "19": "DJ Mix"}

// Field names, exactly as defined (docs/templates/segno.json; no case folding). "extra" is
// space for the user's other scripts: Segno never looks inside it.
var (
	fieldsTop     = []string{"version", "album", "extra"}
	fieldsAlbum   = []string{"id", "releaseType", "year", "name", "credits", "tags", "edition"}
	fieldsCredits = []string{"artists", "with", "composers", "conductor", "dj", "producer", "remixedBy"} // only artists and with are used
	fieldsEdition = []string{"confirmed", "title", "catalogueNumber", "recordLabel", "media", "year"}    // confirmed is not used
	fieldsArtist  = []string{"id", "name"}
)

// ParseSidecar parses a sidecar file. An error means the file is invalid as a whole (REQ-TAG-03): the caller reports
// a scan error and ignores the file. Warnings are dropped values (wrong type) and unknown fields, reported, not fatal.
func ParseSidecar(data []byte) (*Sidecar, []string, error) {
	if len(data) > MaxSidecarBytes {
		return nil, nil, fmt.Errorf("larger than %d bytes", MaxSidecarBytes)
	}
	if !utf8.Valid(data) {
		return nil, nil, errors.New("not UTF-8")
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")) // a BOM from Windows editors is harmless
	var top map[string]json.RawMessage
	if err := json.Unmarshal(data, &top); err != nil {
		return nil, nil, fmt.Errorf("not a JSON object: %v", err)
	}
	if top == nil {
		return nil, nil, errors.New("not a JSON object")
	}
	var version float64
	if raw, ok := top["version"]; !ok || json.Unmarshal(raw, &version) != nil || version != 1 {
		return nil, nil, errors.New("version missing or not 1")
	}
	o := &Sidecar{Version: 1, Info: &AlbumInfo{}}
	warnings := fieldWarnings(top, fieldsTop, "")
	warn := func(field string) { warnings = append(warnings, "album."+field+": wrong type, dropped") }
	raw, ok := top["album"]
	if !ok {
		return o, append(warnings, `no "album" object: the description is ignored`), nil
	}
	obj, err := object(raw)
	if err != nil {
		return o, append(warnings, "album: not an object, ignored"), nil
	}
	warnings = append(warnings, fieldWarnings(obj, fieldsAlbum, "album.")...)
	str := func(m map[string]json.RawMessage, field, name string) string {
		v, ok := m[field]
		if !ok || string(v) == "null" {
			return ""
		}
		s, ok := scalar(v)
		if !ok {
			warn(name)
		}
		return strings.TrimSpace(s)
	}
	year := func(m map[string]json.RawMessage, field, name string) int {
		y := str(m, field, name)
		if y == "" {
			return 0
		}
		if n, err := strconv.Atoi(y); err == nil && n > 0 {
			return n
		}
		warn(name)
		return 0
	}
	o.AlbumID = str(obj, "id", "id")
	o.Info.Name = str(obj, "name", "name")
	o.Info.Year = year(obj, "year", "year")
	if rt := str(obj, "releaseType", "releaseType"); rt != "" {
		if name, ok := releaseTypeNames[rt]; ok {
			o.Info.ReleaseTypes = []string{name}
		} else {
			// Kept as "Unknown", with a warning so it can be added to the list.
			o.Info.ReleaseTypes = []string{"Unknown"}
			warnings = append(warnings, fmt.Sprintf("album.releaseType: unknown type %s, stored as Unknown", rt))
		}
	}
	if v, ok := obj["tags"]; ok {
		var list []string
		if json.Unmarshal(v, &list) != nil {
			warn("tags")
		}
		for _, t := range list {
			// Tracker tags use dots for spaces ("kawaii.metal").
			if t = strings.TrimSpace(strings.ReplaceAll(t, ".", " ")); t != "" {
				o.Info.Tags = append(o.Info.Tags, t)
			}
		}
	}
	if v, ok := obj["credits"]; ok {
		cr, err := object(v)
		if err != nil {
			warn("credits")
		}
		warnings = append(warnings, fieldWarnings(cr, fieldsCredits, "album.credits.")...)
		note := func(w ...string) { warnings = append(warnings, w...) }
		o.Info.Artists = artistRefs(cr["artists"], "credits.artists", warn, note)
		o.Info.With = artistRefs(cr["with"], "credits.with", warn, note)
	}
	if v, ok := obj["edition"]; ok && string(v) != "null" {
		ed, err := object(v)
		if err != nil {
			warn("edition")
		}
		warnings = append(warnings, fieldWarnings(ed, fieldsEdition, "album.edition.")...)
		o.Info.EditionTitle = str(ed, "title", "edition.title")
		o.Info.EditionRecordLabel = str(ed, "recordLabel", "edition.recordLabel")
		o.Info.EditionCatalogNumber = str(ed, "catalogueNumber", "edition.catalogueNumber")
		o.Info.Media = str(ed, "media", "edition.media")
		o.Info.EditionYear = year(ed, "year", "edition.year")
	}
	sort.Strings(warnings)
	return o, warnings, nil
}

// fieldWarnings names the keys of m that are not in known, so a typo in a sidecar writer shows up in the scan and in
// check-sidecars. Keys are matched exactly. Sorted, one per key.
func fieldWarnings(m map[string]json.RawMessage, known []string, prefix string) []string {
	var out []string
	for k := range m {
		if !slices.Contains(known, k) {
			out = append(out, prefix+k+": unknown field, ignored")
		}
	}
	sort.Strings(out)
	return out
}

func object(raw json.RawMessage) (map[string]json.RawMessage, error) {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("not an object")
	}
	return m, nil
}

// scalar accepts a string, number or boolean as a string value (REQ-TAG-03).
func scalar(raw json.RawMessage) (string, bool) {
	var v any
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return "", false
	}
	switch v := v.(type) {
	case string:
		return v, true
	case json.Number:
		return v.String(), true
	case bool:
		return strconv.FormatBool(v), true
	}
	return "", false
}

// audioExt are the file extensions the scanner treats as audio.
var audioExt = map[string]bool{".flac": true, ".mp3": true, ".m4a": true, ".mp4": true, ".aac": true, ".alac": true,
	".ogg": true, ".oga": true, ".opus": true, ".wav": true, ".aif": true, ".aiff": true, ".wv": true, ".ape": true,
	".mpc": true, ".dsf": true, ".wma": true}

// IsAudio reports whether name has an audio file extension.
func IsAudio(name string) bool { return audioExt[strings.ToLower(filepath.Ext(name))] }

// SidecarReport is the result of checking one sidecar.
type SidecarReport struct {
	Path     string
	Error    string   // the file is ignored as a whole
	Warnings []string // dropped values (wrong type), unknown fields
}

// readSidecarFile checks size, reads and parses the sidecar at abs. I/O errors are returned as ioErr;
// size-limit and parse failures are returned as parseErr (so callers can distinguish unreadable files from invalid JSON).
func readSidecarFile(abs string) (ov *Sidecar, warnings []string, parseErr, ioErr error) {
	fi, err := os.Lstat(abs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot stat: %w", err)
	}
	if fi.Size() > MaxSidecarBytes {
		return nil, nil, fmt.Errorf("larger than %d bytes", MaxSidecarBytes), nil
	}
	data, err := os.ReadFile(abs)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("cannot read: %w", err)
	}
	ov, warnings, err = ParseSidecar(data)
	return ov, warnings, err, nil
}

// CheckSidecarFile parses the sidecar file of dir (FindSidecar) and reports whether it is invalid, which values were
// dropped and which fields are unknown. It only reads.
func CheckSidecarFile(dir string) (SidecarReport, error) {
	path := FindSidecar(dir)
	if path == "" {
		return SidecarReport{}, os.ErrNotExist
	}
	rep := SidecarReport{Path: path}
	_, warnings, parseErr, ioErr := readSidecarFile(path)
	if ioErr != nil {
		return rep, ioErr
	}
	if parseErr != nil {
		rep.Error = parseErr.Error()
		return rep, nil
	}
	rep.Warnings = warnings
	return rep, nil
}

func artistRefs(raw json.RawMessage, field string, warn func(string), note func(...string)) []ArtistRef {
	if raw == nil {
		return nil
	}
	var list []map[string]json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		warn(field)
		return nil
	}
	var refs []ArtistRef
	for i, item := range list {
		note(fieldWarnings(item, fieldsArtist, fmt.Sprintf("album.%s[%d].", field, i))...)
		name, okName := scalar(item["name"])
		id, okID := scalar(item["id"])
		if !okName || strings.TrimSpace(name) == "" || (item["id"] != nil && !okID) {
			warn(fmt.Sprintf("%s[%d]", field, i))
			continue
		}
		refs = append(refs, ArtistRef{ID: strings.TrimSpace(id), Name: strings.TrimSpace(name)})
	}
	return refs
}
