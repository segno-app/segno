package playback

import (
	"testing"

	"segno/internal/catalog"
)

// BP-CONN-26: playedBy and a resume point's updatedBy carry the device's kind as Segno last stored it: also offline
// and signed out (token cleared, the row stays); null when Segno has no row for the id (revoked or deleted); a stored
// device without any kind information is "other", as on lastPlayer.
func TestPlayerRefKind(t *testing.T) {
	e := newEnv(t)
	e.s.Cat = &catalog.Catalog{St: e.s.St, Now: e.s.Now}
	must := func(q string, a ...any) {
		t.Helper()
		if _, err := e.s.St.W.Exec(q, a...); err != nil {
			t.Fatal(q, err)
		}
	}
	kind := func(r *PlayerRef) string {
		if r == nil {
			return "<no ref>"
		}
		if r.Kind == nil {
			return "<null>"
		}
		return *r.Kind
	}
	// Known: the phone (android) plays; Queue.playedBy and the live view agree with lastPlayer.
	e.p.setOnline("phone")
	e.playing("phone", "so_1", "so_2")
	l, err := e.s.Live(e.ctx, "u_1", "mac")
	if err != nil || l.Queue == nil {
		t.Fatal(err)
	}
	if got := kind(l.Queue.PlayedBy); got != "phone" || l.Queue.PlayedBy.DeviceName != "phone name" {
		t.Fatalf("playedBy %+v kind %s", l.Queue.PlayedBy, got)
	}
	if l.ActivePlayer == nil || l.ActivePlayer.DeviceID != "phone" {
		t.Fatalf("activePlayer %+v", l.ActivePlayer)
	}
	// A reported kind wins over the platform's; offline and signed out keep what was stored.
	must("UPDATE devices SET kind_reported = 'tablet', token_hash = NULL WHERE id = 'phone'")
	e.p.setOnline()
	l, _ = e.s.Live(e.ctx, "u_1", "mac")
	if got := kind(l.Queue.PlayedBy); got != "tablet" {
		t.Fatalf("offline, signed out: %s", got)
	}
	// Resume points: known (mac, macos → desktop), no kind information (other), no row (null).
	must("INSERT INTO devices(id, user_id, name, created_at, last_seen_at) VALUES('bare', 'u_1', 'Bare', 0, 0)")
	for _, c := range []struct{ album, device, want string }{
		{"al_1", "mac", "desktop"}, {"al_2", "bare", "other"}, {"al_3", "gone", "<null>"},
	} {
		must("INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, updated_at, updated_by) "+
			"VALUES('u_1', 'album', ?, 'so_1', 0, 1000, 5, ?)", c.album, c.device)
		pt, err := e.s.GetResume(e.ctx, "u_1", c.album)
		if err != nil {
			t.Fatal(err)
		}
		if got := kind(pt.UpdatedBy); got != c.want || pt.UpdatedBy.DeviceID != c.device {
			t.Errorf("%s: kind %s, want %s (%+v)", c.device, got, c.want, pt.UpdatedBy)
		}
	}
	// The removed device (revoked or deleted: the row goes): playedBy keeps the id, kind null.
	must("DELETE FROM devices WHERE id = 'phone'")
	l, _ = e.s.Live(e.ctx, "u_1", "mac")
	if l.Queue.PlayedBy == nil || l.Queue.PlayedBy.DeviceID != "phone" || l.Queue.PlayedBy.Kind != nil {
		t.Fatalf("removed device: %+v", l.Queue.PlayedBy)
	}
}
