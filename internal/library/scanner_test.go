package library

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"segno/internal/store"
	"segno/internal/synthlib"
)

// Identity tests (ADR-12, requirements §1.2) over synthetic libraries. They need ffmpeg.

type env struct {
	t    *testing.T
	root string
	st   *store.Store
	sc   *Scanner
	now  time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	data := t.TempDir()
	st, err := store.Open(ctx, data)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	e := &env{t: t, root: t.TempDir(), st: st, now: time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)}
	e.sc = &Scanner{St: st, Root: Root{ID: "main", Path: e.root}, DataDir: data, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) build(albums ...synthlib.Album) {
	e.t.Helper()
	if err := synthlib.Build(context.Background(), e.root, albums); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) scan(req Request) *Report {
	e.t.Helper()
	rep := &Report{}
	if err := e.sc.Scan(context.Background(), req, rep); err != nil {
		e.t.Fatal(err)
	}
	e.now = e.now.Add(time.Second)
	return rep
}

// expect records that the test, acting as Segno, changes rel on purpose: the library is Segno's own (BP-SCAN-05), and
// anything gone that Segno did not record halts it. The top folder is recorded, so everything below it is covered.
func (e *env) expect(rel string) {
	e.t.Helper()
	top := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
	if err := ExpectChange(context.Background(), e.st, "main", top, e.now.UnixMilli()); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) rm(rel string) {
	e.t.Helper()
	e.expect(rel)
	if err := os.RemoveAll(filepath.Join(e.root, rel)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) mv(from, to string) {
	e.t.Helper()
	e.expect(from)
	os.MkdirAll(filepath.Dir(filepath.Join(e.root, to)), 0o755)
	if err := os.Rename(filepath.Join(e.root, from), filepath.Join(e.root, to)); err != nil {
		e.t.Fatal(err)
	}
}

// songs returns live songs as "path=id".
func (e *env) songs() map[string]string {
	e.t.Helper()
	rows, err := e.st.R.Query("SELECT path, id FROM songs WHERE removed_at IS NULL")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var p, id string
		rows.Scan(&p, &id)
		out[p] = id
	}
	return out
}

func (e *env) one(q string, args ...any) string {
	e.t.Helper()
	var v string
	if err := e.st.R.QueryRow(q, args...).Scan(&v); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return v
}

func (e *env) count(q string, args ...any) int {
	var n int
	if err := e.st.R.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func ttags(artist, album, title string, track int) map[string]string {
	return map[string]string{"ARTIST": artist, "ALBUMARTIST": artist, "ALBUM": album, "TITLE": title,
		"TRACKNUMBER": itoa(track), "DATE": "2001"}
}

func itoa(n int) string    { return strconv.Itoa(n) }
func jsonNum(n int) string { return strconv.Itoa(n) }

func album(dir, artist, name string, freq int, titles ...string) synthlib.Album {
	a := synthlib.Album{Dir: dir}
	for i, t := range titles {
		a.Tracks = append(a.Tracks, synthlib.Track{File: fmt.Sprintf("%02d %s.flac", i+1, t), Tags: ttags(artist, name, t, i+1),
			Frequency: freq + i*10})
	}
	return a
}

func requireFFmpeg(t *testing.T) {
	if testing.Short() {
		t.Skip("needs ffmpeg")
	}
}

func TestScanBasic(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(synthlib.Basic()...)
	rep := e.scan(Request{})
	if rep.FilesSeen != 8 || rep.Added != 8 {
		t.Fatalf("files %d added %d, report %+v", rep.FilesSeen, rep.Added, rep)
	}
	if len(rep.Errors) != 1 || !strings.Contains(rep.Errors[0].Path, "Zeta/Broken/segno.json") {
		t.Errorf("errors = %+v, want the broken sidecar", rep.Errors)
	}
	if got := e.one("SELECT discs FROM albums WHERE name = 'Double'"); !strings.Contains(got, `"disc":2`) {
		t.Errorf("Double discs = %s", got)
	}
	if got := e.one("SELECT json_extract(doc, '$.artistName') FROM albums WHERE name = 'Mix'"); got != "Various Artists" {
		t.Errorf("Mix artist = %q", got)
	}
	if got := e.one("SELECT title FROM songs WHERE path = 'Epsilon/Fixed/01 wrong.flac'"); got != "Wrong" {
		t.Errorf("title = %q, want the file tag's: the sidecar describes only the album", got)
	}
	if got := e.one("SELECT name || '|' || ext_id FROM albums WHERE dir = 'Epsilon/Fixed'"); got != "Fixed|epsilon-fixed" {
		t.Errorf("sidecar album = %q", got)
	}
	// Broken sidecar: embedded tags apply.
	if got := e.one("SELECT name FROM albums WHERE dir = 'Zeta/Broken'"); got != "Broken" {
		t.Errorf("broken sidecar album = %q", got)
	}
	if n := e.count("SELECT count(*) FROM artists WHERE removed_at IS NULL"); n != 7 {
		t.Errorf("artists = %d", n) // Alpha Beta Gamma Delta Various Epsilon Zeta
	}
	// The scan reads no artwork (REQ-ART-01): no album has a cover until the album provider ran.
	if n := e.count("SELECT count(*) FROM albums WHERE art_cover_id IS NOT NULL OR art_state IS NOT NULL"); n != 0 {
		t.Errorf("albums with artwork after a scan = %d", n)
	}

	// An unchanged rescan writes nothing, even a full one.
	seq := e.one("SELECT value FROM meta WHERE key = 'seq'")
	gen := e.one("SELECT value FROM meta WHERE key = 'generation'")
	e.scan(Request{})
	rep = e.scan(Request{Full: true})
	if rep.Added+rep.Updated+rep.Removed+rep.Revived != 0 {
		t.Errorf("full rescan changed something: %+v", rep)
	}
	if g := e.one("SELECT value FROM meta WHERE key = 'generation'"); g != gen {
		t.Errorf("generation moved on an unchanged rescan: %s -> %s (seq %s -> %s)", gen, g, seq,
			e.one("SELECT value FROM meta WHERE key = 'seq'"))
	}
}

// The non-atomic replace: the old files go in one scan, the new ones (other bytes) arrive in the next.
func TestReplaceInTwoScans(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/2001 X", "A", "X", 200, "One", "Two"))
	e.scan(Request{})
	before := e.songs()
	albumID := e.one("SELECT id FROM albums")
	e.st.W.Exec("INSERT INTO user_songs(user_id, song_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM songs WHERE path = 'A/2001 X/01 One.flac'")
	e.st.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 4, 1 FROM albums")
	e.st.W.Exec("INSERT INTO user_artists(user_id, artist_id, play_count, ud_seq) SELECT 'u_1', id, 2, 1 FROM artists")

	e.rm("A/2001 X")
	os.MkdirAll(filepath.Join(e.root, "A/2001 X"), 0o755)
	e.scan(Request{})
	if n := e.count("SELECT count(*) FROM songs WHERE removed_at IS NULL"); n != 0 {
		t.Fatalf("live songs after removal: %d", n)
	}
	if n := e.count("SELECT count(*) FROM albums WHERE removed_at IS NOT NULL"); n != 1 {
		t.Fatalf("album tombstone missing")
	}
	e.build(album("A/2001 X", "A", "X", 700, "One", "Two")) // new bytes
	rep := e.scan(Request{})
	if rep.Revived != 2 {
		t.Errorf("revived = %d", rep.Revived)
	}
	if after := e.songs(); !equal(before, after) {
		t.Errorf("song ids changed:\n%v\n%v", before, after)
	}
	if id := e.one("SELECT id FROM albums WHERE removed_at IS NULL"); id != albumID {
		t.Errorf("album id %s -> %s", albumID, id)
	}
	if r := e.one("SELECT u.rating FROM songs s JOIN user_songs u ON u.song_id = s.id WHERE s.path = 'A/2001 X/01 One.flac'"); r != "5" {
		t.Errorf("rating lost: %s", r)
	}
	// The feed gives a revived item before its user data (BP-FEED-02): ud_seq after changed_seq.
	if n := e.count("SELECT count(*) FROM songs s JOIN user_songs u ON u.song_id = s.id WHERE u.ud_seq > s.changed_seq"); n != 1 {
		t.Errorf("revived songs with user data after the song: %d", n)
	}
	if n := e.count("SELECT count(*) FROM albums a JOIN user_albums u ON u.album_id = a.id WHERE u.ud_seq > a.changed_seq"); n != 1 {
		t.Errorf("revived album's user data not after the album: %d", n)
	}
	if n := e.count("SELECT count(*) FROM artists a JOIN user_artists u ON u.artist_id = a.id WHERE u.ud_seq > a.changed_seq"); n != 1 {
		t.Errorf("revived artist's user data not after the artist: %d", n)
	}
}

// A folder moved outside the inbox flow is a new album: only Segno moves folders, and it keeps folder and album id
// equal, so there is no moved-folder matching. The old album is a tombstone.
func TestMovedFolderIsNewAlbum(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two"))
	e.scan(Request{})
	ids := e.songs()
	albumID := e.one("SELECT id FROM albums")
	e.mv("A/X", "A/2001 X")
	e.scan(Request{})
	after := e.songs()
	if len(after) != 2 {
		t.Fatalf("live songs %v", after)
	}
	for _, id := range after {
		for _, old := range ids {
			if id == old {
				t.Errorf("song id %s moved with the folder", id)
			}
		}
	}
	if id := e.one("SELECT id FROM albums WHERE removed_at IS NULL"); id == albumID {
		t.Errorf("album id %s moved with the folder", id)
	}
	if n := e.count("SELECT count(*) FROM albums WHERE id = ? AND removed_at IS NOT NULL", albumID); n != 1 {
		t.Errorf("old album not a tombstone")
	}
}

// Re-tag (a renamed title in the file tags), and a re-encode in place (same path, other bytes).
func TestRetagAndReencode(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two"))
	e.scan(Request{})
	ids := e.songs()
	a := album("A/X", "A", "X", 200, "One (2011 Remaster)", "Two")
	a.Tracks[0].File = "01 One.flac"
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "X (Remastered)"}}
	e.build(a)
	e.scan(Request{})
	if !equal(ids, e.songs()) {
		t.Errorf("re-tag changed ids")
	}
	if got := e.one("SELECT title FROM songs WHERE path = 'A/X/01 One.flac'"); got != "One (2011 Remaster)" {
		t.Errorf("title = %q", got)
	}
	// A re-encode in place: the files match by path (rule 2), and the folder keeps its album (whatever its name).
	e.build(album("A/X", "A", "X", 900, "One", "Two"))
	e.rm("A/X/segno.json")
	e.scan(Request{})
	if !equal(ids, e.songs()) {
		t.Errorf("re-encode changed ids")
	}
}

// A duplicate copy in another folder stays a separate album with new ids; a folder keeps its album whatever it holds
// (managed library: a folder is one album).
func TestDuplicateAndReusedFolder(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two"))
	e.scan(Request{})
	e.build(album("A/X copy", "A", "X", 200, "One", "Two")) // same bytes
	rep := e.scan(Request{})
	if n := e.count("SELECT count(DISTINCT id) FROM albums WHERE removed_at IS NULL"); n != 2 {
		t.Errorf("albums = %d, want 2", n)
	}
	if n := e.count("SELECT count(*) FROM songs WHERE removed_at IS NULL"); n != 4 {
		t.Errorf("songs = %d, want 4", n)
	}
	dup := 0
	for _, w := range rep.Warnings {
		if strings.HasPrefix(w.Reason, "duplicate_of:") {
			dup++
		}
	}
	if dup == 0 {
		t.Errorf("no duplicate warning: %+v", rep.Warnings)
	}

	// Other music in A/X (as a replacement brings): the folder keeps its album id.
	old := e.one("SELECT id FROM albums WHERE dir = 'A/X'")
	e.rm("A/X")
	e.build(album("A/X", "B", "Other", 500, "Alpha", "Beta"))
	e.scan(Request{})
	if id := e.one("SELECT id FROM albums WHERE dir = 'A/X' AND removed_at IS NULL"); id != old {
		t.Errorf("folder A/X: album %s, want %s", id, old)
	}
}

// A remaster in the same folder with "(feat …)" titles, a bonus track and a disc layout change keeps the album and
// the songs by disc + track.
func TestRemasterSameFolder(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two"))
	e.scan(Request{})
	ids := e.songs()
	albumID := e.one("SELECT id FROM albums")
	e.rm("A/X")
	e.build(album("A/X", "A", "X", 800, "One (feat. B)", "Two - 2011 Remaster", "Bonus"))
	e.scan(Request{})
	after := e.songs()
	if after["A/X/01 One (feat. B).flac"] != ids["A/X/01 One.flac"] || after["A/X/02 Two - 2011 Remaster.flac"] != ids["A/X/02 Two.flac"] {
		t.Errorf("remaster lost song ids:\n%v\n%v", ids, after)
	}
	if id := e.one("SELECT id FROM albums WHERE removed_at IS NULL"); id != albumID {
		t.Errorf("album id changed")
	}
	if n := e.one("SELECT song_count FROM albums"); n != "3" {
		t.Errorf("songCount = %s", n)
	}
}

// A removed file leaves the album; songCount counts the files present.
func TestRemovedFile(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	a := album("A/X", "A", "X", 200, "One", "Two", "Three")
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "X"}}
	e.build(a)
	e.scan(Request{})
	e.rm("A/X/03 Three.flac")
	rep := e.scan(Request{})
	if len(rep.Warnings) != 0 || len(rep.Errors) != 0 {
		t.Errorf("issues: %+v %+v", rep.Warnings, rep.Errors)
	}
	if rep.Removed != 1 {
		t.Errorf("removed = %d", rep.Removed)
	}
	if n := e.one("SELECT song_count FROM albums"); n != "2" {
		t.Errorf("songCount = %s", n)
	}
}

func TestDescription(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	a := album("Satriani/2003 X", "Joe Satriani", "x", 200, "One")
	a.Tracks[0].Tags["GENRE"] = "Rock;shred" // the sidecar's tags win over file genres (BP-TAG-06)
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 123, "name": "The X",
		"credits": map[string]any{"artists": []any{map[string]any{"id": 7, "name": "Satriani"}, map[string]any{"id": 8, "name": "Vai"}},
			"with": []any{map[string]any{"id": 9, "name": "Guest"}}},
		"year": 2003, "releaseType": 5, "tags": []any{"kawaii.metal"},
		"edition": map[string]any{"recordLabel": "Epic", "catalogueNumber": "E-1"}}}
	e.build(a)
	e.scan(Request{})
	if got := e.one("SELECT name || '|' || ext_id || '|' || year || '|' || json_extract(doc, '$.artistName') || '|' || " +
		"json_extract(doc, '$.recordLabel') || '|' || json_extract(doc, '$.tags[0]') || '|' || json_extract(doc, '$.releaseTypes[0]') FROM albums"); got != "The X|123|2003|Satriani & Vai|Epic|Kawaii Metal|ep" {
		t.Errorf("album = %q", got)
	}
	if n := e.count("SELECT count(*) FROM album_artists WHERE role = 2"); n != 1 {
		t.Errorf("guests = %d", n)
	}
	if got := e.one("SELECT json_extract(doc, '$.artistName') FROM songs"); got != "Satriani & Vai" {
		t.Errorf("song shows its album's artists: %q", got)
	}
	if got := e.one("SELECT json_extract(doc, '$.tags') FROM songs"); got != `["Kawaii Metal"]` {
		t.Errorf("song tags = %s, want the album's from the sidecar", got)
	}
	// Genres are the sidecar's tags.
	if got := e.one("SELECT json_extract(s.doc, '$.genres') || json_extract(a.doc, '$.genres') FROM songs s JOIN albums a ON a.id = s.album_id"); got != `["Kawaii Metal"]["Kawaii Metal"]` {
		t.Errorf("song|album genres = %s, want the sidecar's tags", got)
	}
	// Edition fields: year stays the original year, edition.year is the edition's release.
	ed := album("CCR/1969 Green River", "CCR", "Green River", 500, "Lodi")
	ed.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "Green River", "year": 1969,
		"edition": map[string]any{"media": "CD", "year": 1987, "title": "West German Edition",
			"recordLabel": "Fantasy Germany", "catalogueNumber": "FCD 8393-2"}}}
	e.build(ed)
	e.scan(Request{})
	if got := e.one("SELECT year || '|' || json_extract(doc, '$.originalReleaseDate.year') || '|' || " +
		"json_extract(doc, '$.releaseDate.year') || '|' || json_extract(doc, '$.recordLabel') || '|' || " +
		"json_extract(doc, '$.catalogNumber') FROM albums WHERE name = 'Green River'"); got != "1969|1969|1969|Fantasy Germany|FCD 8393-2" {
		t.Errorf("edition = %q", got)
	}
	if got := e.one("SELECT json_extract(doc, '$.edition.year') || '|' || json_extract(doc, '$.edition.title') || '|' || " +
		"json_extract(doc, '$.media') FROM albums WHERE name = 'Green River'"); got != "1987|West German Edition|CD" {
		t.Errorf("edition = %q", got)
	}
	// The same artist id with another spelling is one artist.
	b := album("Satriani/2005 Y", "Joe Satriani", "y", 300, "Two")
	b.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "Y",
		"credits": map[string]any{"artists": []any{map[string]any{"id": 7, "name": "Joe Satriani"}}}}}
	e.build(b)
	e.scan(Request{})
	if n := e.count("SELECT count(*) FROM artists WHERE ext_id = '7'"); n != 1 {
		t.Errorf("artist with id 7: %d", n)
	}
	// Its name: the spelling most of its albums use, the newest album's on a tie. Album artists so far:
	// "Satriani" (The X, 2003, with Vai) and "Joe Satriani" (Y, no year).
	if got := e.one("SELECT name FROM artists WHERE ext_id = '7'"); got != "Satriani" {
		t.Errorf("tie: %q, want the newer album's spelling", got)
	}
	c := album("Satriani/2010 Z", "Joe Satriani", "z", 300, "Three")
	c.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "Z", "year": 2010,
		"credits": map[string]any{"artists": []any{map[string]any{"id": 7, "name": "Joe Satriani"}}}}}
	e.build(c)
	e.scan(Request{})
	if got := e.one("SELECT name FROM artists WHERE ext_id = '7'"); got != "Joe Satriani" {
		t.Errorf("most common: %q", got)
	}
}

func TestArtistKeyAndCreatedAt(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("B/One", "Béla Fleck & The Flecktones", "One", 200, "a"),
		album("B/Two", "Bela Fleck and the Flecktones", "Two", 300, "b"))
	old := time.Date(2010, 1, 2, 3, 4, 5, 0, time.UTC)
	os.Chtimes(filepath.Join(e.root, "B/One/01 a.flac"), old, old)
	e.scan(Request{})
	if n := e.count("SELECT count(*) FROM artists WHERE removed_at IS NULL"); n != 1 {
		t.Errorf("artists = %d, want 1", n)
	}
	if got := e.one("SELECT created_at FROM albums WHERE name = 'One'"); got != jsonNum(int(old.UnixMilli())) {
		t.Errorf("createdAt on first import = %s, want the file mtime", got)
	}
	// Later albums are dated by their files too (the managed library has no "first import"): hardlinks keep
	// the originals' times.
	e.build(album("C/Three", "C", "Three", 400, "c"))
	os.Chtimes(filepath.Join(e.root, "C/Three/01 c.flac"), old, old)
	e.scan(Request{})
	if got := e.one("SELECT created_at FROM albums WHERE name = 'Three'"); got != jsonNum(int(old.UnixMilli())) {
		t.Errorf("createdAt of a later album = %s, want the file mtime", got)
	}
}

func TestMissingRootDeletesNothing(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One"))
	e.scan(Request{})
	e.rm("A")
	rep := e.scan(Request{})
	if !rep.Failed {
		t.Errorf("empty root did not fail the scan")
	}
	if n := e.count("SELECT count(*) FROM songs WHERE removed_at IS NULL"); n != 1 {
		t.Errorf("songs removed from an empty root")
	}
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	ka, kb := make([]string, 0), make([]string, 0)
	for k, v := range a {
		ka = append(ka, k+v)
	}
	for k, v := range b {
		kb = append(kb, k+v)
	}
	sort.Strings(ka)
	sort.Strings(kb)
	return strings.Join(ka, ",") == strings.Join(kb, ",")
}

// A unit that splits (a Bonus folder next to the disc folders) or merges (a stray file in the artist folder) must not
// tombstone the songs that moved into the new units.
func TestUnitSplitAndMerge(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	d := album("Art/Album", "Art", "Album", 200, "A", "B")
	d.Tracks[0].File, d.Tracks[1].File = "CD1/01 A.flac", "CD2/01 B.flac"
	d.Tracks[1].Tags["TRACKNUMBER"] = "1"
	e.build(d, album("Art/2001 Other", "Art", "Other", 600, "X"))
	e.scan(Request{})
	before := e.songs()
	e.expect("Art") // the units change shape: as if Segno did it (a managed library halts otherwise)
	e.build(synthlib.Album{Dir: "Art/Album/Bonus", Tracks: []synthlib.Track{{File: "01 C.flac",
		Tags: ttags("Art", "Album", "C", 1), Frequency: 900}}})
	e.scan(Request{})
	e.scan(Request{})
	if n := len(e.songs()); n != 4 {
		t.Fatalf("after split: %d live songs, want 4: %v", n, e.songs())
	}
	for p, id := range before {
		if e.songs()[p] != id {
			t.Errorf("split changed the id of %s", p)
		}
	}
	e.expect("Art")
	e.build(synthlib.Album{Dir: "Art", Tracks: []synthlib.Track{{File: "stray.flac", Tags: ttags("Art", "Stray", "S", 1),
		Frequency: 950}}})
	e.scan(Request{})
	if n := len(e.songs()); n != 5 {
		t.Fatalf("after merge: %d live songs, want 5", n)
	}
	e.rm("Art/stray.flac")
	e.scan(Request{})
	if n := len(e.songs()); n != 4 {
		t.Fatalf("after unmerge: %d live songs, want 4: %v", n, e.songs())
	}
}

// A root given as a symlink is scanned at its target.
func TestSymlinkRoot(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One"))
	link := filepath.Join(t.TempDir(), "music")
	if err := os.Symlink(e.root, link); err != nil {
		t.Skip(err)
	}
	e.sc.Root.Path = link
	e.scan(Request{})
	e.scan(Request{})
	if n := len(e.songs()); n != 1 {
		t.Fatalf("live songs = %d", n)
	}
}

// A file that cannot be read keeps its song; after the permission is fixed a quick scan reads the unit again.
func TestUnreadableFile(t *testing.T) {
	requireFFmpeg(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One", "Two"))
	e.scan(Request{})
	ids := e.songs()
	p := filepath.Join(e.root, "A/X/01 One.flac")
	os.Chmod(p, 0)
	rep := e.scan(Request{Full: true})
	if len(rep.Errors) == 0 || rep.Removed != 0 {
		t.Errorf("unreadable: errors %v removed %d", rep.Errors, rep.Removed)
	}
	os.Chmod(p, 0o644)
	e.scan(Request{})
	if !equal(ids, e.songs()) {
		t.Errorf("ids changed: %v -> %v", ids, e.songs())
	}
	if n := e.count("SELECT count(*) FROM units WHERE fingerprint = ''"); n != 0 {
		t.Errorf("unit still marked for re-reading")
	}
}

// Renaming an album through its sidecar re-sends its songs (they carry albumName), and a revived song
// re-sends its user data.
func TestSongFollowsAlbumAndUserdataRevives(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	e.build(album("A/X", "A", "X", 200, "One"))
	e.scan(Request{})
	seq := e.one("SELECT changed_seq FROM songs")
	a := album("A/X", "A", "X", 200)
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": "x", "name": "X (Deluxe)"}}
	e.build(a)
	e.scan(Request{})
	if e.one("SELECT changed_seq FROM songs") == seq {
		t.Error("song not re-sent after the album rename")
	}
	e.st.W.Exec("INSERT INTO user_songs(user_id, song_id, rating, ud_seq) SELECT 'u_1', id, 3, 1 FROM songs")
	e.rm("A/X/01 One.flac")
	e.scan(Request{})
	e.build(album("A/X", "A", "X", 200, "One"))
	e.scan(Request{})
	if e.one("SELECT ud_seq FROM user_songs") == "1" {
		t.Error("revived song kept its old ud_seq")
	}
}

// Disc folders without disc markers ("folder_1", "folder_2") form one album when their files' tags say so: the same
// ALBUM and different DISCNUMBERs (e.g. Ayreon "The Theory of Everything").
func TestDiscFoldersByTags(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	tr := func(file, title string, disc, track, freq int) synthlib.Track {
		tg := ttags("Ayreon", "The Theory of Everything", title, track)
		tg["DISCNUMBER"] = strconv.Itoa(disc)
		return synthlib.Track{File: file, Tags: tg, Frequency: freq}
	}
	e.build(synthlib.Album{Dir: "ayreon/Ayreon - The Theory of Everything", Tracks: []synthlib.Track{
		tr("folder_1/01 Fluctuations.flac", "Fluctuations", 2, 1, 200), tr("folder_1/02 Transformation.flac", "Transformation", 2, 2, 210),
		tr("folder_2/01 Prologue.flac", "Prologue", 1, 1, 300), tr("folder_2/02 Part 1.flac", "Part 1", 1, 2, 310),
	}, Files: map[string][]byte{"cover.jpg": nil}})
	// Same album name in sibling folders but no disc numbers: still separate albums.
	e.build(synthlib.Album{Dir: "B/Album", Tracks: []synthlib.Track{
		{File: "Studio/01 a.flac", Tags: ttags("B", "Album", "a", 1), Frequency: 400},
		{File: "Live/01 b.flac", Tags: ttags("B", "Album", "b", 1), Frequency: 410},
	}})
	e.scan(Request{})
	if got := e.one("SELECT song_count || '|' || discs FROM albums WHERE name = 'The Theory of Everything'"); !strings.HasPrefix(got, "4|") ||
		!strings.Contains(got, `"disc":2`) {
		t.Errorf("album = %q", got)
	}
	if n := e.count("SELECT count(*) FROM albums WHERE name = 'Album'"); n != 2 {
		t.Errorf("Studio/Live albums = %d, want 2", n)
	}
	if got := e.one("SELECT disc FROM songs WHERE title = 'Prologue'"); got != "1" {
		t.Errorf("Prologue disc = %s", got)
	}
}

// A sidecar in a directory without audio makes it the album directory of its leaf subdirectories,
// whatever their names and tags say (a bonus disc without disc marker or disc tags, discs with their own album names).
func TestDiscFoldersBySidecar(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	tr := func(file, album, title string, track, freq int) synthlib.Track {
		return synthlib.Track{File: file, Tags: ttags("OSI", album, title, track), Frequency: freq}
	}
	osi := synthlib.Album{Dir: "OSI - 2003 - Office of Strategic Influence", Tracks: []synthlib.Track{
		tr("OSI - Office of Strategic Influence/01 The New Math.flac", "Office of Strategic Influence", "The New Math", 1, 200),
		tr("OSI - Office of Strategic Influence/02 OSI.flac", "Office of Strategic Influence", "OSI", 2, 210),
		tr("OSI - Office of Strategic Influence (Bonus CD)/01 New Mama.flac", "Office of Strategic Influence (Bonus CD)", "New Mama", 1, 300),
	}}
	osi.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 56112, "name": "Office of Strategic Influence"}}
	// The same layout without a sidecar stays two albums (no disc markers, no disc tags).
	bare := synthlib.Album{Dir: "B/Album", Tracks: []synthlib.Track{
		{File: "Album/01 a.flac", Tags: ttags("B", "Album", "a", 1), Frequency: 400},
		{File: "Album (Bonus CD)/01 b.flac", Tags: ttags("B", "Album (Bonus CD)", "b", 1), Frequency: 410},
	}}
	e.build(osi, bare)
	e.scan(Request{})
	if got := e.one("SELECT song_count || '|' || ext_id FROM albums WHERE name = 'Office of Strategic Influence'"); got != "3|56112" {
		t.Errorf("album = %q", got)
	}
	if n := e.count("SELECT count(*) FROM albums WHERE name LIKE 'Office of Strategic Influence%'"); n != 1 {
		t.Errorf("OSI albums = %d, want 1", n)
	}
	// Rule 5 of REQ-TAG-07: discs numbered by directory in alphabetical order, the bonus disc second.
	if got := e.one("SELECT disc FROM songs WHERE title = 'New Mama'"); got != "2" {
		t.Errorf("New Mama disc = %s", got)
	}
	if got := e.one("SELECT disc FROM songs WHERE title = 'OSI'"); got != "1" {
		t.Errorf("OSI disc = %s", got)
	}
	if n := e.count("SELECT count(*) FROM albums WHERE name LIKE 'Album%'"); n != 2 {
		t.Errorf("albums without sidecar = %d, want 2", n)
	}
}

// Songs show their album's artists, spelled as the album says, whatever the track credit or title
// says; guests (`with`) belong to the album only; track credits never become artists outside compilations.
func TestSongsShowAlbumArtists(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	a := album("BABYMETAL/2025 METAL FORTH", "BABYMETAL", "METAL FORTH", 300, "RATATATA", "Kon", "Algorism")
	a.Tracks[0].Tags["ARTIST"] = "BABYMETAL & Electric Callboy"
	a.Tracks[1].Tags["TITLE"] = "Kon (feat. Electric Callboy)"
	a.Tracks[2].Tags["TITLE"] = "Electric Callboyz"
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "METAL FORTH",
		"credits": map[string]any{"artists": []any{map[string]any{"id": 1, "name": "BABYMETAL"}},
			"with": []any{map[string]any{"id": 2, "name": "Electric Callboy"}}}}}
	e.build(a)
	e.scan(Request{})
	got := e.one("SELECT group_concat(s.title || '=' || (SELECT group_concat(ar.name, '+') FROM song_artists x JOIN artists ar " +
		"ON ar.id = x.artist_id WHERE x.song_id = s.id AND x.role = 0), '; ') FROM (SELECT * FROM songs ORDER BY track) s")
	want := "RATATATA=BABYMETAL; Kon (feat. Electric Callboy)=BABYMETAL; Electric Callboyz=BABYMETAL"
	if got != want {
		t.Errorf("song artists\n got %s\nwant %s", got, want)
	}
	if got := e.one("SELECT group_concat(DISTINCT json_extract(doc, '$.artistName')) FROM songs"); got != "BABYMETAL" {
		t.Errorf("song artist names %q", got)
	}
	if n := e.count("SELECT count(*) FROM artists WHERE name LIKE '%&%'"); n != 0 {
		t.Errorf("%d fictional artists", n)
	}
}

// A described compilation or soundtrack is by Various Artists (one shared artist), whatever musicInfo.artists says;
// songs keep their track artists; a tag-only compilation keeps its tagged album artist.
func TestDescribedCompilationIsVariousArtists(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	ost := album("OST/2001 Film", "", "Film", 200, "Main Theme", "Love Song")
	ost.Tracks[0].Tags["ARTIST"] = "Composer"
	ost.Tracks[1].Tags["ARTIST"] = "Singer"
	for _, tr := range ost.Tracks {
		tr.Tags["ALBUMARTIST"] = "Composer & Singer" // the long joined list
	}
	ost.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 501, "name": "Film", "releaseType": 3,
		"credits": map[string]any{"artists": []any{map[string]any{"id": 1, "name": "Composer"}, map[string]any{"id": 2, "name": "Singer"}}}}}
	mix := album("Mixes/2010 Hits", "", "Hits", 300, "A", "B")
	mix.Tracks[0].Tags["ARTIST"] = "Alpha"
	mix.Tracks[1].Tags["ARTIST"] = "Beta"
	for _, tr := range mix.Tracks {
		delete(tr.Tags, "ALBUMARTIST")
	}
	mix.Sidecar = map[string]any{"version": 1, "album": map[string]any{"name": "Hits", "releaseType": 7}}
	best := album("Gamma/2012 Best Of", "Gamma", "Best Of", 400, "C")
	best.Tracks[0].Tags["COMPILATION"] = "1"
	e.build(ost, mix, best)
	e.scan(Request{})

	for _, name := range []string{"Film", "Hits"} {
		if got := e.one("SELECT json_extract(doc, '$.artistName') || '|' || json_extract(doc, '$.isCompilation') || '|' || "+
			"(SELECT group_concat(ar.name) FROM album_artists x JOIN artists ar ON ar.id = x.artist_id WHERE x.album_id = a.id AND x.role = 1) "+
			"FROM albums a WHERE name = ?", name); got != "Various Artists|1|Various Artists" {
			t.Errorf("%s: %q", name, got)
		}
	}
	if n := e.count("SELECT count(*) FROM artists WHERE key = 'various artists'"); n != 1 {
		t.Errorf("Various Artists artists: %d, want one shared", n)
	}
	if got := e.one("SELECT group_concat(json_extract(doc, '$.artistName') || '/' || json_extract(doc, '$.albumArtistName'), ', ') " +
		"FROM (SELECT * FROM songs WHERE title IN ('Main Theme', 'Love Song') ORDER BY track)"); got != "Composer/Various Artists, Singer/Various Artists" {
		t.Errorf("soundtrack songs: %q", got)
	}
	if got := e.one("SELECT json_extract(doc, '$.artistName') || '|' || json_extract(doc, '$.isCompilation') FROM albums WHERE name = 'Best Of'"); got != "Gamma|1" {
		t.Errorf("tag compilation: %q", got)
	}
}

// Without sidecar tags an album's genres are its files' GENRE values, joined ones split on ";" (BP-TAG-06, BP-TAG-08);
// a joined RELEASETYPE is split the same way, never on "/".
func TestGenresAndReleaseTypesFromFileTags(t *testing.T) {
	requireFFmpeg(t)
	e := newEnv(t)
	a := album("A/2001 X", "A", "X", 200, "One", "Two")
	a.Tracks[0].Tags["GENRE"] = "heavy metal"
	a.Tracks[1].Tags["GENRE"] = "Rock; shred;Heavy Metal"
	a.Tracks[0].Tags["RELEASETYPE"] = "album;demo"
	a.Tracks[1].Tags["RELEASETYPE"] = "Album; mixtape/street"
	// A sidecar without tags leaves the genres to the files; its releaseType still wins.
	b := album("B/2002 Y", "B", "Y", 300, "One")
	b.Tracks[0].Tags["GENRE"] = " ; Jazz;;"
	b.Tracks[0].Tags["RELEASETYPE"] = "album;demo"
	b.Sidecar = map[string]any{"version": 1, "album": map[string]any{"releaseType": 11, "tags": []any{}}}
	e.build(a, b)
	e.scan(Request{})
	if got := e.one("SELECT group_concat(name || json_extract(doc, '$.genres') || json_extract(doc, '$.tags') || json_extract(doc, '$.releaseTypes'), ' ') " +
		"FROM (SELECT * FROM albums ORDER BY name)"); got != `X["Heavy Metal","Rock","Shred"]["Heavy Metal","Rock","Shred"]["album","demo","mixtape/street"] `+
		`Y["Jazz"]["Jazz"]["live"]` {
		t.Errorf("album genres|tags|releaseTypes = %s", got)
	}
	if n := e.count("SELECT count(*) FROM songs s JOIN albums a ON a.id = s.album_id WHERE json_extract(s.doc, '$.genres') != json_extract(a.doc, '$.genres')"); n != 0 {
		t.Errorf("%d songs without their album's genres", n)
	}
}
