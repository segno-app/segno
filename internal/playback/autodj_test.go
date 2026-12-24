package playback

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// Auto-DJ picker (BP-DJ-01), with a seeded random source.

var djNow = time.Date(2026, 11, 14, 12, 0, 0, 0, time.UTC)

func ago(days float64) int64 { return djNow.Add(-time.Duration(days * float64(day))).UnixMilli() }

// The rated stations share one formula; "liked" stands for all three.
func TestPickRated(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	none := map[string]bool{}
	only := func(cands []djCandidate, blocked map[string]bool, want string) {
		t.Helper()
		for range 200 {
			if got := pick("liked", cands, blocked, djNow, rnd); got != want {
				t.Fatalf("picked %s, want %s", got, want)
			}
		}
	}

	// Cooldown by rating: a 5★ album listened to 10 days ago (C = 14) is never picked.
	only([]djCandidate{
		{ID: "fresh", Added: ago(10), Rating: 5, LastListened: ago(10)},
		{ID: "old", Added: ago(2000), Rating: 4},
	}, none, "old")

	// An explicit skip doubles it: a 4★ listened 25 days ago is back (C = 21), skipped 30 days ago is not (2 × 21).
	only([]djCandidate{
		{ID: "skipped", Added: ago(10), Rating: 4, LastListened: ago(60), SkippedAt: ago(30)},
		{ID: "listened", Added: ago(10), Rating: 4, LastListened: ago(25)},
	}, none, "listened")

	// The previous album just started (one song played, not half) and a look-ahead album never reached are not
	// penalised; only a serve under 24 h without any play is held back.
	c := djCandidate{ID: "x", Added: ago(100), Rating: 4}
	started := c
	started.LastServed = ago(0.05)
	lookahead := c
	lookahead.LastServed = ago(3)
	for _, x := range []djCandidate{started, lookahead} {
		if ratedWeight(x, djNow) == 0 || ratedWeight(x, djNow) != ratedWeight(c, djNow) {
			t.Fatalf("serve without a listen penalised: %+v", x)
		}
	}
	only([]djCandidate{{ID: "pending", Added: ago(1), Rating: 5, LastServed: ago(0.1), Pending: true},
		{ID: "other", Added: ago(900), Rating: 4}}, none, "other")

	// Abandoned (played, under half): a normal cooldown from the serve, not doubled.
	ab := djCandidate{ID: "ab", Added: ago(10), Rating: 4, LastServed: ago(3), PartialAt: ago(3)}
	if ratedWeight(ab, djNow) != 0 {
		t.Fatal("abandoned album back after 3 days")
	}
	if ab.PartialAt, ab.LastServed = ago(25), ago(25); ratedWeight(ab, djNow) == 0 {
		t.Fatal("abandoned album penalised like a skip")
	}
	// The fallback never re-serves a pending album while another one exists.
	only([]djCandidate{{ID: "pending", Added: ago(10), LastServed: ago(0.01), Pending: true},
		{ID: "cool", Added: ago(10), Rating: 3, LastListened: ago(1)}}, none, "cool")

	// Recent beats old on average.
	cands := []djCandidate{{ID: "recent", Added: ago(30), Rating: 4, LastListened: ago(400)},
		{ID: "old", Added: ago(1500), Rating: 4, LastListened: ago(400)}}
	n := map[string]int{}
	for range 2000 {
		n[pick("liked", cands, none, djNow, rnd)]++
	}
	if n["recent"] <= 3*n["old"] || n["old"] == 0 {
		t.Fatalf("recent %d old %d", n["recent"], n["old"])
	}

	// Artist separation, dropped when nothing else is eligible.
	cands = []djCandidate{{ID: "same", Added: ago(10), Rating: 3, Artists: []string{"ar1"}},
		{ID: "other", Added: ago(3000), Rating: 3, Artists: []string{"ar2"}}}
	only(cands, map[string]bool{"ar1": true}, "other")
	cands[1].LastListened = ago(1) // the other artist's album is in cooldown: same artist again rather than nothing
	only(cands, map[string]bool{"ar1": true}, "same")

	// Nothing eligible: the one listened to longest ago.
	only([]djCandidate{{ID: "x", Added: ago(10), Rating: 4, LastListened: ago(2)}, {ID: "y", Added: ago(10), Rating: 4, LastListened: ago(5)}}, none, "y")
}

// The shared weight: ratingWeight (3:1, 4:2, 5:3) × recency (half-life 365 d since added, min 0.1) ×
// neglect (1 + min(1, days since listened / 730), never = 2); cooldown 3:45, 4:21, 5:14 days.
func TestRatedWeight(t *testing.T) {
	for _, tc := range []struct {
		c    djCandidate
		want float64
	}{
		{djCandidate{Rating: 3, Added: ago(0)}, 1 * 1 * 2},
		{djCandidate{Rating: 4, Added: ago(0)}, 2 * 1 * 2},
		{djCandidate{Rating: 5, Added: ago(0)}, 3 * 1 * 2},
		{djCandidate{Rating: 5, Added: ago(365)}, 3 * 0.5 * 2},
		{djCandidate{Rating: 4, Added: ago(730), LastListened: ago(365)}, 2 * 0.25 * 1.5},
		{djCandidate{Rating: 4, Added: ago(5000), LastListened: ago(2000)}, 2 * 0.1 * 2}, // recency floor, neglect cap
		{djCandidate{Rating: 3, Added: ago(0), LastListened: ago(44)}, 0},                // 3★ cooldown 45 d
		{djCandidate{Rating: 3, Added: ago(0), LastListened: ago(46)}, 1 * 1 * (1 + 46.0/730)},
		{djCandidate{Rating: 4, Added: ago(0), LastListened: ago(20)}, 0}, // 4★: 21 d
		{djCandidate{Rating: 5, Added: ago(0), LastListened: ago(13)}, 0}, // 5★: 14 d
		{djCandidate{Rating: 5, Added: ago(0), LastListened: ago(15)}, 3 * 1 * (1 + 15.0/730)},
		{djCandidate{Rating: 5, Added: ago(0), LastListened: ago(40), SkippedAt: ago(20)}, 0}, // skip: 28 d
	} {
		if got := ratedWeight(tc.c, djNow); math.Abs(got-tc.want) > 1e-9 {
			t.Errorf("%+v: weight %v, want %v", tc.c, got, tc.want)
		}
	}
}

func TestPickUniform(t *testing.T) {
	rnd := rand.New(rand.NewPCG(3, 4))
	cands := []djCandidate{
		{ID: "listened", LastListened: ago(10)},
		{ID: "skipped", LastListened: ago(100), SkippedAt: ago(45)},
		{ID: "pending", LastServed: ago(0.5), Pending: true},
		{ID: "unreached", LastServed: ago(3)},
	}
	for range 200 {
		if got := pick("unlistened", cands, nil, djNow, rnd); got != "unreached" {
			t.Fatalf("picked %s", got)
		}
	}
	if got := pick("unlistened", cands[:3], nil, djNow, rnd); got != "skipped" { // least recently listened, not pending
		t.Fatalf("fallback picked %s", got)
	}
}

func TestHalfListened(t *testing.T) {
	if got := halfListened([]int64{5, 9, 7}, 6); got != 5 { // 3 of 6 played: the half was reached at 5
		t.Fatalf("got %d", got)
	}
	if got := halfListened([]int64{9}, 6); got != 0 {
		t.Fatalf("one song of six counted as listened: %d", got)
	}
}
