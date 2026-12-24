package playback

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Segno Connect lease and hand-off rules (§7.9.4, §7.9.7; BP-CONN-10, BP-CONN-23): each test asserts what the
// contract asks for.

// awayAndExpired: the phone plays so_1..so_3, goes away (no connection) and its lease runs out (past its
// expiresAt, BP-CONN-10); the expiry sends it nothing. Returns the queue and the phone's lease.
func awayAndExpired(t *testing.T, e *env) (string, string) {
	t.Helper()
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2", "so_3")
	e.p.setOnline("mac") // the phone goes away and keeps playing locally
	e.advance(LeaseTTL + 5*time.Second)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		t.Fatal(err)
	}
	e.p.take()
	return r.QueueID, lease
}

// A returning holder's first write fails (a stale currentIndex after the Mac inserted a song); its corrected
// retry still gets the lease back: the re-grant is used up only by a write that commits.
func TestRegrantSurvivesFailedWrite(t *testing.T) {
	e := newEnv(t)
	q, lease := awayAndExpired(t, e)
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "insert", At: ptr(0), SongIDs: []string{"so_4"}}); err != nil {
		t.Fatal(err)
	}
	e.p.setOnline("phone", "mac")
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "heartbeat", CurrentIndex: ptr(0), PositionMs: ptr(int64(70000))}); err == nil {
		t.Fatal("stale index accepted")
	}
	got, err := e.write("phone", q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(71000))})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "phone" {
		t.Fatalf("the re-grant was used up by a failed write: %v", err)
	}
}

// A re-grant on a heartbeat is published (queue.updated and live.updated) and sets lastPlayer.state back to playing, so the
// Mac does not keep showing the queue paused with nobody holding it.
func TestRegrantPublishes(t *testing.T) {
	e := newEnv(t)
	q, lease := awayAndExpired(t, e)
	e.p.setOnline("phone", "mac")
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(70000))}); err != nil {
		t.Fatal(err)
	}
	ev := e.p.take()
	if !has(ev, "live.updated") || !has(ev, "queue.updated") {
		t.Fatalf("the re-grant on a heartbeat published %v", ev)
	}
	if l := e.live(); l.LastPlayer == nil || l.LastPlayer.State != "playing" || l.Queue.State != "playing" {
		t.Fatalf("lastPlayer %+v, state %s", l.LastPlayer, l.Queue.State)
	}
}

// The Mac presses next while the phone is away (before the expiry); the phone's write on return with its old If-Match
// must not overwrite that (contract §7.9.4): 409 version_conflict with current, and the retry based on current gets the
// lease back. The expiry's own version step does not count: If-Match from just before the expiry is accepted.
func TestRegrantChecksIfMatch(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	v := r.Queue.Version
	e.p.setOnline("mac")
	e.advance(40 * time.Second)
	if res := e.cmd("mac", CommandInput{Action: "next"}); res.Outcome != "applied" {
		t.Fatalf("next while the holder is away: %+v", res)
	}
	e.advance(35 * time.Second)
	e.s.ExpireDue(e.ctx)
	e.p.setOnline("phone", "mac")
	_, err := e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, lease, v, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(65000))})
	c, ok := err.(*ErrConflict)
	if !ok || c.Code != "version_conflict" || c.Current == nil || c.Current.CurrentIndex != 1 {
		t.Fatalf("the phone's old-version write after the Mac's next: %v", err)
	}
	got, err := e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, lease, c.Current.Version, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(1000))})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "phone" || got.State != "playing" {
		t.Fatalf("the retry based on current: %+v %v", got, err)
	}

	// Nothing but the expiry since: If-Match from before it is fine.
	e2 := newEnv(t)
	e2.p.setOnline("phone", "mac")
	r, lease = e2.playing("phone", "so_1", "so_2")
	e2.p.setOnline("mac")
	e2.advance(LeaseTTL + 5*time.Second)
	e2.s.ExpireDue(e2.ctx)
	got, err = e2.s.Playback(e2.ctx, "u_1", "phone", r.QueueID, lease, r.Queue.Version, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(65000))})
	if err != nil || got.Lease == nil || got.State != "playing" {
		t.Fatalf("If-Match from before the expiry: %+v %v", got, err)
	}
}

// BP-CONN-23: an online holder whose lease ran out is sent no stop (a phone whose
// renewal came late must not go silent) and is remembered like an away one, so its late heartbeat with the old lease
// gets the lease back with the queue playing again: after the sweep, and before it (the write's own expiry, then the
// re-grant in the same write).
func TestOnlineHolderNotStoppedAtExpiry(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	e.advance(LeaseTTL + time.Second)
	e.s.ExpireDue(e.ctx)
	if s := find(e.p.take(), "phone", "queue.command", "stop"); s != nil {
		t.Fatalf("stop sent to the online holder at expiry: %v", s)
	}
	got, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(61000))})
	if err != nil || got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease || got.State != "playing" {
		t.Fatalf("the online holder's late heartbeat after the sweep: %+v %v", got, err)
	}

	// The holder's own late heartbeat, before the sweep ran.
	e2 := newEnv(t)
	e2.p.setOnline("phone", "mac")
	r, lease = e2.playing("phone", "so_1", "so_2")
	e2.p.take()
	e2.advance(LeaseTTL + time.Second)
	got, err = e2.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(61000))})
	if err != nil || got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease || got.State != "playing" {
		t.Fatalf("late heartbeat of an online holder before the sweep: %+v %v", got, err)
	}
	e2.s.ExpireDue(e2.ctx)
	if s := find(e2.p.take(), "phone", "queue.command", "stop"); s != nil {
		t.Fatalf("stop sent to the online holder: %v", s)
	}
	if l := e2.live(); l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" || l.Queue.State != "playing" {
		t.Fatalf("live after it: %+v %s", l.Queue.Lease, l.Queue.State)
	}
}

// A lease change steps the version (§7.3: grant, release, take-over): a takeover confirmed by a heartbeat with
// Segno-Command, and a routed start refused with cannot_play. (The end-of-queue revert: TestEndOfQueueRevertGuard.)
func TestLeaseChangeStepsVersion(t *testing.T) {
	e := newEnv(t)
	q, _, nl, cmd := transferToMac(t, e)
	before := e.live().Queue.Version
	got, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandID: cmd})
	if err != nil || got.Lease.DeviceID != "mac" {
		t.Fatalf("%+v %v", got, err)
	}
	if got.Version != before+1 {
		t.Errorf("takeover: lease moved phone -> mac at version %d, before %d", got.Version, before)
	}

	e2 := newEnv(t)
	e2.p.setOnline("phone", "pad")
	r, lease := e2.playing("phone", "so_1", "so_2")
	e2.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true})
	if p := e2.cmd("pad", CommandInput{Action: "play", CommandID: "c_p"}); p.Outcome != "sent" {
		t.Fatalf("%+v", p)
	}
	pl := find(e2.p.take(), "phone", "queue.command", "play")
	v := pl["version"].(int64)
	got, err = e2.s.Playback(e2.ctx, "u_1", "phone", r.QueueID, *pl["lease"].(*Lease).LeaseID, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandID: "c_p", CommandError: CannotPlay})
	if err != nil || got.Lease != nil {
		t.Fatalf("%+v %v", got, err)
	}
	if got.Version != v+1 {
		t.Errorf("cannot_play: lease given back at version %d, the play's %d", got.Version, v)
	}
}

// During a pending transfer the old holder moves to the next song; the target confirms with a state write at the
// place it was sent (song 0). Segno shows what the target plays (the takeover's place), not song 1 at song 0's position.
func TestHandoffPlaceMatchesTarget(t *testing.T) {
	e := newEnv(t)
	q, lease, nl, _ := transferToMac(t, e)
	if _, err := e.write("phone", q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), SongID: ptr("so_2"), PositionMs: ptr(int64(0)), State: ptr("playing")}); err != nil {
		t.Fatal(err)
	}
	got, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(150000))})
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentIndex != 0 || got.PositionMs != 150000 {
		t.Fatalf("the Mac plays so_1 at 150 s; Segno shows index %d at %d ms", got.CurrentIndex, got.PositionMs)
	}
}

// A takeover confirmed by the target's first write without Segno-Command gives the sender command.done, not
// command.failed {no_answer} after the timeout (§7.9.7).
func TestTakeoverConfirmedByWriteIsDone(t *testing.T) {
	old := resultTimeout
	resultTimeout = 200 * time.Millisecond
	t.Cleanup(func() { resultTimeout = old })
	e := newEnv(t)
	q, _, nl, cmd := transferToMac(t, e)
	if _, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0))}); err != nil {
		t.Fatal(err)
	}
	if d := find(e.p.take(), "pad", "command.done", ""); d == nil || d["commandId"] != cmd {
		t.Fatalf("command.done to the sender: %v", d)
	}
	time.Sleep(300 * time.Millisecond)
	if r := failedReason(e.p.take()); r != "" {
		t.Fatalf("command.failed %s after the confirmation", r)
	}
}

// A grant to a device other than the pending target cancels the transfer (§7.9.7): play here on the pad,
// "this device" on the phone, a routed start. The target gets stop {transfer_cancelled}, the sender command.failed
// {superseded}, and the target's late confirmation does not take the music from the device the user chose last.
func TestGrantCancelsHandoff(t *testing.T) {
	for _, tc := range []struct {
		name string
		do   func(e *env)
	}{
		{"play here", func(e *env) {
			if res := e.cmd("pad", CommandInput{Action: "play", Target: "here"}); res.Outcome != "play_here" {
				t.Fatalf("pad plays here: %+v", res)
			}
		}},
		{"this device", func(e *env) {
			if res, err := e.s.Transfer(e.ctx, "u_1", "phone", "phone", ""); err != nil || res.Outcome != "play_here" {
				t.Fatalf("this device: %+v %v", res, err)
			}
		}},
		{"routed load", func(e *env) {
			if res := e.cmd("admin-web", CommandInput{Action: "load", SongIDs: &[]string{"so_3"}}); res.Outcome != "sent" {
				t.Fatalf("routed load: %+v", res)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			q, _, nl, _ := transferToMac(t, e)
			tc.do(e)
			ev := e.p.take()
			if s := find(ev, "mac", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "transfer_cancelled" {
				t.Fatalf("no stop {transfer_cancelled} to the pending target: %v", ev)
			}
			if failedReason(ev) != "superseded" {
				t.Fatalf("the transfer's sender was not told: %v", ev)
			}
			if _, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0))}); code(err) != "lease_lost" {
				t.Fatalf("the old transfer's confirmation: %v", err)
			}
		})
	}
}

// A command that is refused (here a load of an unknown song) leaves a pending transfer alone.
func TestRefusedCommandKeepsHandoff(t *testing.T) {
	e := newEnv(t)
	q, _, nl, _ := transferToMac(t, e)
	if err := e.cmdErr("pad", CommandInput{Action: "load", SongIDs: &[]string{"so_nope"}}); err == nil {
		t.Fatal("unknown song accepted")
	}
	if err := e.cmdErr("pad", CommandInput{Action: "switch", QueueID: "q_nope", Index: ptr(0)}); err == nil {
		t.Fatal("unknown queue accepted")
	}
	if ev := e.p.take(); find(ev, "mac", "queue.command", "stop") != nil || failedReason(ev) != "" {
		t.Fatalf("a refused command cancelled the transfer: %v", ev)
	}
	if _, err := e.s.Playback(e.ctx, "u_1", "mac", q, nl, -1, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0))}); err != nil {
		t.Fatalf("the confirmation after refused commands: %v", err)
	}
}

// A newer transfer replaces a pending one, and the first one's sender gets command.failed
// {superseded} at once (not no_answer 5 s later); the first target is stopped (transfer_cancelled).
func TestReplacedTransferSuperseded(t *testing.T) {
	e := newEnv(t)
	transferToMac(t, e)
	if res, err := e.s.Transfer(e.ctx, "u_1", "phone", "pad", "c_2"); err != nil || res.Outcome != "sent" {
		t.Fatalf("second transfer: %+v %v", res, err)
	}
	ev := e.p.take()
	var failed map[string]any
	for _, x := range ev {
		if x.typ == "command.failed" && x.device == "pad" {
			failed = x.data.(map[string]any)
		}
	}
	if failed == nil || failed["commandId"] != "c_t" || failed["reason"] != "superseded" {
		t.Fatalf("the first sender: %v", ev)
	}
	if s := find(ev, "mac", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "transfer_cancelled" {
		t.Fatalf("the first target: %v", ev)
	}
	if find(ev, "pad", "queue.command", "takeover") == nil {
		t.Fatalf("no takeover to the new target: %v", ev)
	}
}

// "this device" (transfer to self) stops the old holder with reason transferred (§7.9.7, §12.1); play here keeps
// resumed_elsewhere.
func TestTransferToSelfReason(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	e.playing("phone", "so_1", "so_2")
	e.p.take()
	if _, err := e.s.Transfer(e.ctx, "u_1", "mac", "mac", ""); err != nil {
		t.Fatal(err)
	}
	if s := find(e.p.take(), "phone", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "transferred" {
		t.Fatalf("transfer to self: stop %v", s)
	}
	e.cmd("phone", CommandInput{Action: "play", Target: "here"})
	if s := find(e.p.take(), "mac", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["reason"] != "resumed_elsewhere" {
		t.Fatalf("play here: stop %v", s)
	}
}

// A routed start that granted a lease and is refused with any Segno-Command-Error (here song_unavailable) gives
// the lease back like cannot_play: the queue is left paused, held by nobody. An error on another command the holder
// carries out (a routed next) leaves its lease alone.
func TestRoutedStartAnyError(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "pad")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true})
	e.cmd("pad", CommandInput{Action: "play", CommandID: "c_p"})
	pl := find(e.p.take(), "phone", "queue.command", "play")
	nl := *pl["lease"].(*Lease).LeaseID
	got, err := e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, nl, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandID: "c_p", CommandError: "song_unavailable"})
	if err != nil || got.Lease != nil || got.State != "paused" {
		t.Fatalf("the refused start: %+v %v", got, err)
	}
	if failedReason(e.p.take()) != "song_unavailable" {
		t.Fatal("the sender was not told")
	}

	// The phone plays; a routed next it cannot carry out keeps its lease.
	res := e.cmd("phone", CommandInput{Action: "play", Target: "here"})
	nl = *res.Lease.LeaseID
	e.cmd("pad", CommandInput{Action: "next", CommandID: "c_n"})
	got, err = e.s.Playback(e.ctx, "u_1", "phone", r.QueueID, nl, -1,
		PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(1000)), CommandID: "c_n", CommandError: "song_unavailable"})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "phone" || got.State != "playing" {
		t.Fatalf("a refused next: %+v %v", got, err)
	}
}

// The end-of-queue revert runs only while the station queue still has the switch's lease at the switch's version
// (as dropUnanswered); clearing an online holder's lease sends it stop and steps the version (§7.3). Stand-in for the
// switch: the phone finishes an album, the web loads a queue that Segno routes to the phone (lease and version in the
// command), and that queue is marked as the station queue.
func TestEndOfQueueRevertGuard(t *testing.T) {
	setup := func(t *testing.T) (*env, string, string, *routedStart) {
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		a, lease := e.playing("phone", "so_1", "so_2")
		if _, err := e.write("phone", a.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
			t.Fatal(err)
		}
		e.p.take()
		st := e.cmd("admin-web", CommandInput{Action: "load", SongIDs: &[]string{"so_3", "so_4"}})
		if st.Outcome != "sent" {
			t.Fatalf("routed load: %+v", st)
		}
		ld := find(e.p.take(), "phone", "queue.command", "switch")
		if _, err := e.s.St.W.Exec("UPDATE queues SET station = 'liked' WHERE id = ?", st.QueueID); err != nil {
			t.Fatal(err)
		}
		return e, a.QueueID, st.QueueID, &routedStart{queue: st.QueueID, lease: *ld["lease"].(*Lease).LeaseID, version: ld["version"].(int64)}
	}

	t.Run("unanswered", func(t *testing.T) {
		e, album, _, g := setup(t)
		e.s.endOfQueueRevert(e.ctx, "u_1", album, g, "no_answer")
		l, ev := e.live(), e.p.take()
		if *l.LiveQueueID != album {
			t.Fatalf("the album is not live again: %s", *l.LiveQueueID)
		}
		if s := find(ev, "phone", "queue.command", "stop"); s == nil {
			t.Fatalf("no stop to the phone: %v", ev)
		}
		q, _ := e.s.Get(e.ctx, "u_1", "", g.queue)
		if q.Lease != nil || q.State != "paused" || q.Version != g.version+1 {
			t.Fatalf("the station queue: lease %v, %s, version %d (switch %d)", q.Lease, q.State, q.Version, g.version)
		}
	})
	t.Run("the Mac played it here meanwhile", func(t *testing.T) {
		e, album, station, g := setup(t)
		if res := e.cmd("mac", CommandInput{Action: "play", Target: "here"}); res.Outcome != "play_here" {
			t.Fatalf("mac: %+v", res)
		}
		e.p.take()
		e.s.endOfQueueRevert(e.ctx, "u_1", album, g, "no_answer")
		l, ev := e.live(), e.p.take()
		if *l.LiveQueueID != station || l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "mac" || find(ev, "mac", "queue.command", "stop") != nil {
			t.Fatalf("the Mac's playing station queue was reverted: live %s, lease %+v", *l.LiveQueueID, l.Queue.Lease)
		}
	})
	t.Run("the phone started it without the header", func(t *testing.T) {
		e, album, station, g := setup(t)
		if _, err := e.write("phone", station, g.lease, PlaybackInput{Kind: "state", State: ptr("playing")}); err != nil {
			t.Fatal(err)
		}
		e.s.endOfQueueRevert(e.ctx, "u_1", album, g, "no_answer")
		if l := e.live(); *l.LiveQueueID != station || l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" {
			t.Fatalf("the phone's playing station queue was reverted: live %s", *l.LiveQueueID)
		}
	})
	t.Run("the user transfers it meanwhile", func(t *testing.T) {
		e, album, station, g := setup(t)
		if res, err := e.s.Transfer(e.ctx, "u_1", "admin-web", "mac", "c_t"); err != nil || res.Outcome != "sent" {
			t.Fatalf("transfer: %+v %v", res, err)
		}
		take := find(e.p.take(), "mac", "queue.command", "takeover")
		e.s.endOfQueueRevert(e.ctx, "u_1", album, g, "no_answer")
		if l := e.live(); *l.LiveQueueID != station {
			t.Fatalf("reverted under a pending transfer: live %s", *l.LiveQueueID)
		}
		if _, err := e.s.Playback(e.ctx, "u_1", "mac", station, *take["lease"].(*Lease).LeaseID, -1,
			PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: take["commandId"].(string)}); err != nil {
			t.Fatal(err)
		}
		if l := e.live(); *l.LiveQueueID != station || l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "mac" {
			t.Fatalf("the transfer: live %s, lease %+v", *l.LiveQueueID, l.Queue.Lease)
		}
	})
}

// Segno waits a second longer than a command lives, so a command
// acted on just before its expiresAt still answers before no_answer; resultTimeoutMs publishes that wait (§3.6).
func TestAnswerOutlivesCommand(t *testing.T) {
	if ResultWait < CommandTTL+time.Second || resultTimeout != ResultWait {
		t.Fatalf("Segno waits %v (timer %v) for a command that lives %v", ResultWait, resultTimeout, CommandTTL)
	}
	if CommandTTL != 5*time.Second || ResultWait != 6*time.Second {
		t.Fatalf("commandTTL %v, resultTimeoutMs %v", CommandTTL, ResultWait)
	}
}

// §7.9.5: command ids are the client's, so results are kept per user + id; an id longer than 64
// bytes, with other bytes than [A-Za-z0-9_-], or already pending for another command of the user gets a fresh one (in the answer).
func TestCommandIDs(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "pad")
	e.playing("phone", "so_1", "so_2")
	// Another user's command with the same id waits for its answer.
	e.s.sendCommand(e.ctx, "u_2", "x_sender", "x_target", map[string]any{"commandId": "c_same", "queueId": "q_x", "action": "pause"})
	if res := e.cmd("pad", CommandInput{Action: "pause", CommandID: "c_same"}); res.CommandID != "c_same" || res.Outcome != "sent" {
		t.Fatalf("u_1's c_same: %+v", res)
	}
	e.s.CommandResult("u_1", "phone", "c_same", "")
	if _, _, known := e.s.WaitCommand(e.ctx, "u_2", "c_same", time.Millisecond); !known {
		t.Fatal("u_1's answer resolved u_2's command")
	}
	if d := find(e.p.take(), "pad", "command.done", ""); d == nil || d["commandId"] != "c_same" {
		t.Fatalf("u_1's command.done: %v", d)
	}

	// Already pending for another command: a fresh id, so the first keeps its answer.
	first := e.cmd("pad", CommandInput{Action: "pause", CommandID: "c_dup"})
	second := e.cmd("pad", CommandInput{Action: "next", CommandID: "c_dup"})
	if first.CommandID != "c_dup" || second.CommandID == "c_dup" || second.CommandID == "" {
		t.Fatalf("ids %q, %q", first.CommandID, second.CommandID)
	}

	long := strings.Repeat("c", 65)
	for id, keep := range map[string]bool{long[:64]: true, long: false, "c<x>": false, "c x": false, "c_ok-1": true} {
		got := e.cmd("pad", CommandInput{Action: "shuffle", On: ptr(true), CommandID: id}).CommandID
		if (got == id) != keep || got == "" || !validCommandID(got) {
			t.Errorf("commandId %q answered %q", id, got)
		}
	}
}

// stallPush stalls the first event of type typ it publishes, as a slow socket write or a descheduled goroutine would.
type stallPush struct {
	*fakePush
	typ     string
	stalled atomic.Bool
}

func (p *stallPush) Publish(user, device, typ string, data any) {
	if typ == p.typ && p.stalled.CompareAndSwap(false, true) {
		time.Sleep(100 * time.Millisecond)
	}
	p.fakePush.Publish(user, device, typ, data)
}

// Every commit's events go out in commit order, not only live.updated: two seeks Segno applies while the
// holder is away, the first one's publish stalled; queue.updated must not go out newest first.
func TestEventsInCommitOrder(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	e.playing("phone", "so_1", "so_2")
	e.p.setOnline("mac")
	e.p.take()
	e.s.Push = &stallPush{fakePush: e.p, typ: "queue.updated"}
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
		if q, ok := x.data.(*Queue); ok && x.typ == "queue.updated" {
			got = append(got, q.Version)
		}
	}
	if len(got) != 2 || got[0] > got[1] {
		t.Fatalf("queue.updated versions in publish order: %v", got)
	}
}

// A pause from another device after the playing holder's lease expired (BP-CONN-23, §7.9.4): a present holder is sent
// the pause, and its paused write with the old lease ends with no lease; an absent one is forgotten, so its return is
// lease_lost and the queue stays paused.
func TestPauseAfterExpiry(t *testing.T) {
	for _, present := range []bool{true, false} {
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		r, lease := e.playing("phone", "so_1", "so_2")
		if !present {
			e.p.setOnline("mac")
		}
		e.advance(LeaseTTL + time.Second)
		e.s.ExpireDue(e.ctx)
		res := e.cmd("mac", CommandInput{Action: "pause", CommandID: "c_p"})
		if present {
			if res.Outcome != "sent" || find(e.p.take(), "phone", "queue.command", "pause") == nil {
				t.Fatalf("pause to the present phone: %+v", res)
			}
			got, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(70000)), CommandID: "c_p"})
			if err != nil || got.Lease != nil || got.State != "paused" {
				t.Fatalf("the phone's paused write: %+v %v", got, err)
			}
			continue
		}
		if res.Outcome != "applied" || res.Queue.State != "paused" {
			t.Fatalf("pause with the phone away: %+v", res)
		}
		e.p.setOnline("phone", "mac")
		if _, err := e.write("phone", r.QueueID, lease, hb(80000)); code(err) != "lease_lost" {
			t.Fatalf("the phone back after the pause: %v", err)
		}
		if q := e.live().Queue; q.State != "paused" || q.Lease != nil {
			t.Fatalf("queue after the phone's return: %s %+v", q.State, q.Lease)
		}
	}
}

// Only a write that says paused ends the lease (§7.9.4): a routed play to the paused phone grants a lease on the still
// paused queue, and the phone's first write being a seek keeps it.
func TestSeekAfterRoutedPlayKeepsLease(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	if _, err := e.write("phone", r.QueueID, lease, pausedState()); err != nil {
		t.Fatal(err)
	}
	e.p.take()
	if res := e.cmd("mac", CommandInput{Action: "play", CommandID: "c_play"}); res.Outcome != "sent" {
		t.Fatalf("routed play: %+v", res)
	}
	nl := leaseOf(find(e.p.take(), "phone", "queue.command", "play"))
	got, err := e.write("phone", r.QueueID, nl, PlaybackInput{Kind: "seek", PositionMs: ptr(int64(3000)), CommandID: "c_play"})
	if err != nil || got.Lease == nil || got.Lease.DeviceID != "phone" {
		t.Fatalf("seek with the new lease: %+v %v", got, err)
	}
}

// §7.9.4: a seek never sets the state, so its state paused ends neither the lease of a playing queue nor the one a
// routed play just gave.
func TestSeekWithPausedKeepsLease(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	seek := PlaybackInput{Kind: "seek", PositionMs: ptr(int64(50000)), State: ptr("paused")}
	if q, err := e.write("phone", r.QueueID, lease, seek); err != nil || q.State != "playing" || q.Lease == nil {
		t.Fatalf("seek while playing: %+v %v", q, err)
	}
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused")}); err != nil {
		t.Fatal(err)
	}
	e.p.take()
	e.cmd("mac", CommandInput{Action: "play"})
	lease = *find(e.p.take(), "phone", "queue.command", "play")["lease"].(*Lease).LeaseID
	if q, err := e.write("phone", r.QueueID, lease, seek); err != nil || q.State != "paused" || q.Lease == nil {
		t.Fatalf("seek after a routed play: %+v %v", q, err)
	}
}

// §7.9.5, BP-LEASE-03: a pause Segno applies while a routed start waits for its first write ends that start's lease.
func TestPauseEndsLeaseOfWaitingStart(t *testing.T) {
	for _, by := range []string{"phone", "mac"} {
		e := newEnv(t)
		e.p.setOnline("phone", "mac")
		r, lease := e.playing("phone", "so_1", "so_2")
		if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused")}); err != nil {
			t.Fatal(err)
		}
		e.p.take()
		e.cmd("mac", CommandInput{Action: "play"})
		lease = *find(e.p.take(), "phone", "queue.command", "play")["lease"].(*Lease).LeaseID
		if by == "mac" {
			e.p.setOnline("mac") // the phone is away when the Mac pauses
		}
		if p := e.cmd(by, CommandInput{Action: "pause"}); p.Outcome != "applied" || p.Queue.Lease != nil {
			t.Fatalf("pause by %s: %+v", by, p)
		}
		if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("playing")}); code(err) != "lease_lost" {
			t.Fatalf("the start after the pause by %s: %v", by, err)
		}
	}
}

// §7.9.17: the last player is no play target once it reports that it cannot play.
func TestPlayTargetNeedsCanPlay(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	e.playing("phone", "so_1", "so_2")
	if _, err := e.s.St.W.Exec("UPDATE devices SET can_play = 0 WHERE id = 'phone'"); err != nil {
		t.Fatal(err)
	}
	if l := e.live(); l.PlayTarget.DeviceID != nil {
		t.Fatalf("play target %q", *l.PlayTarget.DeviceID)
	}
}

// §7.6: a track write needs one of the six causes.
func TestTrackWriteNeedsCause(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2")
	for _, cause := range []string{"", "skip"} {
		_, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "track", Cause: cause, CurrentIndex: ptr(1)})
		var bad *ErrBadParam
		if !errors.As(err, &bad) || bad.Field != "cause" {
			t.Fatalf("cause %q: %v", cause, err)
		}
	}
}

// §7.9.3, BP-CONN-22: nowPlayingAlbumId is the album while it plays and while it is paused inside the resume window.
func TestNowPlayingAlbumID(t *testing.T) {
	e := newEnv(t)
	e.withCatalog()
	e.p.setOnline("phone")
	r, lease := e.playing("phone", "so_1", "so_2", "so_7")
	is := func(step, want string) {
		t.Helper()
		got := ""
		if id := e.live().NowPlayingAlbumID; id != nil {
			got = *id
		}
		if got != want {
			t.Fatalf("%s: %q, want %q", step, got, want)
		}
	}
	is("playing", "al_1")
	e.step(r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("paused")})
	is("paused", "al_1")
	e.advance(e.s.ResumeWindow + time.Second)
	is("after the window", "")
	e.playing("phone", "so_1", "so_2")
	is("without its last track", "")
}

// §7.6: a pause during a routed Play of a finished queue ends that lease and leaves the queue stopped and finished.
func TestPauseOnFinishedQueueStaysStopped(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1")
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); err != nil {
		t.Fatal(err)
	}
	if p := e.cmd("mac", CommandInput{Action: "play"}); p.Outcome != "sent" {
		t.Fatalf("play: %+v", p)
	}
	if p := e.cmd("phone", CommandInput{Action: "pause"}); p.Queue.State != "stopped" || !p.Queue.Finished || p.Queue.Lease != nil {
		t.Fatalf("pause: %+v", p.Queue)
	}
}

// §7.9.7, BP-CONN-37: the late report of an older connection's end leaves the grace of a newer one alone.
func TestLatePresenceReportKeepsNewerGrace(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("mac")
	e.s.setGrace("phone", true) // the first connection drops; its report is late
	e.p.setOnline("phone", "mac")
	e.reconnect("phone")
	e.p.take()
	e.s.presenceChanged("u_1", "phone", false, false) // while the second is open
	if has(e.p.take(), "live.updated") {
		t.Fatal("a late report published the live view")
	}
	e.p.setOnline("mac")
	e.drop("phone")
	e.s.presenceChanged("u_1", "phone", false, false) // after the second dropped
	if !e.s.Present("phone") || has(e.p.take(), "live.updated") {
		t.Fatal("the second connection's grace was cut short")
	}
}
