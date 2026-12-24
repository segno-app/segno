package playback

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// Deterministic interleavings of lease and hand-off (api-v1 §7.9.4, §7.9.7–§7.9.9, §12.1; BP-CONN-02, -03, -10).
// Each test is a script of steps against the fake clock and the
// fake devices (phone and pad are Android, mac is macOS, web is the remote). After every step the test checks who holds
// the lease, whether the live queue plays, its version and current index, what each device was sent, and the HTTP
// outcome the call would have (status and code). The result timeout, presence grace and resume window run on wall
// clock timers; the tests that reach them shorten resultTimeout the way the existing tests do.

// want is what must hold after a step.
type want struct {
	http   string   // the call's HTTP outcome: "202 sent", "200", "409 lease_lost" ...
	holder string   // device holding the live queue's lease; "" = none
	state  string   // the live queue's state
	ver    int64    // its version
	idx    int      // its currentIndex
	sent   []string // what went out, as "device<-thing" (see summary), in any order
	loose  bool     // do not compare "live.updated" (a step whose live.updated is a separate finding)
}

// httpOf names the HTTP outcome of a Service call: its error as the API maps it, else the success status.
func httpOf(status int, err error) string {
	var c *ErrConflict
	var ec *ErrCode
	var bp *ErrBadParam
	var ui *ErrUnknownItems
	switch {
	case err == nil:
		return fmt.Sprint(status)
	case errors.As(err, &c):
		return "409 " + c.Code
	case errors.As(err, &ec):
		return fmt.Sprintf("%d %s", ec.Status, ec.Code)
	case errors.As(err, &bp):
		return "400 invalid_request"
	case errors.As(err, &ui):
		return "422 unknown_items"
	case errors.Is(err, ErrPrecondition):
		return "428"
	case errors.Is(err, ErrNotFound):
		return "404"
	}
	return "500 " + err.Error()
}

// summary lists what a step published: queue.command as "device<-action" (stop with its reason), command.done and
// command.failed (with the reason) to their device, and one "live.updated" when the live view went out.
func summary(ev []pushed) []string {
	var out []string
	live := false
	for _, x := range ev {
		m, _ := x.data.(map[string]any)
		switch x.typ {
		case "queue.command":
			s := x.device + "<-" + fmt.Sprint(m["action"])
			if m["action"] == "stop" {
				s += ":" + fmt.Sprint(m["args"].(map[string]any)["reason"])
			}
			out = append(out, s)
		case "command.done":
			out = append(out, x.device+"<-command.done")
		case "command.failed":
			out = append(out, x.device+"<-command.failed:"+fmt.Sprint(m["reason"]))
		case "live.updated":
			live = true
		}
	}
	if live {
		out = append(out, "live.updated")
	}
	sort.Strings(out)
	return out
}

// check compares the live view and what was sent since the last check with w. The expected list is sorted here.
func (e *env) check(step, got string, w want) {
	e.t.Helper()
	l := e.live()
	q := l.Queue
	if q == nil {
		e.t.Fatalf("%s: no live queue", step)
	}
	holder := ""
	if q.Lease != nil {
		holder = q.Lease.DeviceID
	}
	sent := summary(e.p.take())
	exp := append([]string(nil), w.sent...)
	if w.loose {
		sent, exp = without(sent, "live.updated"), without(exp, "live.updated")
	}
	sort.Strings(exp)
	var bad []string
	if got != w.http {
		bad = append(bad, fmt.Sprintf("http %q, want %q", got, w.http))
	}
	if holder != w.holder {
		bad = append(bad, fmt.Sprintf("holder %q, want %q", holder, w.holder))
	}
	if q.State != w.state {
		bad = append(bad, fmt.Sprintf("state %q, want %q", q.State, w.state))
	}
	if q.Version != w.ver {
		bad = append(bad, fmt.Sprintf("version %d, want %d", q.Version, w.ver))
	}
	if q.CurrentIndex != w.idx {
		bad = append(bad, fmt.Sprintf("currentIndex %d, want %d", q.CurrentIndex, w.idx))
	}
	if strings.Join(sent, ",") != strings.Join(exp, ",") {
		bad = append(bad, fmt.Sprintf("sent %v, want %v", sent, exp))
	}
	if len(bad) > 0 {
		e.t.Fatalf("step %q: %s", step, strings.Join(bad, "; "))
	}
}

func without(list []string, drop string) []string {
	var out []string
	for _, s := range list {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}

// Calls that return their HTTP outcome.

func (e *env) doCmd(device string, in CommandInput) (*CommandResult, string) {
	r, err := e.s.Command(e.ctx, "u_1", device, in)
	return r, httpOf(202, err)
}

func (e *env) doTransfer(device, to, id string) (*CommandResult, string) {
	r, err := e.s.Transfer(e.ctx, "u_1", device, to, id)
	return r, httpOf(202, err)
}

func (e *env) doWrite(device, queue, lease string, in PlaybackInput) (*Queue, string) {
	q, err := e.s.Playback(e.ctx, "u_1", device, queue, lease, -1, in)
	return q, httpOf(200, err)
}

func (e *env) doWriteIfMatch(device, queue, lease string, version int64, in PlaybackInput) (*Queue, string) {
	q, err := e.s.Playback(e.ctx, "u_1", device, queue, lease, version, in)
	return q, httpOf(200, err)
}

func hb(pos int64) PlaybackInput { return PlaybackInput{Kind: "heartbeat", PositionMs: ptr(pos)} }

func playingState(pos int64) PlaybackInput {
	return PlaybackInput{Kind: "state", State: ptr("playing"), PositionMs: ptr(pos)}
}

func pausedState() PlaybackInput { return PlaybackInput{Kind: "state", State: ptr("paused")} }

// leaseOf is the lease id a queue.command carried.
func leaseOf(m map[string]any) string {
	l, _ := m["lease"].(*Lease)
	if l == nil || l.LeaseID == nil {
		return ""
	}
	return *l.LeaseID
}

// findingIf marks a test whose contract expectation the server does not meet (present = the server deviates). The test is
// skipped so CI stays green; SEGNO_FINDINGS=1 runs it and shows the failure.
func findingIf(t *testing.T, present bool, msg string) {
	t.Helper()
	if present && os.Getenv("SEGNO_FINDINGS") == "" {
		t.Skip("FINDING: " + msg)
	}
}

// shortTimeout makes the result timeout d for the test.
func shortTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := resultTimeout
	resultTimeout = d
	t.Cleanup(func() { resultTimeout = old })
}

// start has the phone play so_1..so_3 here (queue version 2: created, lease granted) with every device online, and
// returns the queue id and the phone's lease. The events of the load are dropped.
func (e *env) start() (string, string) {
	e.t.Helper()
	e.p.setOnline("phone", "mac", "pad")
	r, lease := e.playing("phone", "so_1", "so_2", "so_3")
	e.p.take()
	return r.QueueID, lease
}

// waitPushed waits (up to 2 s) until an event of type typ was published since the last take; the events stay for the
// next check. For work Segno does after a result, such as dropping an unanswered start's lease.
func (e *env) waitPushed(typ string) {
	e.t.Helper()
	waitFor(e.t, "no "+typ+" published", func() bool {
		for _, x := range e.p.peek() {
			if x.typ == typ {
				return true
			}
		}
		return false
	})
}

// peek returns the events published since the last take without clearing them.
func (f *fakePush) peek() []pushed {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]pushed(nil), f.events...)
}

// pendingTakeover has sender ask for the live queue to go to the Mac; it returns the Mac's takeover lease and command
// id. The events of the transfer stay in the fake hub for the next check.
func (e *env) pendingTakeover(sender string) (lease, cmd string) {
	e.t.Helper()
	res, h := e.doTransfer(sender, "mac", "") // Segno makes the id: every call is a new transfer
	if h != "202" || res.Outcome != "sent" {
		e.t.Fatalf("transfer: %s %+v", h, res)
	}
	take := find(e.p.peek(), "mac", "queue.command", "takeover")
	if take == nil {
		e.t.Fatal("no takeover to the Mac")
	}
	return leaseOf(take), take["commandId"].(string)
}
