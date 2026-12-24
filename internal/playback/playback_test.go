package playback

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"segno/internal/catalog"
	"segno/internal/store"
)

// Segno Connect (contract §7.9): the live queue, the Play rule, leases made by Segno, commands,
// edits, transfer, results, plays and retention. Deterministic: an injectable clock and a fake push hub.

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

// commands returns the queue.command events sent to device since the last call (and clears the list).
func (f *fakePush) take() []pushed {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.events
	f.events = nil
	return out
}

func find(list []pushed, device, typ, action string) map[string]any {
	for _, e := range list {
		if e.device == device && e.typ == typ {
			m, _ := e.data.(map[string]any)
			if action == "" || (m != nil && m["action"] == action) {
				if m == nil {
					return map[string]any{}
				}
				return m
			}
		}
	}
	return nil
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
	// Songs of 200 s: so_1, so_2 on al_1, so_3, so_4 on al_2, so_5, so_6 on al_3; so_short is 20 s; so_gone removed.
	songs := []struct {
		id, album string
		dur       int64
		removed   any
	}{{"so_1", "al_1", 200000, nil}, {"so_2", "al_1", 200000, nil}, {"so_3", "al_2", 200000, nil}, {"so_4", "al_2", 200000, nil},
		{"so_5", "al_3", 200000, nil}, {"so_6", "al_3", 200000, nil}, {"so_short", "al_3", 20000, nil}, {"so_gone", "al_1", 200000, 1}}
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

// drop is what the push hub does when device's connection ends without a quit or a sign-out.
func (e *env) drop(device string) {
	e.s.setGrace(device, true)
	e.s.presenceChanged("u_1", device, false, false)
}

// reconnect is what the push hub does when device opens a connection.
func (e *env) reconnect(device string) {
	e.s.setGrace(device, false)
	e.s.presenceChanged("u_1", device, true, false)
}

func (e *env) advance(d time.Duration) {
	e.mu.Lock()
	e.now = e.now.Add(d)
	e.mu.Unlock()
}

func ptr[T any](v T) *T { return &v }

func (e *env) cmd(device string, in CommandInput) *CommandResult {
	e.t.Helper()
	r, err := e.s.Command(e.ctx, "u_1", device, in)
	if err != nil {
		e.t.Fatalf("%s by %s: %v", in.Action, device, err)
	}
	return r
}

func (e *env) cmdErr(device string, in CommandInput) error {
	e.t.Helper()
	_, err := e.s.Command(e.ctx, "u_1", device, in)
	return err
}

func (e *env) live() *Live {
	e.t.Helper()
	l, err := e.s.Live(e.ctx, "u_1", "")
	if err != nil {
		e.t.Fatal(err)
	}
	return l
}

// playing loads songs and plays them here on device; it returns the lease id.
func (e *env) playing(device string, songs ...string) (*CommandResult, string) {
	e.t.Helper()
	r := e.cmd(device, CommandInput{Action: "load", SongIDs: &songs, Target: "here"})
	if r.Outcome != "play_here" || r.Lease == nil || r.Lease.LeaseID == nil {
		e.t.Fatalf("load here: %+v", r)
	}
	return r, *r.Lease.LeaseID
}

func (e *env) write(device, queue, lease string, in PlaybackInput) (*Queue, error) {
	return e.s.Playback(e.ctx, "u_1", device, queue, lease, -1, in)
}

func code(err error) string {
	var c *ErrConflict
	var ec *ErrCode
	switch {
	case errors.As(err, &c):
		return c.Code
	case errors.As(err, &ec):
		return ec.Code
	case err == nil:
		return ""
	}
	return err.Error()
}

// Load creates a new live queue and, with nobody playing, plays it on the caller with the lease in the answer; the
// previous queue stays; a second load moves the lease to the new queue (the one play-here path).
func TestLoadPlaysHere(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("mac")
	if e.live().LiveQueueID != nil {
		t.Fatal("a live queue before any load")
	}
	r := e.cmd("mac", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}})
	if r.Outcome != "play_here" || r.Lease == nil || r.Lease.LeaseID == nil || r.Lease.RenewMs != LeaseRenew.Milliseconds() ||
		r.Queue.State != "playing" || r.Queue.Lease.DeviceID != "mac" {
		t.Fatalf("first load: %+v", r)
	}
	if l := e.live(); *l.LiveQueueID != r.QueueID || l.Queue.Lease.LeaseID != nil || l.PlayTarget.Reason != "lastPlayer" {
		t.Fatalf("live %+v", l)
	}
	first := r.QueueID
	r2 := e.cmd("mac", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}})
	if r2.Outcome != "play_here" || r2.QueueID == first || *r2.Lease.LeaseID == *r.Lease.LeaseID {
		t.Fatalf("second load: %+v", r2)
	}
	old, err := e.s.Get(e.ctx, "u_1", "mac", first)
	if err != nil || old.Lease != nil || old.State != "paused" {
		t.Fatalf("old queue %+v %v", old, err)
	}
	if q := r2.Queue; (*q.AlbumIDs)[0] == nil || *(*q.AlbumIDs)[0] != "al_2" {
		t.Fatalf("albumIds %v", q.AlbumIDs)
	}
}

// The Play rule (contract §7.9.7): to the last player while it plays or is paused within the window, with a fresh lease
// when its lease ran out; after the window Play plays where it is pressed and the old holder is stopped.
func TestPlayRule(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	if p := e.cmd("mac", CommandInput{Action: "play"}); p.Outcome != "sent" || p.Target.DeviceID != "phone" {
		t.Fatalf("play while the phone plays: %+v", p)
	}
	if c := find(e.p.take(), "phone", "queue.command", "play"); c == nil || c["lease"] != nil {
		t.Fatalf("play command %v", c)
	}
	// The phone pauses (no release) and stops renewing; its lease runs out.
	e.advance(5 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused")}); err != nil {
		t.Fatal(err)
	}
	if l := e.live(); l.ResumeWindowEndsAt == nil || *l.PlayTarget.DeviceID != "phone" {
		t.Fatalf("paused: %+v", l.PlayTarget)
	}
	e.advance(LeaseTTL + time.Second)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	ev := e.p.take() // the expiry stops nobody, a paused holder as a playing one (BP-CONN-23)
	if c := find(ev, "phone", "queue.command", "stop"); c != nil || !has(ev, "live.updated") {
		t.Fatalf("expiry: %v", ev)
	}
	p := e.cmd("mac", CommandInput{Action: "play"})
	c := find(e.p.take(), "phone", "queue.command", "play")
	if p.Outcome != "sent" || c == nil || c["lease"] == nil {
		t.Fatalf("play within the window after expiry: %+v %v", p, c)
	}
	// After the window: Play plays on the presser.
	e.advance(e.s.ResumeWindow + time.Second)
	e.s.ExpireDue(e.ctx)
	e.p.take()
	if l := e.live(); l.PlayTarget.Reason != "here" {
		t.Fatalf("after the window: %+v", l.PlayTarget)
	}
	if p := e.cmd("mac", CommandInput{Action: "play"}); p.Outcome != "play_here" || p.Lease.DeviceID != "mac" {
		t.Fatalf("play after the window: %+v", p)
	}
}

// Lease TTL (contract §7.9.4): a heartbeat keeps the lease; without one it expires on the sweep, which a grant wakes.
func TestLeaseTTL(t *testing.T) {
	e := newEnv(t)
	r, lease := e.playing("phone", "so_1")
	select {
	case <-e.s.wake:
	default:
		t.Fatal("the grant did not wake the expiry timer")
	}
	e.advance(50 * time.Second)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(50000))}); err != nil {
		t.Fatal(err)
	}
	e.advance(50 * time.Second)
	e.s.ExpireDue(e.ctx)
	if q, _ := e.s.Get(e.ctx, "u_1", "phone", r.QueueID); q.Lease == nil {
		t.Fatal("the heartbeat did not keep the lease")
	}
	e.advance(LeaseTTL)
	e.s.ExpireDue(e.ctx)
	if q, _ := e.s.Get(e.ctx, "u_1", "phone", r.QueueID); q.Lease != nil || q.State != "paused" {
		t.Fatalf("not expired: %+v", q)
	}
	// The holder returns with the expired lease and nobody else took the queue: it gets it back.
	if q, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(1))}); err != nil || q.Lease == nil {
		t.Fatalf("old lease: %+v %v", q, err)
	}
}

// Commands to an online holder are sent; with the holder offline Segno applies them; pause ends the lease.
func TestCommandsOnlineAndOffline(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, _ := e.playing("phone", "so_1", "so_2", "so_3")
	e.p.take()
	s := e.cmd("mac", CommandInput{Action: "seek", PositionMs: ptr(int64(42000)), CommandID: "c1"})
	c := find(e.p.take(), "phone", "queue.command", "seek")
	if s.Outcome != "sent" || c == nil || c["commandId"] != "c1" || c["args"].(map[string]any)["positionMs"] != int64(42000) {
		t.Fatalf("seek sent: %+v %v", s, c)
	}
	e.p.setOnline() // the phone loses its connection
	n := e.cmd("mac", CommandInput{Action: "next"})
	if n.Outcome != "applied" || n.Queue.CurrentIndex != 1 || n.Queue.PositionMs != 0 || n.Queue.Lease == nil {
		t.Fatalf("next applied: %+v", n.Queue)
	}
	// Previous rule: more than 3 s played restarts the song; else the item before.
	e.advance(10 * time.Second)
	if p := e.cmd("mac", CommandInput{Action: "previous"}); p.Queue.CurrentIndex != 1 || p.Queue.PositionMs != 0 {
		t.Fatalf("previous after 10 s: %+v", p.Queue)
	}
	e.advance(time.Second)
	if p := e.cmd("mac", CommandInput{Action: "previous"}); p.Queue.CurrentIndex != 0 {
		t.Fatalf("previous after 1 s: %+v", p.Queue)
	}
	if err := e.cmdErr("mac", CommandInput{Action: "jump", Index: ptr(2), SongID: ptr("so_1")}); code(err) != "index_mismatch" {
		t.Fatalf("jump guard: %v", err)
	}
	if p := e.cmd("mac", CommandInput{Action: "pause"}); p.Outcome != "applied" || p.Queue.State != "paused" || p.Queue.Lease != nil {
		t.Fatalf("pause offline (ends the lease, §7.9.4): %+v", p.Queue)
	}
	e.cmd("mac", CommandInput{Action: "jump", Index: ptr(2)})
	if err := e.cmdErr("mac", CommandInput{Action: "next"}); code(err) != "end_of_queue" {
		t.Fatalf("next at the end: %v", err)
	}
	e.cmd("mac", CommandInput{Action: "repeat", Mode: "all"})
	if n := e.cmd("mac", CommandInput{Action: "next"}); n.Queue.CurrentIndex != 0 || n.Queue.Repeat != "all" {
		t.Fatalf("next with repeat all: %+v", n.Queue)
	}
	_ = r
}

// command.done comes from the target's Segno-Command write; without it command.failed {no_answer}.
func TestCommandResult(t *testing.T) {
	old := resultTimeout
	resultTimeout = 500 * time.Millisecond // long enough for the first answer on a slow CI machine
	t.Cleanup(func() { resultTimeout = old })
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	s := e.cmd("mac", CommandInput{Action: "next"})
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), CommandID: s.CommandID}); err != nil {
		t.Fatal(err)
	}
	if c := find(e.p.take(), "mac", "command.done", ""); c == nil || c["commandId"] != s.CommandID {
		t.Fatal("no command.done to the sender")
	}
	s = e.cmd("mac", CommandInput{Action: "pause"})
	ok, reason, known := e.s.WaitCommand(e.ctx, "u_1", s.CommandID, 5*time.Second)
	if ok || reason != "no_answer" || !known {
		t.Fatalf("no answer: %v %q %v", ok, reason, known)
	}
	if c := find(e.p.take(), "mac", "command.failed", ""); c == nil || c["reason"] != "no_answer" {
		t.Fatal("no command.failed")
	}
}

// Edits apply in order without If-Match; the current song stays current; guards.
func TestEdit(t *testing.T) {
	e := newEnv(t)
	e.playing("phone", "so_1", "so_2", "so_3", "so_4")
	e.cmd("phone", CommandInput{Action: "jump", Index: ptr(2)}) // so_3 current
	edit := func(in EditInput) *Queue {
		t.Helper()
		res, err := e.s.Edit(e.ctx, "u_1", "mac", in)
		if err != nil {
			t.Fatalf("%s: %v", in.Op, err)
		}
		if (*res.Queue.Items)[res.Queue.CurrentIndex] != "so_3" {
			t.Fatalf("%s moved the current song: %v at %d", in.Op, *res.Queue.Items, res.Queue.CurrentIndex)
		}
		return res.Queue
	}
	edit(EditInput{Op: "append", SongIDs: []string{"so_5"}})                        // 1 2 3 4 5
	edit(EditInput{Op: "playNext", SongIDs: []string{"so_6"}})                      // 1 2 3 6 4 5
	edit(EditInput{Op: "remove", From: ptr(0), SongIDs: []string{"so_1"}})          // 2 3 6 4 5
	q := edit(EditInput{Op: "move", From: ptr(4), At: ptr(0), SongID: ptr("so_5")}) // 5 2 3 6 4
	if fmt.Sprint(*q.Items) != "[so_5 so_2 so_3 so_6 so_4]" {
		t.Fatalf("items %v", *q.Items)
	}
	q = edit(EditInput{Op: "remove", Indices: []int{0, 4}}) // 2 3 6
	if fmt.Sprint(*q.Items) != "[so_2 so_3 so_6]" {
		t.Fatalf("items %v", *q.Items)
	}
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "remove", From: ptr(0), SongIDs: []string{"so_9"}}); code(err) != "index_mismatch" {
		t.Fatalf("guard: %v", err)
	}
	// BP-CONN-29: insert guards the song it goes in front of ("" = the end); two drops on one list, the second is 409.
	drop := EditInput{Op: "insert", At: ptr(1), SongID: ptr("so_3"), SongIDs: []string{"so_1"}}
	if q = edit(drop); fmt.Sprint(*q.Items) != "[so_2 so_1 so_3 so_6]" { // 2 1 3 6
		t.Fatalf("items %v", *q.Items)
	}
	var stale *ErrConflict
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", drop); !errors.As(err, &stale) || stale.Code != "index_mismatch" ||
		stale.Current == nil || fmt.Sprint(*stale.Current.Items) != "[so_2 so_1 so_3 so_6]" {
		t.Fatalf("stale insert guard: %v", err)
	}
	end := EditInput{Op: "insert", At: ptr(4), SongID: ptr(""), SongIDs: []string{"so_4"}}
	if q = edit(end); fmt.Sprint(*q.Items) != "[so_2 so_1 so_3 so_6 so_4]" {
		t.Fatalf("items %v", *q.Items)
	}
	for _, in := range []EditInput{end, {Op: "insert", At: ptr(5), SongID: ptr("so_4"), SongIDs: []string{"so_5"}}} {
		if _, err := e.s.Edit(e.ctx, "u_1", "mac", in); code(err) != "index_mismatch" {
			t.Fatalf("insert guard %+v: %v", in, err)
		}
	}
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "append", SongIDs: []string{"so_nope"}}); err == nil {
		t.Fatal("unknown song accepted")
	}
}

// Transfer: the target gets takeover with a new lease while the old holder keeps playing;
// the target's first write with that lease moves the lease and stops the old holder. A target that does not answer
// within the result timeout leaves the old holder playing, and the sender gets command.failed no_answer. Offline:
// 409; a device that cannot play: 400 cannot_play; to self: play_here at once.
func TestTransfer(t *testing.T) {
	old := resultTimeout
	resultTimeout = 300 * time.Millisecond
	t.Cleanup(func() { resultTimeout = old })
	e := newEnv(t)
	e.p.setOnline("phone", "mac", "pad", "admin-web")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.advance(7 * time.Second)
	e.p.take()
	e.p.setOnline("phone", "mac", "admin-web")
	if _, err := e.s.Transfer(e.ctx, "u_1", "phone", "pad", ""); code(err) != "device_offline" {
		t.Fatalf("offline target: %v", err)
	}
	if _, err := e.s.Transfer(e.ctx, "u_1", "phone", "admin-web", ""); code(err) != "cannot_play" {
		t.Fatalf("non-player target: %v", err)
	}
	res, err := e.s.Transfer(e.ctx, "u_1", "phone", "mac", "")
	if err != nil || res.Outcome != "sent" || res.Queue.Lease.DeviceID != "phone" {
		t.Fatalf("%+v %v", res, err)
	}
	ev := e.p.take()
	take := find(ev, "mac", "queue.command", "takeover")
	if take == nil || take["lease"] == nil || take["playback"].(map[string]any)["positionMs"] != int64(7000) ||
		find(ev, "phone", "queue.command", "stop") != nil {
		t.Fatalf("takeover without stopping the old holder: %v", ev)
	}
	// The old holder plays on meanwhile.
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(7500))}); err != nil {
		t.Fatalf("old holder during the handoff: %v", err)
	}
	newLease := *take["lease"].(*Lease).LeaseID
	if _, err := e.s.Playback(e.ctx, "u_1", "mac", r.QueueID, newLease, take["version"].(int64),
		PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(7000))}); err != nil {
		t.Fatalf("target's first write: %v", err)
	}
	e.s.CommandResult("u_1", "mac", take["commandId"].(string), "")
	ev = e.p.take()
	if find(ev, "phone", "queue.command", "stop") == nil || !has(ev, "command.done") {
		t.Fatalf("after the confirmation: %v", ev)
	}
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(8000))}); code(err) != "lease_lost" {
		t.Fatalf("old lease after the handoff: %v", err)
	}
	if l := e.live(); l.Queue.Lease.DeviceID != "mac" || *l.PlayTarget.DeviceID != "mac" {
		t.Fatalf("live after the handoff: %+v", l.Queue.Lease)
	}

	// A target that never answers: mac keeps playing.
	e.p.setOnline("phone", "mac")
	res, err = e.s.Transfer(e.ctx, "u_1", "mac", "phone", "c_silent")
	if err != nil || res.Outcome != "sent" {
		t.Fatalf("%+v %v", res, err)
	}
	if ok, reason, _ := e.s.WaitCommand(e.ctx, "u_1", "c_silent", 2*time.Second); ok || reason != "no_answer" {
		t.Fatalf("silent target: %v %s", ok, reason)
	}
	ev = e.p.take()
	if find(ev, "mac", "queue.command", "stop") != nil || !has(ev, "command.failed") {
		t.Fatalf("a silent target stopped the music: %v", ev)
	}
	if l := e.live(); l.Queue.Lease.DeviceID != "mac" {
		t.Fatalf("lease moved without a confirmation: %+v", l.Queue.Lease)
	}
	if res, err := e.s.Transfer(e.ctx, "u_1", "phone", "phone", ""); err != nil || res.Outcome != "play_here" || res.Lease.DeviceID != "phone" {
		t.Fatalf("to self: %+v %v", res, err)
	}
}

// new: an empty live queue; the playing device stops but stays last player; play on it is empty_queue.
func TestNewQueue(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	e.playing("phone", "so_1")
	e.p.take()
	n := e.cmd("mac", CommandInput{Action: "new"})
	if n.Outcome != "applied" || n.Queue.ItemCount != 0 || n.Queue.Name != "New queue" {
		t.Fatalf("%+v", n)
	}
	if c := find(e.p.take(), "phone", "queue.command", "stop"); c == nil || c["args"].(map[string]any)["reason"] != "new_queue" {
		t.Fatal("no stop new_queue")
	}
	if l := e.live(); *l.LiveQueueID != n.QueueID || l.PlayTarget.Reason != "lastPlayer" {
		t.Fatalf("live %+v", l.PlayTarget)
	}
	if err := e.cmdErr("mac", CommandInput{Action: "play"}); code(err) != "empty_queue" {
		t.Fatalf("play on empty: %v", err)
	}
	// §2.3: every move on an empty live queue is empty_queue, also next and jump.
	zero := 0
	for _, in := range []CommandInput{{Action: "next"}, {Action: "jump", Index: &zero}} {
		if err := e.cmdErr("mac", in); code(err) != "empty_queue" {
			t.Fatalf("%s on empty: %v", in.Action, err)
		}
	}
}

// The web never plays: its Play goes to the last player even after the window, else no_player.
func TestWebCannotPlay(t *testing.T) {
	e := newEnv(t)
	e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_1"}, Target: "here"})
	e.cmd("phone", CommandInput{Action: "pause"})
	if err := e.cmdErr("admin-web", CommandInput{Action: "play"}); code(err) != "no_player" {
		t.Fatalf("web play, phone offline: %v", err)
	}
	e.advance(time.Hour)
	e.p.setOnline("phone")
	if p := e.cmd("admin-web", CommandInput{Action: "play", Target: "here"}); p.Outcome != "sent" || p.Target.DeviceID != "phone" {
		t.Fatalf("web play after the window: %+v", p)
	}
	l := e.live()
	for _, d := range l.Devices {
		if d.DeviceID == "admin-web" {
			t.Fatal("the web is in devices")
		}
	}
}

// Switch makes an older queue live and moves the holder's lease to it (sent switch with the new lease).
func TestSwitch(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	first, _ := e.playing("phone", "so_1", "so_2")
	e.cmd("phone", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}})
	e.p.take()
	s := e.cmd("mac", CommandInput{Action: "switch", QueueID: first.QueueID, Index: ptr(1)})
	c := find(e.p.take(), "phone", "queue.command", "switch")
	if s.Outcome != "sent" || c == nil || c["lease"] == nil || c["args"].(map[string]any)["index"] != 1 {
		t.Fatalf("%+v %v", s, c)
	}
	if l := e.live(); *l.LiveQueueID != first.QueueID || l.Queue.Lease.DeviceID != "phone" || l.Queue.CurrentIndex != 1 {
		t.Fatalf("live %+v", l.Queue)
	}
	list, _ := e.s.List(e.ctx, "u_1", "mac", false, true)
	leased := 0
	for _, q := range list {
		if q.Lease != nil {
			leased++
		}
	}
	if leased != 1 {
		t.Fatalf("%d leases", leased)
	}
}

// Shuffle keeps the current song current and restores the original order; edits keep ranks.
func TestShuffle(t *testing.T) {
	e := newEnv(t)
	e.playing("phone", "so_1", "so_2", "so_3", "so_4", "so_5", "so_6")
	e.cmd("phone", CommandInput{Action: "jump", Index: ptr(1)})
	on := e.cmd("mac", CommandInput{Action: "shuffle", On: ptr(true)})
	if !on.Queue.Shuffle || (*on.Queue.Items)[1] != "so_2" || on.Queue.CurrentIndex != 1 || (*on.Queue.Items)[0] != "so_1" {
		t.Fatalf("shuffle on: %v at %d", *on.Queue.Items, on.Queue.CurrentIndex)
	}
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "playNext", SongIDs: []string{"so_short"}}); err != nil {
		t.Fatal(err)
	}
	off := e.cmd("mac", CommandInput{Action: "shuffle", On: ptr(false)})
	if off.Queue.Shuffle || fmt.Sprint(*off.Queue.Items) != "[so_1 so_2 so_3 so_4 so_5 so_6 so_short]" || off.Queue.CurrentIndex != 1 {
		t.Fatalf("shuffle off: %v at %d", *off.Queue.Items, off.Queue.CurrentIndex)
	}
}

// Plays from the holder's writes (contract §7.9.13): half the song or 4 minutes of forward progress while playing; seek
// jumps never count; a song of 30 s or less counts at 90 %.
func TestLivePlays(t *testing.T) {
	e := newEnv(t)
	r, lease := e.playing("phone", "so_1", "so_short", "so_2")
	plays := func() (n int) {
		e.s.St.R.QueryRow("SELECT count(*) FROM plays WHERE source = 'live'").Scan(&n)
		return
	}
	hb := func(pos int64) {
		t.Helper()
		e.advance(30 * time.Second)
		if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(pos)}); err != nil {
			t.Fatal(err)
		}
	}
	hb(30000)
	hb(60000)
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "seek", PositionMs: ptr(int64(190000))}); err != nil {
		t.Fatal(err)
	}
	if plays() != 0 {
		t.Fatal("a seek jump counted")
	}
	hb(199000) // 60 s + 9 s after the seek: under half of 200 s
	if plays() != 0 {
		t.Fatal("counted early")
	}
	// so_short (20 s) left after 15 s: 75 %, no play; started again and played to its end: a play.
	e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.advance(15 * time.Second)
	e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	if plays() != 0 {
		t.Fatal("a 20 s song counted at 75 %")
	}
	e.advance(20 * time.Second)
	e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2)})
	if plays() != 1 {
		t.Fatal("a 20 s song played to its end did not count")
	}
	e.s.St.W.Exec("DELETE FROM plays")
	for p := int64(30000); p <= 120000; p += 30000 {
		hb(p)
	}
	var song, source string
	var started int64
	e.s.St.R.QueryRow("SELECT song_id, source, started_at FROM plays").Scan(&song, &source, &started)
	if plays() != 1 || song != "so_2" || source != "live" || started == 0 {
		t.Fatalf("plays %d %s %s", plays(), song, source)
	}
	var count int
	e.s.St.R.QueryRow("SELECT play_count FROM user_songs WHERE user_id = 'u_1' AND song_id = 'so_2'").Scan(&count)
	if count != 1 {
		t.Fatalf("play_count %d", count)
	}
	// Offline upload: below the threshold rejected; the same play again (start within 30 s) a duplicate; a short song
	// at 90 % accepted, under it rejected.
	at := e.s.Now().UTC().Format(time.RFC3339Nano)
	res, err := e.s.UploadPlays(e.ctx, "u_1", "phone", at, []PlayInput{
		{PlayID: "p1", SongID: "so_3", ClientPlayedAt: at, PlayedMs: 50000},
		{PlayID: "p2", SongID: "so_2", ClientPlayedAt: at, PlayedMs: 120000, StartedAt: time.UnixMilli(started).UTC().Format(time.RFC3339Nano)},
		{PlayID: "p3", SongID: "so_4", ClientPlayedAt: at, PlayedMs: 150000},
		{PlayID: "p4", SongID: "so_short", ClientPlayedAt: at, PlayedMs: 18000},
		{PlayID: "p5", SongID: "so_short", ClientPlayedAt: e.s.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano), PlayedMs: 17000}})
	if err != nil || res.Accepted != 2 || res.Duplicates != 1 || len(res.Rejected) != 2 || res.Rejected[0]["code"] != "below_threshold" ||
		res.Rejected[1]["playId"] != "p5" {
		t.Fatalf("offline upload %+v %v", res, err)
	}
}

// A holder write with an older If-Match is refused, so an offline holder adopts what Segno wrote (contract §7.9.4).
func TestHolderIfMatch(t *testing.T) {
	e := newEnv(t)
	r, lease := e.playing("phone", "so_1", "so_2")
	v := r.Queue.Version
	e.cmd("mac", CommandInput{Action: "next"}) // the phone is offline: Segno applies it
	_, err := e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, lease, v, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(5000))})
	var c *ErrConflict
	if !errors.As(err, &c) || c.Code != "version_conflict" || c.Current == nil || c.Current.CurrentIndex != 1 {
		t.Fatalf("%v", err)
	}
}

// Retention cap (contract §7.8): 20 non-station queues plus the live one.
func TestQueueCap(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < QueueKeep+5; i++ {
		e.advance(time.Second)
		e.cmd("mac", CommandInput{Action: "load", SongIDs: &[]string{"so_1"}})
	}
	list, _ := e.s.List(e.ctx, "u_1", "mac", false, true)
	if len(list) != QueueKeep+1 {
		t.Fatalf("%d queues", len(list))
	}
}

// Deleting a queue another device plays needs force; the holder gets stop.
func TestDeleteQueue(t *testing.T) {
	e := newEnv(t)
	r, _ := e.playing("phone", "so_1")
	if err := e.s.Delete(e.ctx, "u_1", "mac", r.QueueID, r.Queue.Version, false); code(err) != "lease_held" {
		t.Fatalf("%v", err)
	}
	e.p.take()
	if err := e.s.Delete(e.ctx, "u_1", "mac", r.QueueID, r.Queue.Version, true); err != nil {
		t.Fatal(err)
	}
	if find(e.p.take(), "phone", "queue.command", "stop") == nil {
		t.Fatal("no stop")
	}
}

// The live state survives a restart (a new service on the same store): live queue, last player, pause.
func TestLiveStatePersists(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1")
	e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused")})
	s2 := NewService(e.s.St, e.p, nil)
	s2.Now = e.s.Now
	l, err := s2.Live(e.ctx, "u_1", "")
	if err != nil || *l.LiveQueueID != r.QueueID || l.PlayTarget.Reason != "lastPlayer" || l.ResumeWindowEndsAt == nil {
		t.Fatalf("%+v %v", l, err)
	}
}

// The prune and retention rules of main still hold for the queues Segno makes.
func TestPruneRemovedSongs(t *testing.T) {
	e := newEnv(t)
	r, _ := e.playing("phone", "so_1", "so_2")
	e.s.St.W.Exec("DELETE FROM songs WHERE id = 'so_2'")
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	q, _ := e.s.Get(e.ctx, "u_1", "phone", r.QueueID)
	if q.ItemCount != 1 {
		t.Fatalf("%+v", q)
	}
}

// The prune of a forgotten song from a shuffled queue keeps a rank per item, so shuffle stays on (§7.9.15).
func TestPruneShuffledQueueKeepsRanks(t *testing.T) {
	e := newEnv(t)
	r, _ := e.playing("phone", "so_1", "so_2", "so_3")
	e.cmd("phone", CommandInput{Action: "shuffle", On: ptr(true)})
	e.s.St.W.Exec("DELETE FROM songs WHERE id = 'so_2'")
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	var items, ranks string
	e.s.St.R.QueryRow("SELECT items, shuffle_ranks FROM queues WHERE id = ?", r.QueueID).Scan(&items, &ranks)
	var ni, nr int
	e.s.St.R.QueryRow("SELECT json_array_length(?), json_array_length(?)", items, ranks).Scan(&ni, &nr)
	if q, _ := e.s.Get(e.ctx, "u_1", "phone", r.QueueID); ni != 2 || nr != 2 || !q.Shuffle {
		t.Fatalf("items %s, ranks %s, shuffle %v", items, ranks, q.Shuffle)
	}
}

// The artist menu's orders (contract §7.9.15, Android's rules).
func TestPickArtistAlbums(t *testing.T) {
	albums := []catalog.PlayAlbum{ // oldest first, as include=albums
		{ID: "a2001", Rating: 4, PlayCount: 1, DateKey: 20010000, Year: 2001},
		{ID: "a2005", Rating: 2, DateKey: 20050000, Year: 2005},
		{ID: "a2010", Rating: 5, PlayCount: 3, DateKey: 20100101, Year: 2010},
		{ID: "a2012", Rating: 4, PlayCount: 9, DateKey: 20120000, Year: 2012},
		{ID: "undated", Rating: 0},
	}
	ids := func(l []catalog.PlayAlbum) string {
		var out []string
		for _, a := range l {
			out = append(out, a.ID)
		}
		return fmt.Sprint(out)
	}
	if got, _ := pickArtistAlbums("newest", albums); ids(got) != "[a2012]" {
		t.Fatalf("newest %s", ids(got))
	}
	if got, _ := pickArtistAlbums("best", albums); ids(got) != "[a2010 a2012 a2001]" {
		t.Fatalf("best %s", ids(got))
	}
	unrated := []catalog.PlayAlbum{{ID: "x", Rating: 1, DateKey: 2}, {ID: "y", DateKey: 1}, {ID: "z"}}
	if got, _ := pickArtistAlbums("best", unrated); ids(got) != "[y z]" {
		t.Fatalf("best unrated %s", ids(got))
	}
	if got, _ := pickArtistAlbums("discography", albums); len(got) != 5 {
		t.Fatalf("discography %s", ids(got))
	}
}

// The play target stays on the holder through its track writes in any state, and a push reconnect within
// PresenceGrace neither flips it to "here" nor sends live.updated for the gap.
func TestPlayTargetStaysOnHolder(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	target := func() string {
		l := e.live()
		if l.PlayTarget.DeviceID == nil {
			return "here"
		}
		return *l.PlayTarget.DeviceID
	}
	for _, st := range []string{"playing", "stopped", "playing", "paused"} { // paused last: it ends the lease (§7.9.4)
		if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), State: ptr(st)}); err != nil {
			t.Fatal(err)
		}
		if got := target(); got != "phone" {
			t.Fatalf("after a %s track write: %s", st, got)
		}
	}
	e.p.take()
	e.p.setOnline("mac") // the phone's socket drops ...
	e.drop("phone")
	if got := target(); got != "phone" || has(e.p.take(), "live.updated") {
		t.Fatalf("within the grace: %s", got)
	}
	e.p.setOnline("phone", "mac") // ... and is back
	e.reconnect("phone")
	if got := target(); got != "phone" {
		t.Fatalf("after the reconnect: %s", got)
	}
	e.p.setOnline("mac") // gone for good
	e.drop("phone")
	e.advance(e.s.PresenceGrace + time.Second)
	if got := target(); got != "here" {
		t.Fatalf("after the grace: %s", got)
	}
}

// Prune never deletes the user's live queue by age: a finished live queue survives FinishedTTL;
// once another queue is live, the old one goes. The cap never counts the live queue either.
func TestPruneKeepsLiveQueue(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	exists := func(id string) bool {
		var n int
		e.s.St.R.QueryRow("SELECT count(*) FROM queues WHERE id = ?", id).Scan(&n)
		return n == 1
	}
	e.advance(FinishedTTL + time.Hour)
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if !exists(r.QueueID) {
		t.Fatal("the finished live queue was pruned")
	}
	if n := e.cmd("phone", CommandInput{Action: "new"}); n.QueueID == r.QueueID {
		t.Fatalf("new kept the old queue live: %+v", n)
	}
	e.advance(FinishedTTL + time.Hour)
	if err := e.s.Prune(e.ctx); err != nil {
		t.Fatal(err)
	}
	if exists(r.QueueID) {
		t.Fatal("the finished queue that is no longer live was kept")
	}
}

// The play rule: half the song or 4 minutes; 30 s or less at 90 %; an unknown length never.
func TestCountsAsPlay(t *testing.T) {
	for _, c := range []struct {
		dur, played int64
		want        bool
	}{{0, 0, false}, {0, 5000, false}, {-1, 1000, false}, {20000, 17999, false}, {20000, 18000, true}, {30000, 27000, true},
		{30001, 14999, false}, {30001, 15000, true}, {600000, 240000, true}, {600000, 239999, false}} {
		if got := countsAsPlay(c.dur, c.played); got != c.want {
			t.Errorf("%d of %d: %v", c.played, c.dur, got)
		}
	}
}

// cannot_play: a transfer target that cannot start refuses with its first write on the new lease;
// the takeover is dropped, the old holder keeps playing (no stop), the sender gets command.failed cannot_play. A routed
// Play the device cannot start gives the lease back and leaves the queue paused.
func TestTransferCannotPlay(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac", "pad")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.advance(5 * time.Second)
	e.p.take()
	failed := func(ev []pushed) map[string]any {
		for _, x := range ev {
			if x.typ == "command.failed" {
				m, _ := x.data.(map[string]any)
				return m
			}
		}
		return nil
	}
	res, err := e.s.Transfer(e.ctx, "u_1", "pad", "mac", "c_t")
	if err != nil || res.Outcome != "sent" {
		t.Fatalf("%+v %v", res, err)
	}
	take := find(e.p.take(), "mac", "queue.command", "takeover")
	newLease := *take["lease"].(*Lease).LeaseID
	_, err = e.s.Playback(e.ctx, "u_1", "mac", r.QueueID, newLease, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(5000)), CommandID: "c_t", CommandError: CannotPlay})
	if code(err) != "lease_lost" {
		t.Fatalf("the refusing write: %v", err)
	}
	ev := e.p.take()
	if f := failed(ev); f == nil || f["reason"] != CannotPlay || find(ev, "phone", "queue.command", "stop") != nil || !has(ev, "live.updated") {
		t.Fatalf("after cannot_play: %v", ev)
	}
	if l := e.live(); l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" || l.Queue.State != "playing" {
		t.Fatalf("the old holder lost the queue: %+v", l.Queue)
	}
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(6000))}); err != nil {
		t.Fatalf("the old holder's lease: %v", err)
	}

	// A routed Play: the phone pauses and gives the lease back; Play on the pad goes to the phone, which refuses.
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); err != nil {
		t.Fatal(err)
	}
	e.p.take()
	p := e.cmd("pad", CommandInput{Action: "play", CommandID: "c_p"})
	cmd := find(e.p.take(), "phone", "queue.command", "play")
	if p.Outcome != "sent" || cmd == nil || cmd["lease"] == nil {
		t.Fatalf("routed play: %+v %v", p, cmd)
	}
	got, err := e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, *cmd["lease"].(*Lease).LeaseID, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(6000)), CommandID: "c_p", CommandError: CannotPlay})
	if err != nil || got.Lease != nil || got.State != "paused" {
		t.Fatalf("refused start: %+v %v", got, err)
	}
	if f := failed(e.p.take()); f == nil || f["reason"] != CannotPlay {
		t.Fatal("no command.failed cannot_play for the routed play")
	}
}

// BP-CONN-09: a pause from a device that Segno just sent stop acts like any controller's
// pause; it is routed to the new holder, no 5 s guard.
func TestPauseAfterStopActs(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	e.playing("phone", "so_1", "so_2")
	if res, err := e.s.Transfer(e.ctx, "u_1", "mac", "mac", ""); err != nil || res.Outcome != "play_here" {
		t.Fatalf("mac plays here: %+v %v", res, err)
	}
	if find(e.p.take(), "phone", "queue.command", "stop") == nil {
		t.Fatal("no stop to the phone")
	}
	e.advance(1 * time.Second)
	if res := e.cmd("phone", CommandInput{Action: "pause"}); res.Outcome != "sent" || find(e.p.take(), "mac", "queue.command", "pause") == nil {
		t.Fatalf("pause right after the stop: %+v", res)
	}
}

// resume is device's own Play after its pause: play_here with a fresh lease (a pause ends the lease, §7.9.4).
func (e *env) resume(device string) string {
	e.t.Helper()
	res := e.cmd(device, CommandInput{Action: "play"})
	if res.Outcome != "play_here" || res.Lease == nil || res.Lease.LeaseID == nil {
		e.t.Fatalf("%s resumes: %+v", device, res)
	}
	return *res.Lease.LeaseID
}
