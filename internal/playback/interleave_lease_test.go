package playback

import (
	"context"
	"sync"
	"testing"
	"time"
)

// Lease interleavings: expiry against heartbeat, the holder that comes back (api-v1 §7.9.4; BP-CONN-10).

func (e *env) doEdit(device string, in EditInput) string {
	_, err := e.s.Edit(e.ctx, "u_1", device, in)
	return httpOf(200, err)
}

// away has the phone heartbeat at +20 s and then lose its connection while it plays on locally. 75 s later its lease
// has run out (TTL 70 s) and the sweep has paused the queue at the extrapolated place
// (nobody was told: the phone has no connection). The queue is at version 3 (created, granted, expired), paused at 95 s.
func (e *env) away() (q, lease string) {
	e.t.Helper()
	q, lease = e.start()
	e.advance(20 * time.Second)
	if _, h := e.doWrite("phone", q, lease, hb(20000)); h != "200" {
		e.t.Fatalf("heartbeat %s", h)
	}
	e.p.setOnline("mac", "pad")
	e.advance(75 * time.Second)
	if err := e.s.ExpireDue(e.ctx); err != nil {
		e.t.Fatal(err)
	}
	e.check("the lease ran out", "200", want{http: "200", holder: "", state: "paused", ver: 3, sent: []string{"live.updated"}})
	if q := e.live().Queue; q.PositionMs != 95000 {
		e.t.Fatalf("extrapolated place %d, want 95000", q.PositionMs)
	}
	return q, lease
}

// Expiry against heartbeat (§7.9.4): a heartbeat renews and moves no version; the lease runs out TTL after the last
// write (expiresAt) and the sweep expires it then; it pauses the queue at the extrapolated
// place, bumps the version and tells everyone live.updated; it sends no stop, not even to an online holder
// (BP-CONN-23).
func TestInterleaveExpiryAgainstHeartbeat(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.advance(30 * time.Second)
	_, h := e.doWrite("phone", q, lease, hb(30000))
	e.check("heartbeat at +30 s", h, want{http: "200", holder: "phone", state: "playing", ver: 2})
	e.advance(69 * time.Second) // +99 s: one second short of its expiresAt
	e.s.ExpireDue(e.ctx)
	e.check("one second before expiry", "200", want{http: "200", holder: "phone", state: "playing", ver: 2})
	e.advance(time.Second) // exactly TTL after the last write
	e.s.ExpireDue(e.ctx)
	l := e.live()
	if l.Queue.Lease != nil {
		t.Fatalf("the lease still runs at its expiry time: %+v", l.Queue.Lease)
	}
	e.check("at expiry", "200", want{http: "200", holder: "", state: "paused", ver: 3, sent: []string{"live.updated"}})
	if q := e.live().Queue; q.PositionMs != 100000 || q.UpdatedBy == nil || q.UpdatedBy.DeviceID != "phone" {
		t.Fatalf("expiry must pause at the extrapolated place and leave updatedBy: pos %d by %+v", q.PositionMs, q.UpdatedBy)
	}
	if lp := l.LastPlayer; lp == nil || lp.DeviceID != "phone" {
		t.Fatalf("the phone is not the last player: %+v", lp)
	}
}

// The sweep runs on its own timer (Run) and a grant wakes it: the queue is paused soon after the lease is due, without
// any request, and a heartbeat inside the TTL is not expired by it.
func TestInterleaveSweepRuns(t *testing.T) {
	e := newEnv(t)
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); e.s.Run(ctx) }()
	t.Cleanup(func() { cancel(); wg.Wait() })
	q, lease := e.start()
	e.advance(50 * time.Second)
	if _, h := e.doWrite("phone", q, lease, hb(50000)); h != "200" {
		t.Fatal(h)
	}
	e.advance(LeaseTTL - time.Second)
	e.s.poke()
	time.Sleep(100 * time.Millisecond)
	if l := e.live(); l.Queue.Lease == nil {
		t.Fatal("the sweep expired a lease that a heartbeat renewed")
	}
	e.advance(2 * time.Second)
	e.s.poke() // the timer that was set for the old expiry is replaced
	deadline := time.Now().Add(3 * time.Second)
	for e.live().Queue.Lease != nil && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	e.check("swept without a request", "200", want{http: "200", holder: "", state: "paused", ver: 3, sent: []string{"live.updated"}})
}

// BP-CONN-10: a holder that was away longer than the TTL and writes with its old lease gets the lease back (the
// same id, the queue playing again, If-Match not checked) when the queue is still live, nobody holds a lease on any of
// the user's queues and nobody else played it; otherwise 409 lease_lost.
func TestInterleaveHolderReturnsAfterExpiry(t *testing.T) {
	type c struct {
		name  string
		setup func(e *env, q, other string)
		in    PlaybackInput
		match int64 // If-Match: -1 none
		want  want
		then  func(e *env, q, lease string) // a further step
	}
	cases := []c{
		{name: "nobody else, stale If-Match", in: hb(100000), match: 2,
			want: want{http: "200", holder: "phone", state: "playing", ver: 4}},
		{name: "returns with a track change", in: PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), PositionMs: ptr(int64(5000))}, match: -1,
			want: want{http: "200", holder: "phone", state: "playing", ver: 5, idx: 1}},
		{name: "another device played it meanwhile",
			setup: func(e *env, q, other string) {
				if r := e.cmd("mac", CommandInput{Action: "play", Target: "here"}); r.Outcome != "play_here" {
					e.t.Fatalf("mac %+v", r)
				}
			},
			in: hb(100000), match: -1, want: want{http: "409 lease_lost", holder: "mac", state: "playing", ver: 4}},
		{name: "another queue of the user holds a lease",
			setup: func(e *env, q, other string) {
				if _, err := e.s.St.W.Exec("UPDATE queues SET lease_id = 'ls_other', lease_device = 'mac', lease_granted_at = ?, lease_expires_at = ? WHERE id = ?",
					e.s.Now().UnixMilli(), e.s.Now().Add(time.Minute).UnixMilli(), other); err != nil {
					e.t.Fatal(err)
				}
			},
			in: hb(100000), match: -1, want: want{http: "409 lease_lost", holder: "", state: "paused", ver: 3}},
		{name: "the queue is no longer live",
			setup: func(e *env, q, other string) { e.cmd("mac", CommandInput{Action: "new"}) },
			in:    hb(100000), match: -1, want: want{http: "409 lease_lost", holder: "", state: "paused", ver: 1},
			then: func(e *env, q, lease string) {
				if got, _ := e.s.Get(e.ctx, "u_1", "phone", q); got.Lease != nil || got.State != "paused" || got.Version != 3 {
					e.t.Fatalf("the old queue changed: %+v", got)
				}
			}},
		{name: "a restart forgot the expired lease",
			setup: func(e *env, q, other string) { e.s.mu.Lock(); e.s.expired = nil; e.s.mu.Unlock() },
			in:    hb(100000), match: -1, want: want{http: "409 lease_lost", holder: "", state: "paused", ver: 3}},
		{name: "another device edited the queue meanwhile",
			setup: func(e *env, q, other string) {
				if h := e.doEdit("mac", EditInput{Op: "append", SongIDs: []string{"so_4"}}); h != "200" {
					e.t.Fatal(h)
				}
			},
			// A write based on a version older than the edit is a version_conflict (contract §7.9.4); the retry
			// based on current gets the lease back.
			in: hb(100000), match: 3, want: want{http: "409 version_conflict", holder: "", state: "paused", ver: 4},
			then: retryOnCurrent},
		{name: "another device moved the place meanwhile (Segno applied)",
			setup: func(e *env, q, other string) {
				e.cmd("mac", CommandInput{Action: "seek", PositionMs: ptr(int64(1000))})
			},
			in: hb(100000), match: 3, want: want{http: "409 version_conflict", holder: "", state: "paused", ver: 4},
			then: retryOnCurrent},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.p.setOnline("phone", "mac", "pad")
			e.cmd("pad", CommandInput{Action: "load", SongIDs: &[]string{"so_5"}, Target: "here"}) // an older queue
			other := e.live().Queue.ID
			q, lease := e.away()
			if tc.setup != nil {
				tc.setup(e, q, other)
				e.p.take()
			}
			got, h := e.doWriteIfMatch("phone", q, lease, tc.match, tc.in)
			tc.want.loose = true // live.updated after the re-grant: TestInterleaveRegrantPublishesLiveUpdated
			e.check("the phone's write", h, tc.want)
			if h == "200" {
				if got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease {
					t.Fatalf("the lease came back with another id: %+v", got.Lease)
				}
				if tc.in.Kind == "heartbeat" && got.PositionMs != 100000 {
					t.Fatalf("the device's reported place does not count: %d", got.PositionMs)
				}
			}
			if tc.then != nil {
				tc.then(e, q, lease)
			}
		})
	}
}

// retryOnCurrent is the returning phone's write after a version_conflict, based on current (version 4): it gets the
// lease back.
func retryOnCurrent(e *env, q, lease string) {
	e.t.Helper()
	got, h := e.doWriteIfMatch("phone", q, lease, 4, hb(100000))
	e.check("the retry on current", h, want{http: "200", holder: "phone", state: "playing", ver: 5, sent: []string{"live.updated"}})
	if got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease {
		e.t.Fatalf("the lease came back with another id: %+v", got.Lease)
	}
}

// BP-CONN-10, the refusals that leave the way back open: a write by another device with the old lease id, and a write after
// the refusal that took nothing.
func TestInterleaveOtherDeviceCannotUseTheOldLease(t *testing.T) {
	e := newEnv(t)
	q, lease := e.away()
	_, h := e.doWrite("mac", q, lease, hb(1000))
	e.check("the mac with the phone's lease", h, want{http: "409 lease_lost", holder: "", state: "paused", ver: 3})
	_, h = e.doWrite("phone", q, lease, hb(100000))
	e.check("the phone itself", h, want{http: "200", holder: "phone", state: "playing", ver: 4, sent: []string{"live.updated"}})
}

// A pause ends the lease (§7.9.4): the paused phone's later write with that lease is lease_lost, never a lease return.
func TestInterleavePausedHolderReturns(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.advance(5 * time.Second)
	_, h := e.doWrite("phone", q, lease, pausedState())
	e.check("the phone pauses", h, want{http: "200", holder: "", state: "paused", ver: 3, sent: []string{"live.updated"}})
	e.p.setOnline("mac", "pad")
	e.advance(LeaseTTL + time.Second)
	e.s.ExpireDue(e.ctx)
	e.check("nothing to expire", "200", want{http: "200", holder: "", state: "paused", ver: 3})
	_, h = e.doWrite("phone", q, lease, hb(5000))
	e.check("it comes back", h, want{http: "409 lease_lost", holder: "", state: "paused", ver: 3})
}

// The lease coming back is a lease grant, so Segno tells everyone with live.updated (§7.9.3: after every lease
// grant): the Mac must not go on showing "paused, nobody holds it" while the phone plays.
func TestInterleaveRegrantPublishesLiveUpdated(t *testing.T) {
	e := newEnv(t)
	q, lease := e.away()
	_, h := e.doWrite("phone", q, lease, hb(100000))
	sent := summary(e.p.take())
	if h != "200" || len(sent) != 1 || sent[0] != "live.updated" {
		t.Fatalf("%s %v", h, sent)
	}
}

// BP-CONN-10 against expiry: a heartbeat that reaches Segno just after the lease is due (just past expiresAt;
// the sweep has not run yet). The holder is online; the expiry sends it no stop and remembers its lease
// (BP-CONN-23), so the write's own expiry is followed by the re-grant
// in the same write: 200, the phone holds the lease again and the queue plays (version 2 → 3 expiry → 4 re-grant).
func TestInterleaveLateHeartbeatOfOnlineHolder(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.advance(LeaseTTL + time.Millisecond)
	got, h := e.doWrite("phone", q, lease, hb(70001))
	e.check("the late heartbeat", h, want{http: "200", holder: "phone", state: "playing", ver: 4, sent: []string{"live.updated"}})
	if got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease {
		t.Fatalf("the lease came back with another id: %+v", got.Lease)
	}
}

// A routed play to the phone that paused (its lease ended with the pause, §7.9.4) grants it a fresh lease with the
// command; the old lease id is lost.
func TestInterleaveRoutedPlayToPausedHolder(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.advance(5 * time.Second)
	e.doWrite("phone", q, lease, pausedState())
	e.p.take()
	e.advance(30 * time.Second)
	res, h := e.doCmd("pad", CommandInput{Action: "play", CommandID: "c_play"})
	if res.Outcome != "sent" {
		t.Fatalf("outcome %s", res.Outcome)
	}
	play := find(e.p.peek(), "phone", "queue.command", "play")
	if play == nil || leaseOf(play) == "" || leaseOf(play) == lease {
		t.Fatalf("the command must carry a fresh lease: %v", play)
	}
	e.check("routed play", h, want{http: "202", holder: "phone", state: "paused", ver: 4, sent: []string{"phone<-play", "live.updated"}})
	_, h = e.doWrite("phone", q, lease, hb(5000))
	e.check("the old lease id", h, want{http: "409 lease_lost", holder: "phone", state: "paused", ver: 4})
	_, h = e.doWrite("phone", q, leaseOf(play), PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(5000)), CommandID: "c_play"})
	e.check("the fresh lease", h, want{http: "200", holder: "phone", state: "playing", ver: 5, sent: []string{"pad<-command.done", "live.updated"}})
}

// Switch to the queue that is live already, without index or position, is a play: a playing holder keeps its place
// and is sent nothing it must reload; with an index it is a load of that place.
func TestInterleaveSwitchToTheLiveQueue(t *testing.T) {
	e := newEnv(t)
	q, _ := e.start()
	e.advance(20 * time.Second)
	_, h := e.doCmd("mac", CommandInput{Action: "switch", QueueID: q})
	e.check("switch to the live, playing queue", h, want{http: "202", holder: "phone", state: "playing", ver: 2, sent: []string{"phone<-play"}})
	if p := e.live().Queue; p.PositionMs < 20000 && p.PositionMsAt < 20000 {
		t.Fatalf("the live place went back: %d", p.PositionMs)
	}
	_, h = e.doCmd("mac", CommandInput{Action: "switch", QueueID: q, Index: ptr(2)})
	e.check("with an index", h, want{http: "202", holder: "phone", state: "playing", ver: 4, idx: 2,
		sent: []string{"phone<-load", "live.updated"}})
}

// The online holder is told of every change of its queue by someone else or by itself: queue.command
// items with the new version, so its next write is based on it; a write based on an older version is refused with
// version_conflict; after an edit while it is away, the same.
func TestInterleaveHolderLearnsEveryChange(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	h := e.doEdit("phone", EditInput{Op: "append", SongIDs: []string{"so_4"}})
	e.check("the phone's own append", h, want{http: "200", holder: "phone", state: "playing", ver: 3, sent: []string{"phone<-items", "live.updated"}})
	_, h = e.doWriteIfMatch("phone", q, lease, 2, hb(1000))
	e.check("a write on the old version", h, want{http: "409 version_conflict", holder: "phone", state: "playing", ver: 3})
	_, h = e.doWriteIfMatch("phone", q, lease, 3, hb(1000))
	e.check("a write on the new version", h, want{http: "200", holder: "phone", state: "playing", ver: 3})

	e.cmd("mac", CommandInput{Action: "shuffle", On: ptr(true)})
	e.check("the mac shuffles", "202", want{http: "202", holder: "phone", state: "playing", ver: 4, sent: []string{"phone<-items", "live.updated"}})
	e.cmd("phone", CommandInput{Action: "repeat", Mode: "all"})
	e.check("the phone sets repeat", "202", want{http: "202", holder: "phone", state: "playing", ver: 5, sent: []string{"phone<-items", "live.updated"}})
	h = e.doEdit("mac", EditInput{Op: "playNext", SongIDs: []string{"so_6"}})
	e.check("the mac queues a song next", h, want{http: "200", holder: "phone", state: "playing", ver: 6, sent: []string{"phone<-items", "live.updated"}})

	e.p.setOnline("mac", "pad") // the phone loses its connection
	h = e.doEdit("mac", EditInput{Op: "remove", From: ptr(3), Count: ptr(1)})
	e.check("an edit while the phone is away", h, want{http: "200", holder: "phone", state: "playing", ver: 7, sent: []string{"live.updated"}})
	_, h = e.doWriteIfMatch("phone", q, lease, 6, hb(2000))
	e.check("its next write is refused with the current queue", h, want{http: "409 version_conflict", holder: "phone", state: "playing", ver: 7})
}

// Every live.updated goes out in the order of the states it carries even when many writes race: the versions in publish
// order never go back.
func TestInterleaveConcurrentLiveUpdatedOrder(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.p.setOnline("mac", "pad") // the phone is away: every seek is applied by Segno, one version each
	var wg sync.WaitGroup
	for i := 1; i <= 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			dev := "mac"
			if i%2 == 0 {
				dev = "pad"
			}
			e.s.Command(e.ctx, "u_1", dev, CommandInput{Action: "seek", PositionMs: ptr(int64(i * 1000))})
		}(i)
	}
	wg.Wait()
	var versions []int64
	for _, x := range e.p.take() {
		if l, ok := x.data.(*Live); ok && x.typ == "live.updated" && l.Queue != nil {
			versions = append(versions, l.Queue.Version)
		}
	}
	if len(versions) < 12 {
		t.Fatalf("%d live.updated for 12 writes: %v", len(versions), versions)
	}
	for i := 1; i < len(versions); i++ {
		if versions[i] < versions[i-1] {
			t.Fatalf("live.updated went back in time: %v", versions)
		}
	}
	if last := versions[len(versions)-1]; last != 14 {
		t.Fatalf("final version %d, want 14 (2 + 12 seeks)", last)
	}
}

// Reconnect with replayed commands (§7.9.8, §7.9.9): a command is valid for 5 s (CommandTTL, 1 s less than the result timeout), so
// one that a reconnecting device is replayed after the sender heard no_answer is already expired and the device
// ignores it; Segno never applies it by itself. A replayed takeover that a buggy client acts on is lease_lost.
func TestInterleaveReplayedCommandsAfterReconnect(t *testing.T) {
	shortTimeout(t, 200*time.Millisecond)
	e := newEnv(t)
	q, lease := e.start()
	e.advance(10 * time.Second)
	_, h := e.doWrite("phone", q, lease, hb(10000))
	e.check("phone heartbeat", h, want{http: "200", holder: "phone", state: "playing", ver: 2})
	sentAt := e.now

	// The pad seeks; the phone's connection drops before it reads the command.
	_, h = e.doCmd("pad", CommandInput{Action: "seek", PositionMs: ptr(int64(90000)), CommandID: "c_seek"})
	seek := find(e.p.peek(), "phone", "queue.command", "seek")
	e.check("seek sent to the phone", h, want{http: "202", holder: "phone", state: "playing", ver: 2, sent: []string{"phone<-seek"}})
	e.p.setOnline("mac", "pad")
	e.drop("phone")
	e.p.take()
	if ok, reason, _ := e.s.WaitCommand(e.ctx, "u_1", "c_seek", 2*time.Second); ok || reason != "no_answer" {
		t.Fatalf("result %v %q", ok, reason)
	}
	e.check("no answer", "202", want{http: "202", holder: "phone", state: "playing", ver: 2, sent: []string{"pad<-command.failed:no_answer"}})
	e.advance(6 * time.Second)

	// The phone is back and is replayed the command: it carries the expiry the client checks against serverTime.
	exp, err := time.Parse("2006-01-02T15:04:05.000Z", seek["expiresAt"].(string))
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(sentAt.Add(CommandTTL)) || exp.After(e.now) {
		t.Fatalf("expiresAt %v: sent at %v, replayed at %v (a replay must find it expired)", exp, sentAt, e.now)
	}
	e.p.setOnline("phone", "mac", "pad")
	e.reconnect("phone")
	e.check("the phone reconnects", "200", want{http: "200", holder: "phone", state: "playing", ver: 2, sent: []string{"live.updated"}})
	if q := e.live().Queue; q.PositionMs != 10000 {
		t.Fatalf("Segno applied the expired seek: %d", q.PositionMs)
	}
	_, h = e.doWrite("phone", q, lease, hb(16000))
	e.check("the phone plays on", h, want{http: "200", holder: "phone", state: "playing", ver: 2})

	// A takeover that timed out is replayed to the Mac, which (wrongly) acts on it: its lease is dead.
	nl, cmd := e.pendingTakeover("pad")
	if ok, reason, _ := e.s.WaitCommand(e.ctx, "u_1", cmd, 2*time.Second); ok || reason != "no_answer" {
		t.Fatalf("takeover result %v %q", ok, reason)
	}
	e.p.take()
	_, h = e.doWrite("mac", q, nl, PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(int64(0)), CommandID: cmd})
	e.check("a replayed takeover acted on", h, want{http: "409 lease_lost", holder: "phone", state: "playing", ver: 2})
}
