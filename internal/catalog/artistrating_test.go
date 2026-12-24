package catalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"testing"

	"segno/internal/store"
)

// BP-RATE-01, REQ-LIB-03: an artist's mean rating is one decimal, rounded half up, over the ratings above 0.
func TestMeanRating(t *testing.T) {
	for _, c := range []struct {
		sum, n int
		want   float64 // -1: null
	}{
		{0, 0, -1}, {8, 2, 4}, {9, 2, 4.5}, {13, 4, 3.3}, {11, 4, 2.8}, {10, 3, 3.3}, {11, 3, 3.7}, {5, 1, 5}, {7, 7, 1},
	} {
		got := MeanRating(c.sum, c.n)
		switch {
		case c.want < 0 && got != nil:
			t.Errorf("MeanRating(%d, %d) = %v, want null", c.sum, c.n, *got)
		case c.want >= 0 && (got == nil || *got != c.want):
			t.Errorf("MeanRating(%d, %d) = %v, want %v", c.sum, c.n, got, c.want)
		}
	}
}

// The API's Artist (meanRating, ratedCount), the web artists list (ArtistRows) and the web artist page's rule (its own
// albums, not "appears on", ratings above 0, no tombstones) agree on a random library (BP-RATE-01).
func TestArtistMeanRatingAgrees(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const nArtists, nAlbums = 30, 150
	r := rand.New(rand.NewPCG(3, 5))
	tx, err := st.W.Begin()
	if err != nil {
		t.Fatal(err)
	}
	ex := func(q string, a ...any) {
		t.Helper()
		if _, err := tx.Exec(q, a...); err != nil {
			t.Fatal(q, err)
		}
	}
	art := func(i int) string { return fmt.Sprintf("ar_%03d", i) }
	for i := 0; i < nArtists; i++ {
		ex("INSERT INTO artists(id,name,sort_name,sort_key,letter,key,updated_at,changed_seq,album_count) VALUES(?,?,?,?,?,?,0,?,1)",
			art(i), fmt.Sprintf("Artist %d", i), fmt.Sprintf("Artist %d", i), []byte(fmt.Sprintf("artist %03d", i)), "A", fmt.Sprintf("artist %d", i), i+1)
	}
	for i := 0; i < nAlbums; i++ {
		id := fmt.Sprintf("al_%04d", i)
		var removed any
		if r.IntN(8) == 0 {
			removed = 1
		}
		ex(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,artist_key,year,release_sort,
			song_count,doc,created_at,updated_at,changed_seq,removed_at) VALUES(?,?,?,?,?,?,?,?,?,?,2000,'',1,'{}',0,0,?,?)`,
			id, "lib", id, "Album "+id, "Album "+id, []byte(id), "A", []byte("a"), id, "k", 100+i, removed)
		ex("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES('u_1', ?, ?, 1)", id, r.IntN(6))
		if r.IntN(2) == 0 { // another user's ratings never count (REQ-LIB-01)
			ex("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES('u_other', ?, 5, 1)", id)
		}
		main := r.IntN(nArtists - 1) // the last artist has no albums of its own
		ex("INSERT INTO album_artists VALUES(?,?,1,0,'n')", id, art(main))
		if r.IntN(3) == 0 { // a second album artist
			if o := r.IntN(nArtists - 1); o != main {
				ex("INSERT INTO album_artists VALUES(?,?,1,1,'n')", id, art(o))
			}
		}
		if r.IntN(3) == 0 { // a guest: "appears on", never counted
			ex("INSERT INTO album_artists VALUES(?,?,2,0,'n')", id, art(r.IntN(nArtists)))
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	c := &Catalog{St: st}
	rows, err := c.ArtistRows(ctx, "u_1", "", "")
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]float64{}
	for _, row := range rows {
		listed[row.ID] = row.Rating
	}
	rated := 0
	for i := 0; i < nArtists; i++ {
		ar, albums, err := c.Artist(ctx, "u_1", art(i), true)
		if err != nil {
			t.Fatal(err)
		}
		sum, n := 0, 0
		for _, a := range albums {
			if (a.AppearsOn == nil || !*a.AppearsOn) && a.UserRating > 0 {
				sum += a.UserRating
				n++
			}
		}
		want := MeanRating(sum, n)
		if ar.RatedCount != n || (want == nil) != (ar.MeanRating == nil) || (want != nil && *want != *ar.MeanRating) {
			t.Errorf("%s: meanRating %v ratedCount %d, want %v %d", ar.ID, ar.MeanRating, ar.RatedCount, want, n)
		}
		if want != nil {
			rated++
			if listed[ar.ID] != *want {
				t.Errorf("%s: artists list rating %v, artist %v", ar.ID, listed[ar.ID], *want)
			}
		} else if listed[ar.ID] != 0 {
			t.Errorf("%s: artists list rating %v without rated albums", ar.ID, listed[ar.ID])
		}
	}
	if rated < 20 {
		t.Fatalf("only %d artists have rated albums; the test library is too thin", rated)
	}
}
