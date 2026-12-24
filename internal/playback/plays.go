package playback

import (
	"context"
	"database/sql"
	"errors"
	"segno/internal/catalog"
	"sort"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// Plays (contract §9.2, BP-PLAY-01..03): idempotent per (deviceId, playId), clock-corrected, counted on the song,
// its album (album plays, BP-CONN-31) and its artists as user data (ud_seq), all in one feed commit (one
// library.changed per upload).

// Limits (GET /server limits.playsPerUpload; BP-PLAY-01).
const (
	MaxPlaysPerUpload = 1000
	MaxPlayAge        = 365 * 24 * time.Hour
)

// ErrTooManyPlays is 413 over playsPerUpload.
var ErrTooManyPlays = errors.New("too many plays")

// PlayInput is one play of POST /plays: since Segno Connect only plays Segno could not see (offline; contract §7.9.13).
type PlayInput struct {
	PlayID         string `json:"playId"`
	SongID         string `json:"songId"`
	ClientPlayedAt string `json:"clientPlayedAt"`
	PlayedMs       int64  `json:"playedMs"`
	QueueID        string `json:"queueId"`
	StartedAt      string `json:"startedAt"` // optional; default clientPlayedAt − playedMs
}

// dedupeWindow: a play of the same song from the same device starting this close to a recorded play is a duplicate,
// an upload of a live play and a live play of an upload alike (contract §7.9.13, BP-CONN-39).
const dedupeWindow = 30 * time.Second

// sameStart reports whether a play of song from device (only an uploaded one when offline) starts within dedupeWindow
// of started (ms).
func sameStart(tx *store.Tx, user, song, device string, started int64, offline bool) bool {
	q := "SELECT count(*) FROM plays WHERE user_id = ? AND song_id = ? AND device_id = ? AND started_at BETWEEN ? AND ?"
	if offline {
		q += " AND source = 'offline'"
	}
	var n int
	tx.QueryRow(q, user, song, device, started-dedupeWindow.Milliseconds(), started+dedupeWindow.Milliseconds()).Scan(&n)
	return n > 0
}

// countsAsPlay is the play rule (contract §7.9.13): half the song or 4 minutes, whichever is less; a song of 30 s or less
// once it played to the end or nearly (90 %; BP-CONN-06). A song without a known length never counts.
func countsAsPlay(durationMs, playedMs int64) bool {
	switch {
	case durationMs <= 0:
		return false
	case durationMs <= playMinSong.Milliseconds():
		return playedMs*10 >= durationMs*9
	}
	return playedMs >= min(durationMs/2, playThreshold.Milliseconds())
}

// PlaysResult is the answer of POST /plays.
type PlaysResult struct {
	Accepted   int              `json:"accepted"`
	Duplicates int              `json:"duplicates"`
	Rejected   []map[string]any `json:"rejected"`
}

func parseTime(v string) (time.Time, error) { return time.Parse(time.RFC3339Nano, v) }

// UploadPlays records plays; clientNow is the device clock at the upload (BP-PLAY-01:
// playedAt = clientPlayedAt + (receivedAt − clientNow), clamped to receivedAt).
func (s *Service) UploadPlays(ctx context.Context, user, device, clientNow string, plays []PlayInput) (*PlaysResult, error) {
	if len(plays) > MaxPlaysPerUpload {
		return nil, ErrTooManyPlays
	}
	cn, err := parseTime(clientNow)
	if err != nil {
		return nil, &ErrBadParam{"clientNow", "an RFC 3339 timestamp"}
	}
	// Inserted in the order they were played (the device clock, before the clamp below), so equal clamped times keep
	// it and the album walk sees them in order (BP-CONN-31); rejections are reported in the order sent.
	order := make([]int, len(plays))
	when := make([]time.Time, len(plays))
	for i, p := range plays {
		order[i] = i
		when[i], _ = parseTime(p.ClientPlayedAt) // a malformed time sorts first and is rejected below
	}
	sort.SliceStable(order, func(i, j int) bool { return when[order[i]].Before(when[order[j]]) })
	res := &PlaysResult{Rejected: []map[string]any{}}
	var gains []albumGain
	var gone []deletedPoint
	err = s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		*res = PlaysResult{Rejected: []map[string]any{}}
		gains, gone = nil, nil
		var rejectedAt []int
		reject := func(i int, code string) {
			res.Rejected = append(res.Rejected, map[string]any{"playId": plays[i].PlayID, "code": code})
			rejectedAt = append(rejectedAt, i)
		}
		fresh := map[string]map[int64]bool{} // album → rows inserted by this upload
		now := s.Now()
		skew := now.Sub(cn)
		for _, i := range order {
			p := plays[i]
			// A malformed entry is rejected alone, so one bad play never blocks the outbox.
			cp, terr := parseTime(p.ClientPlayedAt)
			if p.PlayID == "" || terr != nil {
				reject(i, "invalid")
				continue
			}
			at := cp.Add(skew)
			if at.After(now) {
				at = now
			}
			if now.Sub(at) > MaxPlayAge {
				reject(i, "too_old")
				continue
			}
			var dur int64
			if err := tx.QueryRow("SELECT duration_ms FROM songs WHERE id = ?", p.SongID).Scan(&dur); errors.Is(err, sql.ErrNoRows) {
				reject(i, "unknown_song")
				continue
			} else if err != nil {
				return err
			}
			if !countsAsPlay(dur, p.PlayedMs) {
				reject(i, "below_threshold")
				continue
			}
			started := at.Add(-time.Duration(max(p.PlayedMs, 0)) * time.Millisecond)
			if p.StartedAt != "" {
				if st, err := parseTime(p.StartedAt); err == nil {
					started = st.Add(skew)
				}
			}
			if sameStart(tx, user, p.SongID, device, started.UnixMilli(), false) {
				res.Duplicates++
				continue
			}
			ok, album, rowid, err := countPlay(tx, user, device, p.PlayID, p.SongID, p.QueueID, at.UnixMilli(), started.UnixMilli(), p.PlayedMs, "offline")
			if err != nil {
				return err
			}
			if !ok {
				res.Duplicates++
				continue
			}
			res.Accepted++
			if fresh[album] == nil {
				fresh[album] = map[int64]bool{}
			}
			fresh[album][rowid] = true
		}
		sort.Sort(byInput{res.Rejected, rejectedAt})
		// Album plays once per album, after all of the batch is in (BP-CONN-31 rule 6); an upload only deletes points
		// written at or before the pass, and never moves lastStartedAt (it was no start).
		albums := make([]string, 0, len(fresh))
		for a := range fresh {
			albums = append(albums, a)
		}
		sort.Strings(albums)
		for _, a := range albums {
			g, err := addAlbumPlays(tx, user, a, fresh[a])
			if err != nil {
				return err
			}
			if g.added == 0 {
				continue
			}
			gains = append(gains, g)
			d, err := deletePoints(tx, "user_id = ? AND kind = 'album' AND target_id = ? AND updated_at <= ?", user, a, g.at)
			if err != nil {
				return err
			}
			gone = append(gone, d...)
		}
		return nil
	})
	if err == nil {
		for _, g := range gains {
			s.info("album play", "album", g.album, "added", g.added, "source", "upload")
			s.publishAlbum(context.WithoutCancel(ctx), user, g.album) // after the commit, also when the uploader hung up
		}
		s.publishGone(gone)
	}
	return res, err
}

// byInput sorts rejections by their index in the upload.
type byInput struct {
	r  []map[string]any
	at []int
}

func (b byInput) Len() int           { return len(b.r) }
func (b byInput) Less(i, j int) bool { return b.at[i] < b.at[j] }
func (b byInput) Swap(i, j int) {
	b.r[i], b.r[j] = b.r[j], b.r[i]
	b.at[i], b.at[j] = b.at[j], b.at[i]
}

// countPlay inserts one play and counts it on the song, its album's lastPlayedAt and its artists (BP-PLAY-03); the
// caller adds album plays (addAlbumPlays, BP-CONN-31). It returns the song's album and the new row; false = a
// duplicate (deviceId, playId).
func countPlay(tx *store.Tx, user, device, playID, song, queue string, at, started, playedMs int64, source string) (bool, string, int64, error) {
	var album string
	if err := tx.QueryRow("SELECT album_id FROM songs WHERE id = ?", song).Scan(&album); err != nil {
		return false, "", 0, err
	}
	r, err := tx.Exec("INSERT INTO plays(device_id, play_id, user_id, song_id, played_at, played_ms, queue_id, started_at, source) "+
		"VALUES(?, ?, ?, ?, ?, ?, nullif(?, ''), ?, ?) ON CONFLICT DO NOTHING", device, playID, user, song, at, max(playedMs, 0),
		queue, started, source)
	if err != nil {
		return false, "", 0, err
	}
	if n, _ := r.RowsAffected(); n == 0 {
		return false, "", 0, nil
	}
	rowid, err := r.LastInsertId()
	if err != nil {
		return false, "", 0, err
	}
	// All of it is user's user data (REQ-LIB-01).
	const set = "play_count = play_count + 1, last_played_at = max(coalesce(last_played_at, 0), ?)"
	if err := catalog.TouchUserdata(tx, "songs", user, song, set, at); err != nil {
		return false, "", 0, err
	}
	// The album's lastPlayedAt is its last song play (BP-CONN-31); its playCount moves only with a pass.
	if err := catalog.TouchUserdata(tx, "albums", user, album, "last_played_at = max(coalesce(last_played_at, 0), ?)", at); err != nil {
		return false, "", 0, err
	}
	// Its artists: track and album artists, each once per play, each row its own sequence number (the feed pages by
	// ud_seq).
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

// recordLivePlay records a play Segno saw on the holder (contract §7.9.13): source live, Segno's play id, the holder as
// device. items is the queue the play belongs to (as it was then: a load or switch may have replaced it since). When
// the play completes a pass of its album (BP-CONN-31) the album play happens in the same commit: the album's resume
// point is deleted (any point predates a live play), and the album's lastStartedAt moves when the album is whole in
// items (the BP-CONN-28 start condition). The feed commit sends library.changed; userdata.updated goes to the user's
// devices. It returns the album when a pass counted, else "".
func (s *Service) recordLivePlay(ctx context.Context, user, device, queue, song string, items []string, startedAt, playedMs int64) (string, bool) {
	at := s.Now().UnixMilli()
	var g albumGain
	var gone []deletedPoint
	whole, uploaded, passed := false, false, ""
	err := s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		g, gone, whole, passed = albumGain{}, nil, false, ""
		// The device uploaded this play already, from while its writes did not get through (BP-CONN-39). Nothing is
		// counted; when the upload completed a pass of an album whole in items, the run is listened as after a live
		// pass, so the visit does not start the album again.
		if uploaded = sameStart(tx, user, song, device, startedAt, true); uploaded {
			// A point opened since the upload (the song handed over mid-song) ends as after a live pass.
			if passed = uploadedPass(ctx, tx, user, song, device, startedAt, items); passed != "" {
				var err error
				gone, err = deletePoints(tx, "user_id = ? AND kind = 'album' AND target_id = ?", user, passed)
				return err
			}
			return nil
		}
		ok, album, rowid, err := countPlay(tx, user, device, library.NewID("pl_"), song, queue, at, startedAt, playedMs, "live")
		if err != nil || !ok {
			return err
		}
		if g, err = addAlbumPlays(tx, user, album, map[int64]bool{rowid: true}); err != nil || g.added == 0 {
			return err
		}
		if gone, err = deletePoints(tx, "user_id = ? AND kind = 'album' AND target_id = ?", user, album); err != nil {
			return err
		}
		if whole = albumEnds(ctx, tx, album).inQueue(items); whole {
			return markStarted(tx, user, album, at)
		}
		return nil
	})
	if err != nil {
		s.info("play", "song", song, "err", err)
		return "", false
	}
	if uploaded {
		s.info("play uploaded already", "song", song, "device", s.deviceName(ctx, s.St.R, device), "queue", queue)
		s.publishGone(gone)
		return passed, passed != ""
	}
	s.info("play", "song", song, "device", s.deviceName(ctx, s.St.R, device), "queue", queue, "playedMs", playedMs)
	var count, rating int
	var last, starred sql.NullInt64
	s.St.R.QueryRowContext(ctx, "SELECT play_count, last_played_at, rating, starred_at FROM user_songs WHERE user_id = ? AND song_id = ?",
		user, song).Scan(&count, &last, &rating, &starred)
	s.publish(user, "", "userdata.updated", map[string]any{"kind": "song", "id": song, "rating": rating,
		"starredAt": optTime(starred), "playCount": count, "lastPlayedAt": optTime(last), "updatedBy": nil})
	if g.added == 0 {
		return "", false
	}
	s.info("album play", "album", g.album, "queue", queue)
	s.publishAlbum(ctx, user, g.album)
	s.publishGone(gone)
	return g.album, whole
}

// uploadedPass is the album whose pass the uploaded play matching a live play (sameStart) completed, when the album is
// whole in items: its lastListenedAt is at or after that play. Else "".
func uploadedPass(ctx context.Context, tx *store.Tx, user, song, device string, started int64, items []string) string {
	var album string
	var playedAt, listenedAt sql.NullInt64
	tx.QueryRow("SELECT s.album_id, max(p.played_at), ua.last_listened_at FROM plays p JOIN songs s ON s.id = p.song_id "+
		"LEFT JOIN user_albums ua ON ua.user_id = p.user_id AND ua.album_id = s.album_id WHERE p.user_id = ? AND p.song_id = ? AND p.device_id = ? AND p.source = 'offline' "+
		"AND p.started_at BETWEEN ? AND ?", user, song, device, started-dedupeWindow.Milliseconds(),
		started+dedupeWindow.Milliseconds()).Scan(&album, &playedAt, &listenedAt)
	if album == "" || !playedAt.Valid || !listenedAt.Valid || listenedAt.Int64 < playedAt.Int64 ||
		!albumEnds(ctx, tx, album).inQueue(items) {
		return ""
	}
	return album
}
