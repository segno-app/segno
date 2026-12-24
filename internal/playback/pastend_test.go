package playback

import (
	"errors"
	"testing"
)

// BP-CONN-41: an index past the end of the list with a guard is 409 index_mismatch with current (the guarded song is not
// there); without a guard 400. Mistakes for every list (negative index, count below 1, an index twice) stay 400.
func TestGuardedIndexPastEnd(t *testing.T) {
	e := newEnv(t)
	q, lease := e.start() // so_1 so_2 so_3, phone holds it
	conflict := func(name string, err error) {
		t.Helper()
		var c *ErrConflict
		if !errors.As(err, &c) || c.Code != "index_mismatch" || c.Current == nil || c.Current.Items == nil || len(*c.Current.Items) != 3 {
			t.Errorf("%s: %v, want 409 index_mismatch with current", name, err)
		}
	}
	bad := func(name string, err error) {
		t.Helper()
		if !isBadParam(err) {
			t.Errorf("%s: %v, want 400", name, err)
		}
	}
	edit := func(in EditInput) error { _, err := e.s.Edit(e.ctx, "u_1", "mac", in); return err }
	for _, c := range []struct {
		name    string
		guarded EditInput
		plain   EditInput
	}{
		{"remove indices", EditInput{Op: "remove", Indices: []int{3}, SongIDs: []string{"so_3"}}, EditInput{Op: "remove", Indices: []int{3}}},
		{"remove from", EditInput{Op: "remove", From: ptr(3), SongIDs: []string{"so_3"}}, EditInput{Op: "remove", From: ptr(3)}},
		{"remove count", EditInput{Op: "remove", From: ptr(2), Count: ptr(2), SongIDs: []string{"so_3", "so_4"}},
			EditInput{Op: "remove", From: ptr(2), Count: ptr(2)}},
		{"move indices", EditInput{Op: "move", Indices: []int{3}, At: ptr(0), SongIDs: []string{"so_3"}},
			EditInput{Op: "move", Indices: []int{3}, At: ptr(0)}},
		{"move at", EditInput{Op: "move", Indices: []int{0, 1}, At: ptr(2), SongIDs: []string{"so_1", "so_2"}},
			EditInput{Op: "move", Indices: []int{0, 1}, At: ptr(2)}},
		{"move from", EditInput{Op: "move", From: ptr(3), At: ptr(0), SongID: ptr("so_3")}, EditInput{Op: "move", From: ptr(3), At: ptr(0)}},
		{"move from at", EditInput{Op: "move", From: ptr(0), At: ptr(3), SongID: ptr("so_1")}, EditInput{Op: "move", From: ptr(0), At: ptr(3)}},
		{"insert at", EditInput{Op: "insert", At: ptr(4), SongID: ptr(""), SongIDs: []string{"so_4"}},
			EditInput{Op: "insert", At: ptr(4), SongIDs: []string{"so_4"}}},
	} {
		conflict(c.name, edit(c.guarded))
		bad(c.name+" without guard", edit(c.plain))
	}
	bad("negative index", edit(EditInput{Op: "remove", Indices: []int{-1, 5}, SongIDs: []string{"so_1", "so_2"}}))
	bad("negative index last", edit(EditInput{Op: "remove", Indices: []int{5, -1}, SongIDs: []string{"so_1", "so_2"}}))
	bad("move from without at", edit(EditInput{Op: "move", From: ptr(3), SongID: ptr("so_3")}))
	bad("move from, at negative", edit(EditInput{Op: "move", From: ptr(3), At: ptr(-1), SongID: ptr("so_3")}))
	bad("move indices, at negative", edit(EditInput{Op: "move", Indices: []int{3}, At: ptr(-1), SongIDs: []string{"so_3"}}))
	bad("move songIds not one per index", edit(EditInput{Op: "move", Indices: []int{3, 4}, At: ptr(0), SongIDs: []string{"so_3"}}))
	bad("count 0", edit(EditInput{Op: "remove", From: ptr(5), Count: ptr(0), SongIDs: []string{}}))
	bad("an index twice", edit(EditInput{Op: "move", Indices: []int{5, 5}, At: ptr(0), SongIDs: []string{"so_1", "so_1"}}))

	// jump (§7.9.5) and the holder's track write (§7.6) without If-Match.
	_, err := e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "jump", Index: ptr(3), SongID: ptr("so_3")})
	conflict("jump", err)
	_, err = e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "jump", Index: ptr(3)})
	bad("jump without guard", err)
	_, err = e.s.Command(e.ctx, "u_1", "mac", CommandInput{Action: "jump", Index: ptr(-1), SongID: ptr("so_1")})
	bad("jump negative", err)
	_, err = e.s.Playback(e.ctx, "u_1", "phone", q, lease, -1, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3), SongID: ptr("so_3")})
	conflict("track", err)
	_, err = e.s.Playback(e.ctx, "u_1", "phone", q, lease, -1, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(3)})
	bad("track without guard", err)
	_, err = e.s.Playback(e.ctx, "u_1", "phone", q, lease, -1, PlaybackInput{Kind: "track", Cause: "next", CurrentIndex: ptr(-1), SongID: ptr("so_1")})
	bad("track negative", err)
}
