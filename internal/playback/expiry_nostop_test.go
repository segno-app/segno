package playback

import (
	"testing"
	"time"
)

// BP-CONN-23: lease expiry never sends stop. A phone that loses Wi-Fi for ~40 s while playing, whose push socket comes
// back but whose renewal arrives after expiresAt, keeps playing. An expiry pauses the queue (lastPlayer
// dropped, version +1, live.updated) but stops nobody, and the
// expired lease is remembered for an online holder as for an away one (BP-CONN-10): its late write with the old lease
// gets the lease back under the re-grant conditions. A device that may still play locally without a lease is stopped
// when Segno grants a lease to another device (stop with the grant's reason and its old leaseId, new_queue for a grant
// on another queue). The end-of-queue revert's stop {expired} is a different case and stays
// (TestEndOfQueueNoAnswerReverts).

// expiredOnline has the phone play so_1..so_3 with every device online (version 2) and lets its lease run out on the
// sweep 71 s later while the phone stays online: version 3, paused at 71 s. The events up to the sweep are returned.
func (e *env) expiredOnline() (q, lease string, ev []pushed) {
	e.t.Helper()
	q, lease = e.start()
	e.advance(LeaseTTL + time.Second)
	e.expire()
	return q, lease, e.p.take()
}

// noStop marks the test failed (and goes on) when any device was sent queue.command stop.
func noStop(t *testing.T, step string, ev []pushed) {
	t.Helper()
	for _, x := range ev {
		if m, _ := x.data.(map[string]any); x.typ == "queue.command" && m != nil && m["action"] == "stop" {
			t.Errorf("%s: stop sent to %s: %v", step, x.device, m["args"])
		}
	}
}

// (a) An online playing holder's lease expires on the sweep: nobody is stopped, live.updated goes out, the phone is
// the dropped last player, the queue paused at the extrapolated place with no lease. Its late heartbeat with the old
// lease: 200, the same lease id, the queue playing again, version stepped, queue.updated and live.updated.
func TestExpiryNoStopOnlineHolderReturns(t *testing.T) {
	e := newEnv(t)
	q, lease, ev := e.expiredOnline()
	noStop(t, "the sweep", ev)
	if !has(ev, "live.updated") || !has(ev, "queue.updated") {
		t.Fatalf("the expiry published %v", summary(ev))
	}
	e.lastPlayerIs("expired", "phone", "dropped", e.at())
	if l := e.live(); l.Queue.Lease != nil || l.Queue.State != "paused" || l.Queue.Version != 3 || l.Queue.PositionMs != 71000 {
		t.Fatalf("after the expiry: lease %+v %s v%d at %d", l.Queue.Lease, l.Queue.State, l.Queue.Version, l.Queue.PositionMs)
	}

	e.advance(5 * time.Second)
	got, h := e.doWrite("phone", q, lease, hb(76000))
	if h != "200" || got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease || got.Lease.DeviceID != "phone" ||
		got.State != "playing" || got.Version != 4 {
		t.Fatalf("the late heartbeat: %s %+v", h, got)
	}
	ev = e.p.take()
	noStop(t, "the late heartbeat", ev)
	if !has(ev, "live.updated") || !has(ev, "queue.updated") {
		t.Fatalf("the re-grant published %v", summary(ev))
	}
	if lp := e.live().LastPlayer; lp == nil || lp.DeviceID != "phone" || lp.State != "playing" {
		t.Fatalf("lastPlayer after the re-grant: %+v", lp)
	}
}

// (b) The same late heartbeat before the sweep ran: the write's own expiry, then the re-grant in the same write (version
// 2 → 3 → 4), with If-Match naming the version before the expiry (BP-CONN-10). The sweep after it has nothing to do.
func TestExpiryNoStopLateHeartbeatBeforeSweep(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.advance(LeaseTTL + time.Second)
	got, h := e.doWriteIfMatch("phone", q, lease, 2, hb(71000))
	if h != "200" || got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease || got.State != "playing" || got.Version != 4 {
		t.Fatalf("the late heartbeat before the sweep: %s %+v", h, got)
	}
	ev := e.p.take()
	noStop(t, "the late heartbeat", ev)
	if !has(ev, "live.updated") || !has(ev, "queue.updated") {
		t.Fatalf("published %v", summary(ev))
	}
	e.expire()
	e.check("the sweep after it", "200", want{http: "200", holder: "phone", state: "playing", ver: 4})
}

// (c) The re-grant conditions are the existing ones for an online holder too: when another device played the queue,
// another lease of the user runs, the queue is no longer live, or a transfer is pending, the late write gets 409
// lease_lost and the phone does not hold the lease.
func TestExpiryNoStopOnlineHolderRefused(t *testing.T) {
	cases := []struct {
		name  string
		setup func(e *env, q, other string)
	}{
		{name: "the mac played it meanwhile", setup: func(e *env, q, other string) {
			if r := e.cmd("mac", CommandInput{Action: "play", Target: "here"}); r.Outcome != "play_here" {
				e.t.Fatalf("mac %+v", r)
			}
		}},
		{name: "another queue of the user holds a lease", setup: func(e *env, q, other string) {
			if _, err := e.s.St.W.Exec("UPDATE queues SET lease_id = 'ls_other', lease_device = 'mac', lease_granted_at = ?, lease_expires_at = ? WHERE id = ?",
				e.s.Now().UnixMilli(), e.s.Now().Add(time.Minute).UnixMilli(), other); err != nil {
				e.t.Fatal(err)
			}
		}},
		{name: "the queue is no longer live", setup: func(e *env, q, other string) {
			e.cmd("mac", CommandInput{Action: "new"})
		}},
		{name: "a transfer to the pad is pending", setup: func(e *env, q, other string) {
			if res, h := e.doTransfer("mac", "pad", "c_t"); h != "202" || res.Outcome != "sent" {
				e.t.Fatalf("transfer %s %+v", h, res)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.p.setOnline("phone", "mac", "pad")
			e.cmd("pad", CommandInput{Action: "load", SongIDs: &[]string{"so_5"}, Target: "here"}) // an older queue
			other := e.live().Queue.ID
			q, lease, _ := e.expiredOnline()
			tc.setup(e, q, other)
			e.p.take()
			if _, h := e.doWrite("phone", q, lease, hb(80000)); h != "409 lease_lost" {
				t.Fatalf("the phone's late heartbeat: %s", h)
			}
			if got, err := e.s.Get(e.ctx, "u_1", "phone", q); err != nil || (got.Lease != nil && got.Lease.DeviceID == "phone") {
				t.Fatalf("the phone holds the queue after lease_lost: %+v %v", got, err)
			}
		})
	}
}

// (d) Lead's decision: an online holder whose lease expired may still play locally, so the next grant to another
// device sends it stop with the grant's reason (new_queue for a grant on another queue) and args.leaseId = its
// expired lease, once (the remembered lease is forgotten). An offline one gets nothing (on return: lease_lost), and a
// grant to the phone itself sends it no stop.
func TestExpiryNoStopGrantElsewhereStopsExpiredHolder(t *testing.T) {
	grants := []struct {
		name, reason string
		grant        func(e *env)
	}{
		{"play here on the Mac", "resumed_elsewhere", func(e *env) { e.cmd("mac", CommandInput{Action: "play", Target: "here"}) }},
		{"load here on the Mac (another queue)", "new_queue", func(e *env) {
			e.cmd("mac", CommandInput{Action: "load", SongIDs: &[]string{"so_4"}, Target: "here"})
		}},
		{"transfer to the Mac itself", "transferred", func(e *env) {
			if _, h := e.doTransfer("mac", "mac", "c_t"); h != "202" {
				e.t.Fatalf("transfer here %s", h)
			}
		}},
	}
	for _, g := range grants {
		t.Run(g.name, func(t *testing.T) {
			e := newEnv(t)
			_, lease, ev := e.expiredOnline()
			noStop(t, "the sweep", ev)
			g.grant(e)
			s := find(e.p.take(), "phone", "queue.command", "stop")
			if s == nil {
				t.Fatal("no stop to the online phone whose lease expired")
			}
			if args := s["args"].(map[string]any); args["reason"] != g.reason || args["leaseId"] != lease {
				t.Fatalf("stop args %v, want reason %s and the expired leaseId %s", args, g.reason, lease)
			}
			// Forgotten: the next grant elsewhere stops the Mac (its own lease), not the phone again.
			e.cmd("pad", CommandInput{Action: "play", Target: "here"})
			if s := find(e.p.take(), "phone", "queue.command", "stop"); s != nil {
				t.Fatalf("a second stop to the phone: %v", s["args"])
			}
		})
	}
	t.Run("offline at expiry and at the grant", func(t *testing.T) {
		e := newEnv(t)
		q, lease := e.start()
		e.p.setOnline("mac", "pad")
		e.advance(LeaseTTL + time.Second)
		e.expire()
		e.cmd("mac", CommandInput{Action: "play", Target: "here"})
		if s := find(e.p.take(), "phone", "queue.command", "stop"); s != nil {
			t.Fatalf("stop to the offline phone: %v", s["args"])
		}
		e.p.setOnline("phone", "mac", "pad")
		if _, h := e.doWrite("phone", q, lease, hb(80000)); h != "409 lease_lost" {
			t.Fatalf("the returning phone: %s", h)
		}
	})
	t.Run("away at expiry, online again at the grant", func(t *testing.T) {
		e := newEnv(t)
		_, lease := e.start()
		e.p.setOnline("mac", "pad")
		e.advance(LeaseTTL + time.Second)
		e.expire()
		e.p.setOnline("phone", "mac", "pad") // its socket is back, its write is not yet
		e.p.take()
		e.cmd("mac", CommandInput{Action: "play", Target: "here"})
		s := find(e.p.take(), "phone", "queue.command", "stop")
		if s == nil || s["args"].(map[string]any)["reason"] != "resumed_elsewhere" || s["args"].(map[string]any)["leaseId"] != lease {
			t.Fatalf("stop to the phone online again: %v", s)
		}
	})
	t.Run("a grant to the phone itself", func(t *testing.T) {
		e := newEnv(t)
		_, _, _ = e.expiredOnline()
		if r := e.cmd("phone", CommandInput{Action: "play", Target: "here"}); r.Outcome != "play_here" || r.Lease == nil {
			t.Fatalf("phone play here: %+v", r)
		}
		noStop(t, "play here on the phone", e.p.take())
	})
}

// (e) The Play rule is unchanged (BP-CONN-01, §7.9.7): an online phone dropped by the expiry (and not stopped) is the
// play target inside the resume window; the Mac's Play is routed to it with a lease, and the phone is sent no stop on
// the way.
func TestExpiryNoStopPlayRoutedToDroppedHolder(t *testing.T) {
	e := newEnv(t)
	q, _, ev := e.expiredOnline()
	noStop(t, "the sweep", ev)
	e.advance(time.Minute)
	if l := e.live(); l.PlayTarget.DeviceID == nil || *l.PlayTarget.DeviceID != "phone" {
		t.Fatalf("play target %+v", l.PlayTarget)
	}
	p := e.cmd("mac", CommandInput{Action: "play", CommandID: "c_play"})
	ev = e.p.take()
	play := find(ev, "phone", "queue.command", "play")
	if p.Outcome != "sent" || p.Target == nil || p.Target.DeviceID != "phone" || play == nil || leaseOf(play) == "" {
		t.Fatalf("Play by the Mac: %+v %v", p, summary(ev))
	}
	noStop(t, "the routed play", ev)
	if _, h := e.doWrite("phone", q, leaseOf(play), PlaybackInput{Kind: "state", State: ptr("playing"), CommandID: "c_play"}); h != "200" {
		t.Fatalf("the phone starts with the play's lease: %s", h)
	}
}

// BP-CONN-23: grants and other ends forget remembered expired leases (§7.9.4), and play credit across an expiry.

// stopsTo is the args of every queue.command stop sent to device.
func stopsTo(ev []pushed, device string) []map[string]any {
	var out []map[string]any
	for _, x := range ev {
		if m, _ := x.data.(map[string]any); x.device == device && x.typ == "queue.command" && m != nil && m["action"] == "stop" {
			out = append(out, m["args"].(map[string]any))
		}
	}
	return out
}

// oneStop fails the test unless device was sent exactly one stop, with reason and args.leaseId = lease.
func oneStop(t *testing.T, step string, ev []pushed, device, reason, lease string) {
	t.Helper()
	s := stopsTo(ev, device)
	if len(s) != 1 || s[0]["reason"] != reason || s[0]["leaseId"] != lease {
		t.Fatalf("%s: stops to the %s %v, want exactly one {%s %s}", step, device, s, reason, lease)
	}
}

// remembered reports whether Segno still remembers an expired lease on queue q (BP-CONN-23).
func (e *env) remembered(q string) bool {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	_, ok := e.s.expired[q]
	return ok
}

// A grant forgets every remembered expired lease of the user, the grantee's own too. The
// phone's L1 expires (online), the phone gets L2 (a routed Play from the Mac, or play here on the phone), then the
// Mac plays here: the phone gets one stop, naming L2, not a second one naming L1.
func TestExpiryGrantForgetsGranteesOwnExpiredLease(t *testing.T) {
	again := []struct {
		name string
		l2   func(e *env, q string) string
	}{
		{"a routed Play from the Mac", func(e *env, q string) string {
			e.advance(time.Minute)
			p := e.cmd("mac", CommandInput{Action: "play", CommandID: "c_play"})
			play := find(e.p.take(), "phone", "queue.command", "play")
			if p.Outcome != "sent" || play == nil || leaseOf(play) == "" {
				e.t.Fatalf("Play by the Mac: %+v", p)
			}
			if _, h := e.doWrite("phone", q, leaseOf(play), PlaybackInput{Kind: "state", State: ptr("playing"), CommandID: "c_play"}); h != "200" {
				e.t.Fatalf("the phone starts with L2: %s", h)
			}
			return leaseOf(play)
		}},
		{"play here on the phone", func(e *env, q string) string {
			r := e.cmd("phone", CommandInput{Action: "play", Target: "here"})
			if r.Outcome != "play_here" || r.Lease == nil || r.Lease.LeaseID == nil {
				e.t.Fatalf("phone play here: %+v", r)
			}
			return *r.Lease.LeaseID
		}},
	}
	for _, a := range again {
		t.Run(a.name, func(t *testing.T) {
			e := newEnv(t)
			q, l1, _ := e.expiredOnline()
			l2 := a.l2(e, q)
			if l2 == l1 {
				t.Fatalf("L2 is the expired lease %s", l1)
			}
			e.p.take()
			e.cmd("mac", CommandInput{Action: "play", Target: "here"})
			oneStop(t, "the Mac plays here", e.p.take(), "phone", "resumed_elsewhere", l2)
		})
	}
}

// After its own release: the phone's L1 expires, the phone plays again with L2 and releases it (paused or stopped), so the queue is
// live, paused, unleased and played by the phone: a late write with L1 (no If-Match) gets 409 lease_lost, the queue
// stays paused.
func TestExpiryOldLeaseAfterOwnReleaseIsLost(t *testing.T) {
	for _, st := range []string{"paused", "stopped"} {
		t.Run(st+" with release", func(t *testing.T) {
			e := newEnv(t)
			q, l1, _ := e.expiredOnline()
			r := e.cmd("phone", CommandInput{Action: "play", Target: "here"})
			if r.Outcome != "play_here" || r.Lease == nil || r.Lease.LeaseID == nil {
				t.Fatalf("phone play here: %+v", r)
			}
			e.advance(10 * time.Second)
			if _, h := e.doWrite("phone", q, *r.Lease.LeaseID, PlaybackInput{Kind: "state", State: ptr(st), Release: true}); h != "200" {
				t.Fatalf("release: %s", h)
			}
			l := e.live()
			if l.Queue.Lease != nil || l.Queue.State != st || l.Queue.PlayedBy == nil || l.Queue.PlayedBy.DeviceID != "phone" {
				t.Fatalf("after the release: lease %+v %s playedBy %+v", l.Queue.Lease, l.Queue.State, l.Queue.PlayedBy)
			}
			e.advance(5 * time.Second)
			if _, h := e.doWrite("phone", q, l1, hb(80000)); h != "409 lease_lost" {
				t.Fatalf("a late write with the old L1: %s, want 409 lease_lost", h)
			}
			if l := e.live(); l.Queue.Lease != nil || l.Queue.State != st {
				t.Fatalf("after the L1 write: lease %+v %s", l.Queue.Lease, l.Queue.State)
			}
		})
	}
}

// Offline: an offline phone's L1 expires, the Mac plays here (no stop: offline) and that grant forgets L1 too. Back
// online the phone gets lease_lost on its heartbeat; when the pad plays here later, the phone is sent no stop.
func TestExpiryGrantForgetsOfflineExpiredLease(t *testing.T) {
	e := newEnv(t)
	q, l1 := e.start()
	e.p.setOnline("mac", "pad")
	e.advance(LeaseTTL + time.Second)
	e.expire()
	e.cmd("mac", CommandInput{Action: "play", Target: "here"})
	if s := stopsTo(e.p.take(), "phone"); len(s) != 0 {
		t.Fatalf("stop to the offline phone: %v", s)
	}
	if e.remembered(q) {
		t.Errorf("the Mac's grant left the offline phone's expired lease remembered")
	}
	e.p.setOnline("phone", "mac", "pad")
	if _, h := e.doWrite("phone", q, l1, hb(80000)); h != "409 lease_lost" {
		t.Fatalf("the returning phone: %s", h)
	}
	e.p.take()
	e.cmd("pad", CommandInput{Action: "play", Target: "here"})
	ev := e.p.take()
	if s := stopsTo(ev, "phone"); len(s) != 0 {
		t.Fatalf("the pad's play here stopped the phone: %v", s)
	}
	if len(stopsTo(ev, "mac")) != 1 {
		t.Fatalf("the Mac (the holder) was not stopped: %v", summary(ev))
	}
}

// Other ends (§7.9.4): wherever Segno stops a lease holder, it also ends a remembered expired lease that the action makes
// impossible to restore: the online device gets the same stop with args.leaseId = the expired lease, and the memory is
// forgotten (online or offline). The actor is not excluded. Afterwards the old lease gets no re-grant.
func TestExpiryActionsEndExpiredLease(t *testing.T) {
	paths := []struct {
		name, reason string
		before       func(e *env) string // runs before the phone plays; returns a value for act
		act          func(e *env, q, arg string)
	}{
		{name: "new from the Mac", reason: "new_queue", act: func(e *env, q, _ string) { e.cmd("mac", CommandInput{Action: "new"}) }},
		{name: "new from the phone itself", reason: "new_queue", act: func(e *env, q, _ string) { e.cmd("phone", CommandInput{Action: "new"}) }},
		{name: "switch to an empty queue", reason: "new_queue",
			before: func(e *env) string {
				e.p.setOnline("phone", "mac", "pad")
				return e.cmd("mac", CommandInput{Action: "new"}).QueueID
			},
			act: func(e *env, q, empty string) {
				if r := e.cmd("mac", CommandInput{Action: "switch", QueueID: empty}); r.Outcome != "applied" || r.QueueID != empty {
					e.t.Fatalf("switch: %+v", r)
				}
			}},
		{name: "a load nobody plays (no_player)", reason: "new_queue", act: func(e *env, q, _ string) {
			// The last player is the pad, away, so nobody is the play target and the web cannot play (no_player, §7.9.7).
			if _, err := e.s.St.W.Exec("UPDATE live_state SET last_player = 'pad' WHERE user_id = 'u_1'"); err != nil {
				e.t.Fatal(err)
			}
			e.p.mu.Lock()
			delete(e.p.online, "pad") // the phone stays as it is (online, or offline in the offline variant)
			e.p.mu.Unlock()
			if _, h := e.doCmd("admin-web", CommandInput{Action: "load", SongIDs: &[]string{"so_5", "so_6"}}); h != "409 no_player" {
				e.t.Fatalf("web load: %s", h)
			}
			if l := e.live(); l.LiveQueueID == nil || *l.LiveQueueID == q {
				e.t.Fatal("the load did not commit a new live queue")
			}
		}},
		{name: "ReleaseDevice of the phone", reason: "signed_out", act: func(e *env, q, _ string) {
			if err := e.s.ReleaseDevice(e.ctx, "phone"); err != nil {
				e.t.Fatal(err)
			}
		}},
		{name: "deleting the queue", reason: "queue_deleted", act: func(e *env, q, _ string) {
			if err := e.s.Delete(e.ctx, "u_1", "mac", q, 3, false); err != nil {
				e.t.Fatal(err)
			}
		}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			e := newEnv(t)
			arg := ""
			if p.before != nil {
				arg = p.before(e)
			}
			q, lease, ev := e.expiredOnline()
			noStop(t, "the sweep", ev)
			p.act(e, q, arg)
			oneStop(t, p.name, e.p.take(), "phone", p.reason, lease)
			if e.remembered(q) {
				t.Errorf("the expired lease is still remembered")
			}
			if _, h := e.doWrite("phone", q, lease, hb(80000)); h == "200" {
				t.Fatalf("the old lease was granted again after %s", p.name)
			}
		})
		t.Run(p.name+", phone offline", func(t *testing.T) {
			e := newEnv(t)
			arg := ""
			if p.before != nil {
				arg = p.before(e)
			}
			q, lease := e.start()
			e.p.setOnline("mac", "pad")
			e.advance(LeaseTTL + time.Second)
			e.expire()
			e.p.take()
			p.act(e, q, arg)
			if s := stopsTo(e.p.take(), "phone"); len(s) != 0 {
				t.Fatalf("stop to the offline phone: %v", s)
			}
			if e.remembered(q) {
				t.Errorf("the expired lease is still remembered")
			}
			e.p.setOnline("phone", "mac", "pad")
			if _, h := e.doWrite("phone", q, lease, hb(80000)); h == "200" {
				t.Fatalf("the returning phone got its old lease again after %s", p.name)
			}
		})
	}
}

// A grant elsewhere in the same write as the expiry (no sweep before it): the phone's lease is due but not
// swept, the Mac plays here, the phone gets exactly one stop {resumed_elsewhere} naming the old lease.
func TestExpiryGrantInTheExpiringWrite(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.advance(LeaseTTL + time.Second)
	if got, _ := e.s.Get(e.ctx, "u_1", "phone", q); got.Lease == nil || got.Lease.DeviceID != "phone" {
		t.Fatalf("swept already: %+v", got.Lease)
	}
	e.cmd("mac", CommandInput{Action: "play", Target: "here"})
	oneStop(t, "the Mac plays here", e.p.take(), "phone", "resumed_elsewhere", lease)
}

// livePlay is the count of live plays and the played_ms of the last one.
func livePlay(e *env) (n int, ms int64) {
	e.s.St.R.QueryRow("SELECT count(*), coalesce(max(played_ms), 0) FROM plays WHERE source = 'live'").Scan(&n, &ms)
	return
}

// Counting across an expiry (§7.9.4): play credit across an expiry whose lease comes back. so_1 is 600 s (a play at 4:00), on al_1 with
// so_2 and so_7. The phone heartbeats at 30 s, loses Wi-Fi, its lease expires (on the sweep at 101 s, or in its own
// late write); its heartbeat at 110 s with position 110000 restores the lease and credits the outage (80 s: the
// position moved, within the time elapsed + slack), as if there had been no expiry. Heartbeats every 30 s after it: at
// 230 s no play yet, at 260 s exactly one, with 260 s played.
func TestExpiryCreditAcrossRegrant(t *testing.T) {
	for _, how := range []string{"the sweep, then the late heartbeat", "the late heartbeat before the sweep", "the sweep's settle after the regrant"} {
		t.Run(how, func(t *testing.T) {
			e := newEnv(t)
			e.withCatalog()
			e.s.St.W.Exec("UPDATE songs SET duration_ms = 600000 WHERE id = 'so_1'")
			e.p.setOnline("phone", "mac", "pad")
			r, lease := e.playing("phone", "so_1", "so_2", "so_7")
			q := r.QueueID
			e.hb("phone", q, lease, 30000) // 30 s
			var late events
			switch how {
			case "the late heartbeat before the sweep":
				e.advance(80 * time.Second)
			case "the sweep, then the late heartbeat":
				e.advance(71 * time.Second)
				e.expire()
				e.advance(9 * time.Second)
			case "the sweep's settle after the regrant":
				// The race: the sweep commits, the regrant's write is tracked, and only then does the sweep's settle
				// (its after-work) run. Built deterministically by taking the settle the sweep makes (settleLater on
				// the due row at the sweep's time) and running it again after the regrant's tracking.
				e.advance(71 * time.Second)
				row, err := load(e.ctx, e.s.St.R, "u_1", q)
				if err != nil {
					t.Fatal(err)
				}
				e.s.settleLater(&late, row, e.s.Now().UnixMilli())
				e.expire()
				e.advance(9 * time.Second)
			}
			got, h := e.doWrite("phone", q, lease, hb(110000)) // 110 s
			if h != "200" || got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != lease || got.State != "playing" {
				t.Fatalf("the late heartbeat: %s %+v", h, got)
			}
			for _, f := range late.after {
				f(e.ctx)
			}
			if len(late.after) > 0 {
				e.s.mu.Lock()
				tr := e.s.tracks[q]
				e.s.mu.Unlock()
				if tr == nil || !tr.playing {
					t.Fatalf("the sweep's late settle stopped the regranted tracking: %+v", tr)
				}
			}
			e.hear("phone", q, lease, 110000, 230000)
			if n, _ := livePlay(e); n != 0 {
				t.Fatalf("230 s of 600 s: %d plays", n)
			}
			e.hb("phone", q, lease, 260000)
			if n, ms := livePlay(e); n != 1 || ms != 260000 {
				t.Fatalf("260 s heard across the outage: %d plays, played_ms %d; want 1 and 260000", n, ms)
			}
			e.step(q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), PositionMs: ptr(int64(260000))})
			if got := e.albumResume("al_1"); got != "so_1@260000" {
				t.Fatalf("album point %q, want so_1@260000", got)
			}
		})
	}
}

// A lease that expires and never comes back credits nothing. A 60 s song heard to 0:01, the phone
// away, its lease expires; the Mac plays the queue here 2 h later (settling the tracking): no play.
func TestExpiryNoReturnNoCredit(t *testing.T) {
	e := newEnv(t)
	e.s.St.W.Exec("UPDATE songs SET duration_ms = 60000 WHERE id = 'so_1'")
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.advance(time.Second)
	if _, h := e.doWrite("phone", r.QueueID, lease, hb(1000)); h != "200" {
		t.Fatal(h)
	}
	e.p.setOnline("mac")
	e.advance(2 * time.Hour)
	e.expire()
	e.cmd("mac", CommandInput{Action: "play", Target: "here"})
	if n, _ := livePlay(e); n != 0 {
		t.Fatalf("a 60 s song heard to 0:01, its lease expired and never came back: %d plays", n)
	}
}

// A holder's heartbeat records it as the queue's player (playedBy) when it was not, so a transfer
// confirmed only by heartbeats can get its lease back after an outage. The phone plays, a transfer to the Mac, the
// Mac confirms with a heartbeat carrying Segno-Command and only heartbeats after it; its lease expires (online, no
// stop); its late heartbeat with the old lease: 200 and the lease back.
func TestExpiryHeartbeatRecordsPlayedBy(t *testing.T) {
	e := newEnv(t)
	q, _ := e.start()
	nl, cmd := e.pendingTakeover("phone")
	e.p.take()
	e.advance(time.Second)
	if _, h := e.doWrite("mac", q, nl, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(1000)), CommandID: cmd}); h != "200" {
		t.Fatalf("the Mac confirms: %s", h)
	}
	if got, _ := e.s.Get(e.ctx, "u_1", "mac", q); got.Lease == nil || got.Lease.DeviceID != "mac" {
		t.Fatalf("holder after the confirmation: %+v", got.Lease)
	} else if got.PlayedBy == nil || got.PlayedBy.DeviceID != "mac" {
		t.Errorf("playedBy after the Mac's confirming heartbeat: %+v, want mac", got.PlayedBy)
	}
	e.advance(30 * time.Second)
	if _, h := e.doWrite("mac", q, nl, hb(31000)); h != "200" {
		t.Fatalf("the Mac's heartbeat: %s", h)
	}
	e.p.take()
	e.advance(LeaseTTL + time.Second)
	e.expire()
	ev := e.p.take()
	noStop(t, "the sweep", ev)
	if l := e.live(); l.Queue.Lease != nil {
		t.Fatalf("not expired: %+v", l.Queue.Lease)
	}
	e.advance(5 * time.Second)
	got, h := e.doWrite("mac", q, nl, hb(107000))
	if h != "200" || got.Lease == nil || got.Lease.LeaseID == nil || *got.Lease.LeaseID != nl || got.Lease.DeviceID != "mac" || got.State != "playing" {
		t.Fatalf("the Mac's late heartbeat: %s %+v", h, got)
	}
}
