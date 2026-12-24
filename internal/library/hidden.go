package library

import (
	"context"
	"errors"

	"segno/internal/store"
)

// Hidden tracks (REQ-LIB-02, contract §4.4): the admin hides songs of an album from the apps; the files stay. A
// hidden song is a tombstone for the apps (feed delete, left out of the album's counts, playlists and queues as for a
// removed song) that is never forgotten; showing it again is a feed upsert with the same id and user data.

// ErrAllHidden refuses hiding every song of an album (deleting the album is the tool for that).
var ErrAllHidden = errors.New("at least one track has to stay visible")

// ErrNoAlbum is an album id with no songs whose files are present.
var ErrNoAlbum = errors.New("album not found")

// SetHidden makes exactly the songs in hide hidden among the album's songs whose files are present (ids of other
// albums are ignored).
func (s *Scanner) SetHidden(ctx context.Context, albumID string, hide map[string]bool) error {
	return s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT id, hidden_at IS NOT NULL FROM songs WHERE album_id = ? AND "+FilePresent, albumID)
		if err != nil {
			return err
		}
		type row struct {
			id     string
			hidden bool
		}
		var list []row
		visible := 0
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.hidden); err != nil {
				rows.Close()
				return err
			}
			list = append(list, r)
			if !hide[r.id] {
				visible++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(list) == 0 {
			return ErrNoAlbum
		}
		if visible == 0 {
			return ErrAllHidden
		}
		now := s.Now().UnixMilli()
		ch := newChanges()
		for _, r := range list {
			var res interface{ RowsAffected() (int64, error) }
			switch {
			case hide[r.id] && !r.hidden:
				res, err = tx.Exec("UPDATE songs SET hidden_at = ?, removed_at = ?, changed_seq = ? WHERE id = ? AND removed_at IS NULL",
					now, now, tx.NextSeq(), r.id)
			case !hide[r.id] && r.hidden:
				// Like a revived song: the apps dropped its user data with the delete, so it is sent again, after the song.
				res, err = tx.Exec("UPDATE songs SET hidden_at = NULL, removed_at = NULL, changed_seq = ? WHERE id = ?",
					tx.NextSeq(), r.id)
				if err == nil {
					err = bumpUserdata(tx, "songs", r.id)
				}
			default:
				continue
			}
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			tx.MarkContent()
			if err := ch.noteSong(tx, r.id); err != nil {
				return err
			}
			if err := ch.notePlaylists(tx, r.id); err != nil {
				return err
			}
		}
		return ch.refresh(tx, now)
	})
}
