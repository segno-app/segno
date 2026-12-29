package playback

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"testing"
	"time"

	"segno/internal/catalog"
	"segno/internal/store"
)

// Connect v2 unit tests + shared test fixture (newEnv) for playback domain tests.

type pushed struct {
	user, device, typ string
	data              any
}

type fakePush struct {
	mu     sync.Mutex
	online map[string]bool
	events []pushed
}

func (f *fakePush) Publish(user, device, typ string, data any) {
	f.mu.Lock()
	f.events = append(f.events, pushed{user, device, typ, data})
	f.mu.Unlock()
}

func (f *fakePush) Online(device string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.online[device]
}

func (f *fakePush) setOnline(devices ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.online = map[string]bool{}
	for _, d := range devices {
		f.online[d] = true
	}
}

func (f *fakePush) take() []pushed {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.events
	f.events = nil
	return out
}

func has(list []pushed, typ string) bool {
	for _, e := range list {
		if e.typ == typ {
			return true
		}
	}
	return false
}

type env struct {
	t   *testing.T
	s   *Service
	p   *fakePush
	mu  sync.Mutex
	now time.Time
	ctx context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	must := func(q string, args ...any) {
		t.Helper()
		if _, err := st.W.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	must("INSERT INTO users(id, name, password_hash, created_at) VALUES('u_1', 'alice', '', 0)")
	for i, d := range [][2]string{{"phone", "android"}, {"mac", "macos"}, {"pad", "android"}, {"admin-web", "web"}} {
		kind := map[string]string{"android": "phone", "macos": "desktop", "web": "web"}[d[1]]
		must("INSERT INTO devices(id, user_id, name, platform, token_hash, created_at, last_seen_at, kind_reported, can_play) "+
			"VALUES(?, 'u_1', ?, ?, ?, 0, ?, ?, ?)", d[0], d[0]+" name", d[1], []byte{byte(i + 1)}, i, kind, d[1] != "web")
	}
	for _, al := range []string{"al_1", "al_2", "al_3"} {
		must("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, name_key, artist_key, "+
			"doc, created_at, updated_at, changed_seq, song_count) VALUES(?, 'main', ?, ?, ?, x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 2)",
			al, al, al, al)
	}
	songs := []struct {
		id, album string
		dur       int64
		removed   any
	}{
		{"so_1", "al_1", 200000, nil}, {"so_2", "al_1", 200000, nil},
		{"so_3", "al_2", 200000, nil}, {"so_4", "al_2", 200000, nil},
		{"so_5", "al_3", 200000, nil}, {"so_6", "al_3", 200000, nil},
		{"so_short", "al_3", 20000, nil}, {"so_gone", "al_1", 200000, 1},
	}
	for _, so := range songs {
		must("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, duration_ms, "+
			"content_hash, size_bytes, mtime, doc, created_at, updated_at, removed_at, changed_seq) "+
			"VALUES(?, ?, 'main', ?, ?, ?, x'00', '', 1, ?, '', 0, 0, '{}', 0, 0, ?, 1)", so.id, so.album, so.id, so.id, so.id, so.dur, so.removed)
	}
	e := &env{t: t, p: &fakePush{online: map[string]bool{}}, now: time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC), ctx: ctx}
	e.s = NewService(st, e.p, nil)
	e.s.Now = func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now }
	return e
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	e.now = e.now.Add(d)
	e.mu.Unlock()
}

func ptr[T any](v T) *T { return &v }

func (e *env) cmd(device string, in CommandInput) *CommandResponse {
	e.t.Helper()
	r, _, err := e.s.Command(e.ctx, "u_1", device, in)
	if err != nil {
		e.t.Fatalf("%s by %s: %v", in.Action, device, err)
	}
	return r
}

func (e *env) edit(device string, in EditInput) *CommandResponse {
	e.t.Helper()
	r, err := e.s.Edit(e.ctx, "u_1", device, in)
	if err != nil {
		e.t.Fatalf("edit %s by %s: %v", in.Op, device, err)
	}
	return r
}

func (e *env) patch(device string, in PlaybackPatch) *PlaybackAck {
	e.t.Helper()
	ack, err := e.s.PatchPlayback(e.ctx, "u_1", device, in)
	if err != nil {
		e.t.Fatalf("patch by %s: %v", device, err)
	}
	return ack
}

func (e *env) live() *Live {
	e.t.Helper()
	l, err := e.s.Live(e.ctx, "u_1", "phone")
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

func (e *env) withCatalog() {
	e.t.Helper()
	e.s.Cat = &catalog.Catalog{St: e.s.St, Now: e.s.Now}
	if _, err := e.s.St.W.Exec("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, " +
		"duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) " +
		"VALUES('so_7', 'al_1', 'main', 'so_7', 'so_7', 'so_7', x'00', '', 1, 200000, '', 0, 0, '{}', 0, 0, 1)"); err != nil {
		e.t.Fatal(err)
	}
	e.s.St.W.Exec("UPDATE albums SET song_count = 3 WHERE id = 'al_1'")
}

func (e *env) playing(device string, songs ...string) *Queue {
	e.t.Helper()
	e.p.setOnline(device)
	res := e.cmd(device, CommandInput{Action: "load", SongIDs: &songs, TargetHere: true})
	return res.Live.Queue
}

func (e *env) hb(dev, qid string, pos int64) {
	e.t.Helper()
	e.advance(30 * time.Second)
	e.patch(dev, PlaybackPatch{QueueID: qid, PositionMs: pos})
}

func (e *env) station() (*Queue, []string) {
	e.t.Helper()
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	e.p.setOnline("phone")
	res := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true})
	var albums []string
	for _, a := range *res.Live.Queue.AlbumIDs {
		albums = append(albums, *a)
	}
	return res.Live.Queue, albums
}

func (e *env) albumResume(album string) string {
	e.t.Helper()
	p, err := e.s.GetResume(e.ctx, "u_1", album)
	if err != nil || p == nil {
		return ""
	}
	return p.SongID + "@" + strconv.FormatInt(p.PositionMs, 10)
}

func (e *env) listens(album string) (int, *int64) {
	e.t.Helper()
	var n int
	var at sql.NullInt64
	_ = e.s.St.R.QueryRow("SELECT play_count, last_listened_at FROM user_albums WHERE user_id = 'u_1' AND album_id = ?", album).Scan(&n, &at)
	if !at.Valid {
		return n, nil
	}
	return n, &at.Int64
}

func (e *env) startedAt(table, id string) sql.NullInt64 {
	e.t.Helper()
	col := "album_id"
	if table == "artists" {
		col = "artist_id"
	}
	var at sql.NullInt64
	_ = e.s.St.R.QueryRow("SELECT last_started_at FROM user_"+table+" WHERE user_id = 'u_1' AND "+col+" = ?", id).Scan(&at)
	return at
}

func (e *env) progress(album string) (string, *ResumePoint) {
	e.t.Helper()
	pg, err := e.s.RecentAlbums(e.ctx, "u_1", url.Values{"albumId": {album}})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, it := range pg.Items {
		if a, ok := it.(*LiveAlbum); ok && a.ID == album {
			p := ""
			if a.Progress != nil {
				p = *a.Progress
			}
			return p, a.Resume
		}
	}
	return "", nil
}

func code(err error) string {
	var c *ErrConflict
	if errors.As(err, &c) {
		return c.Code
	}
	var ec *ErrCode
	if errors.As(err, &ec) {
		return ec.Code
	}
	return ""
}

func TestConnectV2PlayPauseTransferClaimAndHeartbeat(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")

	// Load songs on phone -> single-step 200 { live } with entries[] and activePlayer = phone.
	res, status, err := e.s.Command(e.ctx, "u_1", "phone", CommandInput{
		Action:     "load",
		SongIDs:    &[]string{"so_1", "so_2", "so_3"},
		TargetHere: true,
	})
	if err != nil || status != http.StatusOK || res.Live == nil || res.Live.Queue == nil {
		t.Fatalf("load: %v %d %+v", err, status, res)
	}
	q := res.Live.Queue
	if q.ItemsOmitted || q.Entries == nil || len(*q.Entries) != 3 || q.ItemsVersion != 1 {
		t.Fatalf("expected full entries: %+v", q)
	}
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "phone" || res.Live.ActivePlayer.ActivationKind != "play" {
		t.Fatalf("activePlayer: %+v", res.Live.ActivePlayer)
	}
	rev1 := res.Live.LiveRevision
	entries := *q.Entries

	// Position-only heartbeat renews TTL without bumping liveRevision or broadcasting.
	e.p.take()
	e.advance(30 * time.Second)
	ack := e.patch("phone", PlaybackPatch{
		QueueID:        q.ID,
		EntryID:        &entries[0].EntryID,
		SongID:         &entries[0].SongID,
		Index:          ptr(0),
		PositionMs:     30_000,
		PlayInstanceID: &q.Playback.PlayInstanceID,
	})
	if ack.LiveRevision != rev1 || ack.ItemsVersion != 1 {
		t.Fatalf("heartbeat bumped rev unexpectedly: %+v (want rev %d)", ack, rev1)
	}
	if evs := e.p.take(); len(evs) != 0 {
		t.Fatalf("heartbeat should not broadcast: %+v", evs)
	}

	// Track change PATCH bumps liveRevision and broadcasts slim live.updated (itemsOmitted: true).
	nextPI := "pi-track-2"
	ack = e.patch("phone", PlaybackPatch{
		QueueID:        q.ID,
		EntryID:        &entries[1].EntryID,
		SongID:         &entries[1].SongID,
		Index:          ptr(1),
		PositionMs:     0,
		PlayInstanceID: &nextPI,
	})
	if ack.LiveRevision <= rev1 {
		t.Fatalf("track change must bump liveRevision: %+v", ack)
	}
	evs := e.p.take()
	if !has(evs, "live.updated") {
		t.Fatalf("expected slim live.updated, got %+v", evs)
	}
	for _, ev := range evs {
		if ev.typ == "live.updated" {
			lu := ev.data.(LiveUpdatedData)
			if !lu.Live.Queue.ItemsOmitted || lu.Live.Queue.Entries != nil {
				t.Fatalf("expected slim live.updated on track change: %+v", lu.Live.Queue)
			}
		}
	}

	// Remote Next from Mac while phone is activePlayer -> 202 { sent: true } + queue.control pushed to phone!
	ctrlRes, status, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "next"})
	if err != nil || status != http.StatusAccepted || !ctrlRes.Sent {
		t.Fatalf("remote next: %v %d %+v", err, status, ctrlRes)
	}
	evs = e.p.take()
	foundCtrl := false
	for _, ev := range evs {
		if ev.typ == "queue.control" && ev.device == "phone" {
			foundCtrl = true
		}
	}
	if !foundCtrl {
		t.Fatalf("expected queue.control to phone: %+v", evs)
	}

	// Single-step Transfer to Mac -> activePlayer = mac with activationKind = "transfer", phone gets 409 not_active!
	xfer := e.cmd("phone", CommandInput{Action: "transfer", ToDeviceID: "mac"})
	if xfer.Live.ActivePlayer == nil || xfer.Live.ActivePlayer.DeviceID != "mac" || xfer.Live.ActivePlayer.ActivationKind != "transfer" {
		t.Fatalf("transfer: %+v", xfer.Live.ActivePlayer)
	}
	if _, err := e.s.PatchPlayback(e.ctx, "u_1", "phone", PlaybackPatch{QueueID: q.ID, PositionMs: 1000}); err == nil {
		t.Fatal("old active player should get 409 not_active")
	}

	// Pause clears activePlayer and sets state = paused.
	paused := e.cmd("mac", CommandInput{Action: "pause"})
	if paused.Live.ActivePlayer != nil || paused.Live.Queue.State != "paused" {
		t.Fatalf("pause: %+v", paused.Live)
	}

	// Mobile offline Claim restores phone as activePlayer on its offline track & playInstanceId!
	claimPI := "pi-offline-3"
	claimed := e.cmd("phone", CommandInput{
		Action:         "claim",
		QueueID:        q.ID,
		EntryID:        entries[2].EntryID,
		SongID:         &entries[2].SongID,
		PositionMs:     ptr(int64(42_000)),
		PlayInstanceID: claimPI,
	})
	if claimed.Live.ActivePlayer == nil || claimed.Live.ActivePlayer.DeviceID != "phone" ||
		claimed.Live.Queue.Playback.EntryID != entries[2].EntryID ||
		claimed.Live.Queue.Playback.PositionMs != 42_000 ||
		claimed.Live.Queue.Playback.PlayInstanceID != claimPI {
		t.Fatalf("claim: %+v %+v", claimed.Live.ActivePlayer, claimed.Live.Queue.Playback)
	}

	// 70 s TTL expiry pauses queue and clears activePlayer cleanly.
	e.advance(ActiveTTL + time.Second)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	live := e.live()
	if live.ActivePlayer != nil || live.Queue.State != "paused" {
		t.Fatalf("expected expired activePlayer paused: %+v %+v", live.ActivePlayer, live.Queue.State)
	}
}

func TestConnectV2EditsAndSongEndPlays(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")

	res := e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, TargetHere: true})
	q := res.Live.Queue
	entries := *q.Entries

	// edit_insert after e0 -> bumps itemsVersion to 2.
	ins := e.cmd("phone", CommandInput{
		Action:           "edit_insert",
		BaseItemsVersion: 1,
		AfterEntryID:     &entries[0].EntryID,
		SongID:           ptr("so_3"),
	})
	if ins.Live.Queue.ItemsVersion != 2 || len(*ins.Live.Queue.Entries) != 3 || (*ins.Live.Queue.Entries)[1].SongID != "so_3" {
		t.Fatalf("edit_insert: %+v", ins.Live.Queue)
	}
	insertedID := (*ins.Live.Queue.Entries)[1].EntryID

	// edit_move inserted entry to index 2.
	mv := e.cmd("phone", CommandInput{
		Action:           "edit_move",
		BaseItemsVersion: 2,
		EntryID:          insertedID,
		ToIndex:          ptr(2),
	})
	if mv.Live.Queue.ItemsVersion != 3 || (*mv.Live.Queue.Entries)[2].EntryID != insertedID {
		t.Fatalf("edit_move: %+v", mv.Live.Queue)
	}

	// edit_remove current entry -> advances playback cursor with rotated playInstanceId.
	rm := e.cmd("phone", CommandInput{
		Action:           "edit_remove",
		BaseItemsVersion: 3,
		EntryID:          entries[0].EntryID,
	})
	if rm.Live.Queue.ItemsVersion != 4 || len(*rm.Live.Queue.Entries) != 2 || rm.Live.Queue.Playback.SongID != "so_2" {
		t.Fatalf("edit_remove: %+v", rm.Live.Queue)
	}

	// Song-end play upload deduplicates by (user_id, play_instance_id) across devices.
	at := catalog.FormatTime(e.now.UnixMilli())
	plays := []PlayInput{{PlayInstanceID: "pi-dedup-1", SongID: "so_1", QueueID: q.ID, PlayedAt: at}}
	r1, err := e.s.UploadPlays(e.ctx, "u_1", "phone", plays)
	if err != nil || len(r1.Accepted) != 1 || r1.Accepted[0] != "pi-dedup-1" {
		t.Fatalf("upload 1: %v %+v", err, r1)
	}
	r2, err := e.s.UploadPlays(e.ctx, "u_1", "mac", plays) // same playInstanceId from another device
	if err != nil || len(r2.Accepted) != 1 {
		t.Fatalf("upload 2: %v %+v", err, r2)
	}
	var count int
	e.s.St.R.QueryRow("SELECT play_count FROM user_songs WHERE user_id = 'u_1' AND song_id = 'so_1'").Scan(&count)
	if count != 1 {
		t.Fatalf("expected play_count=1 after duplicate upload, got %d", count)
	}
}
