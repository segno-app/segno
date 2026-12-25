package playback

import "testing"

// The live.updated of the write that carries out a command goes out before its command.done (§7.9.9). summary sorts what
// it lists, so this test reads the events in the order they went out.
func TestLiveUpdatedBeforeCommandDone(t *testing.T) {
	macHolds := func(l *Live) bool { return l.Queue.Lease != nil && l.Queue.Lease.DeviceID == "mac" }
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, e *env) (sender, cmd string) // sends the command and carries it out
		want func(l *Live) bool                              // the view shows it
	}{
		{"routed next", func(t *testing.T, e *env) (string, string) {
			e.p.setOnline("phone", "mac")
			r, lease := e.playing("phone", "so_1", "so_2")
			s := e.cmd("mac", CommandInput{Action: "next"})
			if _, err := e.write("phone", r.QueueID, lease,
				PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(1), CommandID: s.CommandID}); err != nil {
				t.Fatal(err)
			}
			return "mac", s.CommandID
		}, func(l *Live) bool { return l.Queue.CurrentIndex == 1 }},
		{"transfer confirmed by the target's first write", func(t *testing.T, e *env) (string, string) {
			q, _, nl, cmd := transferToMac(t, e)
			if _, err := e.write("mac", q, nl, playingState(0)); err != nil {
				t.Fatal(err)
			}
			return "pad", cmd
		}, macHolds},
		{"transfer completed by a grant", func(t *testing.T, e *env) (string, string) {
			_, _, _, cmd := transferToMac(t, e)
			e.cmd("mac", CommandInput{Action: "play", Target: "here"})
			return "pad", cmd
		}, macHolds},
		{"takeover confirmed by Segno-Command alone", func(t *testing.T, e *env) (string, string) {
			_, _, _, cmd := transferToMac(t, e)
			e.s.CommandResult("u_1", "mac", cmd, "")
			return "pad", cmd
		}, macHolds},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			sender, cmd := tc.run(t, e)
			shown := false
			for _, x := range e.p.take() {
				switch x.typ {
				case "live.updated":
					l := x.data.(*Live)
					shown = l.Queue != nil && tc.want(l)
				case "command.done":
					if m := x.data.(map[string]any); x.device != sender || m["commandId"] != cmd {
						t.Fatalf("command.done to %s: %v", x.device, m)
					}
					if !shown {
						t.Fatal("command.done went out before the live.updated that shows the command")
					}
					return
				}
			}
			t.Fatal("no command.done")
		})
	}
}
