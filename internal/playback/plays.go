package playback

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"time"

	"segno/internal/catalog"
	"segno/internal/store"
)

// Song-end play counting (Connect v2 §4.4): POST /api/v1/plays deduplicates by (user_id, play_instance_id) via
// INSERT OR IGNORE, increments song/artist play counts, computes album plays (BP-CONN-31), and updates album
// resume points.

const (
	MaxPlaysPerUpload = 1000
	MaxPlayAge        = 365 * 24 * time.Hour
)

var (
	ErrTooManyPlays = errors.New("too many plays")
	errPlayConflict = errors.New("play_instance_id already used for another song")
)

// PlayInput is one completed play uploaded to POST /api/v1/plays.
type PlayInput struct {
	PlayInstanceID string `json:"playInstanceId"`
	SongID         string `json:"songId"`
	QueueID        string `json:"queueId"`
	PlayedAt       string `json:"playedAt"`
}

// PlaysResult is the 200 response of POST /api/v1/plays.
type PlaysResult struct {
	Accepted []string `json:"accepted"`
}

func parseTime(v string) (time.Time, error) { return time.Parse(time.RFC3339Nano, v) }

// UploadPlays records song-end completed plays idempotently by (user_id, play_instance_id).
// If a client sends more than MaxPlaysPerUpload plays in one batch, the server processes the
// first MaxPlaysPerUpload plays and returns their IDs in accepted so large outboxes drain cleanly.
func (s *Service) UploadPlays(ctx context.Context, user, device string, plays []PlayInput) (*PlaysResult, error) {
	if len(plays) > MaxPlaysPerUpload {
		plays = plays[:MaxPlaysPerUpload]
	}
	order := make([]int, len(plays))
	when := make([]time.Time, len(plays))
	for i, p := range plays {
		order[i] = i
		when[i], _ = parseTime(p.PlayedAt)
	}
	sort.SliceStable(order, func(i, j int) bool { return when[order[i]].Before(when[order[j]]) })

	res := &PlaysResult{Accepted: []string{}}
	var gains []albumGain
	var gone []deletedPoint
	type finishedItem struct {
		rowid                          int64
		queueID, playID, songID, album string
		playedAt, dur                  int64
	}
	var finished []finishedItem

	err := s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		res.Accepted = []string{}
		gains, gone, finished = nil, nil, nil
		fresh := map[string]map[int64]bool{}
		liveAlbums := map[string]bool{}
		now := s.Now()

		for _, i := range order {
			p := plays[i]
			if p.PlayInstanceID == "" || p.SongID == "" {
				continue
			}
			at, terr := parseTime(p.PlayedAt)
			if terr != nil {
				continue
			}
			if at.After(now) {
				at = now
			}
			if now.Sub(at) > MaxPlayAge {
				continue
			}
			// Check existing (user_id, play_id) BEFORE unknown-song handling so reusing an existing
			// playInstanceId with a nonexistent or different song is rejected rather than accepted.
			var existingSong string
			if qerr := tx.QueryRow("SELECT song_id FROM plays WHERE user_id = ? AND play_id = ?", user, p.PlayInstanceID).Scan(&existingSong); qerr == nil {
				if existingSong != p.SongID {
					continue
				}
				res.Accepted = append(res.Accepted, p.PlayInstanceID)
				continue
			} else if !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			var dur int64
			if err := tx.QueryRow("SELECT duration_ms FROM songs WHERE id = ?", p.SongID).Scan(&dur); errors.Is(err, sql.ErrNoRows) {
				// Genuinely new unknown/removed song: accept ID so the client doesn't retry forever.
				res.Accepted = append(res.Accepted, p.PlayInstanceID)
				continue
			} else if err != nil {
				return err
			}
			inserted, album, rowid, err := countPlay(tx, user, device, p.PlayInstanceID, p.SongID, p.QueueID, at.UnixMilli(), max(dur, 0))
			if errors.Is(err, errPlayConflict) {
				// Reusing an existing playInstanceId for a different song is rejected (omitted from accepted).
				continue
			}
			if err != nil {
				return err
			}
			// Both fresh inserts and idempotent duplicates are returned in accepted.
			res.Accepted = append(res.Accepted, p.PlayInstanceID)
			if inserted {
				if fresh[album] == nil {
					fresh[album] = map[int64]bool{}
				}
				fresh[album][rowid] = true
				if p.QueueID != "" {
					var qPI sql.NullString
					var qFinished bool
					if qerr := tx.QueryRow("SELECT play_instance_id, finished FROM queues WHERE user_id = ? AND id = ?", user, p.QueueID).Scan(&qPI, &qFinished); qerr == nil && !qFinished && qPI.Valid && qPI.String == p.PlayInstanceID {
						liveAlbums[album] = true
					}
					finished = append(finished, finishedItem{rowid: rowid, queueID: p.QueueID, playID: p.PlayInstanceID, songID: p.SongID, album: album, playedAt: at.UnixMilli(), dur: dur})
				}
			}
		}

		albums := make([]string, 0, len(fresh))
		for a := range fresh {
			albums = append(albums, a)
		}
		sort.Strings(albums)
		completedAt := map[string]int64{}
		absorbedRows := map[int64]bool{}
		for _, a := range albums {
			g, err := addAlbumPlays(tx, user, a, fresh[a])
			if err != nil {
				return err
			}
			for rid := range g.absorbed {
				absorbedRows[rid] = true
			}
			if g.added == 0 {
				continue
			}
			completedAt[a] = g.at
			gains = append(gains, g)
			// BP-CONN-28(1,7): an album play moves an existing live start (or a live completing visit),
			// while pure offline uploads do not establish a new lastStartedAt.
			var hasStart bool
			if qerr := tx.QueryRow("SELECT last_started_at IS NOT NULL FROM user_albums WHERE user_id = ? AND album_id = ?", user, a).Scan(&hasStart); qerr != nil && !errors.Is(qerr, sql.ErrNoRows) {
				return qerr
			}
			if liveAlbums[a] || hasStart {
				if err := markStarted(tx, user, a, g.at); err != nil {
					return err
				}
			}
			d, err := deletePoints(tx, "user_id = ? AND kind = 'album' AND target_id = ? AND updated_at <= ?", user, a, g.at)
			if err != nil {
				return err
			}
			gone = append(gone, d...)
		}
		// Keep items played after any completed pass (and not absorbed into a pass's tailWindow)
		// so restarts in the same batch retain progress while absorbed final tracks do not reopen Continue Listening.
		if len(completedAt) > 0 || len(absorbedRows) > 0 {
			kept := finished[:0]
			for _, f := range finished {
				if absorbedRows[f.rowid] {
					continue
				}
				if cat, ok := completedAt[f.album]; ok && f.playedAt <= cat {
					continue
				}
				kept = append(kept, f)
			}
			finished = kept
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	bg := context.WithoutCancel(ctx)
	for _, g := range gains {
		s.info("album play", "album", g.album, "added", g.added)
		s.publishAlbum(bg, user, g.album)
	}
	s.publishGone(gone)
	for _, f := range finished {
		s.updateAlbumResume(bg, user, device, f.queueID, f.playID, f.songID, f.album, f.playedAt, f.dur)
	}
	return res, nil
}

// countPlay inserts one play deduplicated by (user_id, play_id) and updates song/album/artist userdata.
func countPlay(tx *store.Tx, user, device, playID, song, queue string, at, playedMs int64) (bool, string, int64, error) {
	var album string
	if err := tx.QueryRow("SELECT album_id FROM songs WHERE id = ?", song).Scan(&album); err != nil {
		return false, "", 0, err
	}
	started := max(at-playedMs, 0)
	r, err := tx.Exec("INSERT INTO plays(device_id, play_id, user_id, song_id, played_at, played_ms, queue_id, started_at, source) "+
		"VALUES(?, ?, ?, ?, ?, ?, nullif(?, ''), ?, 'live') ON CONFLICT DO NOTHING",
		device, playID, user, song, at, playedMs, queue, started)
	if err != nil {
		return false, "", 0, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		var existingSong string
		if qerr := tx.QueryRow("SELECT song_id FROM plays WHERE user_id = ? AND play_id = ?", user, playID).Scan(&existingSong); qerr == nil && existingSong != song {
			return false, "", 0, errPlayConflict
		}
		return false, "", 0, nil
	}
	rowid, err := r.LastInsertId()
	if err != nil {
		return false, "", 0, err
	}
	const set = "play_count = play_count + 1, last_played_at = max(coalesce(last_played_at, 0), ?)"
	if err := catalog.TouchUserdata(tx, "songs", user, song, set, at); err != nil {
		return false, "", 0, err
	}
	if err := catalog.TouchUserdata(tx, "albums", user, album, "last_played_at = max(coalesce(last_played_at, 0), ?)", at); err != nil {
		return false, "", 0, err
	}
	rows, err := tx.Query("SELECT DISTINCT artist_id FROM song_artists WHERE song_id = ? ORDER BY artist_id", song)
	if err != nil {
		return false, "", 0, err
	}
	var artists []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return false, "", 0, err
		}
		artists = append(artists, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, "", 0, err
	}
	for _, a := range artists {
		if err := catalog.TouchUserdata(tx, "artists", user, a, set, at); err != nil {
			return false, "", 0, err
		}
	}
	return true, album, rowid, nil
}

func (s *Service) publishAlbum(ctx context.Context, user, album string) {
	if s.Push == nil || s.Cat == nil {
		return
	}
	a, _, err := s.Cat.Album(ctx, user, album, false)
	if err != nil {
		return
	}
	s.Push.Publish(user, "", "userdata.updated", map[string]any{
		"kind": "album", "id": a.ID, "rating": a.UserRating,
		"playCount": a.PlayCount, "lastPlayedAt": a.LastPlayedAt,
		"lastListenedAt": a.LastListenedAt, "lastStartedAt": a.LastStartedAt,
	})
}
