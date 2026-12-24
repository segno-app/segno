package playback

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
)

// The live view's display fields: endOfQueue (BP-CONN-16, REQ-CONN-08, api-v1 §7.9.3, §7.9.12)
// and lastPlayer {state, since} (BP-CONN-17, REQ-CONN-09, §7.9.3, §7.9.4). Display only: the Play outcomes of every
// case are the ones the rule gave before (BP-CONN-01, §7.9.7).

func (e *env) at() string { return catalog.FormatTime(e.s.Now().UnixMilli()) }

// lastPlayerIs checks the live view's lastPlayer; dev "" = null.
func (e *env) lastPlayerIs(step, dev, state, since string) {
	e.t.Helper()
	lp := e.live().LastPlayer
	switch {
	case dev == "" && lp != nil:
		e.t.Fatalf("%s: lastPlayer %+v, want null", step, lp)
	case dev != "" && lp == nil:
		e.t.Fatalf("%s: lastPlayer null, want %s %s since %s", step, dev, state, since)
	case dev != "" && (lp.DeviceID != dev || lp.State != state || lp.Since != since):
		e.t.Fatalf("%s: lastPlayer %s %s since %s, want %s %s since %s", step, lp.DeviceID, lp.State, lp.Since, dev, state, since)
	}
}

// endOfQueueIs checks the live view's endOfQueue; station "" = null.
func endOfQueueIs(t *testing.T, step string, got *EndOfQueue, station string) {
	t.Helper()
	switch {
	case station == "" && got != nil:
		t.Fatalf("%s: endOfQueue %+v, want null", step, got)
	case station == "":
	case got == nil:
		t.Fatalf("%s: endOfQueue null, want %s", step, station)
	case got.StationID != station || got.Name != stationByID(station).Name:
		t.Fatalf("%s: endOfQueue %+v, want {%s %s}", step, got, station, stationByID(station).Name)
	}
}

func (e *env) setEnd(mode, station string) {
	e.t.Helper()
	if err := e.s.SetEndOfQueue(e.ctx, "u_1", mode, station); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) expire() {
	e.t.Helper()
	if err := e.s.ExpireDue(e.ctx); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) finish(q, lease string) {
	e.t.Helper()
	if _, h := e.doWrite("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("stopped"), Finished: true, Release: true}); h != "200" {
		e.t.Fatalf("finish: %s", h)
	}
}

// The wire names: endOfQueue is always present (null), lastPlayer carries state and since and no pausedAt.
func TestLiveDisplayJSON(t *testing.T) {
	e := newEnv(t)
	e.start()
	b, _ := json.Marshal(e.live())
	s := string(b)
	if !strings.Contains(s, `"endOfQueue":null`) || !strings.Contains(s, `"state":"playing"`) || !strings.Contains(s, `"since":"`) ||
		strings.Contains(s, "pausedAt") {
		t.Fatal(s)
	}
}

// Setting Stop (the default, and set explicitly): nothing follows.
func TestEndOfQueueStop(t *testing.T) {
	e := newEnv(t)
	e.start()
	endOfQueueIs(t, "default", e.live().EndOfQueue, "")
	e.setEnd("stop", "")
	endOfQueueIs(t, "stop", e.live().EndOfQueue, "")
}

// "Continue with Liked" on a plain live queue without repeat: Liked follows; also the station's own name (Unrated).
func TestEndOfQueuePlainQueue(t *testing.T) {
	e := newEnv(t)
	e.setEnd("station", "liked")
	e.start()
	endOfQueueIs(t, "plain queue", e.live().EndOfQueue, "liked")
	e.setEnd("station", "unlistened")
	endOfQueueIs(t, "unrated", e.live().EndOfQueue, "unlistened")
}

// Repeat all or one: the queue never runs out, nothing follows; repeat off again: Liked.
func TestEndOfQueueRepeat(t *testing.T) {
	e := newEnv(t)
	e.setEnd("station", "liked")
	e.start()
	for _, m := range []string{"all", "one", "off"} {
		e.cmd("mac", CommandInput{Action: "repeat", Mode: m})
		want := ""
		if m == "off" {
			want = "liked"
		}
		endOfQueueIs(t, "repeat "+m, e.live().EndOfQueue, want)
	}
}

// The station queue (load {stationId}) refills itself: nothing follows.
func TestEndOfQueueStationQueue(t *testing.T) {
	e := newEnv(t)
	e.setEnd("station", "liked")
	e.station()
	endOfQueueIs(t, "station queue", e.live().EndOfQueue, "")
}

// A finished plain queue: nothing follows any more (the setting is set after the end, so no switch happened).
func TestEndOfQueueFinished(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.finish(q, lease)
	e.setEnd("station", "liked")
	if l := e.live(); *l.LiveQueueID != q || !l.Queue.Finished {
		t.Fatalf("the finished queue is not live: %+v", l.Queue)
	}
	endOfQueueIs(t, "finished", e.live().EndOfQueue, "")
}

// Changing the setting sends live.updated at once, carrying the new endOfQueue (REQ-CONN-08: "sent at once").
func TestEndOfQueueSettingSendsLiveUpdated(t *testing.T) {
	e := newEnv(t)
	e.start()
	sent := func(step, station string) {
		t.Helper()
		var got *Live
		for _, x := range e.p.take() {
			if x.typ == "live.updated" {
				got, _ = x.data.(*Live)
			}
		}
		if got == nil {
			t.Fatalf("%s: no live.updated", step)
		}
		endOfQueueIs(t, step, got.EndOfQueue, station)
	}
	e.setEnd("station", "liked")
	sent("set to Liked", "liked")
	e.setEnd("stop", "")
	sent("back to Stop", "")
}

// playing since it started, then paused since the pause; still paused (same since) after the lease ran out.
func TestLastPlayerPlayingThenPaused(t *testing.T) {
	e := newEnv(t)
	e.lastPlayerIs("before anyone played", "", "", "")
	start := e.at()
	q, lease := e.start()
	e.advance(30 * time.Second)
	if _, h := e.doWrite("phone", q, lease, hb(30000)); h != "200" {
		t.Fatal(h)
	}
	e.lastPlayerIs("playing", "phone", "playing", start)
	e.advance(5 * time.Second)
	paused := e.at()
	if _, h := e.doWrite("phone", q, lease, pausedState()); h != "200" {
		t.Fatal(h)
	}
	e.lastPlayerIs("paused", "phone", "paused", paused)
	e.p.setOnline("mac", "pad")
	e.advance(LeaseTTL + time.Second)
	e.expire()
	if e.live().Queue.Lease != nil {
		t.Fatal("the paused lease did not run out")
	}
	e.lastPlayerIs("paused, lease expired", "phone", "paused", paused)
}

// The phone stops heartbeating while it plays: dropped since the expiry, kept while it is offline, also after the
// resume window (where Play goes to the presser again).
func TestLastPlayerDropped(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.p.setOnline("mac", "pad")
	e.advance(LeaseTTL) // the grant was the last write: due exactly now
	e.expire()
	dropped := e.at()
	e.lastPlayerIs("dropped", "phone", "dropped", dropped)
	if e.live().LastPlayer.Online {
		t.Fatal("the phone is offline")
	}
	e.advance(e.s.ResumeWindow + time.Minute)
	e.expire()
	e.lastPlayerIs("after the window", "phone", "dropped", dropped)
	if l := e.live(); l.PlayTarget.Reason != "here" {
		t.Fatalf("play target after the window: %+v", l.PlayTarget)
	}
}

// A routed start the target never answers ends its lease: dropped.
func TestLastPlayerDroppedUnansweredRoutedStart(t *testing.T) {
	shortTimeout(t, 250*time.Millisecond)
	e := newEnv(t)
	q, l := e.start()
	if _, h := e.doWrite("phone", q, l, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); h != "200" {
		t.Fatal(h)
	}
	window := e.live().ResumeWindowEndsAt // the window started at the pause (paused_at)
	if window == nil {
		t.Fatal("no resume window after the pause")
	}
	if res := e.cmd("pad", CommandInput{Action: "play", CommandID: "c_p"}); res.Outcome != "sent" {
		t.Fatalf("routed play %+v", res)
	}
	e.p.take() // the play's own live.updated
	e.advance(2 * time.Second)
	if ok, reason, _ := e.s.WaitCommand(e.ctx, "u_1", "c_p", 2*time.Second); ok || reason != "no_answer" {
		t.Fatalf("%v %s", ok, reason)
	}
	e.waitPushed("live.updated") // the drop follows the result: wait for its publish, not a fixed time
	e.lastPlayerIs("unanswered start", "phone", "dropped", e.at())
	if got := e.live().ResumeWindowEndsAt; got == nil || *got != *window {
		t.Fatalf("the unanswered start moved the resume window: %v, want %s", got, *window)
	}
}

// A finished live queue has no last player to show.
func TestLastPlayerGoneWhenFinished(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	e.finish(q, lease)
	e.lastPlayerIs("finished", "", "", "")
}

// Cleared (new: no items): no last player shown.
func TestLastPlayerGoneWhenCleared(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.cmd("mac", CommandInput{Action: "new"})
	e.lastPlayerIs("cleared", "", "", "")
}

// Another device plays: it is the last player, playing since then.
func TestLastPlayerOtherDevicePlays(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start()
	if _, h := e.doWrite("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true}); h != "200" {
		t.Fatal(h)
	}
	e.advance(10 * time.Second)
	if r := e.cmd("mac", CommandInput{Action: "play", Target: "here"}); r.Outcome != "play_here" {
		t.Fatalf("mac %+v", r)
	}
	e.lastPlayerIs("the mac plays", "mac", "playing", e.at())
}

// Deleting the playing live queue (force): no live queue, no last player shown, and everyone is told.
func TestLastPlayerGoneWhenLiveQueueDeleted(t *testing.T) {
	e := newEnv(t)
	q, _ := e.start()
	if err := e.s.Delete(e.ctx, "u_1", "mac", q, e.live().Queue.Version, true); err != nil {
		t.Fatal(err)
	}
	if !has(e.p.take(), "live.updated") {
		t.Fatal("no live.updated after deleting the live queue")
	}
	e.lastPlayerIs("deleted", "", "", "")
}

// The phone plays and goes offline (its lease still runs); the web loads another album: 409 no_player, the new queue
// is live and nobody holds a lease on it, so the phone is not shown playing it.
func TestLastPlayerNotPlayingAfterWebLoad(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.p.setOnline("mac", "pad")
	e.advance(10 * time.Second)
	if err := e.cmdErr("admin-web", CommandInput{Action: "load", SongIDs: &[]string{"so_4"}}); code(err) != "no_player" {
		t.Fatalf("web load: %v", err)
	}
	l := e.live()
	if l.Queue == nil || l.Queue.Lease != nil {
		t.Fatalf("the web's queue: %+v", l.Queue)
	}
	e.lastPlayerIs("after the web's load", "phone", "paused", e.at())
}

// After new, appending songs by live edit does not bring the last player back: null until someone plays.
func TestLastPlayerStaysGoneAfterAppend(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.cmd("mac", CommandInput{Action: "new"})
	if h := e.doEdit("mac", EditInput{Op: "append", SongIDs: []string{"so_4", "so_5"}}); h != "200" {
		t.Fatal(h)
	}
	e.lastPlayerIs("appended after new", "", "", "")
}

// A dropped phone that comes back online gets a routed start and holds the lease paused: it shows paused, not dropped.
func TestLastPlayerRoutedStartAfterDropIsPaused(t *testing.T) {
	e := newEnv(t)
	e.start()
	e.p.setOnline("mac", "pad")
	e.advance(LeaseTTL)
	e.expire()
	e.lastPlayerIs("dropped", "phone", "dropped", e.at())
	e.advance(time.Minute)
	e.p.setOnline("phone", "mac", "pad")
	if p := e.cmd("mac", CommandInput{Action: "play"}); p.Outcome != "sent" || p.Target.DeviceID != "phone" {
		t.Fatalf("routed play %+v", p)
	}
	l := e.live()
	if l.Queue.Lease == nil || l.Queue.Lease.DeviceID != "phone" || l.Queue.State != "paused" {
		t.Fatalf("the phone does not hold the paused queue: %+v %s", l.Queue.Lease, l.Queue.State)
	}
	if lp := l.LastPlayer; lp == nil || lp.DeviceID != "phone" || lp.State != "paused" {
		t.Fatalf("routed start after a drop: %+v", lp)
	}
}

// An empty live queue (after new) has nothing to run out of: endOfQueue null.
func TestEndOfQueueEmptyQueue(t *testing.T) {
	e := newEnv(t)
	e.setEnd("station", "liked")
	e.start()
	e.cmd("mac", CommandInput{Action: "new"})
	endOfQueueIs(t, "empty queue", e.live().EndOfQueue, "")
}

// The Play rule is unchanged (BP-CONN-01, §7.9.7): routed to the last player while it is online and holds the lease
// or stopped playing less than resumeWindow ago, else play_here on the presser. The Mac presses Play.
func TestLiveDisplayPlayRuleUnchanged(t *testing.T) {
	paused := func(e *env, q, lease string) {
		e.advance(5 * time.Second)
		if _, h := e.doWrite("phone", q, lease, pausedState()); h != "200" {
			e.t.Fatal(h)
		}
	}
	dropped := func(e *env, q, lease string) {
		e.p.setOnline("mac", "pad")
		e.advance(LeaseTTL)
		e.expire()
	}
	cases := []struct {
		name    string
		setup   func(e *env, q, lease string)
		presser string // default the Mac
		load    bool   // the presser loads so_4 (no target) instead of pressing Play
		want    string // "phone" = sent to the phone, "mac" = play_here on the Mac, "no_player" = 409
	}{
		{name: "paused, the phone still holds the lease", setup: func(e *env, q, lease string) {
			paused(e, q, lease)
			e.advance(time.Minute)
		}, want: "phone"},
		{name: "paused inside the window, lease expired", setup: func(e *env, q, lease string) {
			paused(e, q, lease)
			e.advance(LeaseTTL + time.Second)
			e.expire()
			if e.live().Queue.Lease != nil {
				e.t.Fatal("the paused lease did not expire")
			}
		}, want: "phone"},
		{name: "paused past the window", setup: func(e *env, q, lease string) {
			paused(e, q, lease)
			e.advance(e.s.ResumeWindow + time.Second)
			e.expire()
		}, want: "mac"},
		{name: "dropped inside the window, online again", setup: func(e *env, q, lease string) {
			dropped(e, q, lease)
			e.advance(time.Minute)
			e.p.setOnline("phone", "mac", "pad")
		}, want: "phone"},
		{name: "dropped inside the window, online throughout (no stop, BP-CONN-23)", setup: func(e *env, q, lease string) {
			e.advance(LeaseTTL)
			e.expire()
			if e.live().Queue.Lease != nil {
				e.t.Fatal("the online phone's lease did not expire")
			}
			e.advance(time.Minute)
		}, want: "phone"},
		{name: "dropped inside the window, still offline", setup: func(e *env, q, lease string) {
			dropped(e, q, lease)
			e.advance(time.Minute)
		}, want: "mac"},
		{name: "dropped past the window, online again", setup: func(e *env, q, lease string) {
			dropped(e, q, lease)
			e.advance(e.s.ResumeWindow + time.Second)
			e.expire()
			e.p.setOnline("phone", "mac", "pad")
		}, want: "mac"},
		{name: "finished inside the window", setup: func(e *env, q, lease string) {
			e.finish(q, lease)
			e.advance(time.Minute)
		}, want: "phone"},
		{name: "new by the Mac inside the window, then the Mac loads", setup: func(e *env, q, lease string) {
			e.cmd("mac", CommandInput{Action: "new"})
			e.advance(time.Minute)
		}, load: true, want: "phone"},
		{name: "web past the window, phone online", setup: func(e *env, q, lease string) {
			paused(e, q, lease)
			e.advance(e.s.ResumeWindow + time.Second)
			e.expire()
		}, presser: "admin-web", want: "phone"},
		{name: "web past the window, phone offline", setup: func(e *env, q, lease string) {
			paused(e, q, lease)
			e.p.setOnline("mac", "pad")
			e.advance(e.s.ResumeWindow + time.Second)
			e.expire()
		}, presser: "admin-web", want: "no_player"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			q, lease := e.start()
			tc.setup(e, q, lease)
			e.p.take()
			presser := tc.presser
			if presser == "" {
				presser = "mac"
			}
			in := CommandInput{Action: "play"}
			if tc.load {
				in = CommandInput{Action: "load", SongIDs: &[]string{"so_4"}}
			}
			p, err := e.s.Command(e.ctx, "u_1", presser, in)
			switch tc.want {
			case "phone":
				if err != nil || p.Outcome != "sent" || p.Target == nil || p.Target.DeviceID != "phone" {
					t.Fatalf("want sent to the phone: %+v %v", p, err)
				}
			case "mac":
				if err != nil || p.Outcome != "play_here" || p.Lease == nil || p.Lease.DeviceID != "mac" {
					t.Fatalf("want play_here on the Mac: %+v %v", p, err)
				}
			case "no_player":
				if code(err) != "no_player" {
					t.Fatalf("want 409 no_player: %+v %v", p, err)
				}
			}
		})
	}
}

// A returning phone after a drop gets its lease back when nobody else played (BP-CONN-10) and plays again;
// after another device played it gets 409 lease_lost (TestInterleaveHolderReturnsAfterExpiry has every case).
func TestLastPlayerRegrantAfterDrop(t *testing.T) {
	t.Run("nobody else played", func(t *testing.T) {
		e := newEnv(t)
		q, lease := e.away()
		if lp := e.live().LastPlayer; lp == nil || lp.State != "dropped" {
			t.Fatalf("away: %+v", lp)
		}
		if _, h := e.doWrite("phone", q, lease, hb(100000)); h != "200" {
			t.Fatal(h)
		}
		if lp := e.live().LastPlayer; lp == nil || lp.DeviceID != "phone" || lp.State != "playing" {
			t.Fatalf("after the regrant: %+v", lp)
		}
	})
	t.Run("the mac played meanwhile", func(t *testing.T) {
		e := newEnv(t)
		q, lease := e.away()
		e.cmd("mac", CommandInput{Action: "play", Target: "here"})
		if _, h := e.doWrite("phone", q, lease, hb(100000)); h != "409 lease_lost" {
			t.Fatal(h)
		}
		if lp := e.live().LastPlayer; lp == nil || lp.DeviceID != "mac" || lp.State != "playing" {
			t.Fatalf("after lease_lost: %+v", lp)
		}
	})
}

// A switch to an empty queue clears the display like new (§7.9.5, BP-CONN-17): songs added later do not bring the
// previous queue's lastPlayer back.
func TestLastPlayerClearedBySwitchToEmptyQueue(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	empty := e.cmd("mac", CommandInput{Action: "new"}).QueueID
	e.playing("phone", "so_1", "so_2")
	e.cmd("mac", CommandInput{Action: "switch", QueueID: empty})
	e.lastPlayerIs("switched to the empty queue", "", "", "")
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "append", SongIDs: []string{"so_3"}}); err != nil {
		t.Fatal(err)
	}
	e.lastPlayerIs("songs added", "", "", "")
}
