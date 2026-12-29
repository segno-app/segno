package playback

import (
	"context"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"segno/internal/store"
)

// stationStore is a store with synthetic albums: add(id, artist, rating, tags…) adds a one-song album.
func stationStore(t *testing.T) (*store.Store, func(id, artist string, rating int, tags ...string)) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	artists := map[string]string{}
	add := func(id, artist string, rating int, tags ...string) {
		t.Helper()
		ar, ok := artists[artist]
		if !ok {
			ar = "ar_" + artist
			artists[artist] = ar
			if _, err := st.W.Exec("INSERT INTO artists(id, name, sort_name, sort_key, letter, key, updated_at, changed_seq) "+
				"VALUES(?, ?, ?, x'00', 'A', ?, 0, 1)", ar, artist, artist, artist); err != nil {
				t.Fatal(err)
			}
		}
		doc, _ := json.Marshal(map[string]any{"genres": tags})
		if _, err := st.W.Exec("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, "+
			"name_key, artist_key, doc, created_at, updated_at, changed_seq, song_count) "+
			"VALUES(?, 'main', ?, ?, ?, x'00', 'A', x'00', '', '', ?, 0, 0, 1, 1)", id, id, id, id, string(doc)); err != nil {
			t.Fatal(err)
		}
		// u1 and u2 rate alike; u_other's 5 stars never count for them (REQ-LIB-01).
		if _, err := st.W.Exec("INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES('u1', ?1, ?2, 1), ('u2', ?1, ?2, 1), "+
			"('u_other', ?1, 5, 1)", id, rating); err != nil {
			t.Fatal(err)
		}
		st.W.Exec("INSERT INTO album_artists VALUES(?, ?, 1, 0, ?)", id, ar, artist)
	}
	return st, add
}

// Stations (REQ-DJ-02): Liked = rating >= 3; Calm = rating >= 3, not disliked on Calm, and either
// judged (a Calm or Energy dislike by this user) or no harsh tag on the album or its album artists' other albums;
// Energy = rating >= 4, not disliked on Energy, and either judged or no calm tag on the album (tags without "metal").
// Once judged, only the dislikes decide; not judged, plain rock plays on both.
func TestCalmEnergyStations(t *testing.T) {
	ctx := context.Background()
	st, add := stationStore(t)
	add("seed", "Calm Band", 4, "Post-Rock", "Ambient")
	add("three", "Prog Band", 3, "Progressive Metal")
	add("harsh", "Core Band", 5, "Black-Metal")
	add("sibling", "Core Band", 4, "Ambient")            // its artist has a harsh album, but ambient is a calm tag: neither
	add("rock", "Rockers", 4, "Rock", "Hard Rock")       // neither harsh nor calm: both
	add("progmetal", "Proggers", 4, "Progressive Metal") // "metal" tags are never calm: both
	add("score", "Composer", 4, "Film Score")            // …core except score
	add("metalcore", "Kids", 4, "Metal.core")            // '.' read as a space, still ends in core
	add("deathE", "Grim", 4, "Death Metal")              // only an Energy dislike: Calm despite the tag
	add("jazzC", "Trio", 4, "Jazz")                      // only a Calm dislike: Energy despite the tag
	add("bothD", "Quartet", 5, "Jazz")                   // dislikes on both: neither
	add("calm3", "Grim", 3, "Death Metal")               // judged by a Calm dislike, but 3★ is never Energy
	add("low", "Low Rated", 2, "Jazz")                   // the rating keeps it out
	add("mixedjazz", "Mixed", 4, "Jazz")                 // the artist's harsh album is removed: calm
	add("mixedgone", "Mixed", 4, "Grindcore")
	add("goneX", "Was There", 4, "Jazz")
	add("unrated", "New", 0, "Death Metal")
	add("vapunk", "various artists", 4, "Punk")       // a harsh compilation…
	add("vajazz", "various artists", 4, "Jazz")       // …keeps no other compilation off Calm
	add("songwriter", "Bard", 4, "Singer/Songwriter") // '/' read as a space: a calm tag
	st.W.Exec("UPDATE albums SET removed_at = 1 WHERE id IN ('goneX', 'mixedgone')")

	s := &Service{St: st, Now: time.Now}
	dislike := func(user, station, id string, on bool) {
		t.Helper()
		if err := s.SetDislike(ctx, user, station, id, on); err != nil {
			t.Fatal(err)
		}
	}
	dislike("u1", "energy", "deathE", true)
	dislike("u1", "calm", "jazzC", true)
	dislike("u1", "calm", "bothD", true)
	dislike("u1", "energy", "bothD", true)
	dislike("u1", "calm", "calm3", true)
	isCand := func(user, station, id string) bool {
		t.Helper()
		cs, _, err := s.djCandidates(ctx, user, station, stationCond(station), nil, nil, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(cs, func(c djCandidate) bool { return c.ID == id })
	}
	checkFor := func(user, id string, liked, calm, energy bool) {
		t.Helper()
		for station, w := range map[string]bool{"liked": liked, "calm": calm, "energy": energy} {
			if isCand(user, station, id) != w {
				t.Errorf("%s %s: want %s %v", user, id, station, w)
			}
		}
	}
	check := func(id string, liked, calm, energy bool) { t.Helper(); checkFor("u1", id, liked, calm, energy) }
	check("seed", true, true, false)
	check("three", true, true, false)
	check("harsh", true, false, true)
	check("sibling", true, false, false)
	check("rock", true, true, true)
	check("progmetal", true, true, true)
	check("score", true, true, false)
	check("metalcore", true, false, true)
	check("deathE", true, true, false)
	check("vapunk", true, false, true)
	check("vajazz", true, true, false)
	check("songwriter", true, true, false)
	check("jazzC", true, false, true)
	check("bothD", true, false, false)
	check("calm3", true, false, false)
	check("low", false, false, false)
	check("mixedjazz", true, true, false)
	check("goneX", false, false, false)
	check("unrated", false, false, false)
	if !isCand("u1", "unlistened", "unrated") {
		t.Error("unrated: want unlistened")
	}
	// Dislikes are per user: for u2 nothing is judged and the tags decide.
	checkFor("u2", "deathE", true, false, true) // death metal not judged: Energy only
	checkFor("u2", "jazzC", true, true, false)  // jazz not judged: never Energy
	checkFor("u2", "bothD", true, true, false)

	list, err := s.StationList(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	var ids []string
	for _, x := range list {
		counts[x.ID] = x.AlbumCount
		ids = append(ids, x.ID)
	}
	if !slices.Equal(ids, []string{"unlistened", "liked", "calm", "energy"}) ||
		counts["unlistened"] != 1 || counts["liked"] != 16 || counts["calm"] != 9 || counts["energy"] != 6 {
		t.Fatalf("stations %v %v", ids, counts)
	}

	// Judging an unjudged calm album: a Calm dislike takes seed off Calm and, now judged, onto Energy (4★); undo
	// makes it unjudged again, back to the tags.
	dislike("u1", "calm", "seed", true)
	dislike("u1", "calm", "seed", true) // idempotent
	check("seed", true, false, true)
	checkFor("u2", "seed", true, true, false)
	if dis, _ := s.Disliked(ctx, "u1", "seed"); !slices.Equal(dis, []string{"calm"}) {
		t.Fatalf("disliked %v", dis)
	}
	dislike("u1", "calm", "seed", false)
	check("seed", true, true, false)
	// A Liked dislike does not judge: it only keeps the album off Liked.
	dislike("u1", "liked", "harsh", true)
	check("harsh", false, false, true)
	for _, old := range []string{"work", "workout", "occasional"} {
		if err := s.SetDislike(ctx, "u1", old, "seed", true); !errors.Is(err, ErrNoStation) {
			t.Fatalf("old station %s: %v", old, err)
		}
	}
	if err := s.SetDislike(ctx, "u1", "calm", "goneX", true); !errors.Is(err, ErrNoAlbum) {
		t.Fatalf("removed album: %v", err)
	}
}

// A dislike is not a skip: it deletes the station's serves of the album, so on the other stations
// the album is not pending, skipped or abandoned and keeps its normal cooldown; a later skip of it is ignored; a skip
// without a dislike still doubles the cooldown; undo makes it a candidate again.
func TestDislikeIsNotASkip(t *testing.T) {
	ctx := context.Background()
	st, add := stationStore(t)
	add("seed", "Calm Band", 4)  // Liked and Calm
	add("three", "Prog Band", 3) // Liked and Calm
	now := time.Now()
	s := &Service{St: st, Now: func() time.Time { return now }}
	serve := func(station, album string) {
		t.Helper()
		if _, err := st.W.Exec("INSERT INTO autodj_served (user_id, station, album_id, served_at) VALUES ('u1', ?, ?, ?)",
			station, album, now.Add(-time.Minute).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	cand := func(station, album string) *djCandidate {
		t.Helper()
		cs, _, err := s.djCandidates(ctx, "u1", station, stationCond(station), nil, nil, now)
		if err != nil {
			t.Fatal(err)
		}
		for i := range cs {
			if cs[i].ID == album {
				return &cs[i]
			}
		}
		return nil
	}

	// Served on Calm, the client skips with the thumbs-down: next(skipped) may even arrive first.
	serve("calm", "seed")
	if c := cand("liked", "seed"); !c.Pending {
		t.Fatalf("served: want pending on Liked, got %+v", c)
	}
	if err := s.recordSkip(ctx, "u1", "calm", "seed", now); err != nil {
		t.Fatal(err)
	}
	if err := s.SetDislike(ctx, "u1", "calm", "seed", true); err != nil {
		t.Fatal(err)
	}
	if c := cand("liked", "seed"); c == nil || c.Pending || c.SkippedAt != 0 || c.PartialAt != 0 || c.LastServed != 0 ||
		ratedWeight(*c, now) == 0 {
		t.Fatalf("after dislike: want a fresh eligible Liked candidate, got %+v", c)
	}
	if cand("calm", "seed") != nil {
		t.Fatal("disliked album still a Calm candidate")
	}
	// A skip of a disliked album is ignored, even if a serve is left.
	serve("calm", "seed")
	if err := s.recordSkip(ctx, "u1", "calm", "seed", now); err != nil {
		t.Fatal(err)
	}
	var n int
	st.R.QueryRow("SELECT count(*) FROM autodj_served WHERE skipped_at IS NOT NULL").Scan(&n)
	if n != 0 {
		t.Fatalf("skip of a disliked album recorded: %d", n)
	}

	// Skip without a dislike: unchanged (skipped_at set, cooldown doubled).
	serve("liked", "three")
	if err := s.recordSkip(ctx, "u1", "liked", "three", now); err != nil {
		t.Fatal(err)
	}
	if c := cand("calm", "three"); c == nil || c.SkippedAt == 0 || eligible(*c, now.Add(46*day), ratingCooldown[3]) {
		t.Fatalf("plain skip: want skipped with a doubled cooldown, got %+v", c)
	}

	// Undo: back on Calm and eligible.
	if err := s.SetDislike(ctx, "u1", "calm", "seed", false); err != nil {
		t.Fatal(err)
	}
	st.W.Exec("DELETE FROM autodj_served WHERE album_id = 'seed'") // the serve added after the dislike would keep it pending
	if c := cand("calm", "seed"); c == nil || ratedWeight(*c, now) == 0 {
		t.Fatalf("undo: %+v", c)
	}
}

// Every station names an icon from the vocabulary (contract §10.1).
// icons is the station icon vocabulary (contract §10.1); "radio" is the generic default for an unknown value.
var icons = []string{"radio", "sparkle", "heart", "leaf", "bolt"}

func TestStationIcons(t *testing.T) {
	want := map[string]string{"unlistened": "sparkle", "liked": "heart", "calm": "leaf", "energy": "bolt"}
	for _, st := range Stations {
		if st.Icon != want[st.ID] || !slices.Contains(icons, st.Icon) {
			t.Errorf("station %s icon %q, want %q from %v", st.ID, st.Icon, want[st.ID], icons)
		}
	}
	if len(Stations) != len(want) || icons[0] != "radio" {
		t.Errorf("stations %d, icons %v", len(Stations), icons)
	}
}

// Fallbacks: a station whose pool is empty (filter, dislikes, exclude) picks from Liked; an empty Liked
// plays a random album of the library; nothing to play only when every album is in exclude.
func TestStationFallback(t *testing.T) {
	ctx := context.Background()
	st, add := stationStore(t)
	add("liked", "Band", 3) // Liked and Calm, not Energy
	add("low", "Other", 2)  // on no station
	s := &Service{St: st, Now: time.Now}
	rnd := rand.New(rand.NewPCG(1, 2))
	next := func(station string, exclude ...string) (string, error) {
		t.Helper()
		return s.nextAlbumID(ctx, "u1", station, exclude, nil, time.Now(), rnd)
	}
	for _, station := range []string{"unlistened", "energy", "liked"} { // no unrated, no 4★: both fall back to Liked
		if id, err := next(station); err != nil || id != "liked" {
			t.Fatalf("%s: %q %v", station, id, err)
		}
	}
	if id, err := next("calm", "liked"); err != nil || id != "low" { // Calm and Liked empty after exclude: random
		t.Fatalf("calm, liked queued: %q %v", id, err)
	}
	if err := s.SetDislike(ctx, "u1", "liked", "liked", true); err != nil {
		t.Fatal(err)
	}
	if id, err := next("unlistened", "low"); err != nil || id != "liked" { // the random album may be a Liked-disliked one
		t.Fatalf("liked disliked: %q %v", id, err)
	}
	if _, err := next("energy", "liked", "low"); !errors.Is(err, ErrNothingToPlay) {
		t.Fatalf("all excluded: %v", err)
	}
}

// Skip repro: Liked pool of 6, queue [A, B], the user skips A (next with skipped A, exclude per §10.1).
// The other albums were all just served (pending), so the last-resort order must not hand A back: not pending, then
// pending, then skipped on this station in the last 24 h.
func TestSkippedAlbumIsLastResort(t *testing.T) {
	ctx := context.Background()
	st, add := stationStore(t)
	for _, id := range []string{"A", "B", "C", "D", "E", "F"} {
		add(id, "Band "+id, 4)
	}
	now := time.Now()
	s := &Service{St: st, Now: func() time.Time { return now }}
	rnd := rand.New(rand.NewPCG(1, 2))
	serve := func(album string, ago time.Duration) {
		t.Helper()
		if _, err := st.W.Exec("INSERT INTO autodj_served (user_id, station, album_id, served_at) VALUES ('u1', 'liked', ?, ?)",
			album, now.Add(-ago).UnixMilli()); err != nil {
			t.Fatal(err)
		}
	}
	next := func(exclude ...string) string {
		t.Helper()
		id, err := s.nextAlbumID(ctx, "u1", "liked", exclude, nil, now, rnd)
		if err != nil {
			t.Fatal(err)
		}
		serve(id, 0)
		return id
	}
	for i, id := range []string{"C", "D", "E", "F"} { // earlier refills today, not played
		serve(id, time.Duration(4-i)*time.Hour)
	}
	serve("A", 2*time.Minute)
	serve("B", time.Minute)

	if err := s.recordSkip(ctx, "u1", "liked", "A", now); err != nil {
		t.Fatal(err)
	}
	x := next("A", "B") // the skip's own next: A is still in the queue
	if x == "A" || x == "B" {
		t.Fatalf("skip answer %s", x)
	}
	if got := next("B", x); got == "A" { // the refill after A left the queue
		t.Fatal("skipped album A came straight back")
	}
	// Only when everything else is excluded may A come back.
	if got := next("B", "C", "D", "E", "F"); got != "A" {
		t.Fatalf("all others excluded: %s", got)
	}
}

// Last resort among skipped-today albums: the one skipped longest ago; a skip older than 24 h is not last resort.
func TestPickSkippedTodayOrder(t *testing.T) {
	rnd := rand.New(rand.NewPCG(1, 2))
	now := time.Now()
	ms := func(d time.Duration) int64 { return now.Add(-d).UnixMilli() }
	cands := []djCandidate{
		{ID: "recent", Rating: 4, SkippedAt: ms(time.Hour), SkippedToday: ms(time.Hour), LastServed: ms(time.Hour)},
		{ID: "morning", Rating: 4, SkippedAt: ms(5 * time.Hour), SkippedToday: ms(5 * time.Hour), LastServed: ms(5 * time.Hour)},
	}
	if got := pick("liked", cands, nil, now, rnd); got != "morning" {
		t.Fatalf("skipped today: %s", got)
	}
	cands = append(cands, djCandidate{ID: "pending", Rating: 4, LastServed: ms(time.Minute), Pending: true})
	if got := pick("liked", cands, nil, now, rnd); got != "pending" {
		t.Fatalf("pending before skipped today: %s", got)
	}
	cands = append(cands, djCandidate{ID: "yesterday", Rating: 4, SkippedAt: ms(30 * time.Hour), LastServed: ms(30 * time.Hour)})
	if got := pick("liked", cands, nil, now, rnd); got != "yesterday" {
		t.Fatalf("skip older than 24 h: %s", got)
	}
}

// BP-DJ-02: every station has a one-line summary (at most 45 characters) and a description of two or three sentences;
// the numbers in Liked's text are those of the picker.
func TestStationTexts(t *testing.T) {
	for _, st := range Stations {
		if n := len([]rune(st.Summary)); n == 0 || n > 45 {
			t.Errorf("%s: summary %q has %d characters", st.ID, st.Summary, n)
		}
		n := strings.Count(st.Description, ". ") + 1
		if !strings.HasSuffix(st.Description, ".") || n < 2 || n > 3 {
			t.Errorf("%s: description has %d sentences: %q", st.ID, n, st.Description)
		}
	}
	if ratingWeight[5] != 3*ratingWeight[3] || ratingWeight[4] != 2*ratingWeight[3] {
		t.Errorf("Liked's description says 5 stars three times and 4 stars twice as often as 3: %v", ratingWeight)
	}
}
