package library

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// Entry is one file the scanner cares about.
type Entry struct {
	Name  string
	Size  int64
	MTime int64 // Unix nanoseconds
}

// Dir is the listing of one directory below a library root.
type Dir struct {
	Rel      string // relative to the root, slash-separated; "." = the root
	Audio    []Entry
	Sidecars []Entry
	Subdirs  []string // base names
}

// Unit is an album directory with its audio subdirectories (requirements §1.2): one unit = one album = one commit.
type Unit struct {
	Dir  string // relative to the root
	Dirs []*Dir // the unit directory and every directory below it with audio files, sorted by Rel
}

// Walk lists the directories of one scope below root: scope "" = everything, "." = only the root's own files, else a
// top-level directory name. Hidden entries are skipped (BP-LIB-02); symbolic links are not followed and reported
// (REQ-LIB-01). It only reads. unlisted names the directories that could not be read: nothing below them is removed.
func Walk(root, scope string, warn func(rel, reason string)) (dirs map[string]*Dir, unlisted []string, err error) {
	dirs = map[string]*Dir{}
	start := root
	if scope != "" && scope != "." {
		start = filepath.Join(root, scope)
	}
	err = filepath.WalkDir(start, func(p string, d fs.DirEntry, err error) error {
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		if err != nil {
			if p == start {
				return err
			}
			warn(rel, "cannot read: "+err.Error())
			if d != nil && d.IsDir() {
				unlisted = append(unlisted, rel)
				return fs.SkipDir
			}
			return nil
		}
		if p != start && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			warn(rel, "symbolic link not followed")
			return nil
		}
		if d.IsDir() {
			if scope == "." && p != start {
				return fs.SkipDir
			}
			dirs[rel] = &Dir{Rel: rel}
			if parent, ok := dirs[path.Dir(rel)]; ok && rel != "." {
				parent.Subdirs = append(parent.Subdirs, d.Name())
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		name := d.Name()
		audio, sidecar := IsAudio(name), IsSidecarName(name)
		if !audio && !sidecar { // the scan reads only music (REQ-ART-01): images are the providers' business
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			warn(rel, "cannot stat: "+err.Error())
			return nil
		}
		e := Entry{Name: name, Size: fi.Size(), MTime: fi.ModTime().UnixNano()}
		dir := dirs[path.Dir(rel)]
		if audio {
			dir.Audio = append(dir.Audio, e)
		} else {
			dir.Sidecars = append(dir.Sidecars, e)
		}
		return nil
	})
	return dirs, unlisted, err
}

// Units groups the directories into album directories (requirements §1.2): a directory with audio files takes every
// directory below it with audio files; a directory without audio of its own whose audio subdirectories all carry a
// disc marker is the album directory of those; the root's own files are a unit of their own. A directory without audio
// whose audio subdirectories have no disc markers but are all direct children without audio below them is their album
// directory when it holds a sidecar (there is one per album), else when sameAlbum (if not
// nil) reports that their tags say they are the discs of one album.
func Units(dirs map[string]*Dir, sameAlbum func(children []*Dir) bool) []Unit {
	hasAudioBelow := map[string]bool{} // the directory or something below it has audio
	for rel, d := range dirs {
		if len(d.Audio) == 0 {
			continue
		}
		for p := rel; ; p = path.Dir(p) {
			if hasAudioBelow[p] {
				break
			}
			hasAudioBelow[p] = true
			if p == "." {
				break
			}
		}
	}
	unitOf := map[string]string{}
	discParent := map[string]bool{}
	rels := make([]string, 0, len(dirs))
	for rel := range dirs {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	for _, rel := range rels {
		d := dirs[rel]
		if len(d.Audio) == 0 {
			continue
		}
		if rel == "." {
			unitOf[rel] = "."
			continue
		}
		top := rel
		for p := path.Dir(rel); p != "."; p = path.Dir(p) {
			if pd, ok := dirs[p]; ok && len(pd.Audio) > 0 {
				top = p
			}
		}
		unit := top
		if parent := path.Dir(top); parent != "." {
			if pd, ok := dirs[parent]; ok && len(pd.Audio) == 0 {
				if _, asked := discParent[parent]; !asked {
					discParent[parent] = allDiscFolders(pd, hasAudioBelow) || leafDiscs(dirs, pd, hasAudioBelow, sameAlbum)
				}
				if discParent[parent] {
					unit = parent
				}
			}
		}
		unitOf[rel] = unit
	}
	byUnit := map[string][]*Dir{}
	for _, rel := range rels {
		if u, ok := unitOf[rel]; ok {
			byUnit[u] = append(byUnit[u], dirs[rel])
		}
	}
	units := make([]Unit, 0, len(byUnit))
	for u, ds := range byUnit {
		if d, ok := dirs[u]; ok && len(d.Audio) == 0 {
			ds = append([]*Dir{d}, ds...) // the album directory itself may hold the cover and the sidecar
		}
		units = append(units, Unit{Dir: u, Dirs: ds})
	}
	sort.Slice(units, func(i, j int) bool { return units[i].Dir < units[j].Dir })
	return units
}

// leafDiscs: two or more audio subdirectories, all direct children with audio of their own and nothing with audio
// below them, that are the discs of one album: d holds a sidecar, or sameAlbum says so.
func leafDiscs(dirs map[string]*Dir, d *Dir, hasAudioBelow map[string]bool, sameAlbum func([]*Dir) bool) bool {
	var children []*Dir
	for _, name := range d.Subdirs {
		rel := path.Join(d.Rel, name)
		if !hasAudioBelow[rel] {
			continue
		}
		c := dirs[rel]
		if c == nil || len(c.Audio) == 0 {
			return false
		}
		for _, sub := range c.Subdirs {
			if hasAudioBelow[path.Join(rel, sub)] {
				return false
			}
		}
		children = append(children, c)
	}
	if len(children) < 2 {
		return false
	}
	return len(d.Sidecars) > 0 || (sameAlbum != nil && sameAlbum(children))
}

func allDiscFolders(d *Dir, hasAudioBelow map[string]bool) bool {
	n := 0
	for _, name := range d.Subdirs {
		if !hasAudioBelow[path.Join(d.Rel, name)] {
			continue
		}
		if !IsDiscFolder(name) {
			return false
		}
		n++
	}
	return n > 0
}

// Fingerprint is the unit's change fingerprint (BP-SCAN-02): names, sizes and mtimes of its audio and sidecar
// files.
func (u Unit) Fingerprint() string {
	h := sha256.New()
	for _, d := range u.Dirs {
		for _, list := range [][]Entry{d.Audio, d.Sidecars} {
			for _, e := range list {
				fmt.Fprintf(h, "%s/%s\x00%d\x00%d\n", d.Rel, e.Name, e.Size, e.MTime)
			}
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Scope returns the scan scope a relative path belongs to: its top-level directory, or "." for the root's own files.
func Scope(rel string) string {
	rel = filepath.ToSlash(rel)
	if rel == "." || !strings.Contains(rel, "/") {
		return rel
	}
	return strings.SplitN(rel, "/", 2)[0]
}
