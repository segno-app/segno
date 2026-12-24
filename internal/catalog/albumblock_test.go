package catalog

import (
	"fmt"
	"strings"
	"testing"
)

// BP-Q-07: album blocks of a queue (contract §7.9.15 examples).
func TestAlbumBlocks(t *testing.T) {
	// s parses "a:1" (album a, track 1), "a:2/1" (disc 2, track 1), "a:-" (no track number), ":1" (no album), "x" (a
	// missing song).
	s := func(spec string) *Song {
		if spec == "x" {
			return nil
		}
		album, rest, _ := strings.Cut(spec, ":")
		so := &Song{AlbumID: album}
		var disc, track int
		if d, tr, ok := strings.Cut(rest, "/"); ok {
			fmt.Sscan(d, &disc)
			fmt.Sscan(tr, &track)
			so.Disc = &disc
		} else if rest != "-" {
			fmt.Sscan(rest, &track)
		}
		if track > 0 {
			so.Track = &track
		}
		return so
	}
	cases := []struct{ items, want string }{
		{"a:1 a:2 a:3", "0-3"},
		{"a:2 a:3 a:4", "0-3"},                     // any first track
		{"a:3 a:1 a:2", "0-3"},                     // any track order
		{"a:1 a:2", ""},                            // too short
		{"a:1 a:2 a:3 a:3 a:1", "0-5"},             // repeats stay in the block
		{"a:1/2 a:1/1 a:5/3", "0-3"},               // discs do not matter
		{"a:- a:- a:-", "0-3"},                     // no track numbers
		{"a:1 a:2 x a:3", ""},                      // a missing song breaks it
		{"a:1 a:2 b:3", ""},                        // another album breaks it
		{"b:1 a:1 a:2 a:3 a:4 b:2", "1-5"},         // a block between plain rows
		{"a:1 a:2 b:1 b:2 b:3 a:3", "2-5"},         // only the long stretch
		{":1 :2 :3", ""},                           // songs without an album
		{"a:1 a:2 a:3 b:1 a:1 a:2 a:3", "0-3 4-7"}, // the album twice with something in between
		{"a:1 a:2 a:3 b:1 b:2 b:3", "0-3 3-6"},     // two albums, the second to the end
		{"", ""},
	}
	for _, c := range cases {
		var songs []*Song
		for _, f := range strings.Fields(c.items) {
			songs = append(songs, s(f))
		}
		var got []string
		for _, b := range AlbumBlocks(songs) {
			got = append(got, fmt.Sprintf("%d-%d", b[0], b[1]))
		}
		if strings.Join(got, " ") != c.want {
			t.Errorf("%q: blocks %v, want %q", c.items, got, c.want)
		}
	}
}
