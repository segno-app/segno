package catalog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"segno/internal/store"
)

// The artist membership queries (artist page own/"appears on", artistId on /albums and /songs) were rewritten to start
// from the artist's link rows. This checks that SQL against the correlated-EXISTS form,
// ids and order, on a random library with guests, compilations, track credits on own albums, tombstoned albums and
// removed or hidden songs (hidden songs are tombstones too).
const (
	oldOwnSQL = "SELECT a.id FROM albums a WHERE a.removed_at IS NULL AND EXISTS (SELECT 1 FROM album_artists aa " +
		"WHERE aa.album_id = a.id AND aa.artist_id = ?1 AND aa.role = 1) ORDER BY " + discographyOrder
	oldOtherSQL = "SELECT a.id FROM albums a WHERE a.removed_at IS NULL " +
		"AND NOT EXISTS (SELECT 1 FROM album_artists aa WHERE aa.album_id = a.id AND aa.artist_id = ?1 AND aa.role = 1) " +
		"AND (EXISTS (SELECT 1 FROM album_artists aa WHERE aa.album_id = a.id AND aa.artist_id = ?1 AND aa.role = 2) " +
		"OR EXISTS (SELECT 1 FROM songs s JOIN song_artists sa ON sa.song_id = s.id WHERE s.album_id = a.id " +
		"AND s.removed_at IS NULL AND sa.artist_id = ?1 AND sa.role = 0)) ORDER BY " + discographyOrder
	oldAlbumFilter = "(EXISTS (SELECT 1 FROM album_artists x WHERE x.album_id = a.id AND x.artist_id = ?) OR EXISTS (SELECT 1 FROM songs s " +
		"JOIN song_artists x ON x.song_id = s.id WHERE s.album_id = a.id AND s.removed_at IS NULL AND x.artist_id = ?))"
)

func TestArtistMembershipRewrite(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const nArtists, nAlbums = 40, 160
	r := rand.New(rand.NewPCG(7, 11))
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
			art(i), fmt.Sprintf("Artist %d", i), fmt.Sprintf("Artist %d", i), []byte(fmt.Sprintf("artist %03d", i)), "A", fmt.Sprintf("artist %d", i), i)
	}
	song := 0
	for i := 0; i < nAlbums; i++ {
		id := fmt.Sprintf("al_%04d", i)
		y := 1970 + r.IntN(20) // few years, so ties fall through to the later ORDER BY keys
		doc := fmt.Sprintf(`{"originalReleaseDate":{"year":%d}}`, y)
		if r.IntN(4) == 0 {
			doc = "{}"
		}
		var removed any
		if r.IntN(12) == 0 {
			removed = 1
		}
		ex(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,artist_key,year,release_sort,
			song_count,doc,created_at,updated_at,changed_seq,removed_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0,?,?)`,
			id, "lib", id, "Album "+id, "Album "+id, []byte(fmt.Sprintf("album %d", r.IntN(30))), "A", []byte("a"), id, "k", y, "", 6, doc, i, removed)
		comp := r.IntN(8) == 0
		main := 1 + r.IntN(nArtists-1)
		if comp {
			main = 0 // Various Artists
		}
		ex("INSERT INTO album_artists VALUES(?,?,1,0,'n')", id, art(main))
		if r.IntN(5) == 0 {
			ex("INSERT INTO album_artists VALUES(?,?,2,0,'n')", id, art(1+r.IntN(nArtists-1)))
		}
		for j := 0; j < 6; j++ {
			sid := fmt.Sprintf("so_%05d", song)
			song++
			var sremoved any
			if r.IntN(10) == 0 {
				sremoved = 1
			}
			ex(`INSERT INTO songs(id,album_id,library_id,path,path_noext,title,sort_key,title_key,disc,track,duration_ms,content_hash,size_bytes,mtime,doc,created_at,updated_at,changed_seq,removed_at)
				VALUES(?,?,?,?,?,?,?,?,1,?,1000,?,1,1,'{}',0,0,?,?)`, sid, id, "lib", sid, sid, "T", []byte(sid), "t", j+1, sid, song, sremoved)
			track := main
			if comp || r.IntN(6) == 0 { // compilation track artists, and track credits on own albums
				track = 1 + r.IntN(nArtists-1)
			}
			ex("INSERT INTO song_artists VALUES(?,?,0,0,'n')", sid, art(track))
			if track != main {
				ex("INSERT INTO song_artists VALUES(?,?,1,0,'n')", sid, art(main))
			}
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	q := func(sql string, args ...any) []string {
		t.Helper()
		ids, err := queryIDs(ctx, st.R, sql, args...)
		if err != nil {
			t.Fatal(sql, err)
		}
		return ids
	}
	nonEmpty := 0
	for i := 0; i < nArtists+1; i++ { // +1: an artist without any rows
		id := art(i)
		for _, c := range []struct {
			name, old, new string
			args           []any
		}{
			{"own", oldOwnSQL, artistOwnAlbumsSQL, []any{id}},
			{"appearsOn", oldOtherSQL, artistOtherAlbumsSQL, []any{id}},
			{"albums?artistId", "SELECT a.id FROM albums a WHERE a.removed_at IS NULL AND " + oldAlbumFilter + " ORDER BY a.sort_key, a.id",
				"SELECT a.id FROM albums a WHERE a.removed_at IS NULL AND " + artistAlbumFilter + " ORDER BY a.sort_key, a.id", []any{id, id}},
		} {
			want, got := q(c.old, c.args...), q(c.new, c.args...)
			if !slices.Equal(got, want) {
				t.Errorf("%s %s: got %v, want %v", c.name, id, got, want)
			}
			if c.name == "appearsOn" && len(want) > 0 {
				nonEmpty++
			}
		}
	}
	if nonEmpty < 10 {
		t.Fatalf("only %d artists appear on other albums; the test library is too thin", nonEmpty)
	}
}
