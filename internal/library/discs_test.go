package library

import (
	"path"
	"reflect"
	"strings"
	"testing"
)

// REQ-TAG-07. Where no rule gives a consistent numbering, the server keeps the numbers it has and warns.
func TestAssignDiscs(t *testing.T) {
	type f struct {
		path  string // relative to the album directory
		disc  string
		album string
		track int
	}
	cases := []struct {
		name  string
		files []f
		want  []int
		warn  string // substring; "" = no warning
	}{
		{"single disc", []f{{"02.FLAC", "", "", 2}, {"01.flac", "", "Source album", 1}}, []int{1, 1}, ""},
		{"folder disc tags win over folder names", []f{{"CD2/a.flac", "1/2", "A", 1}, {"CD1/b.flac", "Disc 2", "A", 1}},
			[]int{1, 2}, ""},
		{"folder numbers win over album numbers", []f{{"CD2/a.flac", "", "Album CD1", 1}, {"CD1/b.flac", "", "Album CD2", 1}},
			[]int{2, 1}, ""},
		{"failed folder candidate does not affect album candidate",
			[]f{{"CD1/a.flac", "", "Album Disc 2", 1}, {"Bonus/b.flac", "", "Album Disc 1", 1}}, []int{2, 1}, ""},
		{"folder fallback alphabetical even with same album tags",
			[]f{{"Studio/b.flac", "", "Source album", 1}, {"Live/a.flac", "", "Source album", 1}}, []int{2, 1}, "alphabetically"},
		{"folder fallback with root and nested tracks", []f{{"a.flac", "", "Source album", 1}, {"Bonus/b.flac", "", "Source album", 1}},
			[]int{1, 2}, "alphabetically"},
		{"flat disc tags", []f{{"a.flac", "2", "A", 1}, {"b.flac", "1", "A", 1}}, []int{2, 1}, ""},
		{"flat explicit discs with unique tracks", []f{{"a.flac", "1", "A", 1}, {"b.flac", "2", "A", 2}}, []int{1, 2}, ""},
		{"flat album disc numbers", []f{{"a.flac", "", "Album CD2", 1}, {"b.flac", "", "Album CD1", 1}}, []int{2, 1}, ""},
		{"flat fallback ignores file order and invalid disc tags",
			[]f{{"01.flac", "1", "Z² - Sky Blue", 1}, {"13.flac", "1", "Z² - Dark Matters", 1}}, []int{2, 1}, "alphabetically"},
		{"alphabetical fallback is case-insensitive", []f{{"a.flac", "", "Zulu", 1}, {"b.flac", "", "alpha", 1}}, []int{2, 1},
			"alphabetically"},
		{"duplicate tracks in flat fallback: kept", []f{{"a.flac", "", "Source album", 1}, {"b.flac", "", "Source album", 1}},
			[]int{1, 1}, "clash"},
		{"duplicate tracks in folder: kept",
			[]f{{"Main/a.flac", "", "S", 1}, {"Main/b.flac", "", "S", 1}, {"Bonus/c.flac", "", "S", 1}}, []int{1, 1, 1}, "clash"},
		{"flat ambiguous tracks without album tags: kept", []f{{"a.flac", "", "", 1}, {"b.flac", "", "", 1}}, []int{1, 1},
			"no ALBUM tags"},
		{"files without track numbers never clash", []f{{"a.flac", "", "", 0}, {"b.flac", "", "", 0}}, []int{1, 1}, ""},
		{"Album CD2 tags", []f{{"a.flac", "", "Album CD2", 1}, {"b.flac", "", "Album CD2", 2}}, []int{1, 1}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := make([]DiscInput, len(c.files))
			for i, x := range c.files {
				dir := path.Dir(x.path)
				name := path.Base(dir)
				if dir == "." {
					name = "Album"
				}
				in[i] = DiscInput{Dir: dir, DirName: name, DiscTag: x.disc, AlbumTag: x.album, Track: x.track}
			}
			got, warn := AssignDiscs(in)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("discs = %v, want %v", got, c.want)
			}
			if (c.warn == "") != (warn == "") || !strings.Contains(warn, c.warn) {
				t.Errorf("warning = %q, want %q", warn, c.warn)
			}
		})
	}
}

func TestStripDiscMarker(t *testing.T) {
	for in, want := range map[string]string{
		"Album CD1": "Album", "Album (CD 1)": "Album", "Album - Disc 1": "Album", "Album [disk-2]": "Album",
		"Album": "Album", "CD1": "CD1", "1999 Discovery": "1999 Discovery", "Album (Deluxe Edition) CD2": "Album (Deluxe Edition)",
	} {
		if got := StripDiscMarker(in); got != want {
			t.Errorf("StripDiscMarker(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestKeys(t *testing.T) {
	if a, b := ArtistKey("Béla Fleck & The Flecktones"), ArtistKey("Bela Fleck and the Flecktones"); a != b {
		t.Errorf("artist keys differ: %q %q", a, b)
	}
	if ArtistKey("A + B") != ArtistKey("a and b") {
		t.Error("+ and 'and' differ")
	}
	for _, s := range []string{"My Song (feat. Other Artist)", "My Song - 2011 Remaster", "My Song", "my  song [Live]",
		"My Song feat. X"} {
		if TitleKey(s) != "my song" {
			t.Errorf("TitleKey(%q) = %q", s, TitleKey(s))
		}
	}
	if SortName("The Beatles") != "Beatles" || SortName("Theatre") != "Theatre" || Letter("Ärzte") != "A" || Letter("1979") != "#" {
		t.Error("sort name or letter")
	}
}

func TestLetterTranslit(t *testing.T) {
	for in, want := range map[string]string{"Ørkenrock": "O", "Ærø": "A", "Þursaflokkurinn": "T", "Ölgaard": "O", "1984": "#"} {
		if got := Letter(in); got != want {
			t.Errorf("Letter(%q) = %q, want %q", in, got, want)
		}
	}
}
