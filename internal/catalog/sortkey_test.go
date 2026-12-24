package catalog

import (
	"bytes"
	"context"
	"fmt"
	"net/url"
	"slices"
	"testing"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// Album/Artist.sortKey (§4.5): sorting by sortKey bytewise, then id, gives exactly sort=name, and the
// first byte of sortKey is the letter section of GET /letters.
func TestSortKeyMatchesSortName(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	// Accents, ignored articles, digits and symbols, case and accent ties (same key, broken by id), a name that is a
	// prefix of another, letters NFKD does not split (Ø, Æ, ß) and a non-Latin name.
	names := []string{"The Beatles", "Beatles", "beatles", "Béla Fleck", "Bela Fleck", "Ørkenrock", "Oasis", "Æther",
		"Aether", "Ab", "Abba", "ABBA", "Ångström", "Angstrom", "Zebra", "Ze", "Los Lobos", "Las Vegas", "Le Tigre", "Les",
		"Die Ärzte", "Der Plan", "Das Ich", "El Guincho", "La Roux", "100 gecs", "2Pac", "10cc", "!!!", "$uicideboy$",
		"...And You Will Know Us", "(hed) p.e.", "Straße", "Strasse", "Ūla", "Mötley Crüe", "Motley Crue", "Ξ Xi", "日本",
		"", " The", "The The"}
	now := time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC).UnixMilli()
	tx, err := st.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i, n := range names {
		sn := library.SortName(n)
		// Ids in reverse insertion order so ties are not accidentally in insertion order.
		ar, al := fmt.Sprintf("ar_%03d", len(names)-i), fmt.Sprintf("al_%03d", len(names)-i)
		if _, err := tx.Exec(`INSERT INTO artists(id,name,sort_name,sort_key,letter,key,album_count,song_count,updated_at,changed_seq)
			VALUES(?,?,?,?,?,?,1,1,?,?)`, ar, n, sn, library.SortKey(sn), library.Letter(sn), library.ArtistKey(n)+ar, now, 2*i+1); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,artist_key,
			song_count,doc,created_at,updated_at,changed_seq) VALUES(?,'lib1',?,?,?,?,?,?,?,?,1,'{}',?,?,?)`,
			al, "d/"+al, n, sn, library.SortKey(sn), library.Letter(sn), library.SortKey(sn), library.Normalize(n), "x", now, now,
			2*i+2); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	c := &Catalog{St: st, Now: func() time.Time { return time.UnixMilli(now) }}
	for _, typ := range []string{"album", "artist"} {
		page, err := c.List(ctx, typ, "u_1", url.Values{"sort": {"name"}, "limit": {"500"}})
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != len(names) {
			t.Fatalf("%s: %d items", typ, len(page.Items))
		}
		type row struct{ id, key, letter string }
		var server []row
		for _, it := range page.Items {
			switch o := it.(type) {
			case *Album:
				server = append(server, row{o.ID, o.SortKey, o.Letter})
			case *Artist:
				server = append(server, row{o.ID, o.SortKey, o.Letter})
			}
		}
		client := slices.Clone(server)
		slices.Reverse(client)
		slices.SortStableFunc(client, func(a, b row) int {
			if c := bytes.Compare([]byte(a.key), []byte(b.key)); c != 0 {
				return c
			}
			return bytes.Compare([]byte(a.id), []byte(b.id))
		})
		if !slices.Equal(server, client) {
			t.Errorf("%s: sort=name order differs from sortKey order\nserver %v\nclient %v", typ, server, client)
		}
		// order=desc reverses sortKey; ties stay by id ascending (§5.2).
		desc, err := c.List(ctx, typ, "u_1", url.Values{"sort": {"name"}, "order": {"desc"}, "limit": {"500"}})
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Clone(client)
		slices.SortStableFunc(want, func(a, b row) int {
			if c := bytes.Compare([]byte(b.key), []byte(a.key)); c != 0 {
				return c
			}
			return bytes.Compare([]byte(a.id), []byte(b.id))
		})
		for i, it := range desc.Items {
			if id := ObjectID(it); id != want[i].id {
				t.Fatalf("%s desc: item %d is %s, want %s", typ, i, id, want[i].id)
			}
		}
		// The first byte of sortKey is the letter.
		for _, r := range client {
			if r.key[:1] != r.letter {
				t.Errorf("%s %s: sortKey %q does not start with letter %q", typ, r.id, r.key, r.letter)
			}
		}
	}
	// Spot checks of the folding: articles, accents and case give the same key (ties go by id).
	key := func(n string) string {
		sn := library.SortName(n)
		return SortKeyOf(library.Letter(sn), library.SortKey(sn))
	}
	for _, p := range [][2]string{{"The Beatles", "beatles"}, {"Béla Fleck", "Bela Fleck"}, {"Mötley Crüe", "Motley Crue"},
		{"ABBA", "Abba"}} {
		if key(p[0]) != key(p[1]) {
			t.Errorf("%q and %q: keys %q, %q", p[0], p[1], key(p[0]), key(p[1]))
		}
	}
	if !(key("Ab") < key("Abba") && key("Abba") < key("Beatles") && key("!!!") < key("Ab")) {
		t.Errorf("prefix/section order: %q %q %q %q", key("!!!"), key("Ab"), key("Abba"), key("Beatles"))
	}
}
