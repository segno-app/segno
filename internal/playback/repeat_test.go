package playback

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"
)

// BP-CONN-38: a command, edit or transfer sent twice (same device, commandId and body) is carried out once.
func TestRepeatedRequests(t *testing.T) {
	e := newEnv(t)
	live := func() *row {
		t.Helper()
		r, err := liveFor(e.ctx, e.s.St.R, "u_1")
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	idx := func() int { t.Helper(); return live().idx }
	items := func() int { t.Helper(); return len(live().items) }
	e.p.setOnline("pad")
	e.cmd("pad", CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2", "so_3", "so_4", "so_5"}, CommandID: "c_load"})

	// Next applied by Segno (nobody plays after the pause): the repeat gets the same answer and moves nothing.
	e.cmd("pad", CommandInput{Action: "pause", CommandID: "c_pause"})
	next := CommandInput{Action: "next", CommandID: "c_next"}
	first, again := e.cmd("pad", next), e.cmd("pad", next)
	if again.CommandID != "c_next" || again.Outcome != first.Outcome || again.Queue.Version != first.Queue.Version || idx() != 1 {
		t.Fatalf("repeated next: index %d, answers %+v %+v", idx(), first, again)
	}
	// Another press, another device and another body are no repeats.
	e.cmd("pad", CommandInput{Action: "next", CommandID: "c_next2"})
	e.cmd("phone", next)
	if idx() != 3 {
		t.Fatalf("index %d, want 3", idx())
	}
	e.cmd("pad", CommandInput{Action: "previous", CommandID: "c_next"})
	if idx() != 2 {
		t.Fatalf("another command under a used id: index %d, want 2", idx())
	}

	// Edits, also at the same moment.
	add, n := EditInput{Op: "append", SongIDs: []string{"so_1"}, CommandID: "c_add"}, items()
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if _, err := e.s.Edit(e.ctx, "u_1", "pad", add); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if items() != n+1 {
		t.Fatalf("5 times the same append added %d songs", items()-n)
	}

	// A first request whose connection is lost is carried out all the same.
	lost, cancel := context.WithCancel(e.ctx)
	cancel()
	add.CommandID = "c_lost"
	if _, err := e.s.Edit(lost, "u_1", "pad", add); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Edit(e.ctx, "u_1", "pad", add); err != nil || items() != n+2 {
		t.Fatalf("after a lost connection: %v, %d added", err, items()-n)
	}

	// A refused request is not remembered: it runs again.
	jump := CommandInput{Action: "jump", Index: ptr(0), SongID: ptr("so_2"), CommandID: "c_jump"}
	for range 2 {
		if _, err := e.s.Command(e.ctx, "u_1", "pad", jump); err == nil {
			t.Fatal("a jump to another song than named was accepted")
		}
	}
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	for k := range e.s.repeats {
		if k.id == "c_jump" {
			t.Fatal("a refused request is remembered")
		}
	}
}

// BP-CONN-38, REQ-CONN-01: a repeated play_here gives the lease it granted while that runs; once another device plays,
// the repeat grants nothing and starts nothing.
func TestRepeatedPlayHere(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "pad")
	in := CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, Target: "here", CommandID: "c_play"}
	first := e.cmd("phone", in)
	again := e.cmd("phone", in)
	if again.Outcome != "play_here" || again.QueueID != first.QueueID || *again.Lease.LeaseID != *first.Lease.LeaseID {
		t.Fatalf("repeat %+v, first %+v", again, first)
	}
	e.cmd("pad", CommandInput{Action: "play", Target: "here", CommandID: "c_pad"})
	late := e.cmd("phone", in)
	if late.Outcome != "applied" || late.Lease != nil || late.Queue.Lease == nil || late.Queue.Lease.DeviceID != "pad" ||
		late.Queue.Lease.LeaseID != nil {
		t.Fatalf("late repeat %+v, lease %+v", late, late.Queue.Lease)
	}
}

// A repeated routed command and a repeated transfer send one queue.command.
func TestRepeatedRoutedRequests(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "pad")
	e.playing("phone", "so_1", "so_2", "so_3")
	e.p.take()
	for range 2 {
		e.cmd("pad", CommandInput{Action: "next", CommandID: "c_n"})
		if _, err := e.s.Transfer(e.ctx, "u_1", "phone", "pad", "c_t"); err != nil {
			t.Fatal(err)
		}
	}
	sent := map[string]int{}
	for _, ev := range e.p.take() {
		if ev.typ == "queue.command" {
			sent[ev.data.(map[string]any)["action"].(string)]++
		}
		if ev.typ == "command.failed" {
			t.Errorf("command.failed %v", ev.data)
		}
	}
	if sent["next"] != 1 || sent["takeover"] != 1 {
		t.Fatalf("sent %v", sent)
	}
}

// After repeatKeep the id is free again.
func TestRepeatForgotten(t *testing.T) {
	keep := repeatKeep
	repeatKeep = time.Millisecond
	defer func() { repeatKeep = keep }()
	e := newEnv(t)
	e.cmd("pad", CommandInput{Action: "load", SongIDs: &[]string{"so_1"}, CommandID: "c_1"})
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		e.s.mu.Lock()
		n := len(e.s.repeats)
		e.s.mu.Unlock()
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d kept", n)
		}
	}
}

// A load answered no_player has made its queue live (§7.9.7): the repeat makes no second one.
func TestRepeatedLoadWithoutPlayer(t *testing.T) {
	e := newEnv(t)
	in := CommandInput{Action: "load", SongIDs: &[]string{"so_1", "so_2"}, CommandID: "c_load"}
	for range 2 {
		var ec *ErrCode
		if err := e.cmdErr("admin-web", in); !errors.As(err, &ec) || ec.Code != "no_player" {
			t.Fatalf("load from the web: %v", err)
		}
	}
	var n int
	if err := e.s.St.R.QueryRow("SELECT count(*) FROM queues").Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d queues, %v", n, err)
	}
}
