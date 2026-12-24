package library

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"segno/internal/synthlib"
)

// inboxEnv: a managed root and an inbox next to it (one filesystem), the user's originals hardlinked into the inbox.
type inboxEnv struct {
	*env
	in    *Inbox
	inbox string
	orig  string
}

func newInboxEnv(t *testing.T) *inboxEnv {
	requireFFmpeg(t)
	e := newEnv(t)
	base := t.TempDir()
	e.root = filepath.Join(base, "library")
	os.MkdirAll(e.root, 0o755)
	e.sc.Root = Root{ID: "main", Path: e.root}
	ie := &inboxEnv{env: e, inbox: filepath.Join(base, "inbox"), orig: filepath.Join(base, "downloads")}
	os.MkdirAll(ie.inbox, 0o755)
	ie.in = NewInbox(e.st, ie.inbox, e.sc.Root, nil, nil)
	ie.in.Now = func() time.Time { return e.now }
	return ie
}

// drop builds the albums in a downloads folder and hardlinks them into the inbox.
func (ie *inboxEnv) drop(albums ...synthlib.Album) {
	ie.t.Helper()
	if err := synthlib.Build(context.Background(), ie.orig, albums); err != nil {
		ie.t.Fatal(err)
	}
	for _, a := range albums {
		src := filepath.Join(ie.orig, a.Dir)
		filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
			rel, _ := filepath.Rel(ie.orig, p)
			dst := filepath.Join(ie.inbox, rel)
			if info.IsDir() {
				return os.MkdirAll(dst, 0o755)
			}
			return os.Link(p, dst)
		})
	}
}

// pass runs the inbox twice, a settle period apart, and scans what it moved.
func (ie *inboxEnv) pass() []string {
	ie.t.Helper()
	ctx := context.Background()
	if n, err := ie.in.Once(ctx); err != nil || n != 0 {
		ie.t.Fatalf("first look moved %d (%v): albums must settle first", n, err)
	}
	ie.now = ie.now.Add(InboxSettle + time.Second)
	before := map[string]bool{}
	entries, _ := os.ReadDir(ie.root)
	for _, x := range entries {
		before[x.Name()] = true
	}
	if _, err := ie.in.Once(ctx); err != nil {
		ie.t.Fatal(err)
	}
	var moved []string
	var imp []string
	rows, _ := ie.st.R.Query("SELECT target FROM imports WHERE kind != 'failed' AND target != '' ORDER BY id")
	for rows.Next() {
		var x string
		rows.Scan(&x)
		imp = append(imp, x)
	}
	rows.Close()
	seen := map[string]bool{}
	for _, x := range imp {
		if !seen[x] {
			seen[x] = true
			moved = append(moved, x)
		}
	}
	if len(moved) > 0 {
		ie.scan(Request{Scopes: moved})
	}
	return moved
}

func readAll(t *testing.T, dir string) map[string][]byte {
	out := map[string][]byte{}
	filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			b, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(dir, p)
			out[rel] = b
		}
		return nil
	})
	return out
}

// BP-SCAN-05: a new album moves from the inbox into its own folder named after its album id; a new version with the
// same sidecar id replaces it, keeping the album id and the songs' ids and plays; the old version goes to the trash;
// the hardlinked originals are never changed.
func TestInboxImportAndReplace(t *testing.T) {
	ie := newInboxEnv(t)
	v1 := album("Alpha/2001 First", "Alpha", "First", 300, "One", "Two")
	v1.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 42, "name": "First",
		"credits": map[string]any{"artists": []any{map[string]any{"id": 7, "name": "Alpha"}}}}}
	ie.drop(v1)
	origBefore := readAll(t, ie.orig)

	moved := ie.pass()
	if len(moved) != 1 || !albumDirName.MatchString(moved[0]) {
		t.Fatalf("moved %v", moved)
	}
	if _, err := os.Stat(filepath.Join(ie.inbox, "Alpha")); !os.IsNotExist(err) {
		t.Fatal("the emptied artist folder is still in the inbox")
	}
	albumID := ie.one("SELECT id FROM albums WHERE removed_at IS NULL")
	if albumID != moved[0] || ie.one("SELECT ext_id FROM albums") != "42" {
		t.Fatalf("album %s in folder %s", albumID, moved[0])
	}
	songsV1 := ie.songs()
	if len(songsV1) != 2 {
		t.Fatalf("songs %v", songsV1)
	}
	ie.st.W.Exec("INSERT INTO user_songs(user_id, song_id, play_count, rating, ud_seq) SELECT 'u_1', id, 5, 4, 1 FROM songs WHERE title_key = 'one'")

	// A new version: other file names, same sidecar id.
	v2 := album("Alpha (new rip)/First [FLAC]", "Alpha", "First", 300, "One", "Two")
	for i := range v2.Tracks {
		v2.Tracks[i].File = "track" + itoa(i+1) + ".flac"
	}
	v2.Sidecar = v1.Sidecar
	ie.drop(v2)
	if moved := ie.pass(); len(moved) != 1 || moved[0] != albumID {
		t.Fatalf("replacement moved to %v, want %s", moved, albumID)
	}
	if ie.one("SELECT kind FROM imports ORDER BY id DESC LIMIT 1") != ImportReplaced {
		t.Fatal("not recorded as a replacement")
	}
	trash, _ := os.ReadDir(filepath.Join(ie.root, TrashDir))
	if len(trash) != 1 {
		t.Fatalf("trash %v", trash)
	}
	if n := ie.count("SELECT count(*) FROM albums WHERE removed_at IS NULL"); n != 1 {
		t.Fatalf("%d live albums after the replacement", n)
	}
	if ie.one("SELECT id FROM albums WHERE removed_at IS NULL") != albumID {
		t.Fatal("the replacement got a new album id")
	}
	songsV2 := ie.songs()
	if len(songsV2) != 2 || songsV2[albumID+"/track1.flac"] != songsV1[albumID+"/01 One.flac"] ||
		songsV2[albumID+"/track2.flac"] != songsV1[albumID+"/02 Two.flac"] {
		t.Fatalf("song ids not kept:\n v1 %v\n v2 %v", songsV1, songsV2)
	}
	if got := ie.one("SELECT u.play_count || '/' || u.rating FROM songs s JOIN user_songs u ON u.song_id = s.id WHERE s.title_key = 'one' AND s.removed_at IS NULL"); got != "5/4" {
		t.Fatalf("plays and rating %s", got)
	}
	// The originals: same files, same bytes (REQ-FS-01 for the originals).
	origAfter := readAll(t, ie.orig)
	for k, b := range origBefore {
		if !bytes.Equal(origAfter[k], b) {
			t.Fatalf("original %s changed", k)
		}
	}
	// Restore puts v1 back (v2 to the trash); the songs keep their ids and plays.
	entries, err := ie.in.Trash(context.Background())
	if err != nil || len(entries) != 1 || entries[0].AlbumID != albumID {
		t.Fatalf("trash %+v %v", entries, err)
	}
	ie.now = ie.now.Add(time.Second)
	if err := ie.in.Restore(context.Background(), entries[0].Name); err != nil {
		t.Fatal(err)
	}
	ie.scan(Request{Scopes: []string{albumID}})
	if got := ie.songs(); got[albumID+"/01 One.flac"] != songsV1[albumID+"/01 One.flac"] || len(got) != 2 {
		t.Fatalf("after restore %v", got)
	}
	if err := ie.in.Restore(context.Background(), "../../etc"); err == nil {
		t.Fatal("restored a path outside the trash")
	}
	// The trash goes after 30 days.
	ie.now = ie.now.Add(TrashDays*24*time.Hour + time.Hour)
	if err := ie.in.PruneTrash(); err != nil {
		t.Fatal(err)
	}
	if trash, _ := os.ReadDir(filepath.Join(ie.root, TrashDir)); len(trash) != 0 {
		t.Fatalf("trash not emptied: %v", trash)
	}
	if _, err := os.Stat(filepath.Join(ie.orig, "Alpha/2001 First/01 One.flac")); err != nil {
		t.Fatal("emptying the trash removed an original")
	}
}

// An album still being copied waits; a broken sidecar or loose files stay in the inbox, logged once.
func TestInboxWaitsAndRefuses(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	a := album("Beta/Second", "Beta", "Second", 400, "Uno")
	ie.drop(a)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle / 2)
	ie.in.Once(ctx)
	// Another file arrives: the minute starts again.
	os.WriteFile(filepath.Join(ie.inbox, "Beta/Second/02 Dos.flac"), []byte("x"), 0o644)
	ie.now = ie.now.Add(InboxSettle/2 + time.Second)
	if n, _ := ie.in.Once(ctx); n != 0 {
		t.Fatal("moved an album that was still changing")
	}
	os.Remove(filepath.Join(ie.inbox, "Beta/Second/02 Dos.flac"))

	os.WriteFile(filepath.Join(ie.inbox, "Beta/Second/segno.json"), []byte("{broken"), 0o644)
	os.WriteFile(filepath.Join(ie.inbox, "loose.flac"), []byte("x"), 0o644)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle + time.Second)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle + time.Second)
	ie.in.Once(ctx) // not tried again
	if n := ie.count("SELECT count(*) FROM imports WHERE kind = 'failed'"); n != 2 {
		t.Fatalf("%d failures logged, want 2 (sidecar, loose files)", n)
	}
	if _, err := os.Stat(filepath.Join(ie.inbox, "Beta/Second/01 Uno.flac")); err != nil {
		t.Fatal("the album with a broken sidecar left the inbox")
	}
	if entries, _ := os.ReadDir(ie.root); len(entries) != 0 {
		t.Fatalf("library %v", entries)
	}
	// Fixed: imported at the next settled look.
	os.WriteFile(filepath.Join(ie.inbox, "Beta/Second/segno.json"), []byte(`{"version": 1, "album": {"id": 9}}`), 0o644)
	os.Remove(filepath.Join(ie.inbox, "loose.flac"))
	if moved := ie.pass(); len(moved) != 1 {
		t.Fatalf("after the fix: %v", moved)
	}
}

// A managed root that is still empty is not a failed scan.
func TestManagedRootEmpty(t *testing.T) {
	ie := newInboxEnv(t)
	if rep := ie.scan(Request{}); rep.Failed || len(rep.Errors) != 0 {
		t.Fatalf("%+v", rep)
	}
}

// BP-SCAN-05: while the library is not there (its folder is gone, empty, or holds only something left below the mount),
// albums wait in the inbox and Delete is refused and records nothing; with the library back they are imported.
func TestInboxWaitsForLibraryFolder(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	ie.drop(album("Alpha/One", "Alpha", "One", 300, "Uno"))
	if moved := ie.pass(); len(moved) != 1 {
		t.Fatalf("first import: %v", moved)
	}
	ie.drop(album("Beta/Two", "Beta", "Two", 400, "Due"))
	disk := ie.root + ".disk"
	if err := os.Rename(ie.root, disk); err != nil {
		t.Fatal(err)
	}
	look := func(what string) {
		t.Helper()
		for range 2 {
			if n, err := ie.in.Once(ctx); n != 0 || err != nil {
				t.Fatalf("%s: moved %d (%v)", what, n, err)
			}
			ie.now = ie.now.Add(InboxSettle + time.Second)
		}
		if w := ie.in.Waiting(); len(w) != 1 || w[0].State != WaitPaused {
			t.Fatalf("%s: waiting %+v", what, w)
		}
		if err := ie.in.Delete(ctx, ie.one("SELECT id FROM albums WHERE name = 'One'")); err == nil {
			t.Fatalf("%s: delete accepted", what)
		}
		if n := ie.one("SELECT count(*) FROM expected_changes"); n != "0" {
			t.Fatalf("%s: %s expected changes recorded", what, n)
		}
	}
	look("folder gone")
	if err := os.Mkdir(ie.root, 0o755); err != nil {
		t.Fatal(err)
	}
	look("folder empty")
	if rep := ie.scan(Request{}); !rep.Failed || rep.Removed != 0 {
		t.Fatalf("scan of the empty folder: %+v", rep)
	}
	left := filepath.Join(ie.root, TrashDir)
	if err := os.Mkdir(left, 0o755); err != nil {
		t.Fatal(err)
	}
	look("something left below the mount")
	if err := os.Remove(left); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(ie.root); err != nil { // fails if anything was put into it
		t.Fatal(err)
	}
	if err := os.Rename(disk, ie.root); err != nil {
		t.Fatal(err)
	}
	ie.pass()
	if rep := ie.scan(Request{}); rep.Failed || rep.Removed != 0 {
		t.Fatalf("after the mount: %+v", rep)
	}
	if n := ie.one("SELECT count(*) FROM albums WHERE removed_at IS NULL"); n != "2" {
		t.Fatalf("%s albums, want 2", n)
	}
}

// The sidecar id is read from disc folders too, as the scanner does, and a second
// version dropped before the first one's scan replaces it instead of becoming a second folder.
func TestInboxDiscSidecarsAndPending(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	double := func(dir string) synthlib.Album {
		a := synthlib.Album{Dir: dir, Tracks: []synthlib.Track{
			{File: "CD1/01 A.flac", Tags: ttags("Beta", "Double", "A", 1), Frequency: 300},
			{File: "CD2/01 B.flac", Tags: ttags("Beta", "Double", "B", 1), Frequency: 310}}}
		a.Tracks[0].Tags["DISCNUMBER"], a.Tracks[1].Tags["DISCNUMBER"] = "1", "2"
		a.Files = map[string][]byte{"CD1/segno.json": []byte(`{"version": 1, "album": {"id": 77, "name": "Double"}}`),
			"CD2/segno.json": []byte(`{"version": 1, "album": {"id": 77, "name": "Double"}}`)}
		return a
	}
	ie.drop(double("Beta/Double"))
	first := ie.pass()
	ie.drop(double("Beta/Double again"))
	if moved := ie.pass(); len(moved) != 1 || moved[0] != first[0] {
		t.Fatalf("disc-folder sidecar replacement went to %v, want %v", moved, first)
	}
	if n := ie.count("SELECT count(*) FROM songs WHERE removed_at IS NULL"); n != 2 {
		t.Fatalf("%d live songs, want 2", n)
	}
	// Two versions in one pass (no scan in between): the second replaces the first.
	a1, a2 := album("Gamma/One", "Gamma", "One", 500, "x"), album("Gamma/One v2", "Gamma", "One", 500, "x")
	a1.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 88}}
	a2.Sidecar = a1.Sidecar
	ie.drop(a1, a2)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle + time.Second)
	ie.in.Once(ctx)
	if n := ie.count("SELECT count(*) FROM imports WHERE kind = 'replaced'"); n != 2 {
		t.Fatalf("%d replacements, want 2 (disc album, same-pass version)", n)
	}
}

// Disc folders without disc markers or matching tags whose parent holds the sidecar move as one album, the sidecar
// with them (no disc folder moves on its own leaving the sidecar behind in the inbox).
func TestInboxParentSidecarMovesWithDiscs(t *testing.T) {
	ie := newInboxEnv(t)
	a := synthlib.Album{Dir: "OSI - 2003 - Office of Strategic Influence", Tracks: []synthlib.Track{
		{File: "Office of Strategic Influence/01 A.flac", Tags: ttags("OSI", "Office of Strategic Influence", "A", 1), Frequency: 300},
		{File: "Office of Strategic Influence (Bonus CD)/01 B.flac", Tags: ttags("OSI", "Office of Strategic Influence (Bonus CD)", "B", 1),
			Frequency: 310}}}
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 56112, "name": "Office of Strategic Influence"}}
	ie.drop(a)
	moved := ie.pass()
	if len(moved) != 1 {
		t.Fatalf("moved %v, want one album folder", moved)
	}
	files := readAll(t, filepath.Join(ie.root, filepath.FromSlash(moved[0])))
	if _, ok := files["segno.json"]; !ok || len(files) != 3 {
		t.Errorf("album folder holds %d files, sidecar there: %v", len(files), ok)
	}
	if got := ie.one("SELECT song_count || '|' || ext_id FROM albums"); got != "2|56112" {
		t.Errorf("album = %q", got)
	}
}

// An album id in two library folders is not replaced; a hidden temp file still growing
// holds the album back.
func TestInboxSharedIDAndTempFiles(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	a := album("Delta/Studio", "Delta", "Both", 600, "s1")
	b := album("Delta/Live", "Delta", "Both", 700, "l1")
	a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 99}}
	b.Sidecar = a.Sidecar
	ie.drop(a)
	ie.pass()
	ie.in.pending = map[string]string{} // as after a restart: only the database knows
	// The second folder with the same id arrives through the library itself (e.g. copied there by hand).
	ie.drop(b)
	ie.pass() // replaces the first: one folder, one album (expected)
	if n := ie.count("SELECT count(*) FROM albums WHERE removed_at IS NULL"); n != 1 {
		t.Fatalf("%d albums", n)
	}
	// Now put a second folder with that id into the library by hand and re-drop: refused.
	src := filepath.Join(ie.root, ie.one("SELECT dir FROM albums WHERE removed_at IS NULL"))
	other := filepath.Join(ie.root, "manual")
	os.MkdirAll(other, 0o755)
	entries, _ := os.ReadDir(src)
	for _, x := range entries {
		os.Link(filepath.Join(src, x.Name()), filepath.Join(other, x.Name()))
	}
	os.Rename(filepath.Join(other, "02 x.flac"), filepath.Join(other, "09 x.flac"))
	ie.scan(Request{})
	if n := ie.count("SELECT count(DISTINCT substr(path, 1, instr(path, '/'))) FROM songs WHERE removed_at IS NULL"); n != 2 {
		t.Skipf("setup: songs in %d folders", n)
	}
	c := album("Delta/Again", "Delta", "Both", 800, "a1")
	c.Sidecar = a.Sidecar
	ie.drop(c)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle + time.Second)
	ie.in.Once(ctx)
	if got := ie.one("SELECT kind || ': ' || reason FROM imports ORDER BY id DESC LIMIT 1"); got != "failed: album id 99 is in several library folders; not replaced" {
		t.Fatalf("last import %q", got)
	}

	// A hidden rsync temp file that grows holds the album back.
	d := album("Eps/Copying", "Eps", "Copying", 900, "c1")
	ie.drop(d)
	tmp := filepath.Join(ie.inbox, "Eps/Copying/.02 c2.flac.Xy12ab")
	os.WriteFile(tmp, []byte("a"), 0o644)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle + time.Second)
	os.WriteFile(tmp, []byte("abc"), 0o644)
	if n, _ := ie.in.Once(ctx); n != 0 {
		t.Fatal("moved an album whose temp file was still growing")
	}
}

// A folder Segno cannot read (a hardlinked album with the originals' 0700 folder) is shown
// on the inbox page with the reason instead of being silently missing.
func TestInboxUnreadableFolderShown(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	ie := newInboxEnv(t)
	dir := filepath.Join(ie.inbox, "Locked")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "01 x.flac"), []byte("x"), 0o644)
	os.Chmod(dir, 0o000)
	defer os.Chmod(dir, 0o755)
	if n, err := ie.in.Once(context.Background()); err != nil || n != 0 {
		t.Fatalf("once: %d %v", n, err)
	}
	w := ie.in.Waiting()
	if len(w) != 1 || w[0].Dir != "Locked" || !strings.Contains(w[0].Failed, "cannot read") {
		t.Fatalf("waiting %+v", w)
	}
}

// REQ-FS-01: an album with an unreadable disc folder or an unreadable audio file stays in the
// inbox with the reason, instead of coming in partly or empty (or replacing a good version). Fixed, it is imported.
func TestInboxPartlyUnreadableAlbumStays(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads everything")
	}
	for _, c := range []struct {
		name string
		lock func(dir string) string // returns what to unlock
	}{
		{"disc folder", func(dir string) string {
			cd2 := filepath.Join(dir, "CD2")
			os.Mkdir(cd2, 0o755)
			os.WriteFile(filepath.Join(cd2, "01 x.flac"), []byte("x"), 0o644)
			os.Chmod(cd2, 0o000)
			return cd2
		}},
		{"audio file", func(dir string) string {
			f := filepath.Join(dir, "01 Uno.flac")
			os.Chmod(f, 0o000)
			return f
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ie := newInboxEnv(t)
			ie.drop(album("Gamma/Third", "Gamma", "Third", 400, "Uno"))
			locked := c.lock(filepath.Join(ie.inbox, "Gamma/Third"))
			defer os.Chmod(locked, 0o755)
			ctx := context.Background()
			ie.in.Once(ctx)
			ie.now = ie.now.Add(InboxSettle + time.Second)
			if n, _ := ie.in.Once(ctx); n != 0 {
				t.Fatal("moved an album Segno cannot read completely")
			}
			var failed string
			for _, w := range ie.in.Waiting() {
				if w.Dir == "Gamma/Third" {
					failed = w.Failed
				}
			}
			if !strings.Contains(failed, "cannot read") {
				t.Fatalf("reason %q", failed)
			}
			mode := os.FileMode(0o755)
			if c.name == "audio file" {
				mode = 0o644
			}
			os.Chmod(locked, mode)
			if moved := ie.pass(); len(moved) != 1 {
				t.Fatalf("after the fix: %v", moved)
			}
		})
	}
}

// Three folders with one sidecar id in one inbox pass replace the album twice in the same second: the second trash name
// must not collide ("file exists") and leave the third folder in the inbox. Each replaced version gets its own trash
// entry (a second later), listed and prunable like any other.
func TestInboxReplacementsInOneSecond(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	var albums []synthlib.Album
	for i, dir := range []string{"Rush/2112", "Rush/2112 [Remaster]", "Rush/2112 [40th Anniversary]"} {
		a := album(dir, "Rush", "2112", 300+50*i, "Overture")
		a.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 2112}}
		albums = append(albums, a)
	}
	ie.drop(albums...)
	ie.in.Once(ctx)
	ie.now = ie.now.Add(InboxSettle + time.Second)
	ie.in.Once(ctx)
	if got := ie.one("SELECT group_concat(kind, ',') FROM (SELECT kind FROM imports ORDER BY id)"); got != "new,replaced,replaced" {
		t.Fatalf("imports %q", got)
	}
	trash, err := ie.in.Trash(ctx)
	if err != nil || len(trash) != 2 || trash[0].Name == trash[1].Name || trash[0].Dir != trash[1].Dir {
		t.Fatalf("trash %+v (%v), want two entries of one folder", trash, err)
	}
	if entries, _ := os.ReadDir(ie.inbox); len(entries) != 0 {
		t.Errorf("left in the inbox: %v", entries)
	}
}

// The trash page tells editions of one album apart by their own sidecar (the album row is the replacing version).
func TestSidecarEdition(t *testing.T) {
	dir := t.TempDir()
	if e, m := sidecarEdition(dir); e != "" || m != "" {
		t.Fatalf("no sidecar: %q %q", e, m)
	}
	os.WriteFile(filepath.Join(dir, SidecarFile), []byte(`{"version":1,"album":{"name":"X","edition":{"media":"CD","year":2009,"title":"Deluxe Edition"}}}`), 0o644)
	if e, m := sidecarEdition(dir); e != "2009 · Deluxe Edition" || m != "CD" {
		t.Fatalf("got %q %q", e, m)
	}
}

// The inbox page never says "imports in about 0 s" waiting for the next look: the worker looks again when a folder
// settles, and Waiting says what a folder is doing: settling (with the time
// to the look that imports it), ready, or paused while the library is halted.
func TestInboxWaitingStates(t *testing.T) {
	ie := newInboxEnv(t)
	ctx := context.Background()
	ie.drop(album("Delta/Fourth", "Delta", "Fourth", 400, "Uno"))
	one := func() WaitingAlbum {
		t.Helper()
		w := ie.in.Waiting()
		if len(w) != 1 {
			t.Fatalf("waiting %+v", w)
		}
		return w[0]
	}
	ie.in.nextLook = ie.now.Add(10 * time.Second)
	if w := one(); w.State != WaitSettling || w.Left != InboxSettle+10*time.Second {
		t.Fatalf("before the first look: %+v", w)
	}
	ie.in.Once(ctx)
	if d := ie.in.nextWait(); d != inboxLook {
		t.Fatalf("next wait %v", d)
	}
	ie.now = ie.now.Add(InboxSettle - 5*time.Second)
	if d := ie.in.nextWait(); d != 5*time.Second {
		t.Fatalf("next wait %v, want the settle deadline", d)
	}
	ie.in.nextLook = ie.now.Add(5 * time.Second)
	if w := one(); w.State != WaitSettling || w.Left != 5*time.Second {
		t.Fatalf("settling: %+v", w)
	}
	ie.in.nextLook = ie.now.Add(20 * time.Second) // a look later than the deadline: the time left runs to it
	if w := one(); w.Left != 20*time.Second {
		t.Fatalf("left %v, want the look", w.Left)
	}
	ie.now = ie.now.Add(10 * time.Second)
	ie.in.nextLook = ie.now.Add(-time.Second) // the look is running
	if w := one(); w.State != WaitReady || w.Left != 0 || w.Settled != 100 {
		t.Fatalf("settled: %+v", w)
	}
	ie.in.mu.Lock()
	ie.in.halted = true
	ie.in.mu.Unlock()
	if w := one(); w.State != WaitPaused {
		t.Fatalf("halted: %+v", w)
	}
	if d := ie.in.nextWait(); d != inboxLook {
		t.Fatalf("halted next wait %v", d)
	}
}

// A settle time below the 30 s look: the inbox is looked at every settle time, so a new folder is seen (and its
// countdown starts) within that time, not at the next 30 s look.
func TestInboxShortSettleLooksOften(t *testing.T) {
	ie := newInboxEnv(t)
	ie.in.Settle = 2 * time.Second
	if d := ie.in.nextWait(); d != 2*time.Second {
		t.Fatalf("empty inbox, next wait %v, want the settle time", d)
	}
	ie.in.Settle = 0
	if d := ie.in.nextWait(); d != time.Second {
		t.Fatalf("settle 0, next wait %v, want the 1 s floor", d)
	}
	ie.in.Settle = 5 * time.Minute
	if d := ie.in.nextWait(); d != inboxLook {
		t.Fatalf("long settle, next wait %v, want inboxLook", d)
	}
}

type fakeSidecars struct {
	asked []string
	err   error
}

func (f *fakeSidecars) Sidecar(_ context.Context, id string) ([]byte, error) {
	f.asked = append(f.asked, id)
	if f.err != nil {
		return nil, f.err
	}
	return []byte(`{"version":1,"album":{"id":555,"name":"From Tracker","credits":{"artists":[{"id":9,"name":"Alpha"}]}}}`), nil
}

// An album folder named by a torrent id gets its segno.json from the tracker before it moves; one with
// its own sidecar, or a name without an id, is not asked; a tracker failure leaves it in the inbox with the reason.
func TestInboxSidecarFromTracker(t *testing.T) {
	for _, c := range []struct{ name, want string }{{"Artist - Album - 2023 (WEB - FLAC)-12345", "12345"}, {"12345", ""}, {"Alpha - First [678]", ""}, {"First 2001", ""}, {"-5", ""}} {
		if got := TorrentID(c.name); got != c.want {
			t.Errorf("TorrentID(%q) = %q", c.name, got)
		}
	}
	ie := newInboxEnv(t)
	src := &fakeSidecars{}
	ie.in.Sidecars = src
	own := album("Own-777", "Alpha", "Own", 300, "One")
	own.Sidecar = map[string]any{"version": 1, "album": map[string]any{"id": 1, "name": "Own"}}
	ie.drop(album("Alpha - First-12345", "Alpha", "First", 300, "One"), album("Plain Name", "Alpha", "Other", 300, "One"), own)
	origBefore := readAll(t, ie.orig)
	if moved := ie.pass(); len(moved) != 3 {
		t.Fatalf("moved %v", moved)
	}
	if len(src.asked) != 1 || src.asked[0] != "12345" {
		t.Errorf("asked %v", src.asked)
	}
	if ie.one("SELECT name FROM albums WHERE ext_id = '555'") != "From Tracker" {
		t.Error("the fetched sidecar was not used")
	}
	if !bytes.Equal(bytes.Join(mapValues(readAll(t, ie.orig)), nil), bytes.Join(mapValues(origBefore), nil)) || len(readAll(t, ie.orig)) != len(origBefore) {
		t.Error("the library originals changed")
	}

	src.err = errors.New("HTTP 503")
	ie.drop(album("Beta - Second-999", "Beta", "Second", 300, "One"))
	ie.pass()
	if _, err := os.Stat(filepath.Join(ie.inbox, "Beta - Second-999")); err != nil {
		t.Fatal("a tracker failure moved the album anyway")
	}
	if w := ie.in.Waiting(); len(w) != 1 || !strings.Contains(w[0].Failed, "HTTP 503") {
		t.Errorf("waiting %+v", w)
	}
}

// Disc folders without disc markers or matching tags
// in a folder named by a torrent id get the tracker's sidecar in that folder first, so they move as one album with it
// (not each disc folder asked for by its own name, which has no id, and moved alone). A tracker failure keeps
// all discs in the inbox with the reason, asked once.
func TestInboxTrackerSidecarJoinsDiscs(t *testing.T) {
	ie := newInboxEnv(t)
	src := &fakeSidecars{}
	ie.in.Sidecars = src
	osi := func(dir string) synthlib.Album {
		return synthlib.Album{Dir: dir, Tracks: []synthlib.Track{
			{File: "OSI - 2003 - Office of Strategic Influence/01 A.flac", Tags: map[string]string{"ARTIST": "OSI", "ALBUM": "Office of Strategic Influence", "TITLE": "A", "TRACKNUMBER": "1"}, Frequency: 300},
			{File: "OSI - 2003 - Office of Strategic Influence (Bonus CD)/01 B.flac", Tags: map[string]string{"ARTIST": "OSI", "ALBUM": "Office of Strategic Influence (Bonus CD)", "TITLE": "B", "TRACKNUMBER": "1"}, Frequency: 310}}}
	}
	dir := "OSI - Office of Strategic Influence - 2003 (CD - FLAC - Lossless)-95282"
	ie.drop(osi(dir))
	os.WriteFile(filepath.Join(ie.inbox, dir, "folder.jpg"), []byte("jpg"), 0o644)
	os.MkdirAll(filepath.Join(ie.inbox, dir, "art"), 0o755)
	os.WriteFile(filepath.Join(ie.inbox, dir, "art", "booklet_0001.jpg"), []byte("jpg"), 0o644)
	if w := ie.in.Waiting(); len(w) != 1 || w[0].Dir != dir || w[0].Files != 2 {
		t.Errorf("waiting %+v, want the torrent folder once with both discs", w)
	}
	if moved := ie.pass(); len(moved) != 0 {
		t.Fatalf("moved %v before the folder was grouped with its sidecar", moved)
	}
	if len(src.asked) != 1 || src.asked[0] != "95282" {
		t.Fatalf("asked %v", src.asked)
	}
	moved := ie.pass()
	if len(moved) != 1 {
		t.Fatalf("moved %v, want one album folder", moved)
	}
	files := readAll(t, filepath.Join(ie.root, filepath.FromSlash(moved[0])))
	for _, f := range []string{"segno.json", "folder.jpg", filepath.Join("art", "booklet_0001.jpg"),
		filepath.Join("OSI - 2003 - Office of Strategic Influence", "01 A.flac"),
		filepath.Join("OSI - 2003 - Office of Strategic Influence (Bonus CD)", "01 B.flac")} {
		if _, ok := files[f]; !ok {
			t.Errorf("%s missing in the album folder", f)
		}
	}
	if got := ie.one("SELECT song_count || '|' || ext_id FROM albums"); got != "2|555" {
		t.Errorf("album = %q", got)
	}
	if _, err := os.Stat(filepath.Join(ie.inbox, dir)); !os.IsNotExist(err) {
		t.Errorf("the torrent folder stayed in the inbox (%v)", err)
	}
	if len(src.asked) != 1 {
		t.Errorf("asked %v", src.asked)
	}

	src.err = errors.New("HTTP 503")
	dir = "OSI - Office of Strategic Influence - 2003 (CD - FLAC - Lossless)-4242"
	ie.drop(osi(dir))
	ie.pass()
	ie.pass()
	if len(src.asked) != 2 || src.asked[1] != "4242" {
		t.Errorf("asked %v, want the failing folder once", src.asked)
	}
	if w := ie.in.Waiting(); len(w) != 1 || w[0].Dir != dir || w[0].State != WaitFailed || !strings.Contains(w[0].Failed, "HTTP 503") {
		t.Errorf("waiting %+v", w)
	}
	ie.in.Retry(dir)
	if w := ie.in.Waiting(); len(w) != 1 || w[0].Failed != "" {
		t.Errorf("after retry, waiting %+v", w)
	}
	if n := ie.count("SELECT count(*) FROM albums"); n != 1 {
		t.Errorf("%d albums, a disc moved despite the tracker failure", n)
	}
}

func mapValues(m map[string][]byte) [][]byte {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([][]byte, 0, len(keys))
	for _, k := range keys {
		out = append(out, m[k])
	}
	return out
}
