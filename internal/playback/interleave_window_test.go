package playback

import (
	"testing"
	"time"
)

// REQ-CONN-04, api-v1 §7.9.3: "Segno tells them when that changes": live.updated is sent when a resume window ends, with
// Play going "here" from then on. The window timer runs on wall clock (like resultTimeout); the test shortens the
// window and moves the fake clock past it, so the published view is the one after the window.
func TestInterleaveResumeWindowEndSendsLiveUpdated(t *testing.T) {
	e := newEnv(t)
	e.s.ResumeWindow = 150 * time.Millisecond
	q, lease := e.start()
	e.advance(5 * time.Second)
	// The phone pauses and releases (its lease is gone, so only the window keeps Play on it).
	_, h := e.doWrite("phone", q, lease, PlaybackInput{Kind: "state", State: ptr("paused"), Release: true})
	e.check("the phone pauses", h, want{http: "200", holder: "", state: "paused", ver: 3, sent: []string{"live.updated"}})
	l := e.live()
	if l.PlayTarget.DeviceID == nil || *l.PlayTarget.DeviceID != "phone" || l.ResumeWindowEndsAt == nil {
		t.Fatalf("inside the window: %+v end %v", l.PlayTarget, l.ResumeWindowEndsAt)
	}
	e.advance(e.s.ResumeWindow + time.Millisecond) // the window is over on the fake clock; the wall timer follows
	deadline := time.Now().Add(3 * time.Second)
	var sent []pushed
	for time.Now().Before(deadline) {
		if sent = e.p.peek(); has(sent, "live.updated") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	var view *Live
	for _, x := range sent {
		if v, ok := x.data.(*Live); ok && x.typ == "live.updated" {
			view = v
		}
	}
	if view == nil {
		t.Fatal("no live.updated at the end of the resume window")
	}
	if view.PlayTarget.Reason != "here" || view.ResumeWindowEndsAt != nil || view.LastPlayer == nil || view.LastPlayer.DeviceID != "phone" {
		t.Fatalf("the view at the window's end: target %+v, window end %v, last player %+v", view.PlayTarget, view.ResumeWindowEndsAt, view.LastPlayer)
	}
	e.p.take()
	if p := e.cmd("mac", CommandInput{Action: "play"}); p.Outcome != "play_here" || p.Lease.DeviceID != "mac" {
		t.Fatalf("Play after the window: %+v", p)
	}
}
