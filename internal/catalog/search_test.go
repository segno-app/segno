package catalog

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestFoldWords(t *testing.T) {
	for in, want := range map[string][]string{
		"Ghøstkid":            {"ghostkid"},
		"Mötley Crüe":         {"motley", "crue"},
		"Ærø Straße":          {"aero", "strasse"},
		"Łódź – Þór":          {"lodz", "thor"},
		"Sigur Rós / Björk":   {"sigur", "ros", "bjork"},
		"ÉLÉGIE (Remastered)": {"elegie", "remastered"},
	} {
		if got := words(in); !slices.Equal(got, want) {
			t.Errorf("words(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestIndexWords(t *testing.T) {
	for in, want := range map[string][]string{
		"AC/DC":    {"ac", "dc", "acdc"},
		"R.E.M.":   {"r", "e", "m", "rem"},
		"Don't Go": {"don", "t", "go", "dont"},
		"a-ha":     {"a", "ha", "aha"},
		"Ghøstkid": {"ghostkid"},
		"Händel":   {"handel", "haendel"},
		"Mötley":   {"motley", "moetley"},
	} {
		if got := indexWords(in); !slices.Equal(got, want) {
			t.Errorf("indexWords(%q) = %v, want %v", in, got, want)
		}
	}
	if !prefixOfAny("京", cjk("京"), []string{"東京事変"}) || prefixOfAny("ost", cjk("ost"), []string{"ghostkid"}) {
		t.Error("CJK matches inside a word, other scripts only at the start")
	}
}

func TestRankMBID(t *testing.T) {
	es := []searchEntry{{id: "al_1", name: "x", nameWords: []string{"x"}, mbid: "5b11f4ce-a62d-471e-81fc-a69a8278c7da"}}
	if got := rank(es, nil, "mbid:5b11f4ce-a62d-471e-81fc-a69a8278c7da", "u", false, false); !slices.Equal(got, []string{"al_1"}) {
		t.Errorf("mbid search = %v", got)
	}
}

// rankTop's first k equal the first k of the full sort for every k, with ties on tier and play count (the sort key
// and id decide), and the total counts every match.
func TestRankTopMatchesFullSort(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 5))
	var es []searchEntry
	for i := 0; i < 400; i++ {
		name := []string{"a", "ab", "abc", "b a", "x"}[r.IntN(5)]
		es = append(es, searchEntry{id: fmt.Sprintf("al_%03d", i), name: name, nameWords: words(name),
			other: []string{"alpha"}, sortKey: []byte{byte(r.IntN(4))}, playCount: r.IntN(3), public: true})
	}
	all := rank(es, []string{"a"}, "a", "u", false, false)
	for _, k := range []int{0, 1, 7, 50, len(all) - 1, len(all), len(all) + 5} {
		got, total := rankTop(es, []string{"a"}, "a", "u", false, false, k)
		want := all[:min(k, len(all))]
		if !slices.Equal(got, want) || total != len(all) {
			t.Errorf("k=%d: %d ids (total %d), want %d (total %d)", k, len(got), total, len(want), len(all))
		}
	}
}

// rank is rankTop for all matches.
func rank(entries []searchEntry, qWords []string, qName, user string, playlists, albumArtistsOnly bool) []string {
	ids, _ := rankTop(entries, qWords, qName, user, playlists, albumArtistsOnly, -1)
	return ids
}
