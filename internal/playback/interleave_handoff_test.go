package playback

import (
	"errors"
	"testing"
	"time"
)

// Hand-off interleavings (api-v1 §7.9.7, §7.9.9, §12.1; BP-CONN-02, BP-CONN-03).

// A transfer to the Mac while the phone plays: the phone keeps the lease and plays on until the Mac's first write with
// the new lease; then the lease moves, the phone is stopped (transferred), the sender hears command.done and the
// phone's old lease is lost. Sender: another device (the pad) or the old holder itself (the output menu on the phone).
func TestInterleaveTakeOver(t *testing.T) {
	for _, sender := range []string{"pad", "phone"} {
		t.Run("sent by "+sender, func(t *testing.T) {
			e := newEnv(t)
			q, lease := e.start()
			e.advance(10 * time.Second)
			_, h := e.doWrite("phone", q, lease, hb(10000))
			e.check("phone heartbeat", h, want{http: "200", holder: "phone", state: "playing", ver: 2})

			nl, cmd := e.pendingTakeover(sender)
			e.check("transfer to the mac", "202", want{http: "202", holder: "phone", state: "playing", ver: 2,
				sent: []string{"mac<-takeover"}})

			e.advance(5 * time.Second)
			_, h = e.doWrite("phone", q, lease, hb(15000))
			e.check("the phone plays on during the hand-off", h, want{http: "200", holder: "phone", state: "playing", ver: 2})

			_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(15000)), CommandID: cmd})
			e.check("the mac's first write", h, want{http: "200", holder: "mac", state: "playing", ver: 4,
				sent: []string{sender + "<-command.done", "phone<-stop:transferred", "live.updated"}})

			_, h = e.doWrite("phone", q, lease, hb(16000))
			e.check("the old lease", h, want{http: "409 lease_lost", holder: "mac", state: "playing", ver: 4})

			e.advance(5 * time.Second)
			_, h = e.doWrite("mac", q, nl, hb(20000))
			e.check("the mac plays on", h, want{http: "200", holder: "mac", state: "playing", ver: 4})
		})
	}
}

// A hand-off, then the phone (stopped by the transfer) pauses at once: with no stale-pause guard (BP-CONN-09)
// that pause goes to the Mac like any controller's.
func TestInterleaveTakeOverThenPause(t *testing.T) {
	e := newEnv(t)
	q, _ := e.start()
	nl, cmd := e.pendingTakeover("pad")
	_, h := e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
	e.check("hand-off done", h, want{http: "200", holder: "mac", state: "playing", ver: 4,
		sent: []string{"mac<-takeover", "pad<-command.done", "phone<-stop:transferred", "live.updated"}})
	e.advance(1 * time.Second)
	res, h := e.doCmd("phone", CommandInput{Action: "pause", CommandID: "c_p1"})
	e.check("the phone's pause right after its stop", h, want{http: "202", holder: "mac", state: "playing", ver: 4, sent: []string{"mac<-pause"}})
	if res.Outcome != "sent" {
		t.Fatalf("outcome %s", res.Outcome)
	}
}

// Version rule §7.3: a take-over bumps the queue version. The Mac confirms with a heartbeat only (the header on a
// heartbeat "if nothing else changes", §7.9.9), so nothing else moves the version.
func TestInterleaveTakeOverBumpsVersion(t *testing.T) {
	e := newEnv(t)
	q, _ := e.start()
	nl, cmd := e.pendingTakeover("pad")
	e.p.take()
	_, h := e.doWrite("mac", q, nl, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandID: cmd})
	e.check("the mac confirms with a heartbeat", h, want{http: "200", holder: "mac", state: "playing", ver: 3,
		sent: []string{"pad<-command.done", "phone<-stop:transferred", "live.updated"}})
}

// Pause, load, new or switch while a transfer waits cancel it: the target gets stop {transfer_cancelled} (not when
// it sent the command itself), the sender command.failed {superseded}, and a late confirmation gets lease_lost.
func TestInterleaveCommandCancelsHandoff(t *testing.T) {
	type c struct {
		name   string
		by     string
		in     CommandInput
		holder string
		state  string
		ver    int64
		sent   []string
		prep   func(e *env) string // makes a second queue and returns its id (switch)
	}
	cases := []c{
		{name: "pause by the sender", by: "pad", in: CommandInput{Action: "pause"}, holder: "phone", state: "playing", ver: 2,
			sent: []string{"mac<-stop:transfer_cancelled", "pad<-command.failed:superseded", "phone<-pause"}},
		{name: "pause by the target", by: "mac", in: CommandInput{Action: "pause"}, holder: "phone", state: "playing", ver: 2,
			sent: []string{"pad<-command.failed:superseded", "phone<-pause"}},
		{name: "load", by: "pad", in: CommandInput{Action: "load", SongIDs: &[]string{"so_5", "so_6"}}, holder: "phone", state: "paused", ver: 2,
			sent: []string{"mac<-stop:transfer_cancelled", "pad<-command.failed:superseded", "phone<-switch", "live.updated"}},
		{name: "new", by: "pad", in: CommandInput{Action: "new"}, holder: "", state: "paused", ver: 1,
			sent: []string{"mac<-stop:transfer_cancelled", "pad<-command.failed:superseded", "phone<-stop:new_queue", "live.updated"}},
		{name: "switch", by: "pad", in: CommandInput{Action: "switch"}, holder: "phone", state: "paused", ver: 2,
			sent: []string{"mac<-stop:transfer_cancelled", "pad<-command.failed:superseded", "phone<-switch", "live.updated"},
			prep: func(e *env) string {
				// An older queue to switch to: the phone loads it, then the first queue again.
				r, _ := e.playing("phone", "so_5", "so_6")
				return r.QueueID
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			var other string
			if tc.prep != nil {
				e.p.setOnline("phone", "mac", "pad")
				other = tc.prep(e)
			}
			var q, lease string
			if tc.prep != nil {
				r, l := e.playing("phone", "so_1", "so_2", "so_3")
				q, lease = r.QueueID, l
				e.p.take()
			} else {
				q, lease = e.start()
			}
			_ = lease
			nl, cmd := e.pendingTakeover("pad")
			e.p.take()
			in := tc.in
			if in.Action == "switch" {
				in.QueueID, in.Index, in.PositionMs = other, ptr(0), ptr(int64(0))
			}
			_, h := e.doCmd(tc.by, in)
			ver := tc.ver
			if tc.prep != nil {
				ver = 2 // the switched-to queue was created and granted once
				if tc.in.Action == "switch" {
					ver = 5 // created 1, granted 2, its lease dropped when the phone moved on 3, the switch moves the place 4 and grants 5
				}
			}
			e.check(tc.name, h, want{http: "202", holder: tc.holder, state: tc.state, ver: ver, idx: 0, sent: tc.sent})
			// The target's late confirmation does not take the lease on the queue it was sent.
			_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
			if h != "409 lease_lost" {
				t.Fatalf("the late confirmation: %s", h)
			}
			if got, err := e.s.Get(e.ctx, "u_1", "mac", q); err == nil && got.Lease != nil && got.Lease.DeviceID == "mac" {
				t.Fatalf("the mac holds %s after a cancelled hand-off", q)
			}
		})
	}
}

// The realistic form: the holder pauses on its own (a paused write, which ends its lease, §7.9.4) while a transfer to
// the Mac waits. That pause cancels the transfer like the pause command (BP-CONN-02): the Mac is
// stopped (transfer_cancelled), the sender hears superseded, and the Mac's late confirmation does not start it there.
func TestInterleaveHolderPausesLocallyDuringHandoff(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	nl, cmd := e.pendingTakeover("pad")
	e.p.take()
	_, h := e.doWrite("phone", q, lease, pausedState())
	e.check("the phone pauses itself", h, want{http: "200", holder: "", state: "paused", ver: 3,
		sent: []string{"live.updated", "mac<-stop:transfer_cancelled", "pad<-command.failed:superseded"}})
	_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
	e.check("the mac's late confirmation", h, want{http: "409 lease_lost", holder: "", state: "paused", ver: 3})
}

// BP-CONN-02, BP-CONN-03: any Segno-Command-Error on the pending lease refuses the hand-off, with or without
// Segno-Command: the old holder keeps its lease and plays on (no stop), the sender hears the reason at once, everyone
// gets live.updated, the write is lease_lost; the dropped lease stays dead and a new transfer works.
func TestInterleaveAnyErrorRefusesTakeOver(t *testing.T) {
	for _, reason := range []string{CannotPlay, "song_unavailable", "decoder_failed"} {
		for _, withID := range []bool{true, false} {
			name := reason
			if !withID {
				name += " without Segno-Command"
			}
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				q, lease := e.start()
				nl, cmd := e.pendingTakeover("pad")
				e.p.take()
				in := PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandError: reason}
				if withID {
					in.CommandID = cmd
				}
				_, werr := e.write("mac", q, nl, in)
				var c *ErrConflict
				if !errors.As(werr, &c) || c.Lease == nil || c.Lease.DeviceID != "phone" {
					t.Fatalf("lease_lost without the phone's lease: %+v", c)
				}
				h := httpOf(200, werr)
				e.check("the refusing write", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2,
					sent: []string{"pad<-command.failed:" + reason, "live.updated"}})
				_, h = e.doWrite("phone", q, lease, hb(1000))
				e.check("the phone plays on", h, want{http: "200", holder: "phone", state: "playing", ver: 2})
				_, h = e.doWrite("mac", q, nl, playingState(0))
				e.check("the dropped lease stays dead", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2})
				nl2, cmd2 := e.pendingTakeover("pad")
				e.p.take()
				if nl2 == nl {
					t.Fatal("a new transfer reused the refused lease")
				}
				_, h = e.doWrite("mac", q, nl2, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(1000)), CommandID: cmd2})
				e.check("a second transfer", h, want{http: "200", holder: "mac", state: "playing", ver: 4,
					sent: []string{"pad<-command.done", "phone<-stop:transferred", "live.updated"}})
			})
		}
	}
}

// What does not refuse a hand-off: an error from a device that is not the pending target, or on a lease that is not the
// pending one, leaves the hand-off waiting and still confirmable.
func TestInterleaveErrorFromOthersDoesNotRefuse(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	nl, cmd := e.pendingTakeover("pad")
	e.p.take()
	// The old holder reports an error on its own write (a different command): it is just applied.
	_, h := e.doWrite("phone", q, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(500)), CommandError: "song_unavailable", CommandID: "c_other"})
	e.check("error from the old holder", h, want{http: "200", holder: "phone", state: "playing", ver: 2})
	// The pad presents the Mac's pending lease with an error: not the target, not its lease.
	_, h = e.doWrite("pad", q, nl, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandError: CannotPlay, CommandID: cmd})
	e.check("error from another device with the pending lease", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2})
	// The Mac with some other lease id and an error.
	_, h = e.doWrite("mac", q, "ls_unknown", PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(0)), CommandError: CannotPlay, CommandID: cmd})
	e.check("error on another lease", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2})
	_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(500)), CommandID: cmd})
	e.check("the hand-off still confirms", h, want{http: "200", holder: "mac", state: "playing", ver: 4, // take-over +1, state +1
		sent: []string{"pad<-command.done", "phone<-stop:transferred", "live.updated"}})
}

// A confirming write that fails validation leaves the hand-off pending; a confirming state write confirms and the
// takeover's place stands (index 0, where the Mac plays, though the phone moved on meanwhile); a confirming
// track write moves the index.
func TestInterleaveConfirmingWrites(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	nl, cmd := e.pendingTakeover("pad")
	e.p.take()
	// The phone moves on to the second song meanwhile.
	_, h := e.doWrite("phone", q, lease, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1)})
	e.check("the phone plays the next song", h, want{http: "200", holder: "phone", state: "playing", ver: 3, idx: 1, sent: []string{"live.updated"}})

	_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(99), CommandID: cmd})
	e.check("a confirming write outside the queue", h, want{http: "400 invalid_request", holder: "phone", state: "playing", ver: 3, idx: 1})

	_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), CurrentIndex: ptr(0), PositionMs: ptr(int64(0)), CommandID: cmd})
	e.check("a confirming state write at the takeover's place", h, want{http: "200", holder: "mac", state: "playing", ver: 5, idx: 0,
		sent: []string{"pad<-command.done", "phone<-stop:transferred", "live.updated"}})

	// A confirming track write is applied as it says.
	e2 := newEnv(t)
	q2, _ := e2.start()
	nl2, cmd2 := e2.pendingTakeover("pad")
	e2.p.take()
	_, h = e2.doWrite("mac", q2, nl2, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(2), CommandID: cmd2})
	e2.check("a confirming track write", h, want{http: "200", holder: "mac", state: "playing", ver: 4, idx: 2,
		sent: []string{"pad<-command.done", "phone<-stop:transferred", "live.updated"}})
}

// Result timeout against the confirmation (api-v1 §7.9.7: 6 s; shortened here). A confirmation in time moves the lease
// and no command.failed follows; one that comes after the timeout is lease_lost, the phone never stopped, the sender
// heard no_answer, the Mac is stopped (transfer_cancelled, with the takeover's lease), and a late Segno-Command from it
// makes no command.done.
func TestInterleaveResultTimeout(t *testing.T) {
	shortTimeout(t, 300*time.Millisecond)
	t.Run("confirmed in time", func(t *testing.T) {
		e := newEnv(t)
		q, _ := e.start()
		nl, cmd := e.pendingTakeover("pad")
		e.p.take()
		time.Sleep(50 * time.Millisecond)
		_, h := e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
		time.Sleep(450 * time.Millisecond) // past the timeout: nothing more may come
		e.check("confirmed", h, want{http: "200", holder: "mac", state: "playing", ver: 4,
			sent: []string{"pad<-command.done", "phone<-stop:transferred", "live.updated"}})
	})
	t.Run("confirmed too late", func(t *testing.T) {
		e := newEnv(t)
		q, lease := e.start()
		nl, cmd := e.pendingTakeover("pad")
		e.p.take()
		if ok, reason, known := e.s.WaitCommand(e.ctx, "u_1", cmd, 2*time.Second); ok || reason != "no_answer" || !known {
			t.Fatalf("result %v %q %v", ok, reason, known)
		}
		if s := find(e.p.peek(), "mac", "queue.command", "stop"); s == nil || s["args"].(map[string]any)["leaseId"] != nl {
			t.Fatalf("stop to the silent target: %v, want lease %s", s, nl)
		}
		e.check("timeout", "202", want{http: "202", holder: "phone", state: "playing", ver: 2,
			sent: []string{"mac<-stop:transfer_cancelled", "pad<-command.failed:no_answer"}})
		_, h := e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
		e.check("the late confirmation", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2})
		_, h = e.doWrite("phone", q, lease, hb(5000))
		e.check("the phone never stopped", h, want{http: "200", holder: "phone", state: "playing", ver: 2})
	})
	t.Run("a newer transfer replaces the pending one", func(t *testing.T) {
		e := newEnv(t)
		q, _ := e.start()
		nl1, _ := e.pendingTakeover("pad")
		e.p.take()
		res, h := e.doTransfer("phone", "pad", "c_2")
		if res.Outcome != "sent" {
			t.Fatalf("second transfer %+v", res)
		}
		take := find(e.p.take(), "pad", "queue.command", "takeover")
		if take == nil || leaseOf(take) == nl1 {
			t.Fatalf("the second takeover: %v", take)
		}
		_, h = e.doWrite("mac", q, nl1, playingState(0))
		e.check("the first target confirms", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2})
		_, h = e.doWrite("pad", q, leaseOf(take), PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: "c_2"})
		e.check("the second target confirms", h, want{http: "200", holder: "pad", state: "playing", ver: 4,
			sent: []string{"phone<-command.done", "phone<-stop:transferred", "live.updated"}})
	})
}

// The timeout's stop does not reach a target that holds a lease by then (§7.9.7): its confirmation committed just as the
// time ran out, or it plays with a newer lease. stopUnconfirmed is called where the timer would call it.
func TestUnconfirmedStopSparesHolder(t *testing.T) {
	for name, takes := range map[string]func(e *env, q, lease, cmd string){
		"confirmed at the last moment": func(e *env, q, lease, cmd string) {
			e.doWrite("mac", q, lease, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
		},
		"a newer lease": func(e *env, _, _, _ string) { e.doTransfer("mac", "mac", "c_here") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			q, _ := e.start()
			nl, cmd := e.pendingTakeover("pad")
			h := e.s.peekHandoff(q, "mac", nl)
			takes(e, q, nl, cmd)
			e.p.take()
			e.s.stopUnconfirmed(e.ctx, h)
			if sent := summary(e.p.take()); len(sent) != 0 {
				t.Fatalf("sent %v to a target that holds the lease", sent)
			}
			if l := e.live().Queue.Lease; l == nil || l.DeviceID != "mac" {
				t.Fatalf("holder %+v", l)
			}
		})
	}
}

// A routed start (play) that granted the target a lease and got no answer gives the lease back and leaves the
// queue paused; a target that wrote with the lease meanwhile keeps it.
func TestInterleaveUnansweredRoutedStart(t *testing.T) {
	shortTimeout(t, 250*time.Millisecond)
	routed := func(e *env) (q, lease string) {
		q, l := e.start()
		_, h := e.doWrite("phone", q, l, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true})
		e.check("the phone pauses and releases", h, want{http: "200", holder: "", state: "paused", ver: 3, sent: []string{"live.updated"}})
		res, h := e.doCmd("pad", CommandInput{Action: "play", CommandID: "c_p"})
		if res.Outcome != "sent" {
			t.Fatalf("routed play %+v", res)
		}
		play := find(e.p.peek(), "phone", "queue.command", "play")
		e.check("play routed to the phone", h, want{http: "202", holder: "phone", state: "paused", ver: 4,
			sent: []string{"phone<-play", "live.updated"}})
		return q, leaseOf(play)
	}
	t.Run("no answer", func(t *testing.T) {
		e := newEnv(t)
		q, lease := routed(e)
		e.s.WaitCommand(e.ctx, "u_1", "c_p", 2*time.Second)
		e.waitPushed("live.updated") // the drop follows the result: wait for its publish, not a fixed time
		e.check("after the timeout", "202", want{http: "202", holder: "", state: "paused", ver: 5,
			sent: []string{"pad<-command.failed:no_answer", "live.updated"}})
		_, h := e.doWrite("phone", q, lease, playingState(0))
		e.check("the late write with the dropped lease", h, want{http: "409 lease_lost", holder: "", state: "paused", ver: 5})
	})
	t.Run("the target wrote meanwhile", func(t *testing.T) {
		e := newEnv(t)
		q, lease := routed(e)
		_, h := e.doWrite("phone", q, lease, playingState(0)) // it plays, but its header was lost
		e.check("a state write with the lease", h, want{http: "200", holder: "phone", state: "playing", ver: 5, sent: []string{"live.updated"}})
		e.s.WaitCommand(e.ctx, "u_1", "c_p", 2*time.Second)
		// Nothing is published here, so there is nothing to wait for: the pause only gives a wrong drop time to show.
		// It cannot fail the test falsely (command.failed is out before WaitCommand returns).
		time.Sleep(60 * time.Millisecond)
		e.check("after the timeout", "202", want{http: "202", holder: "phone", state: "playing", ver: 5, sent: []string{"pad<-command.failed:no_answer"}})
	})
}
