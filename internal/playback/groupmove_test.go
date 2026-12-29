package playback

import (
	"fmt"
	"sync"
	"testing"
)

func isBadParam(err error) bool { _, ok := err.(*ErrBadParam); return ok }

// A group move through POST /live/command (edit_move) is one atomic change: one itemsVersion step, one live.updated;
// the current song and its position stay. A stale baseItemsVersion is 409; two concurrent moves both apply.
func TestEditGroupMove(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	q0 := e.playing("phone", "so_1", "so_2", "so_3", "so_4", "so_5", "so_6")
	e.patch("phone", PlaybackPatch{QueueID: q0.ID, Index: ptr(1), PositionMs: 30000})
	live := func() *Queue {
		t.Helper()
		l, err := e.s.Live(e.ctx, "u_1", "mac")
		if err != nil || l.Queue == nil {
			t.Fatalf("live: %v", err)
		}
		return l.Queue
	}
	q0 = live()
	e0 := *q0.Entries
	e.p.take()
	res, _, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{
		Action:   "edit_move",
		EntryIDs: []string{e0[4].EntryID, e0[5].EntryID},
		ToIndex:  ptr(0),
	})
	if err != nil {
		t.Fatal(err)
	}
	q := res.Live.Queue
	if fmt.Sprint(q.SongIDs()) != "[so_5 so_6 so_1 so_2 so_3 so_4]" || q.CurrentIndex() != 3 || q.ItemsVersion != q0.ItemsVersion+1 {
		t.Fatalf("after the move: %v current %d itemsVersion %d (was %d)", q.SongIDs(), q.CurrentIndex(), q.ItemsVersion, q0.ItemsVersion)
	}
	if q.Playback.PositionMs != q0.Playback.PositionMs || q0.Playback.PositionMs == 0 {
		t.Fatalf("position %d, was %d", q.Playback.PositionMs, q0.Playback.PositionMs)
	}
	ev := e.p.take()
	if !has(ev, "live.updated") {
		t.Fatalf("expected live.updated, got %v", ev)
	}
	if _, _, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{
		Action:           "edit_move",
		EntryIDs:         []string{e0[4].EntryID, e0[5].EntryID},
		ToIndex:          ptr(0),
		BaseItemsVersion: q0.ItemsVersion,
	}); code(err) != "version_conflict" {
		t.Fatalf("stale baseItemsVersion: %v", err)
	}
	curEntries := *q.Entries
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Add(1)
		ids := []string{curEntries[2*i].EntryID, curEntries[2*i+1].EntryID}
		go func() {
			defer wg.Done()
			_, _, errs[i] = e.s.Command(e.ctx, "u_1", "mac", CommandInput{
				Action:   "edit_move",
				EntryIDs: ids,
				ToIndex:  ptr(4),
			})
		}()
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	end := live()
	if end.ItemsVersion != q.ItemsVersion+2 || end.SongIDs()[end.CurrentIndex()] != "so_2" || len(*end.Entries) != 6 {
		t.Fatalf("after two moves: %v current %d itemsVersion %d", end.SongIDs(), end.CurrentIndex(), end.ItemsVersion)
	}
	for _, in := range []CommandInput{
		{Action: "edit_move", EntryID: curEntries[0].EntryID, EntryIDs: []string{curEntries[1].EntryID}, ToIndex: ptr(1)},
		{Action: "edit_move", EntryIDs: []string{curEntries[0].EntryID, curEntries[0].EntryID}, ToIndex: ptr(1)},
		{Action: "edit_move", EntryID: curEntries[0].EntryID},
		{Action: "edit_insert", SongID: ptr("so_1"), SongIDs: &[]string{"so_2"}},
	} {
		if _, _, err := e.s.Command(e.ctx, "u_1", "mac", in); !isBadParam(err) {
			t.Errorf("%+v: %v, want 400", in, err)
		}
	}
	for _, to := range []int{-1, 6} {
		if _, _, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{
			Action:  "edit_move",
			EntryID: curEntries[0].EntryID,
			ToIndex: ptr(to),
		}); code(err) != "index_mismatch" {
			t.Errorf("toIndex=%d: %v, want index_mismatch", to, err)
		}
	}
}

func TestRoutedJumpCarriesEntryAndSongID(t *testing.T) {
	e := newEnv(t)
	e.p.setOnline("phone", "mac")
	q := e.playing("phone", "so_1", "so_2", "so_3")
	entries := *q.Entries
	e.p.take()
	e.cmd("mac", CommandInput{Action: "jump", EntryID: entries[2].EntryID, SongID: ptr("so_3")})
	for _, x := range e.p.take() {
		if x.typ == "queue.control" && x.device == "phone" {
			ctrl := x.data.(QueueControlData).Control
			if ctrl["action"] != "jump" || ctrl["entryId"] != entries[2].EntryID || ctrl["songId"] != "so_3" {
				t.Fatalf("routed jump control %+v", ctrl)
			}
			return
		}
	}
	t.Fatal("the phone got no queue.control")
}
