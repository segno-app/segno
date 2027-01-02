package playback

import (
	"context"
	"database/sql"
	"errors"
)

// Shared queue edit runner for POST /api/v1/live/command (edit_insert, edit_remove, edit_move).
// If an edit leaves a DJ queue's current item in its last album run, refill appends the next album right after commit.

type editMutate func(ctx context.Context, tx *sql.Tx, r *row) (items, eids []string, ranks []int64, cur int, curGone, changed bool, err error)

// errMismatch marks a missing entryId or stale target index (editWith attaches the current queue).
var errMismatch = &ErrConflict{Code: "index_mismatch"}

func (s *Service) editWith(ctx context.Context, user, device, op string, mutate editMutate) (*CommandResponse, error) {
	res := &CommandResponse{}
	var refillQueue string
	var beforeAlbums []string
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		before := append([]string{}, r.items...)
		items, eids, ranks, cur, curGone, changed, err := mutate(ctx, tx, r)
		if err != nil {
			if errors.Is(err, errMismatch) {
				return &ErrConflict{Code: "index_mismatch", Current: s.render(ctx, tx, r, device, true)}
			}
			return err
		}
		if !changed {
			res.Live = s.liveView(ctx, tx, user, device, r, true)
			return nil
		}
		if err := checkItems(ctx, tx, items); err != nil {
			return err
		}
		read := r.version
		live := r.livePos(ctx, tx, now)
		r.items, r.entryIDs, r.ranks, r.idx = items, eids, ranks, cur
		if op == "edit_insert" && r.playlist.Valid {
			r.playlist = sql.NullString{}
		}
		if r.ranks != nil && len(r.ranks) != len(r.items) {
			r.ranks = nil
		}
		if curGone {
			r.pos = 0
			if len(r.items) == 0 {
				r.state = "stopped"
				r.clearLease()
				r.playInstanceID = sql.NullString{}
			} else {
				r.rotatePlayInstance()
			}
		} else if len(before) == 0 && len(r.items) > 0 {
			r.pos = 0
			r.rotatePlayInstance()
		} else {
			r.pos = live
		}
		r.posAt = now
		if !equal(before, r.items) {
			r.finished = false
		}
		r.itemsVersion++
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		if r.stationID() != "" && s.Cat != nil && inLastAlbum(albumIDs(ctx, tx, r.items), r.idx) {
			refillQueue = r.id
			beforeAlbums = distinctAlbums(albumIDs(ctx, tx, before))
		}
		ev.live(user, true)
		res.Live = s.liveView(ctx, tx, user, device, r, true)
		s.info("live edit", "op", op, "queue", r.id, "device", s.deviceName(ctx, tx, device),
			"itemsVersion", r.itemsVersion, "items", len(r.items))
		return nil
	})
	if err != nil {
		return nil, err
	}
	if refillQueue != "" {
		if live := s.refill(context.WithoutCancel(ctx), user, device, refillQueue, false, beforeAlbums...); live != nil {
			res.Live = live
		}
	}
	return res, nil
}
