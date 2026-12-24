package playback

import (
	"testing"
	"time"
)

// BP-CONN-19 (contract §7.9.12 "Event order", §7.9.3 endOfQueue's exception): the finished queue keeps
// endOfQueue set from the finishing write until the end-of-queue switch resolves; a failure or revert ends with the
// finished queue live and endOfQueue null.

// liveSent lists the live.updated payloads in ev, in order.
func liveSent(ev []pushed) []*Live {
	var out []*Live
	for _, x := range ev {
		if x.typ == "live.updated" {
			if l, ok := x.data.(*Live); ok {
				out = append(out, l)
			}
		}
	}
	return out
}

// liveIs checks one live view: queue q live and endOfQueue station ("" = null).
func liveIs(t *testing.T, step string, l *Live, q, station string) {
	t.Helper()
	if l == nil || l.LiveQueueID == nil || *l.LiveQueueID != q {
		var got any
		if l != nil && l.LiveQueueID != nil {
			got = *l.LiveQueueID
		}
		t.Fatalf("%s: live queue %v, want %s", step, got, q)
	}
	endOfQueueIs(t, step, l.EndOfQueue, station)
}

// eoqEnv sets "Continue with Liked" and has the phone play so_1, so_2 (a plain queue) with phone and Mac online.
// rated gives the catalog and rates every album, so Liked has something to play.
func eoqEnv(t *testing.T, rated bool) (*env, string, string) {
	e := newEnv(t)
	e.withCatalog()
	if rated {
		e.s.St.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) SELECT 'u_1', id, 5, 1 FROM albums WHERE true " +
			"ON CONFLICT DO UPDATE SET rating = excluded.rating")
	}
	e.setEnd("station", "liked")
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2")
	e.p.take()
	return e, r.QueueID, lease
}

// BP-CONN-19 step 1 + Switch: the first live.updated after the finishing write shows the finished album queue with
// endOfQueue Liked; then the station queue live with endOfQueue null.
func TestEOQOrderSwitch(t *testing.T) {
	e, album, lease := eoqEnv(t, true)
	e.finish(album, lease)
	ev := e.p.take()
	sw := find(ev, "phone", "queue.command", "switch")
	if sw == nil {
		t.Fatalf("no switch to the phone: %v", summary(ev))
	}
	station := sw["queueId"].(string)
	ls := liveSent(ev)
	if len(ls) < 2 {
		t.Fatalf("live.updated sent %d times, want the finishing write's and the switch's", len(ls))
	}
	liveIs(t, "step 1 (finishing write)", ls[0], album, "liked")
	liveIs(t, "step 2 (switch)", ls[len(ls)-1], station, "")
	liveIs(t, "GET /live after the switch", e.live(), station, "")
}

// BP-CONN-19 step 2, failure before the switch commits: no album to play (song_count 0 everywhere: Liked, its
// fallback and the random album are empty, nothing_to_play). live.updated with endOfQueue Liked, then the album
// still live with endOfQueue null.
func TestEOQOrderFailureBeforeCommit(t *testing.T) {
	e, album, lease := eoqEnv(t, false)
	e.s.St.W.Exec("UPDATE albums SET song_count = 0")
	e.finish(album, lease)
	ev := e.p.take()
	if find(ev, "phone", "queue.command", "") != nil {
		t.Fatalf("the phone got a command: %v", summary(ev))
	}
	ls := liveSent(ev)
	if len(ls) < 2 {
		t.Fatalf("live.updated sent %d times, want the finishing write's and the failure's", len(ls))
	}
	liveIs(t, "step 1 (finishing write)", ls[0], album, "liked")
	liveIs(t, "step 2 (failure)", ls[len(ls)-1], album, "")
	liveIs(t, "GET /live after the failure", e.live(), album, "")
}

// BP-CONN-19 step 2, Revert (no answer within the result timeout, as TestEndOfQueueNoAnswerReverts): step 1
// with endOfQueue Liked; after the revert the last live.updated shows the album live with endOfQueue null.
func TestEOQOrderRevert(t *testing.T) {
	shortTimeout(t, 200*time.Millisecond)
	e, album, lease := eoqEnv(t, true)
	e.finish(album, lease)
	ev := e.p.take()
	if find(ev, "phone", "queue.command", "switch") == nil {
		t.Fatalf("no switch to the phone: %v", summary(ev))
	}
	ls := liveSent(ev)
	if len(ls) == 0 {
		t.Fatal("no live.updated after the finishing write")
	}
	liveIs(t, "step 1 (finishing write)", ls[0], album, "liked")
	deadline := time.Now().Add(10 * time.Second)
	for *e.live().LiveQueueID != album {
		if time.Now().After(deadline) {
			t.Fatal("no revert after the unanswered switch")
		}
		time.Sleep(10 * time.Millisecond)
	}
	ls = nil // the revert's publish may follow its commit by a moment: wait for it, not a fixed time
	for len(ls) == 0 || ls[len(ls)-1].LiveQueueID == nil || *ls[len(ls)-1].LiveQueueID != album {
		if time.Now().After(deadline) {
			t.Fatal("the revert sent no live.updated with the album live")
		}
		ls = append(ls, liveSent(e.p.take())...)
		time.Sleep(10 * time.Millisecond)
	}
	liveIs(t, "step 2 (revert)", ls[len(ls)-1], album, "")
	liveIs(t, "GET /live after the revert", e.live(), album, "")
}

// BP-CONN-19 step 2, Nobody to play it: the phone is offline when the switch starts (no_player after the station
// start's write). It ends with the album live and endOfQueue null.
func TestEOQOrderNobodyToPlay(t *testing.T) {
	e, album, lease := eoqEnv(t, true)
	e.p.setOnline("mac")
	e.finish(album, lease)
	ls := liveSent(e.p.take())
	if len(ls) < 2 {
		t.Fatalf("live.updated sent %d times, want step 1 and the revert", len(ls))
	}
	liveIs(t, "step 1 (finishing write)", ls[0], album, "liked")
	liveIs(t, "step 2 (no player)", ls[len(ls)-1], album, "")
	liveIs(t, "GET /live after no_player", e.live(), album, "")
}

// BP-CONN-19 regression: a finished queue the user makes live again after a switch (switch back) shows null.
func TestEOQOrderSwitchBackShowsNull(t *testing.T) {
	e, album, lease := eoqEnv(t, true)
	e.finish(album, lease)
	if find(e.p.take(), "phone", "queue.command", "switch") == nil {
		t.Fatal("no switch to the phone")
	}
	if _, h := e.doCmd("mac", CommandInput{Action: "switch", QueueID: album}); h[0] != '2' {
		t.Fatalf("switch back: %s", h)
	}
	ls := liveSent(e.p.take())
	if len(ls) == 0 {
		t.Fatal("switch back sent no live.updated")
	}
	liveIs(t, "live.updated after switch back", ls[len(ls)-1], album, "")
	liveIs(t, "GET /live after switch back", e.live(), album, "")
}
