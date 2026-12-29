package playback

import (
	"context"
	"database/sql"
	"errors"
	"slices"
)

// Edits (contract §7.9.6): POST /live/edit. Segno applies list edits to the live queue itself, in order, without If-Match;
// the current song stays current. A DJ's queue is edited the same way and its DJ stays on (BP-CONN-40).

// EditInput is the body of POST /live/edit.
type EditInput struct {
	Op        string   `json:"op"` // append, playNext, insert, remove, move
	SongIDs   []string `json:"songIds"`
	ArtistID  string   `json:"artistId"` // append, playNext, insert: the songs load {artistId, order, shuffle} would queue
	Order     string   `json:"order"`    // artistId: discography | newest | best
	Shuffle   bool     `json:"shuffle"`  // artistId
	SongID    *string  `json:"songId"`   // move guard (the song at from); insert guard (the song at at, "" = the end)
	At        *int     `json:"at"`
	Count     *int     `json:"count"`
	From      *int     `json:"from"`
	Indices   []int    `json:"indices"`
	CommandID string   `json:"commandId"`
}

// Edit applies list edits to the live queue (used by the web player and bulk queue edits).
func (s *Service) Edit(ctx context.Context, user, device string, in EditInput) (*CommandResponse, error) {
	return s.edit(ctx, user, device, in)
}

func (s *Service) edit(ctx context.Context, user, device string, in EditInput) (*CommandResponse, error) {
	if in.ArtistID != "" { // the same songs as load; an edit changes neither the name nor the modes
		if in.Op != "append" && in.Op != "playNext" && in.Op != "insert" {
			return nil, &ErrBadParam{"artistId", "only for append, playNext and insert"}
		}
		if in.SongIDs != nil {
			return nil, &ErrBadParam{"artistId", "not together with songIds"}
		}
		ids, _, _, err := s.loadSongs(ctx, user, CommandInput{ArtistID: in.ArtistID, Order: in.Order, Shuffle: in.Shuffle})
		if err != nil {
			return nil, err
		}
		in.SongIDs = ids
	}
	return s.editWith(ctx, user, device, in.Op, func(_ context.Context, _ *sql.Tx, r *row) ([]string, []string, []int64, int, bool, bool, error) {
		items, eids, ranks, cur, curGone, err := applyEditEntries(r.items, r.entryIDs, r.ranks, r.idx, in)
		return items, eids, ranks, cur, curGone, true, err
	})
}

type editMutate func(ctx context.Context, tx *sql.Tx, r *row) (items, eids []string, ranks []int64, cur int, curGone, changed bool, err error)

// editWith runs any live queue edit (both POST /live/edit and POST /live/command edit_*) through the shared
// Auto-DJ refill path (BP-CONN-40).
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

// djPick is a DJ queue edit's pick: the queue and its station, the albums to leave out and, once picked (done), the
// album's songs.
type djPick struct {
	queue, station string
	exclude        []string
	add            []string
	done           bool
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

// errMismatch marks a failed index guard (the caller adds the current queue).
var errMismatch = &ErrConflict{Code: "index_mismatch"}

// outside is the answer for an index past the list's end: with a guard the guarded song is not there, 409 as when
// another song is (BP-CONN-41); without one, 400.
func outside(name string, guarded bool) error {
	if guarded {
		return errMismatch
	}
	return &ErrBadParam{name, "outside the items"}
}

// applyEditEntries mirrors applyEdit while preserving stable entryIDs across inserts, removes, and moves.
func applyEditEntries(items, entryIDs []string, ranks []int64, cur int, in EditInput) ([]string, []string, []int64, int, bool, error) {
	out := append([]string{}, items...)
	eids := append([]string{}, entryIDs...)
	for len(eids) < len(out) {
		eids = append(eids, newEntryID())
	}
	var rk []int64
	if ranks != nil {
		rk = append([]int64{}, ranks...)
	}
	next := int64(0)
	for _, r := range rk {
		next = max(next, r+1)
	}
	need := func(p *int, name string, hi int, guarded bool) (int, error) {
		if p == nil {
			return 0, &ErrBadParam{name, "required for " + in.Op}
		}
		if *p < 0 {
			return 0, &ErrBadParam{name, "outside the items"}
		}
		if *p > hi {
			return 0, outside(name, guarded)
		}
		return *p, nil
	}
	insert := func(at int, ids []string) {
		out = slices.Insert(out, at, ids...)
		eids = slices.Insert(eids, at, makeEntryIDs(len(ids))...)
		if rk != nil {
			add := make([]int64, len(ids))
			for i := range add {
				add[i] = next + int64(i)
			}
			rk = slices.Insert(rk, at, add...)
		}
		if len(items) > 0 && at <= cur {
			cur += len(ids)
		}
	}
	removeAt := func(at, n int) bool {
		out = slices.Delete(out, at, at+n)
		eids = slices.Delete(eids, at, at+n)
		if rk != nil {
			rk = slices.Delete(rk, at, at+n)
		}
		gone := cur >= at && cur < at+n
		switch {
		case gone:
			cur = min(at, max(len(out)-1, 0))
		case cur >= at+n:
			cur -= n
		}
		return gone
	}
	switch in.Op {
	case "append", "playNext", "insert":
		if len(in.SongIDs) == 0 {
			return nil, nil, nil, 0, false, &ErrBadParam{"songIds", "required for " + in.Op}
		}
		at := len(out)
		if in.Op == "playNext" && len(out) > 0 {
			at = cur + 1
		}
		if in.Op == "insert" {
			var err error
			if at, err = need(in.At, "at", len(out), in.SongID != nil); err != nil {
				return nil, nil, nil, 0, false, err
			}
			if in.SongID != nil {
				want := ""
				if at < len(out) {
					want = out[at]
				}
				if *in.SongID != want {
					return nil, nil, nil, 0, false, errMismatch
				}
			}
		}
		insert(at, in.SongIDs)
	case "remove":
		if len(in.Indices) > 0 {
			idx := append([]int{}, in.Indices...)
			if slices.Min(idx) < 0 {
				return nil, nil, nil, 0, false, &ErrBadParam{"indices", "outside the items"}
			}
			for i, x := range idx {
				if x >= len(out) {
					return nil, nil, nil, 0, false, outside("indices", in.SongIDs != nil)
				}
				if in.SongIDs != nil && (i >= len(in.SongIDs) || out[x] != in.SongIDs[i]) {
					return nil, nil, nil, 0, false, errMismatch
				}
			}
			slices.Sort(idx)
			idx = slices.Compact(idx)
			gone := false
			for i := len(idx) - 1; i >= 0; i-- {
				gone = removeAt(idx[i], 1) || gone
			}
			return out, eids, rk, cur, gone, nil
		}
		at := in.From
		if at == nil {
			at = in.At
		}
		n := 1
		if in.Count != nil {
			n = *in.Count
		}
		if n < 1 {
			return nil, nil, nil, 0, false, &ErrBadParam{"count", "outside the items"}
		}
		from, err := need(at, "from", len(out)-1, in.SongIDs != nil)
		if err != nil {
			return nil, nil, nil, 0, false, err
		}
		if from+n > len(out) {
			return nil, nil, nil, 0, false, outside("count", in.SongIDs != nil)
		}
		if in.SongIDs != nil {
			if len(in.SongIDs) != n || !equal(out[from:from+n], in.SongIDs) {
				return nil, nil, nil, 0, false, errMismatch
			}
		}
		gone := removeAt(from, n)
		return out, eids, rk, cur, gone, nil
	case "move":
		idx, guard := in.Indices, in.SongIDs
		switch {
		case in.From != nil && len(idx) > 0:
			return nil, nil, nil, 0, false, &ErrBadParam{"indices", "not together with from"}
		case in.From != nil && in.SongIDs != nil:
			return nil, nil, nil, 0, false, &ErrBadParam{"songIds", "with indices; from takes songId"}
		case len(idx) > 0 && in.SongID != nil:
			return nil, nil, nil, 0, false, &ErrBadParam{"songId", "with from; indices take songIds"}
		case in.From != nil:
			idx, guard = []int{*in.From}, nil
			if in.SongID != nil {
				guard = []string{*in.SongID}
			}
		case len(idx) == 0:
			return nil, nil, nil, 0, false, &ErrBadParam{"from", "from or indices required for move"}
		}
		var err error
		if out, eids, rk, cur, err = moveGroupEntries(out, eids, rk, cur, idx, guard, in.At); err != nil {
			return nil, nil, nil, 0, false, err
		}
	default:
		return nil, nil, nil, 0, false, &ErrBadParam{"op", "append, playNext, insert, remove or move"}
	}
	if len(out) > MaxItems {
		return nil, nil, nil, 0, false, ErrTooManyItems
	}
	return out, eids, rk, cur, false, nil
}

func moveGroupEntries(items, entryIDs []string, ranks []int64, cur int, idx []int, guard []string, at *int) ([]string, []string, []int64, int, error) {
	out, rk, newCur, err := moveGroup(items, ranks, cur, idx, guard, at)
	if err != nil {
		return nil, nil, nil, 0, err
	}
	moving := make([]bool, len(items))
	for _, x := range idx {
		moving[x] = true
	}
	var blockIDs, restIDs []string
	for i, eid := range entryIDs {
		if moving[i] {
			blockIDs = append(blockIDs, eid)
		} else {
			restIDs = append(restIDs, eid)
		}
	}
	return out, slices.Insert(restIDs, *at, blockIDs...), rk, newCur, nil
}

// applyEdit returns the edited list, its ranks (shuffle on; nil = off), the current item's new index and whether the
// current item was removed.
func applyEdit(items []string, ranks []int64, cur int, in EditInput) ([]string, []int64, int, bool, error) {
	out := append([]string{}, items...)
	var rk []int64
	if ranks != nil {
		rk = append([]int64{}, ranks...)
	}
	next := int64(0)
	for _, r := range rk {
		next = max(next, r+1)
	}
	// need reads an index up to hi. Past hi with a guard the guarded song is not there: 409, as when another song is
	// (BP-CONN-41); a negative index is wrong for every list: 400.
	need := func(p *int, name string, hi int, guarded bool) (int, error) {
		if p == nil {
			return 0, &ErrBadParam{name, "required for " + in.Op}
		}
		if *p < 0 {
			return 0, &ErrBadParam{name, "outside the items"}
		}
		if *p > hi {
			return 0, outside(name, guarded)
		}
		return *p, nil
	}
	insert := func(at int, ids []string) {
		out = slices.Insert(out, at, ids...)
		if rk != nil {
			add := make([]int64, len(ids))
			for i := range add {
				add[i] = next + int64(i) // added songs end up at the end of the original order
			}
			rk = slices.Insert(rk, at, add...)
		}
		if len(items) > 0 && at <= cur {
			cur += len(ids)
		}
	}
	removeAt := func(at, n int) bool {
		out = slices.Delete(out, at, at+n)
		if rk != nil {
			rk = slices.Delete(rk, at, at+n)
		}
		gone := cur >= at && cur < at+n
		switch {
		case gone:
			cur = min(at, max(len(out)-1, 0))
		case cur >= at+n:
			cur -= n
		}
		return gone
	}
	switch in.Op {
	case "append", "playNext", "insert":
		if len(in.SongIDs) == 0 {
			return nil, nil, 0, false, &ErrBadParam{"songIds", "required for " + in.Op}
		}
		at := len(out)
		if in.Op == "playNext" && len(out) > 0 {
			at = cur + 1
		}
		if in.Op == "insert" {
			var err error
			if at, err = need(in.At, "at", len(out), in.SongID != nil); err != nil {
				return nil, nil, 0, false, err
			}
			if in.SongID != nil { // BP-CONN-29: the song the new ones go in front of, "" for the end
				want := ""
				if at < len(out) {
					want = out[at]
				}
				if *in.SongID != want {
					return nil, nil, 0, false, errMismatch
				}
			}
		}
		insert(at, in.SongIDs)
	case "remove":
		if len(in.Indices) > 0 {
			idx := append([]int{}, in.Indices...)
			if slices.Min(idx) < 0 {
				return nil, nil, 0, false, &ErrBadParam{"indices", "outside the items"}
			}
			for i, x := range idx {
				if x >= len(out) {
					return nil, nil, 0, false, outside("indices", in.SongIDs != nil)
				}
				if in.SongIDs != nil && (i >= len(in.SongIDs) || out[x] != in.SongIDs[i]) {
					return nil, nil, 0, false, errMismatch
				}
			}
			slices.Sort(idx)
			idx = slices.Compact(idx)
			gone := false
			for i := len(idx) - 1; i >= 0; i-- { // from the end, so the others keep their place
				gone = removeAt(idx[i], 1) || gone
			}
			return out, rk, cur, gone, nil
		}
		at := in.From
		if at == nil {
			at = in.At
		}
		n := 1
		if in.Count != nil {
			n = *in.Count
		}
		if n < 1 {
			return nil, nil, 0, false, &ErrBadParam{"count", "outside the items"}
		}
		from, err := need(at, "from", len(out)-1, in.SongIDs != nil)
		if err != nil {
			return nil, nil, 0, false, err
		}
		if from+n > len(out) {
			return nil, nil, 0, false, outside("count", in.SongIDs != nil)
		}
		if in.SongIDs != nil {
			if len(in.SongIDs) != n || !equal(out[from:from+n], in.SongIDs) {
				return nil, nil, 0, false, errMismatch
			}
		}
		gone := removeAt(from, n)
		return out, rk, cur, gone, nil
	case "move":
		idx, guard := in.Indices, in.SongIDs
		switch {
		case in.From != nil && len(idx) > 0:
			return nil, nil, 0, false, &ErrBadParam{"indices", "not together with from"}
		case in.From != nil && in.SongIDs != nil:
			return nil, nil, 0, false, &ErrBadParam{"songIds", "with indices; from takes songId"}
		case len(idx) > 0 && in.SongID != nil:
			return nil, nil, 0, false, &ErrBadParam{"songId", "with from; indices take songIds"}
		case in.From != nil: // one item: the group move of [from] (songId guards it); moveGroup checks the indexes
			idx, guard = []int{*in.From}, nil
			if in.SongID != nil {
				guard = []string{*in.SongID}
			}
		case len(idx) == 0:
			return nil, nil, 0, false, &ErrBadParam{"from", "from or indices required for move"}
		}
		var err error
		if out, rk, cur, err = moveGroup(out, rk, cur, idx, guard, in.At); err != nil {
			return nil, nil, 0, false, err
		}
	default:
		return nil, nil, 0, false, &ErrBadParam{"op", "append, playNext, insert, remove or move"}
	}
	if len(out) > MaxItems {
		return nil, nil, 0, false, ErrTooManyItems
	}
	return out, rk, cur, false, nil
}

// moveGroup moves the items at idx (indices into items, before the edit) as one block, in their list order, so the
// first of them ends up at index at (0 … len(items)−len(idx)) and the others follow it (BP-CONN-24); the ranks move with
// their items and the current item stays current. guard, when set, names the song at each index (409 index_mismatch).
func moveGroup(items []string, ranks []int64, cur int, idx []int, guard []string, at *int) ([]string, []int64, int, error) {
	if guard != nil && len(guard) != len(idx) {
		return nil, nil, 0, &ErrBadParam{"songIds", "one per index"}
	}
	// Mistakes for every list first (400); then the list: past its end a guarded song is not there (409, BP-CONN-41).
	seen := map[int]bool{}
	for _, x := range idx {
		if x < 0 {
			return nil, nil, 0, &ErrBadParam{"indices", "outside the items"}
		}
		if seen[x] {
			return nil, nil, 0, &ErrBadParam{"indices", "an index twice"}
		}
		seen[x] = true
	}
	n := len(idx)
	if at == nil {
		return nil, nil, 0, &ErrBadParam{"at", "required for move"}
	}
	if *at < 0 {
		return nil, nil, 0, &ErrBadParam{"at", "outside the items"}
	}
	moving := make([]bool, len(items))
	for _, x := range idx {
		if x >= len(items) {
			return nil, nil, 0, outside("indices", guard != nil)
		}
		moving[x] = true
	}
	if *at > len(items)-n {
		return nil, nil, 0, outside("at", guard != nil)
	}
	for i, x := range idx {
		if guard != nil && items[x] != guard[i] {
			return nil, nil, 0, errMismatch
		}
	}
	var block, rest []string
	var blockRk, restRk []int64
	newCur := -1
	for i, it := range items {
		if moving[i] {
			if i == cur {
				newCur = *at + len(block)
			}
			block = append(block, it)
			if ranks != nil {
				blockRk = append(blockRk, ranks[i])
			}
			continue
		}
		if i == cur {
			newCur = len(rest)
		}
		rest = append(rest, it)
		if ranks != nil {
			restRk = append(restRk, ranks[i])
		}
	}
	if newCur >= 0 && !moving[cur] && newCur >= *at {
		newCur += n
	}
	if newCur < 0 { // an empty list has no current item
		newCur = cur
	}
	out := slices.Insert(rest, *at, block...)
	var rk []int64
	if ranks != nil {
		rk = slices.Insert(restRk, *at, blockRk...)
	}
	return out, rk, newCur, nil
}
