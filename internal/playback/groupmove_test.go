package playback

import (
	"fmt"
	"slices"
	"sync"
	"testing"
)

// BP-CONN-24: move takes indices (a set of entries, list order kept) and at, the index the first of them ends up at.
func TestMoveGroup(t *testing.T) {
	items := []string{"a", "b", "c", "d", "e", "f"}
	ranks := []int64{5, 4, 3, 2, 1, 0}
	for _, c := range []struct {
		idx   []int
		at    int
		cur   int
		want  string
		ranks string
		cur2  int
	}{
		{[]int{3, 4}, 0, 0, "[d e a b c f]", "[2 1 5 4 3 0]", 2},    // album to the front; current a follows
		{[]int{4, 3}, 0, 3, "[d e a b c f]", "[2 1 5 4 3 0]", 0},    // order given does not matter; current d moves with it
		{[]int{0, 1}, 4, 1, "[c d e f a b]", "[3 2 1 0 5 4]", 5},    // to the end
		{[]int{1, 4}, 1, 2, "[a b e c d f]", "[5 4 1 3 2 0]", 3},    // a selection gathers; current c after the block
		{[]int{2}, 2, 2, "[a b c d e f]", "[5 4 3 2 1 0]", 2},       // in place: nothing changes
		{[]int{0, 2, 5}, 1, 4, "[b a c f d e]", "[4 5 3 0 2 1]", 5}, // block in the middle, current e behind it
		{[]int{5}, 0, 5, "[f a b c d e]", "[0 5 4 3 2 1]", 0},       // single move = old move
	} {
		at := c.at
		out, rk, cur, err := moveGroup(items, ranks, c.cur, c.idx, nil, &at)
		if err != nil {
			t.Fatalf("%v → %d: %v", c.idx, c.at, err)
		}
		if fmt.Sprint(out) != c.want || fmt.Sprint(rk) != c.ranks || cur != c.cur2 {
			t.Errorf("%v → %d (cur %d): %v %v cur %d, want %s %s cur %d", c.idx, c.at, c.cur, out, rk, cur, c.want, c.ranks, c.cur2)
		}
		if items[c.cur] != out[cur] {
			t.Errorf("%v: the current item changed", c.idx)
		}
	}
	if !slices.Equal(items, []string{"a", "b", "c", "d", "e", "f"}) {
		t.Fatal("moveGroup changed its input")
	}
	bad := func(idx []int, guard []string, at *int, want string) {
		t.Helper()
		if _, _, _, err := moveGroup(items, nil, 0, idx, guard, at); code(err) != want && !(want == "400" && isBadParam(err)) {
			t.Errorf("%v %v at %v: %v, want %s", idx, guard, at, err, want)
		}
	}
	bad([]int{6}, nil, ptr(0), "400")              // unknown entry
	bad([]int{-1}, nil, ptr(0), "400")             //
	bad([]int{1, 1}, nil, ptr(0), "400")           // duplicate
	bad([]int{1, 2}, nil, ptr(5), "400")           // the block would run past the end
	bad([]int{1, 2}, nil, nil, "400")              // no at
	bad([]int{1, 2}, []string{"b"}, ptr(0), "400") // one guard per index
	bad([]int{1, 2}, []string{"b", "x"}, ptr(0), "index_mismatch")
	if _, _, _, err := moveGroup(items, nil, 0, []int{2, 1}, []string{"c", "b"}, ptr(0)); err != nil {
		t.Errorf("guards in the order of indices: %v", err)
	}
}

func isBadParam(err error) bool { _, ok := err.(*ErrBadParam); return ok }

// A group move through POST /live/edit is one change: one version step, one queue.updated, one queue.command items to
// the holder; the current song and its position stay. A guard against a list another edit changed is 409; two moves
// at once both apply, one after the other.
func TestEditGroupMove(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	r, lease := e.playing("phone", "so_1", "so_2", "so_3", "so_4", "so_5", "so_6")
	e.cmd("phone", CommandInput{Action: "jump", Index: ptr(1)}) // so_2 current
	if _, err := e.write("phone", r.QueueID, lease, PlaybackInput{Kind: "heartbeat", PositionMs: ptr(int64(30000))}); err != nil {
		t.Fatal(err)
	}
	live := func() *Queue {
		t.Helper()
		l, err := e.s.Live(e.ctx, "u_1", "mac")
		if err != nil || l.Queue == nil {
			t.Fatalf("live: %v", err)
		}
		return l.Queue
	}
	q0 := live()
	e.p.take()
	res, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "move", Indices: []int{4, 5}, At: ptr(0),
		SongIDs: []string{"so_5", "so_6"}, CommandID: "c_move"})
	if err != nil {
		t.Fatal(err)
	}
	q := res.Queue
	if fmt.Sprint(*q.Items) != "[so_5 so_6 so_1 so_2 so_3 so_4]" || q.CurrentIndex != 3 || q.Version != q0.Version+1 {
		t.Fatalf("after the move: %v current %d version %d (was %d)", *q.Items, q.CurrentIndex, q.Version, q0.Version)
	}
	if q.PositionMs != q0.PositionMs || q0.PositionMs == 0 {
		t.Fatalf("position %d, was %d", q.PositionMs, q0.PositionMs)
	}
	ev := e.p.take()
	updated, cmds := 0, 0
	for _, x := range ev {
		switch {
		case x.typ == "queue.updated":
			updated++
		case x.typ == "queue.command" && x.device == "phone":
			cmds++
			if m := x.data.(map[string]any); m["action"] != "items" || m["commandId"] != "c_move" {
				t.Fatalf("holder's command %v", m)
			}
		}
	}
	if cmds != 1 {
		t.Fatalf("holder got %d queue.command, want 1: %v", cmds, ev)
	}
	if updated != 1 {
		t.Fatalf("%d queue.updated, want 1: %v", updated, ev)
	}
	// A guard written against the list before another edit: 409 index_mismatch with the current queue.
	if _, err := e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "move", Indices: []int{4, 5}, At: ptr(0),
		SongIDs: []string{"so_5", "so_6"}}); code(err) != "index_mismatch" {
		t.Fatalf("stale guard: %v", err)
	}
	// Two moves at once: both apply, one version step each, the current song still current.
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.s.Edit(e.ctx, "u_1", "mac", EditInput{Op: "move", Indices: []int{0, 1}, At: ptr(4)})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	end := live()
	if end.Version != q.Version+2 || (*end.Items)[end.CurrentIndex] != "so_2" || len(*end.Items) != 6 {
		t.Fatalf("after two moves: %v current %d version %d", *end.Items, end.CurrentIndex, end.Version)
	}
	// guards belong to their form: songIds with indices, songId with from
	for _, in := range []EditInput{
		{Op: "move", From: ptr(0), At: ptr(1), SongIDs: []string{"so_5"}},
		{Op: "move", Indices: []int{0}, At: ptr(1), SongID: ptr("so_5")},
		{Op: "move", From: ptr(0), Indices: []int{1}, At: ptr(1)},
	} {
		if _, err := e.s.Edit(e.ctx, "u_1", "mac", in); !isBadParam(err) {
			t.Errorf("%+v: %v, want 400", in, err)
		}
	}
}

// A jump sent from the Mac to the phone playing the queue carries the sender's songId to the phone (§7.9.8), so a
// target whose list is older can tell before it plays.
func TestRoutedJumpCarriesSongID(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	e.playing("phone", "so_1", "so_2", "so_3")
	e.p.take()
	e.cmd("mac", CommandInput{Action: "jump", Index: ptr(2), SongID: ptr("so_3"), CommandID: "c_jump"})
	for _, x := range e.p.take() {
		if x.typ == "queue.command" && x.device == "phone" {
			args, _ := x.data.(map[string]any)["args"].(map[string]any)
			if args["index"] != 2 || args["songId"] != "so_3" {
				t.Fatalf("routed jump args %v", args)
			}
			return
		}
	}
	t.Fatal("the phone got no queue.command")
}
