package playback

import (
	"database/sql"
	"errors"
	"testing"
	"time"

	"segno/internal/catalog"
)

// Hand-off rules (§7.9.7): a transfer waiting for its target's confirmation against grants, pauses and failed writes.

// A grant to the pending transfer's own target (play here on the Mac, "this device" on the Mac, a routed play
// to the Mac) completes the transfer: the hand-off is dropped quietly (no stop to the Mac), the sender hears
// command.done (not superseded, and no no_answer later), the Mac plays on with the grant's lease, and a late write
// with the takeover's lease gets lease_lost.
func TestGrantToTargetCompletesHandoff(t *testing.T) {
	shortTimeout(t, 200*time.Millisecond)
	for _, tc := range []struct {
		name  string
		grant func(t *testing.T, e *env) (q, takeover, lease string) // sets up the transfer and grants the Mac a lease
	}{
		{"play here on the target", func(t *testing.T, e *env) (string, string, string) {
			q, _, nl, _ := transferToMac(t, e)
			res := e.cmd("mac", CommandInput{Action: "play", Target: "here"})
			if res.Outcome != "play_here" {
				t.Fatalf("mac plays here: %+v", res)
			}
			return q, nl, *res.Lease.LeaseID
		}},
		{"this device on the target", func(t *testing.T, e *env) (string, string, string) {
			q, _, nl, _ := transferToMac(t, e)
			res, err := e.s.Transfer(e.ctx, "u_1", "mac", "mac", "")
			if err != nil || res.Outcome != "play_here" {
				t.Fatalf("this device: %+v %v", res, err)
			}
			return q, nl, *res.Lease.LeaseID
		}},
		{"routed play to the target", func(t *testing.T, e *env) (string, string, string) {
			// The Mac paused and released (last player in the window); the pad sends the queue to the Mac, and before
			// the Mac confirms, Play on the web goes to the Mac (the Play rule) with a lease of its own.
			e.p.setOnline("phone", "mac", "pad")
			r, lease := e.playing("mac", "so_1", "so_2")
			if _, err := e.write("mac", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); err != nil {
				t.Fatal(err)
			}
			e.p.take()
			if res, err := e.s.Transfer(e.ctx, "u_1", "pad", "mac", "c_t"); err != nil || res.Outcome != "sent" {
				t.Fatalf("transfer: %+v %v", res, err)
			}
			nl := leaseOf(find(e.p.take(), "mac", "queue.command", "takeover"))
			res := e.cmd("admin-web", CommandInput{Action: "play", CommandID: "c_w"})
			if res.Outcome != "sent" || res.Target == nil || res.Target.DeviceID != "mac" {
				t.Fatalf("routed play: %+v", res)
			}
			pl := find(e.p.peek(), "mac", "queue.command", "play")
			if pl == nil || leaseOf(pl) == "" {
				t.Fatalf("no play with a lease to the Mac: %v", e.p.peek())
			}
			return r.QueueID, nl, leaseOf(pl)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			q, takeover, lease := tc.grant(t, e)
			ev := e.p.take()
			if find(ev, "mac", "queue.command", "stop") != nil {
				t.Fatalf("the Mac, given the music, was stopped: %v", summary(ev))
			}
			if d := find(ev, "pad", "command.done", ""); d == nil || d["commandId"] != "c_t" || failedReason(ev) != "" {
				t.Fatalf("the transfer's sender: %v", summary(ev))
			}
			if _, err := e.write("mac", q, takeover, playingState(0)); code(err) != "lease_lost" {
				t.Fatalf("a late write with the takeover's lease: %v", err)
			}
			got, err := e.write("mac", q, lease, playingState(1000))
			if err != nil || got.Lease == nil || got.Lease.DeviceID != "mac" || got.State != "playing" {
				t.Fatalf("the Mac's write with the grant's lease: %+v %v", got, err)
			}
			time.Sleep(300 * time.Millisecond) // past the result timeout
			if f := find(e.p.take(), "pad", "command.failed", ""); f != nil {
				t.Fatalf("command.failed %v to the transfer's sender after it completed", f)
			}
		})
	}
}

// The routed-grant branch (grantTo): the phone paused and released (last player in the window), the pad
// sends the queue to the Mac, and before the Mac confirms, Play on the web goes to the phone with a lease of its own.
// That grant to another device than the target cancels the transfer: the Mac gets stop {transfer_cancelled}, the pad
// command.failed {superseded}, and the Mac's late confirmation gets lease_lost; the phone plays with its lease.
func TestRoutedGrantCancelsHandoff(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac", "pad")
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); err != nil {
		t.Fatal(err)
	}
	e.p.take()
	if res, err := e.s.Transfer(e.ctx, "u_1", "pad", "mac", "c_t"); err != nil || res.Outcome != "sent" {
		t.Fatalf("transfer: %+v %v", res, err)
	}
	nl := leaseOf(find(e.p.take(), "mac", "queue.command", "takeover"))
	res := e.cmd("admin-web", CommandInput{Action: "play", CommandID: "c_w"})
	if res.Outcome != "sent" || res.Target == nil || res.Target.DeviceID != "phone" {
		t.Fatalf("routed play: %+v", res)
	}
	ev := e.p.take()
	if s := find(ev, "mac", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "transfer_cancelled" {
		t.Fatalf("no stop {transfer_cancelled} to the pending target: %v", summary(ev))
	}
	if f := find(ev, "pad", "command.failed", ""); f == nil || f["commandId"] != "c_t" || f["reason"] != "superseded" {
		t.Fatalf("the transfer's sender: %v", summary(ev))
	}
	pl := find(ev, "phone", "queue.command", "play")
	if pl == nil || leaseOf(pl) == "" {
		t.Fatalf("no play with a lease to the phone: %v", summary(ev))
	}
	if _, err := e.write("mac", r.QueueID, nl, playingState(0)); code(err) != "lease_lost" {
		t.Fatalf("the Mac's late confirmation: %v", err)
	}
	got, err := e.write("phone", r.QueueID, leaseOf(pl), PlaybackInput{Kind: "state", State: ptr("playing"), CommandID: "c_w"})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "phone" {
		t.Fatalf("the phone's start: %+v %v", got, err)
	}
}

// The end-of-queue revert (§7.9.12): the end of a plain queue with "Continue with Liked" sends the station to the phone as
// Segno's own command; without an answer the timer's no_answer reverts it with the lease the switch granted (attached
// by sendTracked): the album queue is live again, the station queue paused with no lease at the switch's version + 1,
// and the phone is sent stop {expired}.
func TestEndOfQueueNoAnswerReverts(t *testing.T) {
	shortTimeout(t, 200*time.Millisecond)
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
	if _, err := e.write("phone", a.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	ev := e.p.take()
	sw := find(ev, "phone", "queue.command", "switch")
	if sw == nil || leaseOf(sw) == "" {
		t.Fatalf("no switch with a lease to the phone: %v", summary(ev))
	}
	station, version := sw["queueId"].(string), sw["version"].(int64)
	if l := e.live(); *l.LiveQueueID != station {
		t.Fatalf("the station queue is not live: %s", *l.LiveQueueID)
	}
	deadline := time.Now().Add(2 * time.Second)
	for *e.live().LiveQueueID != a.QueueID {
		if time.Now().After(deadline) {
			t.Fatal("no revert after the unanswered switch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if s := find(e.p.take(), "phone", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "expired" {
		t.Fatalf("no stop {expired} to the phone: %v", s)
	}
	q, err := e.s.Get(e.ctx, "u_1", "", station)
	if err != nil || q.Lease != nil || q.State != "paused" || q.Version != version+1 {
		t.Fatalf("the station queue: %+v %v (switch at version %d)", q, err, version)
	}
}

// The wait for the answer starts when the command goes out, not when the switch begins: a switch that takes longer than
// the wait (here 1 µs) is still reverted.
func TestEndOfQueueSlowSwitchReverts(t *testing.T) {
	shortTimeout(t, time.Microsecond)
	e := newEnv(t)
	e.withCatalog()
	e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
		"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", "station", "liked"); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone")
	a, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	if _, err := e.write("phone", a.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	if ev := e.p.take(); find(ev, "phone", "queue.command", "switch") == nil {
		t.Fatalf("no switch to the phone: %v", summary(ev))
	}
	for deadline := time.Now().Add(20 * time.Second); *e.live().LiveQueueID != a.QueueID; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("no revert after the unanswered switch")
		}
	}
}

// cancelThenFail is a write that cancels the pending transfer (as the pause command does) and then fails, as any
// write may after its cancel point. wait, when set, holds it between the two.
func cancelThenFail(e *env, cancelled chan<- struct{}, wait <-chan struct{}) error {
	return e.s.write(e.ctx, func(tx *sql.Tx, now int64, ev *events) error {
		e.s.cancelHandoff(e.ctx, ev, "u_1", "", "pad")
		if cancelled != nil {
			close(cancelled)
			<-wait
		}
		return errors.New("refused after the cancel")
	})
}

// A write that fails after its cancel point puts the transfer back (restoreHandoffs): the Mac is not
// stopped, the pad hears nothing, and the Mac's confirmation still moves the lease.
func TestFailedWriteRestoresHandoff(t *testing.T) {
	e := newEnv(t)
	q, _, nl, _ := transferToMac(t, e)
	if err := cancelThenFail(e, nil, nil); err == nil {
		t.Fatal("the write did not fail")
	}
	if ev := e.p.take(); len(ev) > 0 {
		t.Fatalf("a failed write published %v", summary(ev))
	}
	time.Sleep(20 * time.Millisecond)
	if ev := e.p.take(); len(ev) > 0 {
		t.Fatalf("a failed write's after-work ran: %v", summary(ev))
	}
	got, err := e.write("mac", q, nl, playingState(0))
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "mac" {
		t.Fatalf("the Mac's confirmation after the failed write: %+v %v", got, err)
	}
	if d := find(e.p.take(), "pad", "command.done", ""); d == nil || d["commandId"] != "c_t" {
		t.Fatal("no command.done to the transfer's sender")
	}
}

// The failed write puts the transfer back before it lets the next write in, so no write (here an
// empty one; in life the Mac's confirmation) can run while the transfer is missing. The test holds the service lock
// so the put-back cannot finish, and checks that the next write waits for it.
func TestRestoreBeforeNextWrite(t *testing.T) {
	e := newEnv(t)
	q, _, nl, _ := transferToMac(t, e)
	cancelled, fail := make(chan struct{}), make(chan struct{})
	failed := make(chan error, 1)
	go func() { failed <- cancelThenFail(e, cancelled, fail) }()
	<-cancelled
	next := make(chan struct{})
	go func() {
		e.s.write(e.ctx, func(*sql.Tx, int64, *events) error { return nil })
		close(next)
	}()
	e.s.mu.Lock()
	close(fail)
	select {
	case <-next:
		e.s.mu.Unlock()
		t.Fatal("a write ran before the failed write had put the transfer back")
	case <-time.After(100 * time.Millisecond):
	}
	e.s.mu.Unlock()
	<-next
	if err := <-failed; err == nil {
		t.Fatal("the write did not fail")
	}
	if got, err := e.write("mac", q, nl, playingState(0)); err != nil || got.Lease == nil || got.Lease.DeviceID != "mac" {
		t.Fatalf("the Mac's confirmation: %+v %v", got, err)
	}
}

// BP-CONN-10: a lease lasts 70 s (two heartbeat intervals plus 10 s), so a heartbeat one interval late (60 s after the
// last write) renews it as usual: same id, no version step. The sweep expires it exactly at expiresAt, without a stop
// (BP-CONN-23), and the holder's next heartbeat gets the lease back (the same id, playing, the expiry's and the
// re-grant's version steps).
func TestLeaseExpiresAtExpiresAt(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	v := r.Queue.Version
	e.p.take()
	e.advance(2 * LeaseRenew) // one heartbeat lost
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	if ev := e.p.take(); len(ev) > 0 {
		t.Fatalf("the sweep with one heartbeat lost: %v", summary(ev))
	}
	if w := e.s.sweepWait(e.ctx); w != LeaseTTL-2*LeaseRenew+5*time.Millisecond {
		t.Fatalf("the expiry timer sleeps %v, not until expiresAt", w)
	}
	got, err := e.write("phone", r.QueueID, lease, hb(60000))
	if err != nil || got.Lease == nil || *got.Lease.LeaseID != lease || got.State != "playing" || got.Version != v {
		t.Fatalf("a heartbeat one interval late: %+v %v", got, err)
	}
	if want := e.s.Now().Add(LeaseTTL).UnixMilli(); got.Lease.ExpiresAt != catalog.FormatTime(want) || got.Lease.RenewMs != LeaseRenew.Milliseconds() {
		t.Fatalf("renewed lease %+v, want expiresAt now + ttlMs", got.Lease)
	}

	e.advance(LeaseTTL)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	if s := find(e.p.take(), "phone", "queue.command", "stop"); s != nil {
		t.Fatalf("stop sent at expiresAt: %v", s)
	}
	if l := e.live(); l.Queue.Lease != nil || l.Queue.State != "paused" || l.Queue.Version != v+1 {
		t.Fatalf("after the expiry: %+v %s v%d", l.Queue.Lease, l.Queue.State, l.Queue.Version)
	}
	got, err = e.write("phone", r.QueueID, lease, hb(130000))
	if err != nil || got.Lease == nil || *got.Lease.LeaseID != lease || got.State != "playing" || got.Version != v+2 {
		t.Fatalf("a heartbeat after the expiry: %+v %v", got, err)
	}
}
