package playback

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"math/rand/v2"
	"sort"
	"strconv"
	"strings"
	"time"

	"segno/internal/catalog"
)

// Auto-DJ (REQ-DJ-01, BP-DJ-01): a station hands the client one album at a time; the client appends
// its songs with the normal queue PUT. Constants in code (REQ-OPS-01).

// Station is one built-in Auto-DJ preset; ids and names are stable (REQ-DJ-01).
type Station struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Summary     string `json:"summary"`     // one line, at most 45 characters (BP-DJ-02)
	Description string `json:"description"` // two or three sentences from the station's rules (BP-DJ-02)
	Icon        string `json:"icon"`        // semantic keyword, mapped by the client to its own icon set (contract §10.1)
	AlbumCount  int    `json:"albumCount"`  // albums the station can pick from (cooldowns aside), so a client can grey out an empty one
	cond        string // SQL condition on album a
}

// ErrNothingToPlay is 404 nothing_to_play: nothing to play even after the fallbacks (every album is in exclude).
var ErrNothingToPlay = errors.New("nothing_to_play")

// Stations are the built-in presets, in display order (REQ-DJ-01). Summary and Description (BP-DJ-02) say what the rules below do; TestStationTexts keeps their numbers in step with the constants.
var Stations = []Station{
	{ID: "unlistened", Name: "Unrated", Summary: "Albums you have not rated yet",
		Description: "Plays albums you have not rated yet, one whole album at a time, each as likely as the next. " +
			"An album rests " + days(djUniformDays) + " days after you listened to it, twice as long after a skip. " +
			"Once you rate it, it leaves this station.",
		Icon: "sparkle", cond: "coalesce(u.rating, 0) = 0"},
	{ID: "liked", Name: "Liked", Summary: "Rated 3 to 5 stars, the best more often",
		Description: "Plays your albums rated 3 to 5 stars, one whole album at a time. " +
			"A 5-star album comes up three times and a 4-star album twice as often as a 3-star one, recently added and " +
			"long unheard albums more often still. After a listen an album rests " + days(ratingCooldown[5]) + ", " +
			days(ratingCooldown[4]) + " or " + days(ratingCooldown[3]) + " days (5, 4 or 3 stars), twice as long after a skip.",
		Icon: "heart", cond: "u.rating >= 3"},
	{ID: "calm", Name: "Calm", Summary: "Rated 3 to 5 stars, without the harsh ones",
		Description: "Plays your albums rated 3 to 5 stars that you have not disliked here, picked as on Liked. " +
			"Until you dislike an album on Calm or Energy its tags decide: nothing tagged death, black, thrash, grind, " +
			"sludge, punk, …core or the like, and no artist with such an album. An album you disliked on Energy can play here.",
		Icon: "leaf", cond: "u.rating >= 3 AND (" + judged + " OR " + tagsCalm + ")"},
	{ID: "energy", Name: "Energy", Summary: "Rated 4 or 5 stars, the loud ones",
		Description: "Plays your albums rated 4 or 5 stars that you have not disliked here, picked as on Liked. " +
			"Until you dislike an album on Calm or Energy its tags decide: nothing tagged jazz, ambient, folk, blues, " +
			"classical, soundtrack or the like, unless the tag also says metal. An album you disliked on Calm can play here.",
		Icon: "bolt", cond: "u.rating >= 4 AND (" + judged + " OR NOT " + tagged("a", calmTag) + ")"},
}

func days(d float64) string { return strconv.FormatFloat(d, 'f', -1, 64) }

// Calm and Energy (REQ-DJ-02): dislikes are the only judgement. An album the user has disliked on
// neither station is not judged yet and the tags decide: Calm unless the album has a harsh tag or one of its album
// artists (role 1, Various Artists aside) has a non-removed album with one; Energy unless the album itself has a calm tag (so plain rock may
// play on both). Once it has a dislike on either station, only the dislikes decide (the disliked station's own dislike already keeps it out through stationAlbums). Genres are the
// album's ($.genres: the sidecar's tags, else the files' GENRE, BP-TAG-06), lower-cased with '-', '.' and '/' read as spaces, matched by substring.
var harshTerms = []string{"death", "black", "grind", "thrash", "sludge", "punk", "extreme", "groove metal"}

// calmTerms keep a not-judged album off Energy, matched only on tags without "metal" (REQ-DJ-02).
var calmTerms = []string{"jazz", "fusion", "ambient", "post rock", "progressive rock", "art rock", "space rock",
	"psychedelic", "krautrock", "shoegaze", "slowcore", "folk", "acoustic", "blues", "soul", "country", "bluegrass",
	"singer songwriter", "classical", "neoclassical", "piano", "soundtrack", "score", "trip hop", "downtempo", "new age",
	"lounge", "chillout"}

const tagValue = "replace(replace(replace(lower(g.value), '-', ' '), '.', ' '), '/', ' ')"

var (
	// endsCore is "…core" except score and slowcore (so "Film Score" is not harsh).
	endsCore = "(" + tagValue + " LIKE '%core' AND " + tagValue + " NOT LIKE '%score' AND " + tagValue + " NOT LIKE '%slowcore')"
	harsh    = "(" + likeAny(harshTerms) + " OR " + endsCore + ")"
	calmTag  = "(" + tagValue + " NOT LIKE '%metal%' AND " + likeAny(calmTerms) + ")"

	// harshArtists leaves out Various Artists: one harsh compilation would keep every compilation off Calm.
	harshArtists = "SELECT x.artist_id FROM album_artists x JOIN albums b ON b.id = x.album_id AND b.removed_at IS NULL " +
		"JOIN artists ar ON ar.id = x.artist_id AND ar.key != 'various artists' WHERE x.role = 1 AND " + tagged("b", harsh)
	// tagsCalm is Calm's tag fallback for album a.
	tagsCalm = "(NOT " + tagged("a", harsh) + " AND NOT EXISTS (SELECT 1 FROM album_artists aa " +
		"WHERE aa.album_id = a.id AND aa.role = 1 AND aa.artist_id IN (" + harshArtists + ")))"
	// judged is true when user ?1 has disliked album a on Calm or Energy.
	judged = "EXISTS (SELECT 1 FROM autodj_dislikes d WHERE d.user_id = ?1 AND d.album_id = a.id AND d.station IN ('calm', 'energy'))"
)

func likeAny(terms []string) string {
	s := make([]string, len(terms))
	for i, t := range terms {
		s[i] = tagValue + " LIKE '%" + t + "%'"
	}
	return "(" + strings.Join(s, " OR ") + ")"
}

// tagged is true when album alias has a genre matching cond.
func tagged(alias, cond string) string {
	return "EXISTS (SELECT 1 FROM json_each(" + alias + ".doc, '$.genres') g WHERE " + cond + ")"
}

// stationAlbums is the albums a station draws from for a user (alias a; args ?1 user, ?2 station; station condition
// appended, which may use ?1): albums the user disliked on the station are left out.
const stationAlbums = "FROM albums a LEFT JOIN user_albums u ON u.user_id = ?1 AND u.album_id = a.id WHERE a.removed_at IS NULL AND a.song_count > 0 AND a.id NOT IN " +
	"(SELECT album_id FROM autodj_dislikes WHERE user_id = ?1 AND station = ?2) AND "

// stationCond is the station's SQL condition, "" for an unknown station.
func stationCond(id string) string {
	for _, st := range Stations {
		if st.ID == id {
			return st.cond
		}
	}
	return ""
}

// StationList returns the stations with the user's album counts (one count query each; a few thousand albums).
func (s *Service) StationList(ctx context.Context, user string) ([]Station, error) {
	out := make([]Station, len(Stations))
	for i, st := range Stations {
		out[i] = st
		if err := s.St.R.QueryRowContext(ctx, "SELECT count(*) "+stationAlbums+st.cond, user, st.ID).Scan(&out[i].AlbumCount); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ErrNoAlbum is 404 not_found for a dislike of an unknown or removed album.
var ErrNoAlbum = errors.New("no such album")

// SetDislike adds (on) or removes the user's dislike of album on station (REQ-DJ-02, BP-DJ-01): a disliked album is never
// picked or counted on that station. Both are idempotent; removing needs no album, so a removed album can be undone.
// A dislike is not a skip (BP-DJ-01): it also deletes the user's serves of the album on that station, so the album
// is not pending, abandoned or skipped anywhere and its rotation on the other stations goes by its listens alone. A
// dislike also takes the album out of the station's parked DJ queue (dropDisliked).
func (s *Service) SetDislike(ctx context.Context, user, station, album string, on bool) error {
	if err := s.RecordDislike(ctx, user, station, album, on); err != nil || !on {
		return err
	}
	return s.dropDisliked(ctx, user, station, album) // out of the station's parked queue at once (BP-CONN-34 rule 4)
}

// RecordDislike is SetDislike's database rows alone: it touches no queue, lease or live state, so a second process
// (segno autodj-dislike) may call it while the server runs. The parked DJ queue drops the album at the station's next
// start (BP-CONN-34 rule 4).
func (s *Service) RecordDislike(ctx context.Context, user, station, album string, on bool) error {
	if stationCond(station) == "" {
		return ErrNoStation
	}
	if on {
		var n int
		if err := s.St.R.QueryRowContext(ctx, "SELECT count(*) FROM albums WHERE id = ? AND removed_at IS NULL", album).Scan(&n); err != nil {
			return err
		}
		if n == 0 {
			return ErrNoAlbum
		}
	}
	return s.St.Write(ctx, func(tx *sql.Tx) error {
		if !on {
			_, err := tx.ExecContext(ctx, "DELETE FROM autodj_dislikes WHERE user_id = ? AND station = ? AND album_id = ?", user, station, album)
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO autodj_dislikes (user_id, station, album_id, created_at) VALUES (?, ?, ?, ?)",
			user, station, album, s.Now().UnixMilli()); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "DELETE FROM autodj_served WHERE user_id = ? AND station = ? AND album_id = ?", user, station, album)
		return err
	})
}

// Disliked is the stations, in station order, that the user disliked the album on.
func (s *Service) Disliked(ctx context.Context, user, album string) ([]string, error) {
	rows, err := s.St.R.QueryContext(ctx, "SELECT station FROM autodj_dislikes WHERE user_id = ? AND album_id = ?", user, album)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	dis := map[string]bool{}
	for rows.Next() {
		var st string
		if err := rows.Scan(&st); err != nil {
			return nil, err
		}
		dis[st] = true
	}
	var out []string
	for _, st := range Stations {
		if dis[st.ID] {
			out = append(out, st.ID)
		}
	}
	return out, rows.Err()
}

// Picker constants (BP-DJ-01).
const (
	djHalfLifeDays = 365.0 // recency weight halves every year since the album was added to the library
	djMinRecency   = 0.1
	djNeglectDays  = 730.0
	djUniformDays  = 30.0 // unlistened: 30 days since listened or skipped (60 after a skip)
	djArtistServes = 3    // artist separation: not an artist of the station's last 3 serves or of the queue
	djPending      = 24 * time.Hour
	day            = 24 * time.Hour
)

// ErrNoStation is 404 not_found for an unknown station.
var ErrNoStation = errors.New("no such station")

// djCandidate is one album a station may pick; times are Unix ms, 0 = never. Its state is derived at pick time:
// listened = at least half its songs played (LastListened, the time the half was reached); skipped = the client said
// so on its last serve (SkippedAt); abandoned = the last serve was played but less than half (PartialAt: a normal
// cooldown, not a skip); pending = served less than 24 h ago with no play since; a serve that was never
// reached costs nothing.
type djCandidate struct {
	ID           string
	Added        int64
	Rating       int
	Artists      []string
	LastListened int64
	SkippedAt    int64 // explicit skip of the last serve, 0 = none
	PartialAt    int64 // the last serve, when it was played but under half; 0 = none
	LastServed   int64
	Pending      bool
	SkippedToday int64 // the latest skip on this station in the last 24 h, 0 = none (last resort in pick)
}

func daysSince(now time.Time, ms int64) float64 {
	return float64(now.UnixMilli()-ms) / float64(day.Milliseconds())
}

func recency(c djCandidate, now time.Time) float64 {
	return math.Max(djMinRecency, math.Pow(0.5, daysSince(now, c.Added)/djHalfLifeDays))
}

// eligible is the hard gate: not pending, and C days since it was last listened to or explicitly skipped, doubled
// when the skip is the later of the two.
func eligible(c djCandidate, now time.Time, cooldownDays float64) bool {
	if c.Pending {
		return false
	}
	last := max(c.LastListened, c.SkippedAt, c.PartialAt)
	if last == 0 {
		return true
	}
	if c.SkippedAt > 0 && c.SkippedAt >= max(c.LastListened, c.PartialAt) {
		cooldownDays *= 2
	}
	return daysSince(now, last) >= cooldownDays
}

// neglect is 1 + min(1, days since listened / 730); never listened = 2.
func neglect(c djCandidate, now time.Time) float64 {
	if c.LastListened == 0 {
		return 2
	}
	return 1 + math.Min(1, daysSince(now, c.LastListened)/djNeglectDays)
}

// The rated stations (liked, calm, energy) share one formula (BP-DJ-01): weight = ratingWeight × recency ×
// neglect, cooldown (days) by rating, doubled after a skip.
var (
	ratingWeight   = map[int]float64{3: 1, 4: 2, 5: 3}
	ratingCooldown = map[int]float64{3: 45, 4: 21, 5: 14}
)

// ratedWeight is the weight of an album on a rated station, 0 while it is not eligible.
func ratedWeight(c djCandidate, now time.Time) float64 {
	if !eligible(c, now, ratingCooldown[c.Rating]) {
		return 0
	}
	return ratingWeight[c.Rating] * recency(c, now) * neglect(c, now)
}

// pick chooses the station's album: eligible ones without a blocked artist, else eligible ones, else the last
// resort: not pending before pending before skipped on this station in the last 24 h (on a small pool a
// skipped album is otherwise the only non-pending one and comes straight back), the least recently listened first, among the
// skipped-today ones the one skipped longest ago. Unrated is uniform, the rated stations share ratedWeight.
func pick(station string, cands []djCandidate, blocked map[string]bool, now time.Time, rnd *rand.Rand) string {
	if len(cands) == 0 {
		return ""
	}
	weight := func(c djCandidate) float64 {
		if station != "unlistened" {
			return ratedWeight(c, now)
		}
		if !eligible(c, now, djUniformDays) {
			return 0
		}
		return 1
	}
	for _, sep := range []bool{true, false} {
		var ids []string
		var ws []float64
		total := 0.0
		for _, c := range cands {
			if sep && sharesArtist(c, blocked) {
				continue
			}
			if w := weight(c); w > 0 {
				ids, ws, total = append(ids, c.ID), append(ws, w), total+w
			}
		}
		if len(ids) == 0 {
			continue
		}
		x := rnd.Float64() * total
		for i, w := range ws {
			if x -= w; x < 0 {
				return ids[i]
			}
		}
		return ids[len(ids)-1] // rounding
	}
	s := append([]djCandidate(nil), cands...)
	tier := func(c djCandidate) int {
		switch {
		case c.SkippedToday > 0:
			return 2
		case c.Pending:
			return 1
		}
		return 0
	}
	key := func(c djCandidate) int64 {
		if c.SkippedToday > 0 {
			return c.SkippedToday
		}
		return max(c.LastListened, c.SkippedAt, c.PartialAt)
	}
	sort.Slice(s, func(i, j int) bool {
		if tier(s[i]) != tier(s[j]) {
			return tier(s[i]) < tier(s[j])
		}
		if key(s[i]) != key(s[j]) {
			return key(s[i]) < key(s[j])
		}
		if s[i].LastServed != s[j].LastServed {
			return s[i].LastServed < s[j].LastServed
		}
		return s[i].ID < s[j].ID
	})
	return s[0].ID
}

func sharesArtist(c djCandidate, blocked map[string]bool) bool {
	for _, a := range c.Artists {
		if blocked[a] {
			return true
		}
	}
	return false
}

// halfListened is the time at least half of n songs had been played: the ⌈n/2⌉-th latest of the songs' last plays.
func halfListened(lastPlays []int64, n int) int64 {
	need := (n + 1) / 2
	if n == 0 || len(lastPlays) < need {
		return 0
	}
	s := append([]int64(nil), lastPlays...)
	sort.Slice(s, func(i, j int) bool { return s[i] > s[j] })
	return s[need-1]
}

// AutoDJNext picks the station's next album for user (with the fallbacks of nextAlbumID), records it as served and returns it with its visible songs.
// exclude are the albums already in the station's queue; the albums still to play in the user's other DJ queues are
// left out too, without their artists (parkedAlbums, BP-CONN-34 rule 5); skipped marks that album's last serve on this station as
// skipped (Skip Album; the left-early rule records its skips in afterHolderWrite), unless the user disliked it there
// (recordSkip).
func (s *Service) AutoDJNext(ctx context.Context, user, station string, exclude []string, skipped string) (*catalog.Album, []*catalog.Song, error) {
	if stationCond(station) == "" {
		return nil, nil, ErrNoStation
	}
	now := s.Now()
	if skipped != "" {
		if err := s.recordSkip(ctx, user, station, skipped, now); err != nil {
			return nil, nil, err
		}
	}
	parked, err := parkedAlbums(ctx, s.St.R, user, station)
	if err != nil {
		return nil, nil, err
	}
	id, err := s.nextAlbumID(ctx, user, station, exclude, parked, now, rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
	if err != nil {
		return nil, nil, err
	}
	album, songs, err := s.Cat.Album(ctx, user, id, true)
	if err != nil {
		return nil, nil, err
	}
	err = s.St.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "INSERT INTO autodj_served (user_id, station, album_id, served_at) VALUES (?, ?, ?, ?)",
			user, station, id, now.UnixMilli())
		return err
	})
	return album, songs, err
}

// djFallback is the station a station with an empty pool falls back to (REQ-DJ-01): every station but Liked
// falls back to Liked; an empty Liked plays a random album of the library. The pool is empty when no album is left
// after the station's filter, the user's dislikes there and exclude. The client is not told; the serve is recorded
// on the station it asked.
const djFallback = "liked"

// nextAlbumID is the station's pick with the fallbacks; parked albums are never candidates, and the random last resort
// takes one only when nothing else is left. ErrNothingToPlay only when every album is in exclude.
func (s *Service) nextAlbumID(ctx context.Context, user, station string, exclude []string, parked map[string]bool, now time.Time,
	rnd *rand.Rand) (string, error) {
	chain := []string{station}
	if station != djFallback {
		chain = append(chain, djFallback)
	}
	for _, st := range chain {
		cands, blocked, err := s.djCandidates(ctx, user, st, stationCond(st), exclude, parked, now)
		if err != nil {
			return "", err
		}
		if id := pick(st, cands, blocked, now, rnd); id != "" {
			return id, nil
		}
	}
	ex := map[string]bool{}
	for _, id := range exclude {
		ex[id] = true
	}
	rows, err := s.St.R.QueryContext(ctx, "SELECT id FROM albums WHERE removed_at IS NULL AND song_count > 0 ORDER BY id")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids, held []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return "", err
		}
		switch {
		case ex[id]:
		case parked[id]:
			held = append(held, id)
		default:
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	if len(ids) == 0 {
		ids = held
	}
	if len(ids) == 0 {
		return "", ErrNothingToPlay
	}
	return ids[rnd.IntN(len(ids))], nil
}

// recordSkip marks the user's last serve of album on station as skipped. A skip of an album the user disliked on the
// station is ignored (a thumbs-down is a dislike, not a skip; BP-DJ-01), whichever call reaches the server first:
// the dislike deletes the serves anyway.
func (s *Service) recordSkip(ctx context.Context, user, station, album string, now time.Time) error {
	return s.St.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "UPDATE autodj_served SET skipped_at = ? WHERE rowid = (SELECT rowid FROM autodj_served "+
			"WHERE user_id = ? AND station = ? AND album_id = ? ORDER BY served_at DESC, rowid DESC LIMIT 1) AND skipped_at IS NULL "+
			"AND NOT EXISTS (SELECT 1 FROM autodj_dislikes WHERE user_id = ? AND station = ? AND album_id = ?)",
			now.UnixMilli(), user, station, album, user, station, album)
		return err
	})
}

// djCandidates loads the station's albums (minus exclude and parked) with their derived state, and the blocked artists:
// those of the station's last serves and of the albums in exclude. A few thousand albums and ~30 000 songs: read whole.
func (s *Service) djCandidates(ctx context.Context, user, station, cond string, exclude []string, parked map[string]bool,
	now time.Time) ([]djCandidate, map[string]bool, error) {
	db := s.St.R
	each := func(query string, fn func(*sql.Rows) error, args ...any) error {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := fn(rows); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	artists := map[string][]string{}
	if err := each("SELECT album_id, artist_id FROM album_artists WHERE role = 1", func(r *sql.Rows) error {
		var al, ar string
		err := r.Scan(&al, &ar)
		artists[al] = append(artists[al], ar)
		return err
	}); err != nil {
		return nil, nil, err
	}
	plays := map[string][]int64{}
	if err := each("SELECT s.album_id, u.last_played_at FROM user_songs u JOIN songs s ON s.id = u.song_id "+
		"WHERE u.user_id = ? AND s.removed_at IS NULL AND u.last_played_at IS NOT NULL",
		func(r *sql.Rows) error {
			var al string
			var t int64
			err := r.Scan(&al, &t)
			plays[al] = append(plays[al], t)
			return err
		}, user); err != nil {
		return nil, nil, err
	}
	type serve struct{ at, skipped int64 }
	served := map[string]serve{}
	// The last serve per album on any station; SQLite takes the bare skipped_at from the max(served_at) row.
	if err := each("SELECT album_id, max(served_at), coalesce(skipped_at, 0) FROM autodj_served WHERE user_id = ? GROUP BY album_id",
		func(r *sql.Rows) error {
			var al string
			var sv serve
			err := r.Scan(&al, &sv.at, &sv.skipped)
			served[al] = sv
			return err
		}, user); err != nil {
		return nil, nil, err
	}
	skippedToday := map[string]int64{}
	if err := each("SELECT album_id, max(skipped_at) FROM autodj_served WHERE user_id = ? AND station = ? AND skipped_at > ? "+
		"GROUP BY album_id", func(r *sql.Rows) error {
		var al string
		var t int64
		err := r.Scan(&al, &t)
		skippedToday[al] = t
		return err
	}, user, station, now.Add(-day).UnixMilli()); err != nil {
		return nil, nil, err
	}
	blocked := map[string]bool{}
	ex := map[string]bool{}
	block := func(album string) {
		for _, a := range artists[album] {
			blocked[a] = true
		}
	}
	for _, id := range exclude {
		ex[id] = true
		block(id)
	}
	if err := each("SELECT album_id FROM autodj_served WHERE user_id = ? AND station = ? ORDER BY served_at DESC, rowid DESC LIMIT ?",
		func(r *sql.Rows) error {
			var al string
			err := r.Scan(&al)
			block(al)
			return err
		}, user, station, djArtistServes); err != nil {
		return nil, nil, err
	}
	var cands []djCandidate
	err := each("SELECT a.id, a.created_at, coalesce(u.rating, 0), a.song_count "+stationAlbums+cond+" ORDER BY a.id", func(r *sql.Rows) error {
		var c djCandidate
		var n int
		if err := r.Scan(&c.ID, &c.Added, &c.Rating, &n); err != nil {
			return err
		}
		if ex[c.ID] || parked[c.ID] {
			return nil
		}
		c.Artists = artists[c.ID]
		c.LastListened = halfListened(plays[c.ID], n)
		sv := served[c.ID]
		c.LastServed, c.SkippedAt, c.SkippedToday = sv.at, sv.skipped, skippedToday[c.ID]
		if sv.at > 0 && sv.skipped == 0 {
			anyPlay := false
			for _, t := range plays[c.ID] {
				anyPlay = anyPlay || t >= sv.at
			}
			c.Pending = !anyPlay && now.Sub(time.UnixMilli(sv.at)) < djPending
			if anyPlay && c.LastListened < sv.at {
				c.PartialAt = sv.at // played, but not half of it: abandoned
			}
		}
		cands = append(cands, c)
		return nil
	}, user, station)
	return cands, blocked, err
}
