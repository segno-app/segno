package media

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"segno/internal/catalog"
	"segno/internal/store"
)

// The album-list rule (contract §7.9.15): 80 % of the songs in runs that hold the whole album.
func TestIsAlbumList(t *testing.T) {
	counts := map[string]int{"a": 2, "b": 3, "c": 1}
	cases := []struct {
		songs, albums []string
		want          bool
	}{
		{[]string{"a1", "a2", "b1", "b2", "b3"}, []string{"a", "a", "b", "b", "b"}, true},
		{[]string{"a1", "b1", "a2", "b2", "b3"}, []string{"a", "b", "a", "b", "b"}, false}, // a is split: 3 of 5 whole
		{[]string{"a1", "a2", "b1", "b2", "b3", "x"}, []string{"a", "a", "b", "b", "b", "c"}, true},
		{[]string{"a1", "b1"}, []string{"a", "b"}, false},
		{nil, nil, false},
	}
	for i, c := range cases {
		if got := isAlbumList(c.songs, c.albums, counts); got != c.want {
			t.Errorf("case %d: %v, want %v", i, got, c.want)
		}
	}
}

// The command line follows the design: a transparent canvas, filling the square, back to front, PNG out.
func TestPlaylistArtArgs(t *testing.T) {
	a := &PlaylistArt{DataDir: "/d"}
	shelf := strings.Join(a.args(plan{style: "shelf",
		albums: []artAlbum{{cover: "c1", ext: "jpg"}, {cover: "c2", ext: "png"}}}), " ")
	if !strings.HasPrefix(shelf, "-size 600x600 xc:none ") || !strings.HasSuffix(shelf, " png:-") || strings.Contains(shelf, "sparse-color") ||
		strings.Index(shelf, "c2.png") > strings.Index(shelf, "c1.jpg") || !strings.Contains(shelf, "330x330") ||
		!strings.Contains(shelf, "+170+12") || !strings.Contains(shelf, "+35+12") ||
		!strings.Contains(shelf, "75x16+0+12") {
		t.Fatalf("shelf: %s", shelf)
	}
	fan := strings.Join(a.args(plan{style: "fan", albums: []artAlbum{{cover: "c1", ext: "jpg"}, {cover: "c2", ext: "jpg"},
		{cover: "c3", ext: "jpg"}, {cover: "c4", ext: "jpg"}}}), " ")
	if !strings.Contains(fan, "xc:none") || !strings.Contains(fan, "-rotate -14") || !strings.Contains(fan, "-80+11") || !strings.Contains(fan, "340x340") ||
		strings.Index(fan, "c4.jpg") > strings.Index(fan, "c1.jpg") || !strings.Contains(fan, "70x14+0+10") {
		t.Fatalf("fan: %s", fan)
	}
}

// A real render with ImageMagick (skipped without it): a Shelf for an album list, a Fan for a track list, stored as
// a generated cover; unchanged inputs keep the picture; one album uses its cover as is. OUT=dir keeps the PNGs.
func TestPlaylistArtRender(t *testing.T) {
	ctx := context.Background()
	tools := CheckTools(ctx, nil)
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	art := NewPlaylistArt(st, dir, tools, nil)
	if art == nil {
		t.Skip("no ImageMagick")
	}
	os.MkdirAll(filepath.Join(dir, "artwork", "albums"), 0o755)
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := st.W.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	colors := []string{"#C0392B", "#2980B9", "#27AE60", "#8E44AD"}
	for i, c := range colors {
		al, cv := fmt.Sprintf("al_%d", i), fmt.Sprintf("cv_%d", i)
		if out, err := exec.Command(art.Bin, "-size", "400x400", "xc:"+c, filepath.Join(dir, "artwork", "albums", cv+".png")).CombinedOutput(); err != nil {
			t.Fatalf("%v %s", err, out)
		}
		must("INSERT INTO covers(id, ext, mime, width, height, created_at, accent) VALUES(?, 'png', 'image/png', 400, 400, 0, ?)",
			cv, `{"color":"`+c+`"}`)
		must("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, name_key, artist_key, "+
			"doc, created_at, updated_at, changed_seq, song_count, art_cover_id) VALUES(?, 'main', ?, ?, ?, x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 2, ?)",
			al, al, al, al, cv)
		for k := 0; k < 2; k++ {
			so := fmt.Sprintf("so_%d_%d", i, k)
			must("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, duration_ms, "+
				"content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) VALUES(?, ?, 'main', ?, ?, ?, x'00', '', 1, 1000, '', 0, 0, '{}', 0, 0, 1)",
				so, al, so, so, so)
		}
	}
	playlist := func(id string, songs ...string) {
		must("INSERT INTO playlists(id, owner_id, name, sort_key, version, created_at, updated_at, changed_seq) VALUES(?, 'u_1', ?, x'00', 1, 0, 0, 1)", id, id)
		for i, so := range songs {
			must("INSERT INTO playlist_songs(playlist_id, pos, song_id) VALUES(?, ?, ?)", id, i, so)
		}
	}
	playlist("pl_albums", "so_0_0", "so_0_1", "so_1_0", "so_1_1", "so_2_0", "so_2_1")
	playlist("pl_tracks", "so_0_0", "so_1_0", "so_2_0", "so_3_0", "so_0_1")
	playlist("pl_one", "so_3_0", "so_3_1")
	keep := os.Getenv("OUT")
	for _, id := range []string{"pl_albums", "pl_tracks", "pl_one"} {
		if err := art.Refresh(ctx, id); err != nil {
			t.Fatal(err)
		}
		var cover, key string
		st.R.QueryRow("SELECT gen_cover_id, gen_key FROM playlists WHERE id = ?", id).Scan(&cover, &key)
		if id == "pl_one" {
			if cover != "cv_3" {
				t.Fatalf("one album: %q", cover)
			}
			continue
		}
		var data []byte
		var gen int
		st.R.QueryRow("SELECT data, generated FROM uploaded_covers WHERE id = ?", cover).Scan(&data, &gen)
		var mime string
		st.R.QueryRow("SELECT mime FROM uploaded_covers WHERE id = ?", cover).Scan(&mime)
		// A PNG with alpha (colour type 6 = RGBA) and a transparent corner.
		if !strings.HasPrefix(cover, "pg_") || gen != 1 || len(data) < 1000 || string(data[1:4]) != "PNG" || mime != "image/png" ||
			data[25] != 6 {
			t.Fatalf("%s: cover %q generated %d, %d bytes", id, cover, gen, len(data))
		}
		if keep != "" {
			os.WriteFile(filepath.Join(keep, id+".png"), data, 0o644)
		}
		if err := art.Refresh(ctx, id); err != nil { // unchanged: same picture
			t.Fatal(err)
		}
		var again string
		st.R.QueryRow("SELECT gen_cover_id FROM playlists WHERE id = ?", id).Scan(&again)
		if again != cover {
			t.Fatalf("rebuilt without a change: %s → %s", cover, again)
		}
	}
	// The Cover object says generated for Segno's Shelf/Fan only, not for a one-album playlist's album cover.
	cat := &catalog.Catalog{St: st}
	for id, want := range map[string]bool{"pl_albums": true, "pl_tracks": true, "pl_one": false} {
		p, _, err := cat.Playlist(ctx, "u_1", id, false)
		if err != nil || p.Cover == nil || p.Cover.Generated != want {
			t.Fatalf("%s: cover %+v, err %v, want generated %v", id, p.Cover, err, want)
		}
	}
	var n int
	st.R.QueryRow("SELECT count(*) FROM uploaded_covers WHERE generated = 1").Scan(&n)
	if n != 2 {
		t.Fatalf("%d generated pictures", n)
	}
}

func TestClearGeneratedPlaylistArt(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := st.W.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must("INSERT INTO uploaded_covers(id, mime, width, height, data, created_at, generated) VALUES('pg_1', 'image/png', 600, 600, x'89504E47', 0, 1)")
	must("INSERT INTO uploaded_covers(id, mime, width, height, data, created_at, generated) VALUES('up_1', 'image/png', 600, 600, x'89504E47', 0, 0)")
	must("INSERT INTO playlists(id, owner_id, name, sort_key, version, created_at, updated_at, changed_seq, gen_cover_id, gen_key) VALUES('pl_gen', 'u_1', 'Gen', x'00', 1, 0, 0, 1, 'pg_1', 'k1')")
	must("INSERT INTO playlists(id, owner_id, name, sort_key, version, created_at, updated_at, changed_seq, cover_id, gen_cover_id, gen_key) VALUES('pl_up', 'u_1', 'Up', x'00', 1, 0, 0, 1, 'up_1', 'pg_1', 'k1')")

	if err := ClearGeneratedPlaylistArt(ctx, st); err != nil {
		t.Fatal(err)
	}
	cat := &catalog.Catalog{St: st}
	pGen, _, err := cat.Playlist(ctx, "u_1", "pl_gen", false)
	if err != nil || pGen.Cover != nil {
		t.Fatalf("pl_gen should fall back to null cover, got %+v err %v", pGen, err)
	}
	pUp, _, err := cat.Playlist(ctx, "u_1", "pl_up", false)
	if err != nil || pUp.Cover == nil || pUp.Cover.ID != "up_1" {
		t.Fatalf("pl_up must preserve explicit upload up_1, got %+v err %v", pUp, err)
	}
	var genCount int
	st.R.QueryRow("SELECT count(*) FROM uploaded_covers WHERE generated = 1").Scan(&genCount)
	if genCount != 0 {
		t.Fatalf("expected generated uploaded_covers deleted, got %d", genCount)
	}
}
