package catalog

// List benchmark: a synthetic library of 2,200 albums and 23,500 songs, the list,
// starred, random, library, playlist and feed calls timed with and without planner statistics. Not part of the normal
// test run: SEGNO_LISTBENCH=1 go test ./internal/catalog -run TestListBench -v -timeout 30m
// SEGNO_LISTBENCH_OUT=file writes the results as JSON lines.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"segno/internal/store"
)

// benchUser owns the bench library's user data and playlists.
const benchUser = "us_bench"

func benchWords(r *rand.Rand, n int) string {
	w := []string{"night", "blood", "river", "ghost", "silver", "the", "of", "dream", "black", "light", "storm", "winter",
		"fire", "lost", "eternal", "shadow", "moon", "glass"}
	var s []string
	for i := 0; i < n; i++ {
		s = append(s, w[r.IntN(len(w))])
	}
	t := strings.Join(s, " ")
	return strings.ToUpper(t[:1]) + t[1:]
}

func benchID(r *rand.Rand, p string) string {
	const a = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := []byte(p)
	for i := 0; i < 22; i++ {
		b = append(b, a[r.IntN(len(a))])
	}
	return string(b)
}

func benchSortKey(s string) []byte {
	b := make([]byte, 0, 2*len(s))
	for _, c := range strings.ToLower(s) {
		b = append(b, byte(c), 0x05)
	}
	return b
}

// buildBenchLibrary fills an opened store (migrations already applied to the empty database, as on a fresh install)
// with 1700 artists, 2200 albums and 23500 songs with real-sized documents, ratings, stars and plays, plus 11
// playlists. Seeded, so every branch gets the same rows.
func buildBenchLibrary(tb testing.TB, st *store.Store) {
	const nArtists, nAlbums, nSongs = 1700, 2200, 23500
	r := rand.New(rand.NewPCG(1, 2))
	now := time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC).UnixMilli()
	tx, err := st.W.Begin()
	if err != nil {
		tb.Fatal(err)
	}
	ex := func(q string, a ...any) {
		if _, err := tx.Exec(q, a...); err != nil {
			tb.Fatal(q, err)
		}
	}
	genres := []string{"Metal", "Progressive Metal", "Rock", "Jazz", "Death Metal", "Ambient", "Electronic", "Folk", "Classical", "Pop"}
	arts := make([]string, nArtists)
	names := make([]string, nArtists)
	for i := range arts {
		arts[i], names[i] = benchID(r, "ar_"), benchWords(r, 2)
		var starred any
		if r.IntN(15) == 0 {
			starred = now - r.Int64N(365*86400000)
		}
		ex(`INSERT INTO artists(id,name,sort_name,sort_key,letter,key,album_count,song_count,updated_at,changed_seq)
			VALUES(?,?,?,?,?,?,?,?,?,?)`, arts[i], names[i], names[i], benchSortKey(names[i]), names[i][:1],
			strings.ToLower(names[i]), 1, 10, now, i+1)
		if starred != nil {
			ex(`INSERT INTO user_artists(user_id,artist_id,starred_at,ud_seq) VALUES(?,?,?,?)`, benchUser, arts[i], starred, i+1)
		}
	}
	seq := nArtists + 1
	var songIDs []string
	for ai := 0; ai < nAlbums; ai++ {
		alb, cov, name := benchID(r, "al_"), benchID(r, "cv_"), benchWords(r, 3)
		art, year := r.IntN(nArtists), 1970+r.IntN(55)
		g := []string{genres[r.IntN(10)], genres[r.IntN(10)], genres[r.IntN(10)]}
		adoc, _ := json.Marshal(map[string]any{"sortName": name, "artistName": names[art], "genres": g,
			"releaseDate": map[string]int{"year": year, "month": 3, "day": 14}, "originalReleaseDate": map[string]int{"year": year},
			"label": benchWords(r, 2), "catalogNumber": "CAT-1234", "releaseTypes": []string{"album"},
			"comment": strings.Repeat("x", 900), "media": "CD"})
		created := now - r.Int64N(3*365*86400000)
		var starred, played any
		rating, pc := 0, 0
		if r.IntN(10) == 0 {
			rating = 1 + r.IntN(5)
		}
		if r.IntN(12) == 0 {
			starred = now - r.Int64N(365*86400000)
		}
		if r.IntN(3) == 0 {
			played, pc = now-r.Int64N(365*86400000), 1+r.IntN(30)
		}
		ex(`INSERT INTO covers(id,ext,mime,width,height,created_at) VALUES(?,?,?,?,?,?)`, cov, "jpg", "image/jpeg", 1200, 1200, created)
		ex(`INSERT INTO albums(id,library_id,dir,name,sort_name,sort_key,letter,artist_sort_key,name_key,artist_key,year,release_sort,
			art_cover_id,song_count,doc,created_at,updated_at,changed_seq)
			VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, alb, "lib1", names[art]+"/"+name, name, name, benchSortKey(name),
			name[:1], benchSortKey(names[art]), strings.ToLower(name), strings.ToLower(names[art]), year, fmt.Sprintf("%d-03-14", year),
			cov, 11, string(adoc), created, created, seq)
		if rating > 0 || starred != nil || played != nil {
			ex(`INSERT INTO user_albums(user_id,album_id,rating,starred_at,play_count,last_played_at,ud_seq) VALUES(?,?,?,?,?,?,?)`,
				benchUser, alb, rating, starred, pc, played, seq)
		}
		seq++
		ex(`INSERT INTO album_artists VALUES(?,?,1,0,?)`, alb, arts[art], names[art])
		n := nSongs / nAlbums
		if ai < nSongs%nAlbums {
			n++
		}
		for t := 1; t <= n; t++ {
			id, title, hash := benchID(r, "so_"), benchWords(r, 3), benchID(r, "")
			sdoc, _ := json.Marshal(map[string]any{"sortTitle": title, "artistName": names[art], "genres": g,
				"file": map[string]any{"suffix": "flac", "contentType": "audio/flac", "codec": "FLAC", "bitRate": 980000,
					"bitDepth": 16, "sampleRate": 44100, "channels": 2, "sizeBytes": 35000000, "contentHash": hash},
				"comment": strings.Repeat("y", 600), "composer": benchWords(r, 2)})
			var played, starred, removed any
			pc, rating, udSeq := 0, 0, 0
			if r.IntN(3) == 0 {
				played, pc = now-r.Int64N(365*86400000), 1+r.IntN(40)
			}
			if r.IntN(8) == 0 {
				rating = 1 + r.IntN(5)
			}
			if r.IntN(20) == 0 {
				starred = now - r.Int64N(365*86400000)
			}
			if played != nil || rating > 0 || starred != nil {
				udSeq = seq
			}
			if r.IntN(200) == 0 {
				removed = now - 1000 // tombstones and hidden songs
			}
			path := fmt.Sprintf("%s/%s/%02d %s.flac", names[art], name, t, title)
			ex(`INSERT INTO songs(id,album_id,library_id,path,path_noext,title,sort_key,title_key,disc,track,duration_ms,content_hash,
				size_bytes,mtime,year,doc,rg,rg_for,created_at,updated_at,changed_seq,removed_at)
				VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, alb, "lib1", path, strings.TrimSuffix(path, ".flac"),
				title, benchSortKey(title), strings.ToLower(title), 1, t, 240000+r.IntN(200000), hash, 35000000, 1, year, string(sdoc),
				`{"trackGainDb":-7.2,"trackPeak":0.97,"albumGainDb":-7.4,"albumPeak":0.99}`, hash+"/rsgain-3.5",
				created+int64(t), created+int64(t), seq, removed)
			if udSeq > 0 {
				ex(`INSERT INTO user_songs(user_id,song_id,rating,starred_at,play_count,last_played_at,ud_seq) VALUES(?,?,?,?,?,?,?)`,
					benchUser, id, rating, starred, pc, played, udSeq)
			}
			seq++
			ex(`INSERT INTO song_artists VALUES(?,?,0,0,?)`, id, arts[art], names[art])
			ex(`INSERT INTO song_artists VALUES(?,?,1,0,?)`, id, arts[art], names[art])
			songIDs = append(songIDs, id)
		}
	}
	for i := 0; i < 11; i++ {
		id := fmt.Sprintf("pl_bench%02d", i)
		ex(`INSERT INTO playlists(id,owner_id,name,sort_key,version,created_at,updated_at,changed_seq) VALUES(?,?,?,?,1,?,?,?)`,
			id, benchUser, fmt.Sprintf("Playlist %d", i), benchSortKey(fmt.Sprintf("playlist %d", i)), now, now, seq)
		seq++
		n := 20 + r.IntN(400)
		if i == 0 {
			n = 2159
		}
		for pos := 0; pos < n; pos++ {
			ex(`INSERT INTO playlist_songs VALUES(?,?,?)`, id, pos, songIDs[r.IntN(len(songIDs))])
		}
	}
	ex(`UPDATE meta SET value = ? WHERE key = 'seq'`, fmt.Sprint(seq))
	if err := tx.Commit(); err != nil {
		tb.Fatal(err)
	}
}

type benchCase struct {
	name string
	run  func(ctx context.Context, c *Catalog) (string, error) // returns a digest of the result
}

func listCase(name, typ, query string) benchCase {
	return benchCase{name, func(ctx context.Context, c *Catalog) (string, error) {
		p, _ := url.ParseQuery(query)
		page, err := c.List(ctx, typ, benchUser, p)
		if err != nil {
			return "", err
		}
		h := sha256.New()
		fmt.Fprint(h, page.Total)
		for _, it := range page.Items {
			fmt.Fprint(h, " ", ObjectID(it))
		}
		return hex.EncodeToString(h.Sum(nil))[:12], nil
	}}
}

func benchCases(head string) []benchCase {
	return []benchCase{
		listCase("albums name 500", "album", "limit=500"),
		listCase("albums playCount 50", "album", "sort=playCount&limit=50"),
		listCase("albums added 50", "album", "sort=added&limit=50"),
		listCase("albums starred 100", "album", "starred=true&limit=100"),
		listCase("artists name 500", "artist", "limit=500"),
		listCase("artists starred 100", "artist", "starred=true&limit=100"),
		listCase("playlists", "playlist", "limit=100"),
		{"library", func(ctx context.Context, c *Catalog) (string, error) {
			info, err := c.Library(ctx, benchUser)
			if err != nil {
				return "", err
			}
			return fmt.Sprint(info.Counts), nil
		}},
		{"feed at head", func(ctx context.Context, c *Catalog) (string, error) {
			f, err := c.Changes(ctx, benchUser, head, 500, nil)
			if err != nil {
				return "", err
			}
			return fmt.Sprint(len(f.Changes)), nil
		}},
		{"feed 300 changes", func(ctx context.Context, c *Catalog) (string, error) {
			f, _ := store.ReadFeedState(c.St.R)
			feed, err := c.Changes(ctx, benchUser, encodeCursor(f.Epoch, "c", fmt.Sprint(f.Head-300)), 500, nil)
			if err != nil {
				return "", err
			}
			return fmt.Sprint(len(feed.Changes)), nil
		}},
		{"library.changed probe", func(ctx context.Context, c *Catalog) (string, error) {
			f, _ := store.ReadFeedState(c.St.R)
			d, _, err := c.LibraryChanged(ctx, f.Head-300)
			return fmt.Sprint(d["types"]), err
		}},
	}
}

func TestListBench(t *testing.T) {
	if os.Getenv("SEGNO_LISTBENCH") == "" {
		t.Skip("SEGNO_LISTBENCH not set")
	}
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	buildBenchLibrary(t, st)
	t.Logf("library built in %s", time.Since(t0).Round(time.Millisecond))
	st.Close()
	var out *os.File
	if p := os.Getenv("SEGNO_LISTBENCH_OUT"); p != "" {
		if out, err = os.Create(p); err != nil {
			t.Fatal(err)
		}
		defer out.Close()
	}
	label := os.Getenv("SEGNO_LISTBENCH_LABEL")
	digests := map[string]string{}
	for _, state := range []string{"fresh", "analyzed"} {
		st, err := store.Open(ctx, dir) // a new read pool, so the planner sees the statistics of this state
		if err != nil {
			t.Fatal(err)
		}
		if state == "analyzed" {
			if _, err := st.W.Exec("ANALYZE"); err != nil {
				t.Fatal(err)
			}
			st.Close()
			if st, err = store.Open(ctx, dir); err != nil {
				t.Fatal(err)
			}
		}
		c := &Catalog{St: st, Now: time.Now}
		head, err := headCursor(c)
		if err != nil {
			t.Fatal(err)
		}
		for _, bc := range benchCases(head) {
			var d []time.Duration
			var digest string
			for i := 0; i < 18; i++ {
				s := time.Now()
				if digest, err = bc.run(ctx, c); err != nil {
					t.Fatal(bc.name, err)
				}
				if i >= 3 {
					d = append(d, time.Since(s))
				}
			}
			sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
			p50 := float64(d[len(d)/2].Microseconds()) / 1000
			if prev, ok := digests[bc.name]; ok && prev != digest {
				t.Errorf("%s: result differs between states (%s vs %s)", bc.name, prev, digest)
			}
			digests[bc.name] = digest
			t.Logf("%-9s %-26s %8.2f ms  %s", state, bc.name, p50, digest)
			if out != nil {
				b, _ := json.Marshal(map[string]any{"label": label, "state": state, "case": bc.name, "p50ms": p50, "digest": digest})
				fmt.Fprintln(out, string(b))
			}
		}
		st.Close()
	}
}
