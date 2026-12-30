package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"segno/internal/catalog"
	"segno/internal/store"
)

// Resume points (contract §8, BP-RES-01): where the user left an album. Segno writes them from playback (Continue
// Listening, §7.9.15); the client decides how to resume.

// ResumePoint is the contract's ResumePoint object.
type ResumePoint struct {
	Kind           string        `json:"kind"`
	TargetID       string        `json:"targetId"`
	SongID         string        `json:"songId"`
	Index          int           `json:"index"`
	PositionMs     int64         `json:"positionMs"`
	SongDurationMs int64         `json:"songDurationMs"`
	UpdatedAt      string        `json:"updatedAt"`
	UpdatedBy      *PlayerRef    `json:"updatedBy"` // with the device's kind (BP-CONN-26)
	Target         *ResumeTarget `json:"target"`
	updated        int64
}

// ResumeTarget is the Continue Listening summary of the album.
type ResumeTarget struct {
	Name         string          `json:"name"`
	ArtistName   string          `json:"artistName"`
	Cover        *catalog.Cover  `json:"cover"`
	Accent       json.RawMessage `json:"accent"`
	WindowColors json.RawMessage `json:"windowColors"`
	SongCount    int             `json:"songCount"`
	UserRating   int             `json:"userRating"` // the album's rating for the card's badge
}

// bare is the point without its target: the data of resume.updated and of the feed's resume items (BP-CONN-28), so
// the apps update the point in place.
func (p *ResumePoint) bare() any {
	return struct {
		*ResumePoint
		Target *ResumeTarget `json:"target,omitempty"`
	}{ResumePoint: p}
}

// logResume moves the album point's change-feed position (resume_log, BP-CONN-28): a write or a delete of the point.
func logResume(tx *store.Tx, user, album string) error {
	_, err := tx.Exec("INSERT INTO resume_log(user_id, target_id, seq) VALUES(?, ?, ?) "+
		"ON CONFLICT(user_id, target_id) DO UPDATE SET seq = excluded.seq", user, album, tx.NextSeq())
	return err
}

// albumTrackOrder returns the album's visible song ids in album order.
func albumTrackOrder(ctx context.Context, db q, album string) []string {
	if album == "" {
		return nil
	}
	rows, err := db.QueryContext(ctx, "SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL AND hidden_at IS NULL "+
		"ORDER BY disc, track IS NULL, track, sort_key, id", album)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}

// albumTarget is an album's Continue Listening summary.
func albumTarget(a *catalog.Album) *ResumeTarget {
	return &ResumeTarget{Name: a.Name, ArtistName: a.ArtistName, Cover: a.Cover, Accent: a.Accent, WindowColors: a.WindowColors,
		SongCount: a.SongCount, UserRating: a.UserRating}
}

const resumeCols = "r.kind, r.target_id, r.song_id, r.idx, r.position_ms, r.updated_at, r.updated_by, " +
	"coalesce(s.duration_ms, 0)"

// scanPoint reads one row of resumeCols, without its target or device: the caller fills the device with withDevice
// once the rows are closed (a lookup takes a read connection).
func scanPoint(sc scanner) (*ResumePoint, sql.NullString, error) {
	p := &ResumePoint{}
	var by sql.NullString
	if err := sc.Scan(&p.Kind, &p.TargetID, &p.SongID, &p.Index, &p.PositionMs, &p.updated, &by,
		&p.SongDurationMs); err != nil {
		return nil, by, err
	}
	p.UpdatedAt = catalog.FormatTime(p.updated)
	return p, by, nil
}

// withDevice fills the point's updatedBy (name and kind) for the device id by.
func (p *ResumePoint) withDevice(ctx context.Context, db q, by sql.NullString) {
	if by.Valid {
		p.UpdatedBy = lookupDevice(ctx, db, by.String).ref(by.String)
	}
}

func (s *Service) scanResume(ctx context.Context, user string, sc scanner) (*ResumePoint, error) {
	p, by, err := scanPoint(sc)
	if err != nil {
		return nil, err
	}
	p.withDevice(ctx, s.St.R, by)
	if s.Cat != nil {
		a, _, err := s.Cat.Album(ctx, user, p.TargetID, false)
		if err != nil && !errors.Is(err, catalog.ErrNotFound) {
			return nil, err
		}
		if a != nil {
			p.Target = albumTarget(a) // nil while the target is removed (still remembered)
		}
	}
	return p, nil
}

const resumeFrom = " FROM resume_points r LEFT JOIN songs s ON s.id = r.song_id "

// GetResume returns the user's point of the album with its target; ErrNotFound without one.
func (s *Service) GetResume(ctx context.Context, user, album string) (*ResumePoint, error) {
	p, err := s.scanResume(ctx, user, s.St.R.QueryRowContext(ctx, "SELECT "+resumeCols+resumeFrom+
		"WHERE r.user_id = ? AND r.kind = 'album' AND r.target_id = ?", user, album))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// putResume writes the user's point of the album at song (its index in the album) and pos.
// Inside the write transaction it checks both user_albums.last_listened_at (when creating) and any
// existing resume_points.updated_at so stale or concurrent offline uploads cannot recreate or regress
// Continue Listening. Without create, only an existing point is updated.
func (s *Service) putResume(ctx context.Context, user, device, album, song string, idx int, pos, at int64, create bool) (*ResumePoint, error) {
	if at <= 0 {
		at = s.Now().UnixMilli()
	}
	updated := false
	err := s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		if create {
			var lastListened int64
			if err := tx.QueryRowContext(ctx,
				"SELECT coalesce(last_listened_at, 0) FROM user_albums WHERE user_id = ? AND album_id = ?",
				user, album).Scan(&lastListened); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if lastListened > 0 && at <= lastListened {
				return errNoPoint
			}
		} else {
			var n int
			if err := tx.QueryRowContext(ctx,
				"SELECT count(*) FROM resume_points WHERE user_id = ? AND kind = 'album' AND target_id = ?",
				user, album).Scan(&n); err != nil {
				return err
			}
			if n == 0 {
				return errNoPoint
			}
		}
		res, err := tx.ExecContext(ctx, "INSERT INTO resume_points(user_id, kind, target_id, song_id, idx, position_ms, "+
			"updated_at, updated_by) VALUES(?, 'album', ?, ?, ?, ?, ?, ?) ON CONFLICT(user_id, kind, target_id) DO UPDATE SET "+
			"song_id = excluded.song_id, idx = excluded.idx, position_ms = excluded.position_ms, "+
			"updated_at = excluded.updated_at, updated_by = excluded.updated_by "+
			"WHERE excluded.updated_at >= resume_points.updated_at",
			user, album, song, idx, max(pos, 0), at, device)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return errNoPoint
		}
		updated = true
		return logResume(tx, user, album)
	})
	if errors.Is(err, errNoPoint) || !updated {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p, err := s.GetResume(ctx, user, album)
	if err != nil {
		return nil, err
	}
	s.publish(user, "", "resume.updated", p.bare()) // the full point (BP-CONN-28)
	return p, nil
}

// errNoPoint: putResume without create found no point (nothing written).
var errNoPoint = errors.New("no resume point")

// deletedPoint is a resume point deletePoints removed.
type deletedPoint struct{ user, kind, target string }

// deletePoints deletes the resume points matching cond and logs the album ones for the feed (BP-CONN-28): every
// delete of a point goes through it, so the feed's resume items never miss one.
func deletePoints(tx *store.Tx, cond string, args ...any) ([]deletedPoint, error) {
	rows, err := tx.Query("DELETE FROM resume_points WHERE "+cond+" RETURNING user_id, kind, target_id", args...)
	if err != nil {
		return nil, err
	}
	var list []deletedPoint
	for rows.Next() {
		var p deletedPoint
		if err := rows.Scan(&p.user, &p.kind, &p.target); err != nil {
			rows.Close()
			return nil, err
		}
		list = append(list, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range list {
		if p.kind == "album" {
			if err := logResume(tx, p.user, p.target); err != nil {
				return nil, err
			}
		}
	}
	return list, nil
}

// dropResumeBefore deletes the user's point of the album if its updated_at <= at, and sends resume.deleted.
func (s *Service) dropResumeBefore(ctx context.Context, user, album string, at int64) {
	var gone []deletedPoint
	err := s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var err error
		gone, err = deletePoints(tx, "user_id = ? AND kind = 'album' AND target_id = ? AND updated_at <= ?", user, album, at)
		return err
	})
	if err != nil {
		s.info("album resume", "album", album, "err", err)
		return
	}
	s.publishGone(gone)
}

// publishGone sends resume.deleted for the points deletePoints removed, after their commit.
func (s *Service) publishGone(gone []deletedPoint) {
	for _, p := range gone {
		s.publish(p.user, "", "resume.deleted", map[string]any{"kind": p.kind, "targetId": p.target})
	}
}

// pruneResume deletes points whose song or album the server has forgotten (§8) and points not written for
// AlbumPointTTL (BP-CONN-32: the album stays in Recently Played by lastStartedAt, unfinished). Runs
// inside Prune; playing (a JSON list of "user/album") is kept from expiry; moved says whether it handed out feed
// numbers (the caller pokes library.changed).
func pruneResume(tx *sql.Tx, now int64, playing string, ev *events) (moved bool, err error) {
	return store.WithSeq(tx, func(t *store.Tx) error {
		gone, err := deletePoints(t, "NOT EXISTS (SELECT 1 FROM songs s WHERE s.id = resume_points.song_id) OR "+
			"NOT EXISTS (SELECT 1 FROM albums a WHERE a.id = resume_points.target_id) OR "+
			"(updated_at < ? AND user_id || '/' || target_id NOT IN (SELECT value FROM json_each(?)))",
			now-AlbumPointTTL.Milliseconds(), playing)
		for _, p := range gone {
			ev.add(p.user, "", "resume.deleted", map[string]any{"kind": p.kind, "targetId": p.target})
		}
		return err
	})
}

// albumPoints loads the user's album resume points of the albums ids with db, by album id, without their targets.
func albumPoints(ctx context.Context, db q, user string, ids []string) (map[string]*ResumePoint, error) {
	out := map[string]*ResumePoint{}
	if len(ids) == 0 {
		return out, nil
	}
	list, _ := json.Marshal(ids)
	rows, err := db.QueryContext(ctx, "SELECT "+resumeCols+resumeFrom+"WHERE r.user_id = ? AND r.kind = 'album' AND "+
		"r.target_id IN (SELECT value FROM json_each(?))", user, string(list))
	if err != nil {
		return nil, err
	}
	devs := map[string]sql.NullString{}
	for rows.Next() {
		pt, by, err := scanPoint(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out[pt.TargetID], devs[pt.TargetID] = pt, by
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	known := map[string]storedDevice{} // one lookup per device, not per point
	for id, pt := range out {          // after the rows are closed: each lookup takes a read connection
		if by := devs[id]; by.Valid {
			d, ok := known[by.String]
			if !ok {
				d = lookupDevice(ctx, db, by.String)
				known[by.String] = d
			}
			pt.UpdatedBy = d.ref(by.String)
		}
	}
	return out, nil
}

// FeedPoints is catalog.Catalog.ResumeFeed: the user's album points of ids read with tx (the feed page's read
// transaction), as the feed's resume items (BP-CONN-28).
func FeedPoints(ctx context.Context, tx *sql.Tx, user string, ids []string) (map[string]any, error) {
	points, err := albumPoints(ctx, tx, user, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]any, len(points))
	for id, p := range points {
		out[id] = p.bare()
	}
	return out, nil
}

func (s *Service) publish(user, device, typ string, data any) {
	if s.Push != nil {
		s.Push.Publish(user, device, typ, data)
	}
}

// runBounds is the album run around index i (consecutive items of one album).
func runBounds(albums []*string, i int) (int, int) {
	if i < 0 || i >= len(albums) || albums[i] == nil {
		return i, i
	}
	a := *albums[i]
	start, end := i, i
	for start > 0 && albums[start-1] != nil && *albums[start-1] == a {
		start--
	}
	for end+1 < len(albums) && albums[end+1] != nil && *albums[end+1] == a {
		end++
	}
	return start, end
}

// wholeAlbumRun reports whether items[idx] belongs to a contiguous run holding every visible track of its album
// (2+ tracks). Works identically regardless of queue source (album, playlist, manual queue, or DJ station), while
// single tracks or partial albums never match.
func wholeAlbumRun(ctx context.Context, db q, items []string, idx int) (album string, order []string, start, end int) {
	if idx < 0 || idx >= len(items) {
		return "", nil, -1, -1
	}
	albums := albumIDs(ctx, db, items)
	if albums[idx] == nil {
		return "", nil, -1, -1
	}
	start, end = runBounds(albums, idx)
	order = albumTrackOrder(ctx, db, *albums[idx])
	if len(order) < 2 {
		return "", nil, -1, -1
	}
	need := make(map[string]bool, len(order))
	for _, id := range order {
		need[id] = true
	}
	seen := 0
	for _, id := range items[start : end+1] {
		if need[id] {
			delete(need, id)
			seen++
		}
	}
	if seen != len(order) {
		return "", nil, -1, -1
	}
	return *albums[idx], order, start, end
}

// runAlbum is the album of r's current item when its contiguous run holds the whole album, else "".
func runAlbum(ctx context.Context, db q, r *row) string {
	if r == nil {
		return ""
	}
	album, _, _, _ := wholeAlbumRun(ctx, db, r.items, r.idx)
	return album
}

// NowPlayingAlbum is the album of the live queue's current whole-album run while it is actively playing.
func (s *Service) NowPlayingAlbum(ctx context.Context, user string) string {
	r, err := liveRow(ctx, s.St.R, user)
	if err != nil {
		return ""
	}
	return s.nowPlayingAlbum(ctx, s.St.R, user, r)
}

func (s *Service) nowPlayingAlbum(ctx context.Context, db q, _ string, r *row) string {
	if r == nil || r.finished || !r.leased() || r.state != "playing" {
		return ""
	}
	return runAlbum(ctx, db, r)
}

// markStarted moves user's lastStartedAt of the album and its non-compilation album artists to at.
func markStarted(tx *store.Tx, user, album string, at int64) error {
	const set = "last_started_at = max(coalesce(last_started_at, 0), ?)"
	if err := catalog.TouchUserdata(tx, "albums", user, album, set, at); err != nil {
		return err
	}
	rows, err := tx.Query("SELECT DISTINCT aa.artist_id FROM album_artists aa JOIN albums al ON al.id = aa.album_id "+
		"WHERE aa.album_id = ? AND aa.role = 1 AND NOT coalesce(json_extract(al.doc, '$.isCompilation'), 0) "+
		"ORDER BY aa.artist_id", album)
	if err != nil {
		return err
	}
	var artists []string
	for rows.Next() {
		var a string
		if err := rows.Scan(&a); err != nil {
			rows.Close()
			return err
		}
		artists = append(artists, a)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, a := range artists {
		if err := catalog.TouchUserdata(tx, "artists", user, a, set, at); err != nil {
			return err
		}
	}
	return nil
}

const albumStartThresholdMs int64 = 30_000

func findSongIndex(items []string, songID string, prefer ...int) int {
	for _, i := range prefer {
		if i >= 0 && i < len(items) && items[i] == songID {
			return i
		}
	}
	for i, id := range items {
		if id == songID {
			return i
		}
	}
	return -1
}

// attemptCompletedAlbum reports whether playInstanceID was already recorded in plays at or before the
// album's latest completed pass (last_listened_at), so continuing playback of the completing track does
// not reopen Continue Listening or advance lastStartedAt.
func (s *Service) attemptCompletedAlbum(ctx context.Context, user, album, playInstanceID string) bool {
	if playInstanceID == "" {
		return false
	}
	var playedAt, lastListened int64
	if err := s.St.R.QueryRowContext(ctx,
		"SELECT p.played_at, coalesce(ua.last_listened_at, 0) FROM plays p "+
			"LEFT JOIN user_albums ua ON ua.user_id = p.user_id AND ua.album_id = ? "+
			"WHERE p.user_id = ? AND p.play_id = ?",
		album, user, playInstanceID).Scan(&playedAt, &lastListened); err != nil {
		return false
	}
	return lastListened > 0 && playedAt <= lastListened
}

// saveLiveResume updates (or opens when create is true) a whole-album resume point for songID in queueID.
// When create is true (live playback reaching >= 30 s), it also moves lastStartedAt on a new start or song
// transition and publishes album userdata.updated (BP-CONN-30).
func (s *Service) saveLiveResume(ctx context.Context, user, device, queueID, songID, playInstanceID string, pos, at int64, create bool) {
	if s.Cat == nil || queueID == "" || songID == "" {
		return
	}
	r, err := load(ctx, s.St.R, user, queueID)
	if err != nil || len(r.items) == 0 {
		return
	}
	idx := findSongIndex(r.items, songID, r.idx)
	album, order, _, _ := wholeAlbumRun(ctx, s.St.R, r.items, idx)
	if album == "" {
		return
	}
	if create && (isPassTailSong(ctx, s.St.R, user, album, songID, at) || s.attemptCompletedAlbum(ctx, user, album, playInstanceID)) {
		create = false
	}
	var prevSong string
	_ = s.St.R.QueryRowContext(ctx,
		"SELECT song_id FROM resume_points WHERE user_id = ? AND kind = 'album' AND target_id = ?",
		user, album).Scan(&prevSong)
	var hasStart bool
	_ = s.St.R.QueryRowContext(ctx,
		"SELECT last_started_at IS NOT NULL FROM user_albums WHERE user_id = ? AND album_id = ?",
		user, album).Scan(&hasStart)
	for i, id := range order {
		if id == songID {
			p, err := s.putResume(ctx, user, device, album, songID, i, pos, at, create)
			if err == nil && p != nil && create && (!hasStart || prevSong != songID) {
				_ = s.St.WriteSeq(ctx, func(tx *store.Tx) error { return markStarted(tx, user, album, at) })
				s.publishAlbum(ctx, user, album)
			}
			return
		}
	}
}

// dropFinishedAlbumResume drops an open bookmark when playback leaves the counted last track of a contiguous
// full-album run (either finishing the queue or advancing into another song/album).
func (s *Service) dropFinishedAlbumResume(ctx context.Context, user, queueID, oldSong, oldPI string, oldIdx int, at int64) {
	if s.Cat == nil || queueID == "" || oldSong == "" || oldPI == "" {
		return
	}
	r, err := load(ctx, s.St.R, user, queueID)
	if err != nil || len(r.items) == 0 {
		return
	}
	idx := findSongIndex(r.items, oldSong, oldIdx)
	album, _, _, end := wholeAlbumRun(ctx, s.St.R, r.items, idx)
	if album == "" || idx != end {
		return
	}
	var one int
	if err := s.St.R.QueryRowContext(ctx,
		"SELECT 1 FROM plays WHERE user_id = ? AND play_id = ? AND song_id = ?",
		user, oldPI, oldSong).Scan(&one); err == nil {
		s.dropResumeBefore(ctx, user, album, at)
	}
}

// updateAlbumResume updates or clears the album resume point after a track play is recorded in queueID.
func (s *Service) updateAlbumResume(ctx context.Context, user, device, queueID, playInstanceID, finishedSong, album string, playedAt, dur int64) {
	if s.Cat == nil || queueID == "" || album == "" {
		return
	}
	r, err := load(ctx, s.St.R, user, queueID)
	if err != nil || len(r.items) == 0 {
		return
	}
	// If this play matches the queue's current live or paused attempt (e.g. 60 s threshold qualified
	// mid-track), keep the resume point at finishedSong's live/settled cursor.
	sameAttempt := playInstanceID != "" && r.playInstanceID.Valid && r.playInstanceID.String == playInstanceID &&
		r.idx >= 0 && r.idx < len(r.items) && r.items[r.idx] == finishedSong && !r.finished
	if sameAttempt {
		alb, order, _, _ := wholeAlbumRun(ctx, s.St.R, r.items, r.idx)
		if alb != album {
			return
		}
		targetPos := r.livePos(ctx, s.St.R, s.Now().UnixMilli())
		at := max(playedAt, r.posAt)
		for i, id := range order {
			if id == finishedSong {
				if p, err := s.putResume(ctx, user, device, album, finishedSong, i, targetPos, at, true); err == nil && p != nil {
					_ = s.St.WriteSeq(ctx, func(tx *store.Tx) error { return markStarted(tx, user, album, at) })
					s.publishAlbum(ctx, user, album)
				}
				return
			}
		}
		return
	}

	curIdx := findSongIndex(r.items, finishedSong, r.idx-1, r.idx)
	alb, order, _, end := wholeAlbumRun(ctx, s.St.R, r.items, curIdx)
	if alb != album {
		return
	}
	if curIdx >= end {
		// Finished the last track of the full-album run: drop any open resume point.
		s.dropResumeBefore(ctx, user, album, playedAt)
		return
	}
	nextSong := r.items[curIdx+1]
	nowMs := s.Now().UnixMilli()
	shortTrack := dur > 0 && dur <= albumStartThresholdMs && r.leased() && r.holder() == device && r.idx > curIdx &&
		nowMs-playedAt < 15_000 && playedAt-nowMs < 15_000
	for i, id := range order {
		if id == nextSong {
			if p, err := s.putResume(ctx, user, device, album, nextSong, i, 0, playedAt, true); err == nil && p != nil && shortTrack {
				_ = s.St.WriteSeq(ctx, func(tx *store.Tx) error { return markStarted(tx, user, album, playedAt) })
				s.publishAlbum(ctx, user, album)
			}
			return
		}
	}
}
