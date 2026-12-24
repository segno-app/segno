package playback

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Takeover, hand-off and routed-start rules (§7.9.4, §7.9.7, §7.9.9).

func failedReason(ev []pushed) string {
	for _, x := range ev {
		if x.typ == "command.failed" {
			if m, ok := x.data.(map[string]any); ok {
				r, _ := m["reason"].(string)
				return r
			}
		}
	}
	return ""
}

// transferToMac: the phone plays, a transfer to the Mac is pending; returns the queue, the phone's lease, the
// takeover's lease and command id.
func transferToMac(t *testing.T, e *env) (string, string, string, string) {
	t.Helper()
	e.p.setOnline("phone", "mac", "pad")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	if _, err := e.s.Transfer(e.ctx, "u_1", "pad", "mac", "c_t"); err != nil {
		t.Fatal(err)
	}
	take := find(e.p.take(), "mac", "queue.command", "takeover")
	return r.QueueID, lease, *take["lease"].(*Lease).LeaseID, take["commandId"].(string)
}

// Any Segno-Command-Error on a pending hand-off drops it (not only cannot_play).
func TestAnyErrorRefusesTakeover(t *testing.T) {
	e := newEnv(t)
	q, _, nl, cmd := transferToMac(t, e)
	_, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandID: cmd, CommandError: "song_unavailable"})
	if code(err) != "lease_lost" {
		t.Fatalf("the refusing write: %v", err)
	}
	ev := e.p.take()
	if failedReason(ev) != "song_unavailable" || find(ev, "phone", "queue.command", "stop") != nil {
		t.Fatalf("events %v", ev)
	}
	if l := e.live(); l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" {
		t.Fatalf("the hand-off completed: %+v", l.Queue.Lease)
	}
}

// A cannot_play on a takeover without Segno-Command still tells the sender cannot_play at once.
func TestCannotPlayWithoutCommandID(t *testing.T) {
	e := newEnv(t)
	q, _, nl, _ := transferToMac(t, e)
	e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandError: CannotPlay})
	if r := failedReason(e.p.take()); r != CannotPlay {
		t.Fatalf("command.failed reason %q, want cannot_play", r)
	}
}

// A confirming write that fails validation leaves the hand-off pending; a confirming state write with a stale
// currentIndex confirms and keeps Segno's index.
func TestHandoffSurvivesBadWrite(t *testing.T) {
	e := newEnv(t)
	q, _, nl, _ := transferToMac(t, e)
	if _, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(99)}); err == nil {
		t.Fatal("an index outside the queue was accepted")
	}
	if l := e.live(); l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" {
		t.Fatalf("a failed write moved the lease: %+v", l.Queue.Lease)
	}
	got, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "state", State: ptr("playing"), CurrentIndex: ptr(1)})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "mac" || got.CurrentIndex != 0 {
		t.Fatalf("the confirming state write with a stale index: %+v %v", got, err)
	}
}

var _ = time.Second

// A holder offline past its lease keeps playing; its first write on return gets its lease back (same lease id)
// and its place counts, if nobody else took or played the queue meanwhile.
func TestExpiredHolderRegrant(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.p.setOnline("mac") // the phone goes away and keeps playing locally
	e.advance(LeaseTTL + 5*time.Second)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone", "mac")
	got, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(70000))})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "phone" || got.State != "playing" || got.PositionMs != 70000 {
		t.Fatalf("return after expiry: %+v %v", got, err)
	}
	// Someone else played it meanwhile: lease_lost.
	e.p.setOnline("mac")
	e.advance(LeaseTTL + 5*time.Second)
	e.s.ExpireDue(e.ctx)
	if res := e.cmd("mac", CommandInput{Action: "play", Target: "here"}); res.Outcome != "play_here" {
		t.Fatalf("mac plays: %+v", res)
	}
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(80000))}); code(err) != "lease_lost" {
		t.Fatalf("return after another device played: %v", err)
	}
}

// The holder's own edit, shuffle and repeat reach its player as queue.command (items), not only another
// holder's.
func TestHolderGetsOwnChanges(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	e.playing("phone", "so_1", "so_2")
	e.p.take()
	if _, err := e.s.Edit(e.ctx, "u_1", "phone", EditInput{Op: "append", SongIDs: []string{"so_3"}}); err != nil {
		t.Fatal(err)
	}
	if find(e.p.take(), "phone", "queue.command", "items") == nil {
		t.Fatal("own edit: no items to the holder")
	}
	e.cmd("phone", CommandInput{Action: "shuffle", On: ptr(true)})
	if find(e.p.take(), "phone", "queue.command", "items") == nil {
		t.Fatal("own shuffle: no items to the holder")
	}
	e.cmd("phone", CommandInput{Action: "repeat", Mode: "all"})
	if find(e.p.take(), "phone", "queue.command", "items") == nil {
		t.Fatal("own repeat: the holder is not told of the new version")
	}
}

// Pause, load, switch or new while a transfer waits cancels it: the target is stopped, the sender's command
// fails (superseded) and the target's late confirmation does not take the lease.
func TestCommandCancelsHandoff(t *testing.T) {
	for _, in := range []CommandInput{
		{Action: "pause"},
		{Action: "load", SongIDs: &[]string{"so_3"}},
		{Action: "new"},
	} {
		t.Run(in.Action, func(t *testing.T) {
			e := newEnv(t)
			q, _, nl, _ := transferToMac(t, e)
			e.cmd("pad", in)
			ev := e.p.take()
			if s := find(ev, "mac", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "transfer_cancelled" {
				t.Fatalf("no stop to the pending target: %v", ev)
			}
			if failedReason(ev) != "superseded" {
				t.Fatalf("the transfer did not fail: %v", ev)
			}
			if _, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1,
				PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0))}); code(err) != "lease_lost" {
				t.Fatalf("a late confirmation took the lease: %v", err)
			}
		})
	}
}

// A routed start the target never answers gives the lease back (as cannot_play does), so the queue is not held
// by a device that does not play.
func TestNoAnswerDropsRoutedLease(t *testing.T) {
	old := resultTimeout
	resultTimeout = 200 * time.Millisecond
	t.Cleanup(func() { resultTimeout = old })
	e := newEnv(t)
	e.p.setOnline("phone", "pad")
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); err != nil {
		t.Fatal(err)
	}
	e.p.take()
	p := e.cmd("pad", CommandInput{Action: "play", CommandID: "c_p"})
	if p.Outcome != "sent" {
		t.Fatalf("routed play: %+v", p)
	}
	if ok, reason, _ := e.s.WaitCommand(e.ctx, "u_1", "c_p", 2*time.Second); ok || reason != "no_answer" {
		t.Fatalf("%v %s", ok, reason)
	}
	time.Sleep(50 * time.Millisecond) // the drop runs after the result
	if l := e.live(); l.Queue.Lease != nil || l.Queue.State != "paused" {
		t.Fatalf("an unanswered start kept the lease: %+v %s", l.Queue.Lease, l.Queue.State)
	}
}

// slowPush stalls the first live.updated it publishes, as a slow socket write or a descheduled goroutine would.
type slowPush struct {
	*fakePush
	stalled atomic.Bool
}

func (p *slowPush) Publish(user, device, typ string, data any) {
	if typ == "live.updated" {
		if p.stalled.CompareAndSwap(false, true) { // not sync.Once: that would hold the second publish back too
			time.Sleep(100 * time.Millisecond)
		}
	}
	p.fakePush.Publish(user, device, typ, data)
}

// Every live.updated goes out in the order of the states it carries: a publish that stalls between reading the live
// view and sending it must not land after a newer view (two seeks while the holder is away, Segno moves the queue).
func TestLiveUpdatedInOrder(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	e.playing("phone", "so_1", "so_2")
	e.p.setOnline("mac")
	e.p.take()
	e.s.Push = &slowPush{fakePush: e.p}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "seek", PositionMs: ptr(int64(1000))})
	}()
	time.Sleep(30 * time.Millisecond) // the first publish is stalled now
	e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "seek", PositionMs: ptr(int64(2000))})
	wg.Wait()
	var got []int64
	for _, x := range e.p.take() {
		if l, ok := x.data.(*Live); ok && x.typ == "live.updated" && l.Queue != nil {
			got = append(got, l.Queue.Version)
		}
	}
	if len(got) != 2 || got[0] > got[1] {
		t.Fatalf("live.updated versions in publish order: %v", got)
	}
}

// A routed play to the holder that paused (and still holds the lease) renews its lease, so it does not run out
// right after the play went out.
func TestRoutedPlayRenewsLease(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "pad")
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused")}); err != nil {
		t.Fatal(err)
	}
	e.advance(LeaseTTL - time.Second) // just before the sweep would expire it
	if p := e.cmd("pad", CommandInput{Action: "play"}); p.Outcome != "sent" || p.Target == nil || p.Target.DeviceID != "phone" {
		t.Fatalf("routed play: %+v", p)
	}
	e.advance(2 * time.Second)
	e.s.ExpireDue(e.ctx)
	if l := e.live(); l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" {
		t.Fatalf("the lease ran out right after the routed play: %+v", l.Queue.Lease)
	}
}

// Switch to the queue that is already live and playing keeps the live position (it does not jump back to the
// last stored one).
func TestSwitchToPlayingLiveQueue(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, _ := e.playing("phone", "so_1", "so_2")
	e.advance(20 * time.Second)
	e.p.take()
	e.cmd("mac", CommandInput{Action: "switch", QueueID: r.QueueID})
	for _, x := range e.p.take() {
		if x.typ == "queue.command" && x.device == "phone" {
			m := x.data.(map[string]any)
			if a, _ := m["args"].(map[string]any); a != nil && a["positionMs"] != nil && a["positionMs"].(int64) < 20000 {
				t.Fatalf("the playing holder was sent back: %v", m)
			}
		}
	}
	if l := e.live(); l.Queue.State != "playing" || l.Queue.PositionMs < 20000 && l.Queue.PositionAt == "" {
		t.Fatalf("live after the switch: %+v", l.Queue)
	}
}
