package catalog

import (
	"strings"
	"testing"
)

func render(parts []CreditPart) string {
	var b strings.Builder
	for _, p := range parts {
		if p.ArtistID != "" {
			b.WriteString("[" + p.Text + "→" + p.ArtistID + "]")
		} else {
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// A song's credit is its linked artists (the album's, or the track artists on compilations), never parsed from text.
func TestSongCredit(t *testing.T) {
	bm := Ref{"ar_bm", "BABYMETAL"}
	satch, vai := Ref{"ar_s", "Satriani"}, Ref{"ar_v", "Vai"}
	for _, c := range []struct {
		name, text string
		artists    []Ref
		want       string
	}{
		{"album artist, whatever the tag says", "Babymetal & Electric Callboy", []Ref{bm}, "[BABYMETAL→ar_bm]"},
		{"two album artists", "Joe Satriani & Steve Vai", []Ref{satch, vai}, "[Satriani→ar_s] & [Vai→ar_v]"},
		{"no artists", "Somebody", nil, "Somebody"},
	} {
		if got := render(songCredit(c.text, c.artists)); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}
