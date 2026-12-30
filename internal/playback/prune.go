package playback

import (
	"context"
	"database/sql"
	"encoding/json"
)

// Pruning (contract §7.2 "Removed songs in queues", §7.8, BP-Q-03), run daily after the tombstone pruning.

// Prune removes ids the server no longer knows from every queue (one version step per queue, currentIndex on the same
// item or the next one, updatedBy unchanged) and deletes queues without a lease untouched for FinishedTTL (finished)
// or IdleTTL (any other), and resume points whose song or target is gone or album points older than AlbumPointTTL,
// except each user's now-playing album (pruneResume). DJ queues age like any other (BP-Q-03, BP-CONN-34); the user's live queue (BP-CONN-05) is
// never deleted.
func (s *Service) Prune(ctx context.Context) error {
	playing, err := s.nowPlayingKeys(ctx)
	if err != nil {
		return err
	}
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		rows, err := tx.QueryContext(ctx, "SELECT "+rowCols+" FROM queues q WHERE EXISTS (SELECT 1 FROM json_each(q.items) j "+
			"WHERE NOT EXISTS (SELECT 1 FROM songs s WHERE s.id = j.value)) OR "+
			"(q.lease_device IS NULL AND q.id IS NOT (SELECT l.queue_id FROM live_state l WHERE l.user_id = q.user_id) AND "+
			"max(q.updated_at, q.position_at) < CASE q.finished WHEN 1 THEN ? ELSE ? END)",
			now-FinishedTTL.Milliseconds(), now-IdleTTL.Milliseconds())
		if err != nil {
			return err
		}
		var list []*row
		for rows.Next() {
			r, err := scanRow(rows)
			if err != nil {
				rows.Close()
				return err
			}
			list = append(list, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range list {
			// The user's live queue (also one live by liveRow's fallback) is never deleted by age (BP-CONN-05).
			live, err := liveRow(ctx, tx, r.user)
			if err != nil {
				return err
			}
			if expired(r, now, live != nil && live.id == r.id) {
				if _, err := tx.ExecContext(ctx, "DELETE FROM queues WHERE id = ?", r.id); err != nil {
					return err
				}
				continue
			}
			known := map[string]bool{}
			if len(r.items) > 0 {
				b, _ := json.Marshal(r.items)
				srows, err := tx.QueryContext(ctx, "SELECT id FROM songs WHERE id IN (SELECT value FROM json_each(?))", string(b))
				if err != nil {
					return err
				}
				for srows.Next() {
					var id string
					if srows.Scan(&id) == nil {
						known[id] = true
					}
				}
				srows.Close()
				if err := srows.Err(); err != nil {
					return err
				}
			}
			read, cur := r.version, r.currentSong()
			gone := func(i int) bool { return !known[r.items[i]] }
			kept, keptIDs, idx := dropEntries(r.items, r.entryIDs, r.idx, gone)
			if len(kept) == len(r.items) {
				continue
			}
			if r.ranks != nil {
				ranks := make([]int64, 0, len(kept))
				for i, rk := range r.ranks {
					if !gone(i) {
						ranks = append(ranks, rk)
					}
				}
				r.ranks = ranks
			}
			r.items, r.entryIDs = kept, keptIDs
			r.idx = min(idx, max(len(kept)-1, 0))
			if r.currentSong() != cur {
				r.pos, r.posAt = 0, now
				r.rotatePlayInstance()
			}
			r.itemsVersion++
			r.version++
			if err := save(tx, r, read); err != nil {
				return err
			}
			if live != nil && live.id == r.id {
				if _, err := bumpLiveRevision(ctx, tx, r.user, now); err != nil {
					return err
				}
				ev.live(r.user, true)
			}
		}
		moved, err := pruneResume(tx, now, playing, ev)
		if moved && s.St.OnCommit != nil {
			ev.then(func(context.Context) { s.St.OnCommit() }) // library.changed for the feed's resume deletes
		}
		return err
	})
}

// nowPlayingKeys is the now-playing album of every user with album points, as a JSON list of "user/album": a point
// resumed less than 30 s ago is not written yet and must not expire under the playing album.
func (s *Service) nowPlayingKeys(ctx context.Context) (string, error) {
	rows, err := s.St.R.QueryContext(ctx, "SELECT DISTINCT user_id FROM resume_points WHERE kind = 'album'")
	if err != nil {
		return "", err
	}
	var users []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			rows.Close()
			return "", err
		}
		users = append(users, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return "", err
	}
	keys := []string{}
	for _, u := range users { // after the rows are closed: NowPlayingAlbum takes a read connection
		if a := s.NowPlayingAlbum(ctx, u); a != "" {
			keys = append(keys, u+"/"+a)
		}
	}
	b, err := json.Marshal(keys)
	return string(b), err
}

// expired says whether r is due for deletion: no lease, not the live queue, and untouched for FinishedTTL
// (finished) or IdleTTL (§7.8).
func expired(r *row, now int64, live bool) bool {
	if live {
		return false
	}
	ttl := IdleTTL
	if r.finished {
		ttl = FinishedTTL
	}
	return !r.leased() && max(r.updatedAt, r.posAt) < now-ttl.Milliseconds()
}
