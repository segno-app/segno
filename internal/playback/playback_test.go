package playback

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"slices"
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
	for _, en := range *res.Live.Queue.Entries {
		albums = append(albums, *en.AlbumID)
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

func TestTransferRejectsOtherUsersDevice(t *testing.T) {
	e := newEnv(t)
	if _, err := e.s.St.W.Exec("INSERT INTO users(id, name, password_hash, is_admin, created_at) VALUES('u_2', 'bob', 'x', 0, 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.St.W.Exec("INSERT INTO devices(id, user_id, name, platform, token_hash, created_at, last_seen_at, can_play) VALUES('bob_phone', 'u_2', 'Bob Phone', 'android', X'09', 1, 1, 1)"); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone", "bob_phone")
	e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, TargetHere: true})

	if _, _, err := e.s.Command(e.ctx, "u_1", "phone", CommandInput{Action: "transfer", ToDeviceID: "bob_phone"}); err == nil {
		t.Fatal("expected transfer to another user's device to fail")
	}
	live := e.live()
	if live.ActivePlayer == nil || live.ActivePlayer.DeviceID != "phone" {
		t.Fatalf("u_1 activePlayer should remain phone, got %+v", live.ActivePlayer)
	}
}

func TestSwitchToParkedOrFinishedQueue(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")

	qA := e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, TargetHere: true}).Live.Queue
	e.advance(30 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: qA.ID, EntryID: &(*qA.Entries)[0].EntryID, SongID: ptr("so_1"), Index: ptr(0),
		PositionMs: 30_000, PlayInstanceID: &qA.Playback.PlayInstanceID,
	})

	// Switch to queue B and let 10 minutes pass.
	e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}, TargetHere: true})
	e.advance(10 * time.Minute)

	// Switch back to parked queue A and immediately pause: parked time must NOT be added.
	sw := e.cmd("phone", CommandInput{Action: "switch", QueueID: qA.ID, TargetHere: true})
	if sw.Live.Queue.Playback.PositionMs != 30_000 {
		t.Fatalf("switched parked queue pos = %d, want 30000", sw.Live.Queue.Playback.PositionMs)
	}
	paused := e.cmd("phone", CommandInput{Action: "pause"})
	if paused.Live.Queue.Playback.PositionMs != 30_000 {
		t.Fatalf("paused after switch pos = %d, want 30000", paused.Live.Queue.Playback.PositionMs)
	}

	// Finish queue A, switch to B, then switch back to finished A -> restarts at 0 with fresh playInstanceId.
	e.cmd("phone", CommandInput{Action: "play", TargetHere: true})
	oldPI := e.live().Queue.Playback.PlayInstanceID
	e.patch("phone", PlaybackPatch{QueueID: qA.ID, Index: ptr(1), PositionMs: 180_000, Finished: true})
	e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_4"}, TargetHere: true})
	restarted := e.cmd("phone", CommandInput{Action: "switch", QueueID: qA.ID, TargetHere: true}).Live.Queue
	if restarted.Finished || restarted.Playback.Index != 0 || restarted.Playback.PositionMs != 0 || restarted.Playback.PlayInstanceID == oldPI {
		t.Fatalf("expected finished queue restart: finished=%v pb=%+v oldPI=%s", restarted.Finished, restarted.Playback, oldPI)
	}
}

func TestActivePlayerSeekBroadcastsLiveUpdated(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")

	q := e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1"}, TargetHere: true}).Live.Queue
	rev1 := e.live().LiveRevision
	e.p.take()

	// Advance 20 s and heartbeat at 20 s (no discontinuity) -> silent.
	e.advance(20 * time.Second)
	ack := e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &(*q.Entries)[0].EntryID, SongID: ptr("so_1"), Index: ptr(0),
		PositionMs: 20_000, PlayInstanceID: &q.Playback.PlayInstanceID,
	})
	if ack.LiveRevision != rev1 || len(e.p.take()) != 0 {
		t.Fatalf("ordinary heartbeat should stay silent: rev=%d want=%d", ack.LiveRevision, rev1)
	}

	// Seek from 20 s to 150 s with the same entryId & playInstanceId -> bumps liveRevision and broadcasts!
	ack = e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &(*q.Entries)[0].EntryID, SongID: ptr("so_1"), Index: ptr(0),
		PositionMs: 150_000, PlayInstanceID: &q.Playback.PlayInstanceID,
	})
	if ack.LiveRevision <= rev1 {
		t.Fatalf("seek must bump liveRevision: got %d, prev %d", ack.LiveRevision, rev1)
	}
	if !has(e.p.take(), "live.updated") {
		t.Fatal("seek must broadcast live.updated")
	}
}

func TestClaimFallbackDoesNotApplyStalePositionOrPlayInstance(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")

	q := e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, TargetHere: true}).Live.Queue
	e.cmd("phone", CommandInput{Action: "pause"})
	origPI := e.live().Queue.Playback.PlayInstanceID

	// Claim referencing an entry that no longer exists must NOT apply stale position or playInstanceId.
	claimed := e.cmd("phone", CommandInput{
		Action:         "claim",
		QueueID:        q.ID,
		EntryID:        "e_gone",
		SongID:         ptr("so_99"),
		PositionMs:     ptr(int64(99_000)),
		PlayInstanceID: "pi-stale",
	}).Live.Queue
	if claimed.Playback.SongID != "so_1" || claimed.Playback.PositionMs != 0 || claimed.Playback.PlayInstanceID != origPI {
		t.Fatalf("stale entry claim corrupted playback: %+v (want song so_1 pos 0 pi %s)", claimed.Playback, origPI)
	}

	// Claim referencing a deleted queue falls back to live queue cleanly without applying stale pos/pi.
	claimed2 := e.cmd("phone", CommandInput{
		Action:         "claim",
		QueueID:        "q_deleted",
		EntryID:        (*q.Entries)[1].EntryID,
		PositionMs:     ptr(int64(88_000)),
		PlayInstanceID: "pi-deleted-q",
	}).Live.Queue
	if claimed2.ID != q.ID || claimed2.Playback.Index != 0 || claimed2.Playback.PositionMs != 0 || claimed2.Playback.PlayInstanceID != origPI {
		t.Fatalf("deleted queue claim corrupted playback: %+v", claimed2.Playback)
	}
}

func TestContinueListeningPauseAndOfflineOrdering(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Load whole album al_1 (so_1, so_2, so_7).
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *q.Entries
	s1, s2, s3 := entries[0].SongID, entries[1].SongID, entries[2].SongID

	// Hear 60 s of track 1 -> opens Continue Listening bookmark at track 1's live position (60 s).
	e.advance(60 * time.Second)
	t1 := e.now
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: q.Playback.PlayInstanceID, SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(t1.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s1 || rp.PositionMs != 60_000 {
		t.Fatalf("resume after 60s of track 1: %v %+v", err, rp)
	}

	// Advance to track 2 -> bookmark moves to track 2 @ 0, then play 45 s and pause -> track 2 @ 45 s!
	e.advance(5 * time.Second)
	pi2 := "pi-track-2"
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[1].EntryID, SongID: &s2, Index: ptr(1),
		PositionMs: 0, PlayInstanceID: &pi2,
	})
	rp, err = e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s2 || rp.PositionMs != 0 {
		t.Fatalf("resume after advancing to track 2: %v %+v", err, rp)
	}
	e.advance(45 * time.Second)
	e.cmd("phone", CommandInput{Action: "pause"})

	rp, err = e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s2 || rp.PositionMs != 45_000 {
		t.Fatalf("resume after pause: %v %+v (want %s @ 45000)", err, rp, s2)
	}

	// Uploading an OLDER offline completion from before the pause must NOT regress or delete the bookmark!
	older := t1.Add(-5 * time.Minute)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "mac", []PlayInput{{
		PlayInstanceID: "pi-old-offline", SongID: s3, QueueID: q.ID, PlayedAt: catalog.FormatTime(older.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	rp, err = e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s2 || rp.PositionMs != 45_000 {
		t.Fatalf("older offline upload regressed resume: %v %+v", err, rp)
	}
}

func TestAutoDJEditRemoveRefillsStation(t *testing.T) {
	e := newEnv(t)
	q, _ := e.station()
	entries := *q.Entries
	firstAlbum := entries[0].AlbumID
	if firstAlbum == nil {
		t.Fatal("expected albumId on station entry")
	}

	// Remove every entry belonging to the second album via Connect v2 edit_remove.
	var secondAlbumEntries []string
	for _, en := range entries {
		if en.AlbumID != nil && *en.AlbumID != *firstAlbum {
			secondAlbumEntries = append(secondAlbumEntries, en.EntryID)
		}
	}
	if len(secondAlbumEntries) == 0 {
		t.Fatal("expected a second album queued in station")
	}
	var latest *Queue
	for _, eid := range secondAlbumEntries {
		latest = e.cmd("phone", CommandInput{Action: "edit_remove", EntryID: eid}).Live.Queue
	}
	// After removing the second album, station must have refilled another album so current isn't the last!
	var distinct = map[string]bool{}
	for _, en := range *latest.Entries {
		if en.AlbumID != nil {
			distinct[*en.AlbumID] = true
		}
	}
	if len(distinct) < 2 {
		t.Fatalf("expected Auto-DJ refill after edit_remove, only %d album(s) left: %+v", len(distinct), *latest.Entries)
	}
}

func TestUploadPlaysDrainsOversizedBatch(t *testing.T) {
	e := newEnv(t)
	at := catalog.FormatTime(e.now.UnixMilli())
	plays := make([]PlayInput, MaxPlaysPerUpload+5)
	for i := range plays {
		plays[i] = PlayInput{PlayInstanceID: "pi-bulk-" + strconv.Itoa(i), SongID: "so_1", PlayedAt: at}
	}
	res1, err := e.s.UploadPlays(e.ctx, "u_1", "phone", plays)
	if err != nil {
		t.Fatalf("oversized upload should process subset instead of 413: %v", err)
	}
	if len(res1.Accepted) != MaxPlaysPerUpload {
		t.Fatalf("accepted %d, want %d", len(res1.Accepted), MaxPlaysPerUpload)
	}
	res2, err := e.s.UploadPlays(e.ctx, "u_1", "phone", plays[MaxPlaysPerUpload:])
	if err != nil || len(res2.Accepted) != 5 {
		t.Fatalf("remainder upload: %v %d", err, len(res2.Accepted))
	}
}

func TestStationStartsFreshAndAppearsInQueues(t *testing.T) {
	e := newEnv(t)
	q, _ := e.station()
	origIDs := make([]string, len(*q.Entries))
	for i, en := range *q.Entries {
		origIDs[i] = en.EntryID
	}

	// Play 30 s, pause, then start the same station again -> fresh DJ queue; old one stays in Queues list.
	e.advance(30 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &origIDs[0], SongID: &(*q.Entries)[0].SongID, Index: ptr(0),
		PositionMs: 30_000, PlayInstanceID: &q.Playback.PlayInstanceID,
	})
	e.cmd("phone", CommandInput{Action: "pause"})

	fresh := e.cmd("phone", CommandInput{Action: "load", StationID: "liked", TargetHere: true}).Live.Queue
	if fresh.ID == q.ID || fresh.Station != "liked" || fresh.Name != "Liked" {
		t.Fatalf("expected fresh Liked DJ queue, got %+v (old %s)", fresh, q.ID)
	}
	list, err := e.s.List(e.ctx, "u_1", "phone", false, false)
	if err != nil {
		t.Fatal(err)
	}
	seenOld, seenFresh := false, false
	for _, item := range list {
		if item.ID == q.ID && item.Station == "liked" && item.Name == "Liked" {
			seenOld = true
		}
		if item.ID == fresh.ID && item.Station == "liked" && item.Name == "Liked" {
			seenFresh = true
		}
	}
	if !seenOld || !seenFresh {
		t.Fatalf("expected both DJ queues in List (old=%v fresh=%v)", seenOld, seenFresh)
	}

	// Switching back to the earlier DJ queue resumes it at 30 s with its original entry IDs.
	resumed := e.cmd("phone", CommandInput{Action: "switch", QueueID: q.ID, TargetHere: true}).Live.Queue
	if resumed.ID != q.ID || resumed.Playback.PositionMs != 30_000 || (*resumed.Entries)[0].EntryID != origIDs[0] {
		t.Fatalf("switch back to earlier DJ queue: got %+v", resumed)
	}
}

func TestEndOfQueueArmedBeforeFinished(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	e.p.setOnline("phone")
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", "station", "liked"); err != nil {
		t.Fatal(err)
	}

	q := e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1"}, TargetHere: true}).Live.Queue
	e.p.take()
	e.patch("phone", PlaybackPatch{QueueID: q.ID, Index: ptr(0), PositionMs: 180_000, Finished: true})

	// The first live.updated (for the finishing write) should still announce endOfQueue before the DJ queue takes over.
	evs := e.p.take()
	sawFinishedWithEOQ := false
	for _, ev := range evs {
		if ev.typ == "live.updated" {
			lu := ev.data.(LiveUpdatedData)
			if lu.Live.Queue != nil && lu.Live.Queue.ID == q.ID && lu.Live.Queue.Finished && lu.Live.EndOfQueue != nil && lu.Live.EndOfQueue.StationID == "liked" {
				sawFinishedWithEOQ = true
			}
		}
	}
	if !sawFinishedWithEOQ {
		t.Fatalf("expected finishing live.updated to keep endOfQueue armed before switch, events: %+v", evs)
	}
}

func TestReuseClearedQueueMintsFreshPlayInstance(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")

	// Cycle 1: create empty queue -> insert so_1 -> play -> finish & upload play.
	q := e.cmd("phone", CommandInput{Action: "new_queue"}).Live.Queue
	ins1 := e.cmd("phone", CommandInput{Action: "edit_insert", SongID: ptr("so_1")}).Live.Queue
	pi1 := ins1.Playback.PlayInstanceID
	if pi1 == "" {
		t.Fatal("expected non-empty playInstanceId after inserting into empty queue")
	}
	e.cmd("phone", CommandInput{Action: "play", TargetHere: true})
	at1 := catalog.FormatTime(e.now.UnixMilli())
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi1, SongID: "so_1", QueueID: q.ID, PlayedAt: at1,
	}}); err != nil {
		t.Fatal(err)
	}

	// Cycle 2: clear the same queue -> insert so_2 -> play -> finish & upload play.
	e.cmd("phone", CommandInput{Action: "clear"})
	ins2 := e.cmd("phone", CommandInput{Action: "edit_insert", SongID: ptr("so_2")}).Live.Queue
	pi2 := ins2.Playback.PlayInstanceID
	if pi2 == "" || pi2 == pi1 {
		t.Fatalf("expected fresh playInstanceId on reused empty queue: pi1=%q pi2=%q", pi1, pi2)
	}
	e.cmd("phone", CommandInput{Action: "play", TargetHere: true})
	e.advance(time.Minute)
	at2 := catalog.FormatTime(e.now.UnixMilli())
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi2, SongID: "so_2", QueueID: q.ID, PlayedAt: at2,
	}}); err != nil {
		t.Fatal(err)
	}

	var rows int
	if err := e.s.St.R.QueryRow("SELECT count(*) FROM plays WHERE user_id = 'u_1'").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 2 {
		t.Fatalf("expected 2 inserted plays across cleared-queue reuse, got %d", rows)
	}
}

func TestOfflinePlaysCannotRecreateCompletedBookmarkAndPreserveRestart(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Load whole album al_1 (so_1, so_2, so_7) and complete all 3 tracks online.
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *q.Entries
	s1, s2, s3 := entries[0].SongID, entries[1].SongID, entries[2].SongID
	base := e.now
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{
		{PlayInstanceID: "pi-pass1-1", SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.UnixMilli())},
		{PlayInstanceID: "pi-pass1-2", SongID: s2, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.Add(time.Minute).UnixMilli())},
		{PlayInstanceID: "pi-pass1-3", SongID: s3, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.Add(2 * time.Minute).UnixMilli())},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected bookmark deleted after full pass, got err=%v", err)
	}

	// (a) Uploading an OLDER offline completion of track 1 must NOT recreate a Continue Listening bookmark.
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "mac", []PlayInput{{
		PlayInstanceID: "pi-stale-offline-1", SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.Add(-10 * time.Minute).UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("stale offline play recreated deleted bookmark: %+v (err=%v)", rp, err)
	}

	// (b) Uploading a full pass + a newer track-1 restart in one batch retains the restart bookmark at track 2!
	e.advance(2 * time.Hour)
	tPass2 := base.Add(time.Hour)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{
		{PlayInstanceID: "pi-pass2-1", SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(tPass2.UnixMilli())},
		{PlayInstanceID: "pi-pass2-2", SongID: s2, QueueID: q.ID, PlayedAt: catalog.FormatTime(tPass2.Add(time.Minute).UnixMilli())},
		{PlayInstanceID: "pi-pass2-3", SongID: s3, QueueID: q.ID, PlayedAt: catalog.FormatTime(tPass2.Add(2 * time.Minute).UnixMilli())},
		{PlayInstanceID: "pi-pass3-1", SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(tPass2.Add(5 * time.Minute).UnixMilli())},
	}); err != nil {
		t.Fatal(err)
	}
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s2 || rp.PositionMs != 0 {
		t.Fatalf("expected restart bookmark at %s@0 after same-batch restart, got %v %+v", s2, err, rp)
	}
}

func TestClaimDifferentQueuePublishesFullEntries(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")

	// Queue A on phone, then Mac loads queue B and pauses.
	qA := e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, TargetHere: true}).Live.Queue
	e.cmd("mac", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}, TargetHere: true})
	e.cmd("mac", CommandInput{Action: "pause"})
	e.p.take()

	// Phone claims queue A -> live queue changes from B to A, so BOTH response and live.updated MUST include full entries!
	claimed := e.cmd("phone", CommandInput{
		Action:         "claim",
		QueueID:        qA.ID,
		EntryID:        (*qA.Entries)[0].EntryID,
		PositionMs:     ptr(int64(15_000)),
		PlayInstanceID: "pi-claim-full",
	})
	if claimed.Live.Queue.ItemsOmitted || claimed.Live.Queue.Entries == nil || len(*claimed.Live.Queue.Entries) != 2 {
		t.Fatalf("claim response missing full entries: %+v", claimed.Live.Queue)
	}
	sawFull := false
	for _, ev := range e.p.take() {
		if ev.typ == "live.updated" {
			lu := ev.data.(LiveUpdatedData)
			if lu.Live.Queue != nil && lu.Live.Queue.ID == qA.ID && !lu.Live.Queue.ItemsOmitted && lu.Live.Queue.Entries != nil && len(*lu.Live.Queue.Entries) == 2 {
				sawFull = true
			}
		}
	}
	if !sawFull {
		t.Fatal("expected live.updated broadcast with full entries when claim changed live queue")
	}
}

func TestAbsorbedFinalTrackDoesNotReopenBookmark(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	// Add a 4th equal-length track to al_1 so 3/4 tracks (75% > 2/3) completes the pass and track 3 is absorbed.
	if _, err := e.s.St.W.Exec("INSERT INTO songs(id, album_id, library_id, path, path_noext, title, sort_key, title_key, disc, track, " +
		"duration_ms, content_hash, size_bytes, mtime, doc, created_at, updated_at, changed_seq) " +
		"VALUES('so_8', 'al_1', 'main', 'so_8', 'so_8', 'so_8', x'00', '', 1, 4, 200000, '', 0, 0, '{}', 0, 0, 1)"); err != nil {
		t.Fatal(err)
	}
	e.s.St.W.Exec("UPDATE albums SET song_count = 4 WHERE id = 'al_1'")
	e.p.setOnline("phone")

	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *q.Entries
	if len(entries) != 4 {
		t.Fatalf("expected 4 tracks in al_1, got %d", len(entries))
	}
	t1, t2, t3, t4 := entries[0].SongID, entries[1].SongID, entries[2].SongID, entries[3].SongID

	// Upload tracks 1, 2, 4 (completes pass at 600 s), then track 3 (absorbed at 800 s) in one batch.
	e.advance(20 * time.Minute)
	base := e.now.Add(-15 * time.Minute)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{
		{PlayInstanceID: "pi-abs-1", SongID: t1, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.UnixMilli())},
		{PlayInstanceID: "pi-abs-2", SongID: t2, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.Add(200 * time.Second).UnixMilli())},
		{PlayInstanceID: "pi-abs-4", SongID: t4, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.Add(400 * time.Second).UnixMilli())},
		{PlayInstanceID: "pi-abs-3", SongID: t3, QueueID: q.ID, PlayedAt: catalog.FormatTime(base.Add(600 * time.Second).UnixMilli())},
	}); err != nil {
		t.Fatal(err)
	}
	if n, _ := e.listens("al_1"); n != 1 {
		t.Fatalf("expected 1 album pass, got %d", n)
	}
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("absorbed track 3 must NOT reopen Continue Listening bookmark, got %+v (err=%v)", rp, err)
	}
}

func TestUnbundledMidTrackPlayAndSwitchPreservesResumePosition(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Start al_1 at track 1, play 60 s, submit play at 60 s while still listening to track 1.
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	s1 := (*q.Entries)[0].SongID
	pi1 := q.Playback.PlayInstanceID
	e.advance(60 * time.Second)
	res, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi1, SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
	}})
	if err != nil || len(res.Accepted) != 1 {
		t.Fatalf("upload 60s play: %v %+v", err, res)
	}
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s1 || rp.PositionMs != 60_000 {
		t.Fatalf("expected live mid-track resume at %s@60000, got err=%v %+v", s1, err, rp)
	}

	// Keep playing to 2:00, then switch to another album WITHOUT pausing first -> resume must save 120_000!
	e.advance(60 * time.Second)
	e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_2", TargetHere: true})
	rp, err = e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s1 || rp.PositionMs != 120_000 {
		t.Fatalf("switching away mid-track must preserve 120000 on %s, got err=%v %+v", s1, err, rp)
	}

	// Reusing the same playInstanceId for a DIFFERENT song (known OR unknown) is rejected (omitted from accepted).
	s2 := (*q.Entries)[1].SongID
	for _, other := range []string{s2, "so_nonexistent"} {
		conflictRes, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
			PlayInstanceID: pi1, SongID: other, QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
		}})
		if err != nil {
			t.Fatal(err)
		}
		if len(conflictRes.Accepted) != 0 {
			t.Fatalf("reusing playInstanceId for %q must not be accepted: %+v", other, conflictRes)
		}
	}
	// Repeating the same (playInstanceId, songId) remains idempotently accepted.
	dupRes, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi1, SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
	}})
	if err != nil || len(dupRes.Accepted) != 1 {
		t.Fatalf("idempotent duplicate must be accepted: %v %+v", err, dupRes)
	}
}

func TestLastTrackMidQualificationKeepsBookmarkUntilDeparture(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// 3-track album al_1: qualify track 1, skip track 2, hear 60 s of track 3 (no album play).
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *q.Entries
	s1, s3 := entries[0].SongID, entries[2].SongID
	e.advance(60 * time.Second)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: q.Playback.PlayInstanceID, SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	pi3 := "pi-last-track"
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[2].EntryID, SongID: &s3, Index: ptr(2), PositionMs: 0, PlayInstanceID: &pi3,
	})
	e.advance(60 * time.Second)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi3, SongID: s3, QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	// Bookmark must remain at s3@60s while still playing track 3, and update on pause at 120s.
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s3 || rp.PositionMs != 60_000 {
		t.Fatalf("last-track mid qualification dropped/corrupted bookmark: %v %+v", err, rp)
	}
	e.advance(60 * time.Second)
	e.cmd("phone", CommandInput{Action: "pause"})
	rp, err = e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s3 || rp.PositionMs != 120_000 {
		t.Fatalf("pause on counted last track: %v %+v", err, rp)
	}
	// Resuming and finishing the queue on the counted last track deletes the bookmark (BP-CONN-28(4)).
	e.cmd("phone", CommandInput{Action: "play", TargetHere: true})
	e.advance(60 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[2].EntryID, SongID: &s3, Index: ptr(2), PositionMs: 180_000, PlayInstanceID: &pi3, Finished: true,
	})
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("finishing counted last track should delete bookmark, got %v %+v", err, rp)
	}
}

func TestDelayedPlayUploadPreservesLiveAndPausedCursor(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	s1 := (*q.Entries)[0].SongID
	pi1 := q.Playback.PlayInstanceID
	// Qualify at 60 s, pause at 70 s, and upload arrives delayed at 90 s (> 15 s later).
	e.advance(60 * time.Second)
	qualifiedAt := e.now
	e.advance(10 * time.Second)
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(20 * time.Second)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi1, SongID: s1, QueueID: q.ID, PlayedAt: catalog.FormatTime(qualifiedAt.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s1 || rp.PositionMs != 70_000 {
		t.Fatalf("delayed upload after pause skipped unfinished song: %v %+v", err, rp)
	}
}

func TestContinueListeningRequiresContiguousFullAlbum(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Single track or scattered album tracks in a mixed queue must NOT open Continue Listening.
	mixed := e.cmd("phone", CommandInput{
		Action: "load", SongIDs: &[]string{"so_1", "so_3", "so_2", "so_7"}, TargetHere: true,
	}).Live.Queue
	e.advance(35 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: mixed.ID, EntryID: &(*mixed.Entries)[0].EntryID, SongID: ptr("so_1"), Index: ptr(0),
		PositionMs: 35_000, PlayInstanceID: &mixed.Playback.PlayInstanceID,
	})
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("scattered/partial album in mixed queue should not open Continue Listening, got %v %+v", err, rp)
	}

	// A contiguous full album inside a multi-album queue DOES open Continue Listening.
	full := e.cmd("phone", CommandInput{
		Action: "load", SongIDs: &[]string{"so_3", "so_1", "so_2", "so_7"}, TargetHere: true,
	}).Live.Queue
	entries := *full.Entries
	pi := "pi-full-1"
	e.advance(35 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: full.ID, EntryID: &entries[1].EntryID, SongID: ptr("so_1"), Index: ptr(1),
		PositionMs: 35_000, PlayInstanceID: &pi,
	})
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != "so_1" || rp.PositionMs != 35_000 {
		t.Fatalf("contiguous full album in queue should open Continue Listening, got %v %+v", err, rp)
	}
}

func TestLeaseExpiryWithConcurrentEditMoveSavesAgainstRightSong(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Load al_1, move to track 2 (so_2), let lease expire, then edit_move so_2 to index 0 as the write that triggers expiry.
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *q.Entries
	s2 := entries[1].SongID
	pi2 := "pi-s2"
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[1].EntryID, SongID: &s2, Index: ptr(1), PositionMs: 35_000, PlayInstanceID: &pi2,
	})
	e.advance(ActiveTTL + time.Second)
	// This write triggers expireDue() AND moves entries[1] (so_2) to index 0 in the same tx.
	e.cmd("phone", CommandInput{
		Action: "edit_move", EntryID: entries[1].EntryID, ToIndex: ptr(0),
	})
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s2 {
		t.Fatalf("lease expiry + edit_move saved cursor against wrong song: %v %+v (want %s)", err, rp, s2)
	}
}

func TestAlbumStartRule30sLiveAndOfflineNoLastStartedAt(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// (a) Unheard album al_1: play 40 s and pause -> opens bookmark AND sets lastStartedAt (BP-CONN-28).
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	s1 := (*q.Entries)[0].SongID
	e.advance(40 * time.Second)
	e.cmd("phone", CommandInput{Action: "pause"})
	rp, err := e.s.GetResume(e.ctx, "u_1", "al_1")
	if err != nil || rp.SongID != s1 || rp.PositionMs != 40_000 {
		t.Fatalf("40s pause on unheard album should open bookmark: %v %+v", err, rp)
	}
	if !e.startedAt("albums", "al_1").Valid {
		t.Fatal("40s live playback on unheard album must set lastStartedAt")
	}

	// (b) Historical offline upload on unheard album al_2 must NOT set lastStartedAt (BP-CONN-28(7)).
	q2 := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_2", TargetHere: true}).Live.Queue
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(5 * time.Minute)
	old := e.now.Add(-2 * time.Hour)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "mac", []PlayInput{{
		PlayInstanceID: "pi-hist-al2", SongID: (*q2.Entries)[0].SongID, QueueID: q2.ID, PlayedAt: catalog.FormatTime(old.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	if got := e.startedAt("albums", "al_2"); got.Valid {
		t.Fatalf("historical offline upload must not set lastStartedAt, got %d", got.Int64)
	}

	// (c) Completing al_1 entirely offline (without queueId) must NOT move its existing lastStartedAt (BP-CONN-28(7)).
	prevStart := e.startedAt("albums", "al_1").Int64
	e.advance(10 * time.Minute)
	entries1 := *q.Entries
	for i, en := range entries1 {
		if _, err := e.s.UploadPlays(e.ctx, "u_1", "mac", []PlayInput{{
			PlayInstanceID: "pi-off-done-" + strconv.Itoa(i),
			SongID:         en.SongID,
			PlayedAt:       catalog.FormatTime(e.now.Add(time.Duration(i) * time.Minute).UnixMilli()),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	if got := e.startedAt("albums", "al_1").Int64; got != prevStart {
		t.Fatalf("offline album completion moved lastStartedAt %d -> %d", prevStart, got)
	}
}

func TestCompletedAlbumDoesNotReopenOnContinuingHeartbeatAndSeekDoesNotStartAlbum(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// (a) Seeking to 90 s after 5 s on unheard album al_2 must NOT open a bookmark or set lastStartedAt.
	q2 := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_2", TargetHere: true}).Live.Queue
	e.advance(5 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: q2.ID, Index: ptr(0), PositionMs: 90_000, PlayInstanceID: &q2.Playback.PlayInstanceID,
	})
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("seek on unheard album opened bookmark: %v %+v", err, rp)
	}
	if got := e.startedAt("albums", "al_2"); got.Valid {
		t.Fatalf("seek on unheard album set lastStartedAt: %d", got.Int64)
	}

	// (b) Completing a 3-track album straight through and continuing past 90 s on track 3 must NOT reopen Continue Listening.
	q := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *q.Entries
	for i, en := range entries {
		pi := "pi-full-" + strconv.Itoa(i)
		if i == 0 {
			pi = q.Playback.PlayInstanceID
		} else {
			e.patch("phone", PlaybackPatch{
				QueueID: q.ID, EntryID: &en.EntryID, SongID: &en.SongID, Index: ptr(i), PositionMs: 0, PlayInstanceID: &pi,
			})
		}
		e.advance(30 * time.Second)
		e.patch("phone", PlaybackPatch{
			QueueID: q.ID, EntryID: &en.EntryID, SongID: &en.SongID, Index: ptr(i), PositionMs: 30_000, PlayInstanceID: &pi,
		})
		e.advance(30 * time.Second)
		if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
			PlayInstanceID: pi, SongID: en.SongID, QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
		}}); err != nil {
			t.Fatal(err)
		}
	}
	// Album pass completed on track 3 at 60 s -> bookmark deleted.
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected bookmark deleted after album pass, got %v %+v", err, rp)
	}
	// Continue listening on track 3 to 90 s heartbeat + pause at 110 s -> must stay completed!
	pi3 := "pi-full-2"
	e.advance(30 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[2].EntryID, SongID: &entries[2].SongID, Index: ptr(2), PositionMs: 90_000, PlayInstanceID: &pi3,
	})
	e.advance(20 * time.Second)
	e.cmd("phone", CommandInput{Action: "pause"})
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("continuing heartbeat/pause after album completion reopened bookmark: %v %+v", err, rp)
	}
	if p, pt := e.progress("al_1"); p != "finished" || pt != nil {
		t.Fatalf("expected progress=finished, got %q pt=%+v", p, pt)
	}
}

func TestLastPlayerStickyWindowForPlayLoadSwitchAndJump(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("mac", "phone")

	// Mac starts playing al_1, then phone pauses it.
	q := e.cmd("mac", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	e.cmd("phone", CommandInput{Action: "pause"})

	// 1. Within 10 minutes: Play from phone resumes on Mac (remote control!).
	e.advance(2 * time.Minute)
	res := e.cmd("phone", CommandInput{Action: "play"})
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "mac" {
		t.Fatalf("unpause within 10m should resume mac, got %+v", res.Live.ActivePlayer)
	}

	// 2. Pause again -> within 10 minutes: Jump from phone starts track 2 on Mac!
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(3 * time.Minute)
	entries := *q.Entries
	res = e.cmd("phone", CommandInput{Action: "jump", EntryID: entries[1].EntryID, SongID: &entries[1].SongID, Index: ptr(1)})
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "mac" || res.Live.Queue.Playback.Index != 1 {
		t.Fatalf("jump within 10m should play on mac @ idx 1, got ap=%+v pb=%+v", res.Live.ActivePlayer, res.Live.Queue.Playback)
	}

	// 3. Pause again -> within 10 minutes: Load new album from phone plays on Mac!
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(4 * time.Minute)
	res = e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_2"})
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "mac" {
		t.Fatalf("load within 10m should play on mac, got %+v", res.Live.ActivePlayer)
	}
	entries2 := *res.Live.Queue.Entries

	// 4. Explicit targetHere: true takes over on phone immediately even within 10 minutes.
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(1 * time.Minute)
	res = e.cmd("phone", CommandInput{Action: "play", TargetHere: true})
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "phone" {
		t.Fatalf("explicit targetHere should play on phone, got %+v", res.Live.ActivePlayer)
	}

	// 5. After > 10 minutes paused on phone: Play & Jump from mac take over on mac!
	e.cmd("mac", CommandInput{Action: "pause"})
	e.advance(LastPlayerSticky + time.Second)
	res = e.cmd("mac", CommandInput{Action: "play"})
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "mac" {
		t.Fatalf("play after 10m window should play on caller (mac), got %+v", res.Live.ActivePlayer)
	}
	e.cmd("mac", CommandInput{Action: "pause"})
	e.advance(LastPlayerSticky + time.Second)
	res = e.cmd("phone", CommandInput{Action: "jump", EntryID: entries2[0].EntryID, SongID: &entries2[0].SongID, Index: ptr(0)})
	if res.Live.ActivePlayer == nil || res.Live.ActivePlayer.DeviceID != "phone" {
		t.Fatalf("jump after 10m window should play on caller (phone), got %+v", res.Live.ActivePlayer)
	}
}

func TestLastTrackMidQualificationDropsBookmarkOnTransitionToNextAlbum(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Contiguous full 3-track album al_1 (so_1, so_2, so_7) followed by al_2 (so_3, so_4).
	q := e.cmd("phone", CommandInput{
		Action:     "load",
		SongIDs:    &[]string{"so_1", "so_2", "so_7", "so_3", "so_4"},
		TargetHere: true,
	}).Live.Queue
	entries := *q.Entries
	// Qualify track 1 (so_1), skip track 2 (so_2), hear 60 s of track 3 (so_7) -> no complete album pass.
	e.advance(60 * time.Second)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: q.Playback.PlayInstanceID, SongID: "so_1", QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	pi3 := "pi-al1-last"
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[2].EntryID, SongID: ptr("so_7"), Index: ptr(2), PositionMs: 0, PlayInstanceID: &pi3,
	})
	e.advance(60 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[2].EntryID, SongID: ptr("so_7"), Index: ptr(2), PositionMs: 60_000, PlayInstanceID: &pi3,
	})
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: pi3, SongID: "so_7", QueueID: q.ID, PlayedAt: catalog.FormatTime(e.now.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	// Bookmark stays while on track 3.
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); err != nil || rp.SongID != "so_7" {
		t.Fatalf("expected bookmark on so_7 while still playing, got %v %+v", err, rp)
	}
	// Advance naturally into al_2 (so_3) without finishing the queue -> al_1's bookmark must be dropped.
	pi4 := "pi-al2-first"
	e.advance(60 * time.Second)
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[3].EntryID, SongID: ptr("so_3"), Index: ptr(3), PositionMs: 0, PlayInstanceID: &pi4,
	})
	if rp, err := e.s.GetResume(e.ctx, "u_1", "al_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("advancing off counted last track into next album should drop bookmark, got %v %+v", err, rp)
	}
}

func TestEditRefillConcurrentSwitchDoesNotReturnStaleQueueWithNewRevision(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")

	qA, albums := e.station()
	first := albums[0]
	var drop []string
	curA := e.liveRowOf(qA.ID)
	for i, a := range albums {
		if a != first {
			drop = append(drop, curA.entryIDs[i])
		}
	}
	if len(drop) == 0 {
		t.Fatalf("expected second album to remove: %v", albums)
	}
	origVer := curA.itemsVersion

	// Hold refillMu so edit_remove commits its tx and blocks right before refill.
	e.s.refillMu.Lock()
	done := make(chan *CommandResponse, 1)
	go func() {
		res, _, err := e.s.Command(e.ctx, "u_1", "phone", CommandInput{Action: "edit_remove", EntryIDs: drop})
		if err != nil {
			t.Errorf("edit_remove: %v", err)
		}
		done <- res
	}()
	// Wait until edit_remove's write tx commits (itemsVersion bumps).
	deadline := time.Now().Add(2 * time.Second)
	for e.liveRowOf(qA.ID).itemsVersion == origVer {
		if time.Now().After(deadline) {
			e.s.refillMu.Unlock()
			t.Fatal("timed out waiting for edit_remove tx to commit")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Switch to a different queue B on mac while edit_remove is waiting on refillMu.
	qBRes := e.cmd("mac", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true})
	qBRev := qBRes.Live.LiveRevision
	e.s.refillMu.Unlock()

	editRes := <-done
	if editRes == nil || editRes.Live == nil || editRes.Live.Queue == nil {
		t.Fatalf("missing edit response: %+v", editRes)
	}
	if editRes.Live.Queue.ID == qA.ID && editRes.Live.LiveRevision >= qBRev {
		t.Fatalf("edit response returned stale queue %s stamped with newer revision %d (B rev %d)",
			editRes.Live.Queue.ID, editRes.Live.LiveRevision, qBRev)
	}
}

func TestDJQueueRetentionAndFreshEOQ(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")

	// Start Liked DJ (q1) and pause it.
	q1, _ := e.station()
	e.cmd("phone", CommandInput{Action: "pause"})

	// Configure EOQ to start Liked, load plain al_1, and finish it -> creates a fresh DJ queue q2 != q1.
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", "station", "liked"); err != nil {
		t.Fatal(err)
	}
	plain := e.cmd("phone", CommandInput{Action: "load", AlbumID: "al_1", TargetHere: true}).Live.Queue
	entries := *plain.Entries
	last := entries[len(entries)-1]
	e.patch("phone", PlaybackPatch{
		QueueID: plain.ID, EntryID: &last.EntryID, SongID: &last.SongID, Index: ptr(len(entries) - 1),
		PositionMs: 200_000, Finished: true,
	})
	live, err := e.s.Live(e.ctx, "u_1", "phone")
	if err != nil || live.Queue == nil {
		t.Fatalf("live after EOQ: %v %+v", err, live)
	}
	q2 := live.Queue
	if q2.Station != "liked" || q2.ID == q1.ID {
		t.Fatalf("EOQ should create a fresh DJ queue != %s, got id=%s station=%q", q1.ID, q2.ID, q2.Station)
	}

	// Both DJ queues appear in GET /queues.
	items, err := e.s.List(e.ctx, "u_1", "phone", false, false)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	if !slices.Contains(ids, q1.ID) || !slices.Contains(ids, q2.ID) {
		t.Fatalf("expected both DJ queues %s and %s in List, got %v", q1.ID, q2.ID, ids)
	}

	// Idle DJ queue q1 expires after IdleTTL (14 days) while live q2 is kept.
	e.cmd("phone", CommandInput{Action: "pause"})
	e.advance(IdleTTL + time.Hour)
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Get(e.ctx, "u_1", "phone", q1.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("idle DJ queue %s should expire after IdleTTL, got %v", q1.ID, err)
	}
	if _, err := e.s.Get(e.ctx, "u_1", "phone", q2.ID); err != nil {
		t.Fatalf("live DJ queue %s should be kept by Prune, got %v", q2.ID, err)
	}
}

func TestHistoricalShortTrackUploadDoesNotSetLastStartedAt(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")

	// Queue with short track so_short (al_3, 20 s) followed by so_1 (al_1), actively playing at index 1.
	q := e.cmd("phone", CommandInput{
		Action:     "load",
		SongIDs:    &[]string{"so_5", "so_6", "so_short", "so_1"},
		TargetHere: true,
	}).Live.Queue
	entries := *q.Entries
	piNext := "pi-short-next"
	e.patch("phone", PlaybackPatch{
		QueueID: q.ID, EntryID: &entries[3].EntryID, SongID: ptr("so_1"), Index: ptr(3), PositionMs: 1000, PlayInstanceID: &piNext,
	})

	// Historical upload (2 h old) for so_short referencing this active queue must NOT set al_3's lastStartedAt.
	old := e.now.Add(-2 * time.Hour)
	if _, err := e.s.UploadPlays(e.ctx, "u_1", "phone", []PlayInput{{
		PlayInstanceID: "pi-old-short",
		SongID:         "so_short",
		QueueID:        q.ID,
		PlayedAt:       catalog.FormatTime(old.UnixMilli()),
	}}); err != nil {
		t.Fatal(err)
	}
	if got := e.startedAt("albums", "al_3"); got.Valid {
		t.Fatalf("historical short-track upload must not set lastStartedAt, got %d", got.Int64)
	}
}
