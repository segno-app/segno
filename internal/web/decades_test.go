package web

import (
	"testing"

	"segno/internal/catalog"
)

// An 1860 recording goes into "Earlier"; the axis then runs on from the 1960s with full-year labels.
func TestDecadeBars(t *testing.T) {
	cases := []struct {
		in   []catalog.NameCount
		want []string
	}{
		{[]catalog.NameCount{{Name: "1860", N: 1}, {Name: "1950", N: 2}, {Name: "1970", N: 4}, {Name: "2020", N: 9}},
			[]string{"Earlier 3", "1960s 0", "1970s 4", "1980s 0", "1990s 0", "2000s 0", "2010s 0", "2020s 9"}},
		{[]catalog.NameCount{{Name: "1990", N: 1}, {Name: "2010", N: 2}}, []string{"1990s 1", "2000s 0", "2010s 2"}},
		{[]catalog.NameCount{{Name: "1930", N: 5}}, []string{"Earlier 5"}},
		{nil, nil},
	}
	for _, c := range cases {
		var got []string
		for _, b := range bars(decadeBars(c.in)) {
			got = append(got, b.Label+" "+b.Value)
		}
		if len(got) != len(c.want) {
			t.Errorf("%v: got %q, want %q", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%v: got %q, want %q", c.in, got, c.want)
				break
			}
		}
	}
}
