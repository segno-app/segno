package playback

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Lease and hand-off races (§7.9.4, §7.9.7; BP-CONN-02).

// hookLog is a slog handler that hands every message to fn (in the logging goroutine).
type hookLog struct{ fn func(msg string) }

func (h hookLog) Enabled(context.Context, slog.Level) bool { return true }
func (h hookLog) Handle(_ context.Context, r slog.Record) error {
	h.fn(r.Message)
	return nil
}
func (h hookLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h hookLog) WithGroup(string) slog.Handler      { return h }

// leasedQueues maps every queue that holds a lease to its holder.
func (e *env) leasedQueues() map[string]string {
	e.t.Helper()
	rows, err := e.s.St.R.Query("SELECT id, lease_device FROM queues WHERE lease_id IS NOT NULL")
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, dev string
		rows.Scan(&id, &dev)
		out[id] = dev
	}
	return out
}

// oneLiveQueue fails when a lease is held on a queue other than the live one (§7.9.4: the live queue is the queue
// whose lease is held; when the live queue changes, Segno moves the holder's lease to it).
func (e *env) oneLiveQueue(step string) {
	e.t.Helper()
	live := e.live().LiveQueueID
	for q, dev := range e.leasedQueues() {
		if live == nil || *live != q {
			e.t.Fatalf("%s: %s holds a lease on %s, but the live queue is %v", step, dev, q, deref(live))
		}
	}
}

func deref(s *string) string {
	if s == nil {
		return "<nil>"
	}
	return *s
}

// A pause that runs after the confirming write released pubMu but before Playback forgot the hand-off finds it
// still pending: the new holder (the Mac) gets stop {transfer_cancelled} and the sender command.failed {superseded},
// although the transfer was confirmed. Deterministic hook: the confirming write (a paused state write, so persist
// schedules the resume-window timer) calls s.Now in its after-work, outside pubMu; the pause runs there.
func TestPauseInForgetGap(t *testing.T) {
	e := newEnv(t)
	q, _ := e.start()
	nl, cmd := e.pendingTakeover("pad")
	e.p.take()
	base := e.s.Now
	var armed, fired atomic.Bool
	e.s.Now = func() time.Time {
		now := base()
		if armed.Load() && e.s.pubMu.TryLock() { // outside any write: the after-work of the confirming write
			e.s.pubMu.Unlock()
			if armed.CompareAndSwap(true, false) {
				fired.Store(true)
				e.cmd("phone", CommandInput{Action: "pause", CommandID: "c_p"})
			}
		}
		return now
	}
	armed.Store(true)
	_, h := e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(0)), CommandID: cmd})
	armed.Store(false)
	if h != "200" {
		t.Fatalf("the Mac's confirming write: %s", h)
	}
	if !fired.Load() {
		t.Skip("no s.Now call in the gap: the hook did not fire")
	}
	sent := summary(e.p.take())
	if q := e.live().Queue; q.Lease != nil { // the confirming write was a pause, which ends the Mac's new lease (§7.9.4)
		t.Fatalf("holder after the paused confirmation: %+v", q.Lease)
	}
	for _, bad := range []string{"mac<-stop:transfer_cancelled", "pad<-command.failed:superseded"} {
		if slices.Contains(sent, bad) {
			t.Fatalf("a pause right after the confirmed hand-off sent %s to the confirmed side (sent %v)", bad, sent)
		}
	}
	if !slices.Contains(sent, "pad<-command.done") {
		t.Fatalf("the sender did not get command.done for the confirmed transfer (sent %v)", sent)
	}
}

// A switch to an empty queue while the phone plays the live queue makes the empty queue live; the phone's
// lease must not stay on the old queue.
func TestSwitchToEmptyQueue(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac", "pad")
	e.playing("phone", "so_1")
	empty := e.cmd("phone", CommandInput{Action: "new"}).QueueID
	e.playing("phone", "so_3", "so_4")
	e.p.take()
	r, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "switch", QueueID: empty})
	if err != nil {
		return // refused: no split
	}
	sent := summary(e.p.take())
	if !slices.ContainsFunc(sent, func(s string) bool { return strings.HasPrefix(s, "phone<-stop") }) {
		t.Logf("no stop to the phone (sent %v, outcome %s)", sent, r.Outcome)
	}
	e.oneLiveQueue("switch to an empty queue")
}

// The phone plays, its push connection is gone past the presence grace (lease still valid), the web loads
// songs: 409 no_player, but the load committed a new live queue and the phone's lease stays on the old one.
func TestWebLoadNoPlayerSplitsLease(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.p.setOnline("mac", "pad") // the phone's socket is gone
	e.advance(6 * time.Second)
	_, h := e.doCmd("admin-web", CommandInput{Action: "load", SongIDs: &[]string{"so_5", "so_6"}})
	if h != "409 no_player" {
		t.Logf("web load: %s", h)
	}
	e.oneLiveQueue("web load with no player")
}

// Load {songIds: []} must not grant a playing lease on an empty queue (play on an empty live queue is
// 400 empty_queue, §7.9.5).
func TestLoadEmptySongsGrantsLease(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, err := e.s.Command(e.ctx, "u_1", "phone", CommandInput{Action: "load", SongIDs: &[]string{}, Target: "here"})
	if err != nil {
		return
	}
	if r.Lease != nil || (r.Queue != nil && r.Queue.State == "playing") {
		t.Fatalf("load {songIds: []} answered %s with a lease %+v on an empty queue (state %s)", r.Outcome, r.Lease, r.Queue.State)
	}
}

// The album queue finishes on the phone with "Continue with Liked"; before the station switch writes, the Mac
// loads another album here. The station must not overwrite the Mac's new live queue. Hook: the "end of queue" log
// line, which endOfQueueSwitch writes outside any write before startStation.
func TestEndOfQueueSwitchOverwritesNewLoad(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", "station", "liked"); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone", "mac")
	a, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	var armed atomic.Bool
	var macQ atomic.Value
	e.s.Log = slog.New(hookLog{func(msg string) {
		if msg == "end of queue" && armed.CompareAndSwap(true, false) {
			r, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "load", SongIDs: &[]string{"so_5", "so_6"}, Target: "here"})
			if err == nil {
				macQ.Store(r.QueueID)
			}
		}
	}})
	armed.Store(true)
	if _, err := e.write("phone", a.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	armed.Store(false)
	m, _ := macQ.Load().(string)
	if m == "" {
		t.Fatal("the hook did not run the Mac's load")
	}
	l := e.live()
	if *l.LiveQueueID != m || l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "mac" {
		holder := ""
		if l.Queue.Lease != nil {
			holder = l.Queue.Lease.DeviceID
		}
		t.Fatalf("the end-of-queue station overwrote the Mac's load: live %s (station %v) held by %q, want %s held by mac",
			*l.LiveQueueID, l.Queue.Station, holder, m)
	}
}

// The phone's lease ran out while it was away (remembered for the regrant), the web transfers to the Mac, then
// the phone returns with its old lease. The user's
// transfer wins over a returning heartbeat, so no regrant while a hand-off waits on the queue: the phone gets
// 409 lease_lost, and the Mac's confirmation completes the transfer as usual.
func TestRegrantDoesNotCancelHandoff(t *testing.T) {
	e := newEnv(t)
	q, lease := e.away()
	res, h := e.doTransfer("admin-web", "mac", "c_t")
	if h != "202" || res.Outcome != "sent" {
		t.Fatalf("transfer: %s %+v", h, res)
	}
	nl := leaseOf(find(e.p.take(), "mac", "queue.command", "takeover"))
	e.p.setOnline("phone", "mac", "pad")
	if _, h := e.doWrite("phone", q, lease, hb(96000)); h != "409 lease_lost" {
		t.Fatalf("the phone's return while a transfer to the Mac waits: %s, want 409 lease_lost", h)
	}
	if _, h = e.doWrite("mac", q, nl, playingState(96000)); h != "200" {
		t.Fatalf("the Mac's confirmation: %s, want 200", h)
	}
	if l := e.live(); l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "mac" {
		t.Fatalf("holder %+v, want mac", l.Queue.Lease)
	}
	if sent := summary(e.p.take()); !slices.Contains(sent, "admin-web<-command.done") {
		t.Errorf("the sender heard no command.done (sent %v)", sent)
	}
}
