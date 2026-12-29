package playback

import (
	"context"
	"database/sql"
	"errors"
)

// Shared Auto-DJ-aware queue edit runner for POST /api/v1/live/command (edit_insert, edit_remove, edit_move).
// A DJ queue's edit gets the station's next album in the same write when it leaves the current item in the last
// album run (BP-CONN-40).

type editMutate func(ctx context.Context, tx *sql.Tx, r *row) (items, eids []string, ranks []int64, cur int, curGone, changed bool, err error)

// errMismatch marks a missing entryId or stale target index (editWrite attaches the current queue).
var errMismatch = &ErrConflict{Code: "index_mismatch"}

type djPick struct {
	queue, station string
	exclude        []string
	add            []string
	done           bool
}

func (s *Service) editWith(ctx context.Context, user, device, op string, mutate editMutate) (*CommandResponse, error) {
	res := &CommandResponse{}
	locked := false
	if live, _ := liveRow(ctx, s.St.R, user); live != nil && live.stationID() != "" && s.Cat != nil {
		s.refillMu.Lock()
		locked = true
	}
	defer func() {
		if locked {
			s.refillMu.Unlock()
		}
	}()
	var pick *djPick
	for {
		err := s.editWrite(ctx, user, device, op, mutate, res, &pick, locked)
		switch {
		case errors.Is(err, errNeedLock):
			s.refillMu.Lock()
			locked = true
		case errors.Is(err, errNeedRefill):
			if pick.add, err = s.stationAlbums(ctx, user, pick.station, pick.exclude, 1); err != nil && !errors.Is(err, ErrNothingToPlay) {
				return nil, err
			}
			pick.done = true
		default:
			return res, err
		}
	}
}

func (s *Service) editWrite(ctx context.Context, user, device, op string, mutate editMutate, res *CommandResponse, pick **djPick, locked bool) error {
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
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
		if st := r.stationID(); st != "" && s.Cat != nil && inLastAlbum(albumIDs(ctx, tx, items), cur) {
			p := *pick
			switch {
			case !locked:
				return errNeedLock
			case p == nil || !p.done && (p.queue != r.id || p.station != st):
				*pick = &djPick{queue: r.id, station: st,
					exclude: distinctAlbums(append(albumIDs(ctx, tx, before), albumIDs(ctx, tx, items)...))}
				return errNeedRefill
			case p.done && p.queue == r.id && p.station == st && len(p.add) > 0 && len(items)+len(p.add) <= MaxItems:
				if err := checkItems(ctx, tx, p.add); err != nil {
					return err
				}
				next := int64(len(items))
				for _, rk := range ranks {
					next = max(next, rk+1)
				}
				for i, so := range p.add {
					items = append(items, so)
					eids = append(eids, newEntryID())
					if ranks != nil {
						ranks = append(ranks, next+int64(i))
					}
				}
				s.info("station refill", "queue", r.id, "station", st, "added", len(p.add))
			}
		}
		read := r.version
		live := r.livePos(ctx, tx, now)
		r.items, r.entryIDs, r.ranks, r.idx = items, eids, ranks, cur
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
		ev.live(user, true)
		res.Live = s.liveView(ctx, tx, user, device, r, true)
		s.info("live edit", "op", op, "queue", r.id, "device", s.deviceName(ctx, tx, device),
			"itemsVersion", r.itemsVersion, "items", len(r.items))
		return nil
	})
}
