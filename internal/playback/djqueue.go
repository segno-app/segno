package playback

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// One queue per DJ (BP-CONN-34, §10.1): each user has at most one queue per station, created on the station's first
// start and kept hidden from GET /queues. load {stationId} switches to it at its place; before the switch Segno
// drops the albums that went stale while it was parked and, after a long break, starts the current song again.

// DJRestartAfter is how long a DJ queue may go untouched before the switch to it starts its current song again from
// 0:00 (BP-CONN-34 rule 3).
const DJRestartAfter = 12 * time.Hour

// djQueue loads the user's queue of station; nil when there is none.
func djQueue(ctx context.Context, db q, user, station string) (*row, error) {
	r, err := scanRow(db.QueryRowContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ? AND station = ?", user, station))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// touched is when r was last written: by its holder (positionAt, playedAt) or by a command (updatedAt).
func (r *row) touched() int64 {
	t := max(r.updatedAt, r.posAt)
	if r.playedAt.Valid {
		t = max(t, r.playedAt.Int64)
	}
	return t
}

// djResume is what the switch to a DJ queue changes (BP-CONN-34 rules 3 and 4).
type djResume struct {
	items    []string
	entryIDs []string
	idx      int
	pos      int64
	dropped  bool // items left the queue
	moved    bool // the current item went: the cursor is on the first item after it at 0:00
	restart  bool // the current song starts again at 0:00 after a long break
	fresh    bool // nothing is left to play: the queue starts with fresh albums
	last     bool // the current item is in the queue's last album: the switch refills
}

func (p djResume) changed() bool { return p.dropped || p.restart || p.fresh }

// djPlan works out the switch to r, the queue of its station, at now. It drops every album that was disliked on
// the station, removed from the library (items whose song is gone), or counted an album play in another queue
// since r was last touched (BP-CONN-31); the cursor stays on its item, or goes to the first item after a dropped
// current one at 0:00. A queue with nothing left at or after the cursor, or a finished one, starts fresh. An untouched
// queue's current song starts again at 0:00 after DJRestartAfter. last says whether the switch refills.
func djPlan(ctx context.Context, db q, r *row, now int64) (djResume, error) {
	p := djResume{items: r.items, entryIDs: r.entryIDs, idx: r.idx, pos: r.pos}
	if r.finished || len(r.items) == 0 {
		p.fresh = true
		return p, nil
	}
	since := r.touched()
	albums := albumIDs(ctx, db, r.items)
	stale := map[string]bool{}
	for _, a := range distinctAlbums(albums) {
		var n int
		err := db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM autodj_dislikes WHERE user_id = ?1 AND station = ?2 AND album_id = ?3) "+
			"OR EXISTS (SELECT 1 FROM user_albums a WHERE a.user_id = ?1 AND a.album_id = ?3 AND a.last_listened_at > ?4 AND EXISTS (SELECT 1 FROM plays p "+
			"JOIN songs s ON s.id = p.song_id WHERE s.album_id = ?3 AND p.user_id = ?1 AND p.played_at > ?4 AND "+
			"p.queue_id IS NOT ?5))", r.user, r.stationID(), a, since, r.id).Scan(&n)
		if err != nil {
			return p, err
		}
		stale[a] = n > 0
	}
	drop := func(i int) bool { return albums[i] == nil || stale[*albums[i]] }
	p.items, p.entryIDs, p.idx = dropEntries(r.items, r.entryIDs, r.idx, drop)
	p.dropped = len(p.items) != len(r.items)
	p.moved = drop(r.idx)
	if p.idx >= len(p.items) {
		p.fresh = true // nothing left to play
		return p, nil
	}
	if p.moved {
		p.pos = 0
	} else if r.pos > 0 && now-since > DJRestartAfter.Milliseconds() {
		p.pos, p.restart = 0, true
	}
	p.last = inLastAlbum(albumIDs(ctx, db, p.items), p.idx)
	return p, nil
}

// dropItems removes the items drop selects along with their parallel entryIDs.
func dropItems(items []string, idx int, drop func(int) bool) ([]string, int) {
	kept := make([]string, 0, len(items))
	at := 0
	for i, it := range items {
		if drop(i) {
			continue
		}
		if i < idx {
			at++
		}
		kept = append(kept, it)
	}
	return kept, at
}

func dropEntries(items, entryIDs []string, idx int, drop func(int) bool) ([]string, []string, int) {
	kept := make([]string, 0, len(items))
	keptIDs := make([]string, 0, len(entryIDs))
	at := 0
	for i, it := range items {
		if drop(i) {
			continue
		}
		if i < idx {
			at++
		}
		kept = append(kept, it)
		if i < len(entryIDs) {
			keptIDs = append(keptIDs, entryIDs[i])
		} else {
			keptIDs = append(keptIDs, newEntryID())
		}
	}
	return kept, keptIDs, at
}

// parkedAlbums are the albums still to play (the current one and those after it) in the user's DJ queues of other
// stations than station: a pick leaves them out, so no album is parked in two DJs (BP-CONN-34 rule 5).
func parkedAlbums(ctx context.Context, db q, user, station string) (map[string]bool, error) {
	list, err := scanRows(db.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ? AND station IS NOT NULL AND station != ?",
		user, station))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, r := range list {
		if r.finished || r.idx < 0 || r.idx >= len(r.items) {
			continue
		}
		for _, a := range albumIDs(ctx, db, r.items[r.idx:]) {
			if a != nil {
				out[*a] = true
			}
		}
	}
	return out, nil
}

// dropDisliked removes album from the user's parked queue of station right after a dislike there (BP-CONN-34 rule
// 4): every item of it goes; a dropped current item moves the cursor to the first item after it at 0:00, and with
// nothing after it the queue is emptied (its next start is fresh). Not the live queue (Dislike there is djSkip's)
// and not a leased one. A server action: the version steps, updatedAt and updatedBy stay, so the queue's park time
// does not move.
func (s *Service) dropDisliked(ctx context.Context, user, station, album string) error {
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := djQueue(ctx, tx, user, station)
		if err != nil || r == nil || r.leased() {
			return err
		}
		if live, err := liveRow(ctx, tx, user); err != nil || live != nil && live.id == r.id {
			return err
		}
		albums := albumIDs(ctx, tx, r.items)
		drop := func(i int) bool { return albums[i] != nil && *albums[i] == album }
		items, eids, idx := dropEntries(r.items, r.entryIDs, r.idx, drop)
		if len(items) == len(r.items) {
			return nil
		}
		read := r.version
		moved := r.idx < len(r.items) && drop(r.idx)
		if idx >= len(items) {
			items, eids, idx, moved = []string{}, []string{}, 0, true
		}
		if moved {
			r.pos = 0
			r.rotatePlayInstance()
		}
		r.items, r.entryIDs, r.idx, r.ranks = items, eids, idx, nil
		r.itemsVersion++
		r.version++
		if err := save(tx, r, read); err != nil {
			return err
		}
		s.info("station dislike parked", "queue", r.id, "station", station, "album", album)
		return nil
	})
}
