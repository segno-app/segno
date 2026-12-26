package catalog

import (
	"context"
	"testing"

	"segno/internal/store"
)

// PlaylistRows counts and sums only live, visible songs, matching the API playlist response.
func TestPlaylistRowsExcludesRemovedAndHiddenSongs(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, q := range []string{
		"INSERT INTO users(id, name, password_hash, created_at) VALUES('us_1', 'alice', 'x', 0)",
		"INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, name_key, artist_key, doc, created_at, updated_at, changed_seq, song_count) VALUES('al_1', 'main', 'd', 'A', 'a', x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 3)",
		"INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, track, duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) VALUES('so_live', 'al_1', 'main', '1.flac', '1', 'Live', x'01', 'live', 1, 1, 180000, 'h1', 1, 1, '{}', 0, 0, 1)",
		"INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, track, duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, removed_at, changed_seq) VALUES('so_rem', 'al_1', 'main', '2.flac', '2', 'Removed', x'02', 'removed', 1, 2, 200000, 'h2', 1, 1, '{}', 0, 0, 10, 1)",
		"INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, track, duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, hidden_at, changed_seq) VALUES('so_hid', 'al_1', 'main', '3.flac', '3', 'Hidden', x'03', 'hidden', 1, 3, 220000, 'h3', 1, 1, '{}', 0, 0, 10, 1)",
		"INSERT INTO playlists(id, name, sort_key, owner_id, public, version, created_at, updated_at, changed_seq) VALUES('pl_1', 'Mix', x'01', 'us_1', 0, 1, 0, 100, 1)",
		"INSERT INTO playlist_songs(playlist_id, pos, song_id) VALUES('pl_1', 0, 'so_live'), ('pl_1', 1, 'so_rem'), ('pl_1', 2, 'so_hid')",
	} {
		if _, err := st.W.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	cat := &Catalog{St: st}
	rows, err := cat.PlaylistRows(ctx, "us_1")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].Tracks != 1 || rows[0].DurationMs != 180000 {
		t.Fatalf("got %+v; want 1 track / 180000 ms", rows)
	}
}
