package catalog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"segno/internal/library"
	"segno/internal/store"
)

// Playlists (contract §4.5, §5.3, REQ-PL-01). Whole-list writes with a version, like queues. A tombstoned song stays in
// playlist_songs but is hidden from songIds and the counts until it is revived or pruned (BP-PL-01).

// Errors of playlist writes.
var (
	ErrForbidden = errors.New("forbidden")
)

// ErrVersionConflict is 409 version_conflict; Current is the playlist as it is now.
type ErrVersionConflict struct{ Current *Playlist }

func (e *ErrVersionConflict) Error() string { return "version conflict" }

// ErrUnknownItems is 422 unknown_items.
type ErrUnknownItems struct{ IDs []string }

func (e *ErrUnknownItems) Error() string { return fmt.Sprintf("unknown items %v", e.IDs) }

// MaxPlaylistSongs caps one playlist, as playback.MaxItems caps a queue.
const MaxPlaylistSongs = 10000

// DeviceRef is {deviceId, deviceName}.
type DeviceRef struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
}

// Playlist is the contract's Playlist object. updatedBy: the device of the last client write,
// which a replayed PUT needs (contract §2.8).
type Playlist struct {
	ID           string          `json:"id"`
	Name         string          `json:"name"`
	Comment      string          `json:"comment"`
	Owner        Ref             `json:"owner"`
	Public       bool            `json:"public"`
	ReadOnly     bool            `json:"readOnly"`
	SongCount    int             `json:"songCount"`
	DurationMs   int64           `json:"durationMs"`
	Cover        *Cover          `json:"cover"`  // the upload, else the picture Segno made (Shelf/Fan), else null
	Mosaic       []*Cover        `json:"mosaic"` // when cover is null: up to 4 covers of the first distinct albums
	Accent       json.RawMessage `json:"accent"`
	WindowColors json.RawMessage `json:"windowColors"`
	Version      int64           `json:"version"`
	CreatedAt    string          `json:"createdAt"`
	UpdatedAt    string          `json:"updatedAt"`
	UpdatedBy    *DeviceRef      `json:"updatedBy"`
	SongIDs      *[]string       `json:"songIds,omitempty"`
}

// visible is the SQL condition for playlists user can see (P15): own or public.
const visible = "(p.owner_id = ? OR p.public = 1)"

// playlists loads live, visible playlists by id in the order of ids.
func (c *Catalog) playlists(ctx context.Context, db q, user string, ids []string, withSongs bool) ([]*Playlist, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := db.QueryContext(ctx, "SELECT p.id, p.name, p.comment, p.owner_id, coalesce(u.name, ''), p.public, p.version, "+
		"p.created_at, p.updated_at, p.updated_by, coalesce(d.name, ''), "+
		"coalesce(uc.id, gu.id, gc.id), coalesce(uc.width, gu.width, gc.width), coalesce(uc.height, gu.height, gc.height), "+
		"CASE WHEN uc.id IS NOT NULL THEN uc.accent WHEN gu.id IS NOT NULL THEN gu.accent ELSE gc.accent END, "+
		"CASE WHEN uc.id IS NOT NULL THEN uc.window_colors WHEN gu.id IS NOT NULL THEN gu.window_colors ELSE gc.window_colors END, "+
		"uc.id IS NULL AND coalesce(gu.generated, 0) = 1 "+
		"FROM playlists p LEFT JOIN users u ON u.id = p.owner_id LEFT JOIN devices d ON d.id = p.updated_by "+
		"LEFT JOIN uploaded_covers uc ON uc.id = p.cover_id "+
		"LEFT JOIN uploaded_covers gu ON gu.id = p.gen_cover_id "+ // Segno's picture (contract §7.9.15)
		"LEFT JOIN covers gc ON gc.id = p.gen_cover_id "+ // a one-album playlist: that album's cover
		"WHERE p.removed_at IS NULL AND "+visible+" AND p.id IN (SELECT value FROM json_each(?))", user, idsJSON(ids))
	if err != nil {
		return nil, err
	}
	byID := map[string]*Playlist{}
	for rows.Next() {
		p := &Playlist{}
		var created, updated int64
		var by sql.NullString
		var devName string
		var cid sql.NullString
		var cw, ch sql.NullInt64
		var accent, window sql.NullString
		var generated bool
		if err := rows.Scan(&p.ID, &p.Name, &p.Comment, &p.Owner.ID, &p.Owner.Name, &p.Public, &p.Version, &created, &updated,
			&by, &devName, &cid, &cw, &ch, &accent, &window, &generated); err != nil {
			rows.Close()
			return nil, err
		}
		p.ReadOnly = p.Owner.ID != user
		p.CreatedAt, p.UpdatedAt = FormatTime(created), FormatTime(updated)
		if by.Valid {
			p.UpdatedBy = &DeviceRef{by.String, devName}
		}
		if cid.Valid {
			p.Cover = c.cover(cid.String, cw.Int64, ch.Int64)
			p.Cover.Generated = generated
		}
		if accent.Valid {
			p.Accent = json.RawMessage(accent.String)
		}
		if window.Valid {
			p.WindowColors = json.RawMessage(window.String)
		}
		if withSongs {
			p.SongIDs = &[]string{}
		}
		byID[p.ID] = p
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = db.QueryContext(ctx, "SELECT ps.playlist_id, ps.song_id, s.duration_ms FROM playlist_songs ps "+
		"JOIN songs s INDEXED BY songs_id_live_dur ON s.id = ps.song_id AND s.removed_at IS NULL "+
		"WHERE ps.playlist_id IN (SELECT value FROM json_each(?)) ORDER BY ps.playlist_id, ps.pos", idsJSON(ids))
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var pid, sid string
		var dur int64
		if err := rows.Scan(&pid, &sid, &dur); err != nil {
			rows.Close()
			return nil, err
		}
		if p := byID[pid]; p != nil {
			p.SongCount++
			p.DurationMs += dur
			if p.SongIDs != nil {
				*p.SongIDs = append(*p.SongIDs, sid)
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, p := range byID {
		if p.Cover == nil { // no upload and no picture (yet, or no ImageMagick): the mosaic fallback
			if p.Mosaic, err = c.playlistMosaic(ctx, db, p.ID); err != nil {
				return nil, err
			}
		}
	}
	out := make([]*Playlist, 0, len(ids))
	for _, id := range ids {
		if p := byID[id]; p != nil {
			out = append(out, p)
		}
	}
	return out, nil
}

// playlistMosaic is up to 4 covers of the playlist's first distinct albums, in playlist order.
func (c *Catalog) playlistMosaic(ctx context.Context, db q, id string) ([]*Cover, error) {
	rows, err := db.QueryContext(ctx, "SELECT cv.id, cv.width, cv.height FROM (SELECT a.id AS album, "+library.AlbumCover+" AS cover, "+
		"min(ps.pos) AS first FROM playlist_songs ps JOIN songs s ON s.id = ps.song_id AND s.removed_at IS NULL "+
		"JOIN albums a ON a.id = s.album_id WHERE ps.playlist_id = ? GROUP BY a.id) x JOIN covers cv ON cv.id = x.cover "+
		"ORDER BY x.first LIMIT 4", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Cover{}
	for rows.Next() {
		var cid string
		var w, h int64
		if err := rows.Scan(&cid, &w, &h); err != nil {
			return nil, err
		}
		out = append(out, c.cover(cid, w, h))
	}
	return out, rows.Err()
}

// Playlist returns one visible playlist with its songIds and, with songs, its visible songs in order.
func (c *Catalog) Playlist(ctx context.Context, user, id string, withSongs bool) (*Playlist, []*Song, error) {
	list, err := c.playlists(ctx, c.St.R, user, []string{id}, true)
	if err != nil {
		return nil, nil, err
	}
	if len(list) == 0 {
		return nil, nil, ErrNotFound
	}
	if !withSongs {
		return list[0], nil, nil
	}
	// songs() de-duplicates by id; a playlist may hold a song twice.
	loaded, err := c.songs(ctx, c.St.R, user, *list[0].SongIDs)
	if err != nil {
		return nil, nil, err
	}
	byID := map[string]*Song{}
	for _, s := range loaded {
		byID[s.ID] = s
	}
	songs := make([]*Song, 0, len(*list[0].SongIDs))
	for _, sid := range *list[0].SongIDs {
		if s := byID[sid]; s != nil {
			songs = append(songs, s)
		}
	}
	return list[0], songs, nil
}

// PlaylistInput is the body of POST and PUT (and, with nil members, PATCH).
type PlaylistInput struct {
	Name    *string   `json:"name"`
	Comment *string   `json:"comment"`
	Public  *bool     `json:"public"`
	SongIDs *[]string `json:"songIds"`
}

// checkSongs returns ErrUnknownItems for ids that are not live songs.
func checkSongs(tx *store.Tx, ids []string) error {
	if len(ids) > MaxPlaylistSongs {
		return &ErrBadParam{"songIds", fmt.Sprintf("at most %d", MaxPlaylistSongs)}
	}
	unknown, err := queryIDs(context.Background(), tx, "SELECT DISTINCT j.value FROM json_each(?) j "+
		"WHERE NOT EXISTS (SELECT 1 FROM songs s WHERE s.id = j.value AND s.removed_at IS NULL)", idsJSON(ids))
	if err != nil {
		return err
	}
	if len(unknown) > 0 {
		return &ErrUnknownItems{unknown}
	}
	return nil
}

func setSongs(tx *store.Tx, id string, ids []string, from int) error {
	if from == 0 {
		if _, err := tx.Exec("DELETE FROM playlist_songs WHERE playlist_id = ?", id); err != nil {
			return err
		}
	}
	for i, sid := range ids {
		if _, err := tx.Exec("INSERT INTO playlist_songs(playlist_id, pos, song_id) VALUES(?, ?, ?)", id, from+i, sid); err != nil {
			return err
		}
	}
	return nil
}

// CreatePlaylist is POST /playlists: version 1, owned by user.
func (c *Catalog) CreatePlaylist(ctx context.Context, user, device string, in PlaylistInput) (*Playlist, error) {
	if in.Name == nil || *in.Name == "" {
		return nil, &ErrBadParam{"name", "required"}
	}
	ids := []string{}
	if in.SongIDs != nil {
		ids = *in.SongIDs
	}
	id := library.NewID("pl_")
	err := c.St.WriteSeq(ctx, func(tx *store.Tx) error {
		if err := checkSongs(tx, ids); err != nil {
			return err
		}
		now := c.Now().UnixMilli()
		comment, public := "", false
		if in.Comment != nil {
			comment = *in.Comment
		}
		if in.Public != nil {
			public = *in.Public
		}
		if _, err := tx.Exec("INSERT INTO playlists(id, owner_id, name, comment, public, sort_key, version, updated_by, "+
			"created_at, updated_at, changed_seq) VALUES(?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)", id, user, *in.Name, comment, public,
			library.SortKey(*in.Name), device, now, now, tx.NextSeq()); err != nil {
			return err
		}
		tx.MarkContent()
		return setSongs(tx, id, ids, 0)
	})
	if err != nil {
		return nil, err
	}
	c.playlistChanged(id)
	p, _, err := c.Playlist(ctx, user, id, false)
	return p, err
}

func (c *Catalog) playlistChanged(id string) {
	if c.OnPlaylistChange != nil {
		c.OnPlaylistChange(id)
	}
}

// writePlaylist checks ownership and, when version >= 0, the version, then runs fn and bumps the version as a write
// by device.
func (c *Catalog) writePlaylist(ctx context.Context, user, device, id string, version int64, fn func(tx *store.Tx) error) error {
	err := c.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var owner string
		var cur int64
		err := tx.QueryRow("SELECT owner_id, version FROM playlists WHERE id = ? AND removed_at IS NULL", id).Scan(&owner, &cur)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if owner != user {
			var public bool
			tx.QueryRow("SELECT public FROM playlists WHERE id = ?", id).Scan(&public)
			if !public {
				return ErrNotFound
			}
			return ErrForbidden
		}
		if version >= 0 && version != cur {
			return &ErrVersionConflict{}
		}
		if err := fn(tx); err != nil {
			return err
		}
		tx.MarkContent()
		_, err = tx.Exec("UPDATE playlists SET version = version + 1, updated_by = ?, updated_at = ?, changed_seq = ? WHERE id = ?",
			device, c.Now().UnixMilli(), tx.NextSeq(), id)
		return err
	})
	var vc *ErrVersionConflict
	if errors.As(err, &vc) {
		vc.Current, _, _ = c.Playlist(ctx, user, id, false)
	}
	if err == nil {
		c.playlistChanged(id)
	}
	return err
}

// ReplacePlaylist is PUT /playlists/{id}: the whole playlist; hidden entries are dropped for good (BP-PL-01).
func (c *Catalog) ReplacePlaylist(ctx context.Context, user, device, id string, version int64, in PlaylistInput) (*Playlist, error) {
	if in.Name == nil || *in.Name == "" {
		return nil, &ErrBadParam{"name", "required"}
	}
	if in.SongIDs == nil {
		return nil, &ErrBadParam{"songIds", "required"}
	}
	comment, public := "", false
	if in.Comment != nil {
		comment = *in.Comment
	}
	if in.Public != nil {
		public = *in.Public
	}
	err := c.writePlaylist(ctx, user, device, id, version, func(tx *store.Tx) error {
		if err := checkSongs(tx, *in.SongIDs); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE playlists SET name = ?, sort_key = ?, comment = ?, public = ? WHERE id = ?",
			*in.Name, library.SortKey(*in.Name), comment, public, id); err != nil {
			return err
		}
		return setSongs(tx, id, *in.SongIDs, 0)
	})
	return c.afterWrite(ctx, user, id, err)
}

// PatchPlaylist is PATCH /playlists/{id}: name, comment, public; the list is untouched.
func (c *Catalog) PatchPlaylist(ctx context.Context, user, device, id string, version int64, in PlaylistInput) (*Playlist, error) {
	if in.Name != nil && *in.Name == "" {
		return nil, &ErrBadParam{"name", "must not be empty"}
	}
	err := c.writePlaylist(ctx, user, device, id, version, func(tx *store.Tx) error {
		if in.Name != nil {
			if _, err := tx.Exec("UPDATE playlists SET name = ?, sort_key = ? WHERE id = ?", *in.Name, library.SortKey(*in.Name), id); err != nil {
				return err
			}
		}
		if in.Comment != nil {
			if _, err := tx.Exec("UPDATE playlists SET comment = ? WHERE id = ?", *in.Comment, id); err != nil {
				return err
			}
		}
		if in.Public != nil {
			if _, err := tx.Exec("UPDATE playlists SET public = ? WHERE id = ?", *in.Public, id); err != nil {
				return err
			}
		}
		return nil
	})
	return c.afterWrite(ctx, user, id, err)
}

// AppendPlaylist is POST /playlists/{id}/songs: append without If-Match; order and duplicates are kept.
func (c *Catalog) AppendPlaylist(ctx context.Context, user, device, id string, songIDs []string) (*Playlist, error) {
	if songIDs == nil {
		return nil, &ErrBadParam{"songIds", "required"}
	}
	err := c.writePlaylist(ctx, user, device, id, -1, func(tx *store.Tx) error {
		var n, next int
		if err := tx.QueryRow("SELECT count(*), coalesce(max(pos) + 1, 0) FROM playlist_songs WHERE playlist_id = ?", id).
			Scan(&n, &next); err != nil {
			return err
		}
		if n+len(songIDs) > MaxPlaylistSongs {
			return &ErrBadParam{"songIds", fmt.Sprintf("a playlist holds at most %d songs", MaxPlaylistSongs)}
		}
		if err := checkSongs(tx, songIDs); err != nil {
			return err
		}
		return setSongs(tx, id, songIDs, next)
	})
	return c.afterWrite(ctx, user, id, err)
}

// SetPlaylistCover stores an uploaded cover (BP-COV-03); the bytes live in the database (ADR-03).
func (c *Catalog) SetPlaylistCover(ctx context.Context, user, device, id string, cv library.Cover, data []byte) (*Playlist, error) {
	err := c.writePlaylist(ctx, user, device, id, -1, func(tx *store.Tx) error {
		if _, err := tx.Exec("INSERT INTO uploaded_covers(id, mime, width, height, data, created_at) VALUES(?, ?, ?, ?, ?, ?) "+
			"ON CONFLICT DO NOTHING", cv.ID, cv.MIME, cv.Width, cv.Height, data, c.Now().UnixMilli()); err != nil {
			return err
		}
		_, err := tx.Exec("UPDATE playlists SET cover_id = ? WHERE id = ?", cv.ID, id)
		return err
	})
	return c.afterWrite(ctx, user, id, err)
}

// ClearPlaylistCover removes the uploaded cover (admin page): the playlist falls back to its mosaic. The
// bytes stay in uploaded_covers (another playlist may share them by content id).
func (c *Catalog) ClearPlaylistCover(ctx context.Context, user, device, id string) (*Playlist, error) {
	err := c.writePlaylist(ctx, user, device, id, -1, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE playlists SET cover_id = NULL WHERE id = ?", id)
		return err
	})
	return c.afterWrite(ctx, user, id, err)
}

// DeletePlaylist is DELETE /playlists/{id}: a tombstone for the feed (BP-FEED-02).
func (c *Catalog) DeletePlaylist(ctx context.Context, user, device, id string, version int64) error {
	return c.writePlaylist(ctx, user, device, id, version, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE playlists SET removed_at = ? WHERE id = ?", c.Now().UnixMilli(), id)
		return err
	})
}

func (c *Catalog) afterWrite(ctx context.Context, user, id string, err error) (*Playlist, error) {
	if err != nil {
		return nil, err
	}
	p, _, err := c.Playlist(ctx, user, id, false)
	return p, err
}
