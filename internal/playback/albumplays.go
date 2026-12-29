package playback

import (
	"context"

	"segno/internal/catalog"
	"segno/internal/store"
)

// Album plays (BP-CONN-31): an album's playCount is the number of passes over its tracks, worked out
// from the dated play history (plays). A pass is the album's plays since the last pass, within passWindow, covering
// it (covers); the one track a pass left out still belongs to it when it plays within tailWindow, before any other
// track. The walk keeps no state between calls: every insert walks the album's whole history and adds what the new
// rows add, so a late upload or a changed track list never takes a play away. lastListenedAt is the newest pass;
// lastPlayedAt stays the last song play. The counts before the dated history (the starting value from imported plays)
// are kept as they are.

const (
	passWindow = 14 * 24 * 3600 * 1000 // ms: plays of one pass lie within 14 days
	tailWindow = 24 * 3600 * 1000      // ms: the left-out track's play within 24 h still belongs to its pass
)

// albumTrackSet is an album's visible tracks (live, not hidden) with their lengths.
type albumTrackSet struct {
	dur   map[string]int64
	total int64
}

// covers reports whether the distinct tracks seen cover the album (BP-CONN-31 rule 1): all of them for 1–3 tracks,
// else all but at most one and together at least 2/3 of its length. Never for an album without tracks or length.
func (a albumTrackSet) covers(seen map[string]bool) bool {
	n := len(a.dur)
	if n == 0 || a.total <= 0 {
		return false
	}
	if n <= 3 {
		return len(seen) == n
	}
	var covered int64
	for id := range seen {
		covered += a.dur[id]
	}
	return len(seen) >= n-1 && covered*3 >= a.total*2
}

// missing is the one track of a not in seen ("" when none or more than one).
func (a albumTrackSet) missing(seen map[string]bool) string {
	m := ""
	for id := range a.dur {
		if !seen[id] {
			if m != "" {
				return ""
			}
			m = id
		}
	}
	return m
}

// albumPlay is one row of plays for a track of the album, in walk order.
type albumPlay struct {
	rowid int64
	song  string
	at    int64
}

// albumPasses walks plays (ordered by time, then rowid) and returns the times of the passes, leaving out the rows in
// skip (BP-CONN-31 rules 2–4).
func albumPasses(a albumTrackSet, plays []albumPlay, skip map[int64]bool) []int64 {
	passes, _ := albumPassesWithAbsorbed(a, plays, skip)
	return passes
}

func albumPassesWithAbsorbed(a albumTrackSet, plays []albumPlay, skip map[int64]bool) ([]int64, map[int64]bool) {
	passes, absorbedRows, _, _, _, _ := albumPassesWalk(a, plays, skip)
	return passes, absorbedRows
}

func albumPassesWalk(a albumTrackSet, plays []albumPlay, skip map[int64]bool) ([]int64, map[int64]bool, string, int64, string, int64) {
	var passes []int64
	absorbedRows := map[int64]bool{}
	var kept []albumPlay
	tail, tailAt := "", int64(0)
	absorbedTail, absorbedAt := "", int64(0)
	for _, p := range plays {
		if skip[p.rowid] {
			continue
		}
		if tail != "" {
			absorbed := p.song == tail && p.at-tailAt <= tailWindow
			if absorbed {
				absorbedRows[p.rowid] = true
				absorbedTail, absorbedAt = p.song, tailAt
				tail = ""
				continue
			}
			tail = ""
		}
		absorbedTail = ""
		i := 0
		for i < len(kept) && kept[i].at < p.at-passWindow {
			i++
		}
		kept = append(kept[i:], p)
		seen := map[string]bool{}
		for _, k := range kept {
			seen[k.song] = true
		}
		if a.covers(seen) {
			passes = append(passes, p.at)
			tail, tailAt, kept = a.missing(seen), p.at, nil
		}
	}
	return passes, absorbedRows, tail, tailAt, absorbedTail, absorbedAt
}

// isPassTailSong reports whether songID at time at is the left-out track of the album's latest completed pass
// within tailWindow (before any other track), so listening to the closer does not reopen Continue Listening.
func isPassTailSong(ctx context.Context, db q, user, album, songID string, at int64) bool {
	a := albumTrackSet{dur: map[string]int64{}}
	rows, err := db.QueryContext(ctx, "SELECT id, duration_ms FROM songs WHERE album_id = ? AND removed_at IS NULL AND hidden_at IS NULL", album)
	if err != nil {
		return false
	}
	for rows.Next() {
		var id string
		var d int64
		if err := rows.Scan(&id, &d); err != nil {
			rows.Close()
			return false
		}
		a.dur[id] = max(d, 0)
		a.total += max(d, 0)
	}
	rows.Close()
	if len(a.dur) == 0 {
		return false
	}
	prows, err := db.QueryContext(ctx, "SELECT p.rowid, p.song_id, p.played_at FROM songs s JOIN plays p ON p.song_id = s.id "+
		"WHERE s.album_id = ? AND p.user_id = ? AND s.removed_at IS NULL AND s.hidden_at IS NULL ORDER BY p.played_at, p.rowid",
		album, user)
	if err != nil {
		return false
	}
	var plays []albumPlay
	for prows.Next() {
		var p albumPlay
		if err := prows.Scan(&p.rowid, &p.song, &p.at); err != nil {
			prows.Close()
			return false
		}
		plays = append(plays, p)
	}
	prows.Close()
	_, _, tail, tailAt, absorbedTail, absorbedAt := albumPassesWalk(a, plays, nil)
	return (tail == songID && at >= tailAt && at-tailAt <= tailWindow) ||
		(absorbedTail == songID && at >= absorbedAt && at-absorbedAt <= tailWindow)
}

// loadAlbumTracks reads the album's visible tracks.
func loadAlbumTracks(tx *store.Tx, album string) (albumTrackSet, error) {
	a := albumTrackSet{dur: map[string]int64{}}
	rows, err := tx.Query("SELECT id, duration_ms FROM songs WHERE album_id = ? AND removed_at IS NULL AND hidden_at IS NULL", album)
	if err != nil {
		return a, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var d int64
		if err := rows.Scan(&id, &d); err != nil {
			return a, err
		}
		a.dur[id] = max(d, 0)
		a.total += max(d, 0)
	}
	return a, rows.Err()
}

// loadAlbumPlays reads the plays of the album's visible tracks in walk order (index plays_song_at).
func loadAlbumPlays(tx *store.Tx, user, album string) ([]albumPlay, error) {
	rows, err := tx.Query("SELECT p.rowid, p.song_id, p.played_at FROM songs s JOIN plays p ON p.song_id = s.id "+
		"WHERE s.album_id = ? AND p.user_id = ? AND s.removed_at IS NULL AND s.hidden_at IS NULL ORDER BY p.played_at, p.rowid",
		album, user)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []albumPlay
	for rows.Next() {
		var p albumPlay
		if err := rows.Scan(&p.rowid, &p.song, &p.at); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// albumGain is what newly inserted plays did to an album: the passes they added, the time of its newest pass,
// and any play rowids absorbed into a pass's tailWindow.
type albumGain struct {
	album    string
	added    int
	at       int64
	absorbed map[int64]bool
}

// addAlbumPlays adds to user's album the passes the rows in fresh add to the walk of user's plays (BP-CONN-31 rule 5):
// playCount and lastListenedAt = the newest pass (never moved back). Nothing when they add none.
func addAlbumPlays(tx *store.Tx, user, album string, fresh map[int64]bool) (albumGain, error) {
	g := albumGain{album: album}
	a, err := loadAlbumTracks(tx, album)
	if err != nil || len(a.dur) == 0 {
		return g, err
	}
	plays, err := loadAlbumPlays(tx, user, album)
	if err != nil {
		return g, err
	}
	with, absorbed := albumPassesWithAbsorbed(a, plays, nil)
	g.absorbed = absorbed
	g.added = len(with) - len(albumPasses(a, plays, fresh))
	if g.added <= 0 {
		g.added = 0
		return g, nil
	}
	g.at = with[len(with)-1]
	err = catalog.TouchUserdata(tx, "albums", user, album,
		"play_count = play_count + ?, last_listened_at = max(coalesce(last_listened_at, 0), ?)", g.added, g.at)
	return g, err
}
