package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
)

// Stations in the Connect v2 flow: each station has its own queue per user (BP-CONN-34).
// load {stationId} switches to it, refills when entering the last album, prunes played albums, and
// handles Skip Album, Dislike, and single-step end-of-queue station activation.

func stationByID(id string) *Station {
	for i := range Stations {
		if Stations[i].ID == id {
			return &Stations[i]
		}
	}
	return nil
}

var (
	errNeedPick   = errors.New("station start: fresh albums needed")
	errNeedRefill = errors.New("station start: the next album needed")
	errNeedLock   = errors.New("edit: a DJ queue's refill needs refillMu")
)

func (s *Service) startStation(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	st := stationByID(in.StationID)
	if st == nil {
		return nil, 0, ErrNoStation
	}
	s.refillMu.Lock()
	defer s.refillMu.Unlock()
	var picked, add []string
	pick := false
	for attempt := 0; ; attempt++ {
		cur, err := djQueue(ctx, s.St.R, user, st.ID)
		if err != nil {
			return nil, 0, err
		}
		live, err := liveRow(ctx, s.St.R, user)
		if err != nil {
			return nil, 0, err
		}
		if eoqStale(live, in) {
			return nil, 0, errSwitchStale
		}
		need := cur == nil
		if cur != nil {
			playing := in.onlyAfter == "" && live != nil && live.id == cur.id && cur.leased() && cur.state == "playing"
			p, err := djPlan(ctx, s.St.R, cur, s.Now().UnixMilli())
			if err != nil {
				return nil, 0, err
			}
			need = p.fresh && !playing
			if p.last && !p.fresh && add == nil && !playing {
				add = []string{}
				if a, err := s.stationAlbums(ctx, user, st.ID, distinctAlbums(albumIDs(ctx, s.St.R, p.items)), 1); err == nil {
					add = a
				} else if !errors.Is(err, ErrNothingToPlay) {
					return nil, 0, err
				}
			}
		}
		if (need || pick) && picked == nil {
			if picked, err = s.stationAlbums(ctx, user, st.ID, nil, 2); err != nil {
				return nil, 0, err
			}
		}
		if attempt > 0 && add == nil {
			add = []string{}
		}
		res, err := s.switchStation(ctx, user, device, st, in, picked, add)
		if attempt == 0 && (errors.Is(err, errNeedPick) || errors.Is(err, errNeedRefill)) {
			pick = errors.Is(err, errNeedPick)
			continue
		}
		return res, http.StatusOK, err
	}
}

func eoqStale(live *row, in CommandInput) bool {
	return in.onlyAfter != "" && (live == nil || live.id != in.onlyAfter || !live.finished || live.leased())
}

func (s *Service) switchStation(ctx context.Context, user, device string, st *Station, in CommandInput, picked, add []string) (*CommandResponse, error) {
	var resp *CommandResponse
	err := s.commitNoPlayer(ctx, user, func(tx *sql.Tx, now int64, ev *events) error {
		if err := checkItems(ctx, tx, append(append([]string{}, picked...), add...)); err != nil {
			return err
		}
		old, err := liveRow(ctx, tx, user)
		if err != nil {
			return err
		}
		if eoqStale(old, in) {
			return errSwitchStale
		}
		r, err := djQueue(ctx, tx, user, st.ID)
		if err != nil {
			return err
		}
		if r == nil {
			if picked == nil {
				return errNeedPick
			}
			s.disarmAfter(ev, user, in)
			r = newRow(user, device, st.Name, picked, now)
			r.station = sql.NullString{String: st.ID, Valid: true}
			if err := s.create(ctx, tx, r, now, ev); err != nil {
				return err
			}
			s.info("station started", "queue", r.id, "station", st.ID, "items", len(picked))
			return s.startLive(ctx, tx, user, device, in, old, r, now, ev, &resp)
		}
		p, err := djPlan(ctx, tx, r, now)
		if err != nil {
			return err
		}
		isLive := in.onlyAfter == "" && old != nil && old.id == r.id
		if isLive && r.leased() && r.state == "playing" {
			return s.startLive(ctx, tx, user, device, in, old, r, now, ev, &resp)
		}
		if p.fresh && picked == nil {
			return errNeedPick
		}
		if !p.fresh && p.last && len(add) > 0 {
			if start := pruneStart(albumIDs(ctx, tx, p.items), p.idx); start > 0 {
				p.items, p.entryIDs, p.idx = p.items[start:], p.entryIDs[start:], p.idx-start
			}
			p.items = append(append([]string{}, p.items...), add...)
			p.entryIDs = append(append([]string{}, p.entryIDs...), makeEntryIDs(len(add))...)
			p.dropped = true
		} else if !p.fresh && p.last && add == nil {
			return errNeedRefill
		}
		if isLive && !p.changed() {
			return s.startLive(ctx, tx, user, device, in, old, r, now, ev, &resp)
		}
		s.disarmAfter(ev, user, in)
		if p.changed() {
			read := r.version
			if p.fresh {
				p.items, p.entryIDs, p.idx, p.pos, p.moved = picked, makeEntryIDs(len(picked)), 0, 0, true
			}
			if p.moved || p.restart {
				r.pos, r.posAt = p.pos, now
				r.rotatePlayInstance()
			}
			if p.fresh || p.dropped {
				r.items, r.entryIDs, r.ranks = p.items, p.entryIDs, nil
				r.itemsVersion++
			}
			r.idx, r.finished = p.idx, false
			r.byDevice(device, now)
			if err := save(tx, r, read); err != nil {
				return err
			}
		}
		sw := in
		sw.QueueID, sw.Index, sw.PositionMs = r.id, nil, nil
		return s.switchIn(ctx, tx, user, device, sw, now, ev, &resp)
	})
	return resp, err
}

func (s *Service) disarmAfter(ev *events, user string, in CommandInput) {
	if in.onlyAfter != "" {
		ev.committed = append(ev.committed, func() { s.disarmEOQ(user, in.onlyAfter) })
	}
}

func (s *Service) stationAlbums(ctx context.Context, user, station string, exclude []string, n int) ([]string, error) {
	items := []string{}
	ex := append([]string{}, exclude...)
	for i := 0; i < n; i++ {
		a, songs, err := s.AutoDJNext(ctx, user, station, ex, "")
		if errors.Is(err, ErrNothingToPlay) && i > 0 {
			break
		}
		if err != nil {
			return nil, err
		}
		ex = append(ex, a.ID)
		for _, so := range songs {
			items = append(items, so.ID)
		}
	}
	return items, nil
}

func distinctAlbums(albums []*string) []string {
	seen := map[string]bool{}
	var out []string
	for _, a := range albums {
		if a != nil && !seen[*a] {
			seen[*a] = true
			out = append(out, *a)
		}
	}
	return out
}

func inLastAlbum(albums []*string, idx int) bool {
	if idx < 0 || idx >= len(albums) || albums[idx] == nil {
		return false
	}
	_, end := runBounds(albums, idx)
	return end == len(albums)-1
}

func pruneStart(albums []*string, idx int) int {
	start, _ := runBounds(albums, idx)
	if idx < 0 || idx >= len(albums) || albums[idx] == nil {
		return start
	}
	for i := 0; i < start; i++ {
		if albums[i] != nil && *albums[i] == *albums[idx] {
			return i
		}
	}
	return start
}

func (s *Service) refill(ctx context.Context, user, device, id string) {
	if s.Cat == nil {
		return
	}
	s.refillMu.Lock()
	defer s.refillMu.Unlock()
	r, err := load(ctx, s.St.R, user, id)
	if err != nil {
		return
	}
	if live, _ := liveRow(ctx, s.St.R, user); live == nil || live.id != r.id {
		return
	}
	station := r.stationID()
	if station == "" {
		return
	}
	albums := albumIDs(ctx, s.St.R, r.items)
	if !inLastAlbum(albums, r.idx) {
		return
	}
	add, err := s.stationAlbums(ctx, user, station, distinctAlbums(albums), 1)
	if err != nil || len(add) == 0 {
		return
	}
	_ = s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := load(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if live, _ := liveRow(ctx, tx, user); live == nil || live.id != r.id {
			return nil
		}
		albums := albumIDs(ctx, tx, r.items)
		if !inLastAlbum(albums, r.idx) {
			return nil
		}
		read := r.version
		if start := pruneStart(albums, r.idx); start > 0 {
			r.items, r.entryIDs, r.idx = r.items[start:], r.entryIDs[start:], r.idx-start
			if r.ranks != nil {
				r.ranks = r.ranks[start:]
			}
		}
		next := int64(len(r.items))
		for _, rk := range r.ranks {
			next = max(next, rk+1)
		}
		for i, so := range add {
			r.items = append(r.items, so)
			r.entryIDs = append(r.entryIDs, newEntryID())
			if r.ranks != nil {
				r.ranks = append(r.ranks, next+int64(i))
			}
		}
		r.itemsVersion++
		r.version++
		r.updatedAt = now
		if err := save(tx, r, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, true)
		s.info("station refill", "queue", r.id, "station", station, "added", len(add))
		return nil
	})
}

func (s *Service) djSkip(ctx context.Context, user, device string, dislike bool, in CommandInput) (*CommandResponse, int, error) {
	s.refillMu.Lock()
	defer s.refillMu.Unlock()
	r, err := liveFor(ctx, s.St.R, user)
	if err != nil {
		return nil, 0, err
	}
	station := r.stationID()
	if station == "" {
		return nil, 0, &ErrCode{Status: 400, Code: "not_station", Title: "The live queue is not a station"}
	}
	albums := albumIDs(ctx, s.St.R, r.items)
	if r.idx >= len(albums) || albums[r.idx] == nil {
		return nil, 0, &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
	}
	album := *albums[r.idx]
	if dislike && in.AlbumID != "" {
		album = in.AlbumID
	}
	if dislike {
		if err := s.SetDislike(ctx, user, station, album, true); err != nil {
			return nil, 0, err
		}
	}
	skipped := album
	if dislike {
		skipped = ""
	}
	var add []string
	if _, songs, err := s.AutoDJNext(ctx, user, station, distinctAlbums(albums), skipped); err == nil {
		for _, so := range songs {
			add = append(add, so.ID)
		}
	} else if !errors.Is(err, ErrNothingToPlay) {
		return nil, 0, err
	}
	var resp *CommandResponse
	err = s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		cur, err := load(ctx, tx, user, r.id)
		if err != nil {
			return err
		}
		read := cur.version
		curAlbums := albumIDs(ctx, tx, cur.items)
		drop := func(i int) bool { return curAlbums[i] != nil && *curAlbums[i] == album }
		items, eids, idx := dropEntries(cur.items, cur.entryIDs, cur.idx, drop)
		moved := cur.idx < len(cur.items) && drop(cur.idx)
		items = append(items, add...)
		eids = append(eids, makeEntryIDs(len(add))...)
		cur.items, cur.entryIDs, cur.ranks = items, eids, nil
		cur.idx = min(idx, max(len(items)-1, 0))
		if moved {
			cur.pos, cur.posAt, cur.finished = 0, now, false
			cur.rotatePlayInstance()
		}
		if len(items) == 0 {
			cur.state = "stopped"
			cur.clearLease()
		}
		cur.itemsVersion++
		cur.byDevice(device, now)
		if err := save(tx, cur, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, true)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, cur, true)}
		s.info("station "+in.Action, "queue", cur.id, "station", station, "album", album)
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) capQueues(ctx context.Context, tx *sql.Tx, user string, _ *events) error {
	live := getLiveState(ctx, tx, user).queueID
	rows, err := tx.QueryContext(ctx,
		"SELECT id FROM queues WHERE user_id = ? AND station IS NULL AND lease_device IS NULL AND id != ? "+
			"ORDER BY coalesce(played_at, updated_at) DESC, id LIMIT -1 OFFSET ?", user, live, QueueKeep)
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	rows.Close()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "DELETE FROM queues WHERE id = ?", id); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Service) EndOfQueue(ctx context.Context, user string) (string, string) {
	return endOfQueueSetting(ctx, s.St.R, user)
}

func endOfQueueSetting(ctx context.Context, db q, user string) (string, string) {
	var v string
	if err := db.QueryRowContext(ctx, "SELECT value FROM user_settings WHERE user_id = ? AND key = 'endOfQueue'", user).Scan(&v); err != nil {
		return "stop", ""
	}
	var x struct {
		Mode      string `json:"mode"`
		StationID string `json:"stationId"`
	}
	if json.Unmarshal([]byte(v), &x) != nil || x.Mode != "station" || stationByID(x.StationID) == nil {
		return "stop", ""
	}
	return "station", x.StationID
}

func (s *Service) SetEndOfQueue(ctx context.Context, user, mode, station string) error {
	switch mode {
	case "stop":
		station = ""
	case "station":
		if stationByID(station) == nil {
			return ErrNoStation
		}
	default:
		return &ErrBadParam{"mode", "stop or station"}
	}
	b, _ := json.Marshal(map[string]string{"mode": mode, "stationId": station})
	_, err := s.St.W.ExecContext(ctx, "INSERT INTO user_settings(user_id, key, value) VALUES(?, 'endOfQueue', ?) "+
		"ON CONFLICT(user_id, key) DO UPDATE SET value = excluded.value", user, string(b))
	if err != nil {
		return err
	}
	s.info("setting changed", "user", user, "endOfQueue", mode, "station", station)
	s.publishLive(context.WithoutCancel(ctx), user, false)
	return nil
}

func (s *Service) endOfQueueNext(ctx context.Context, db q, user string, r *row) *EndOfQueue {
	if r == nil || len(r.items) == 0 || r.repeat != "off" || r.stationID() != "" || (r.finished && !s.armedEOQ(user, r.id)) {
		return nil
	}
	mode, id := endOfQueueSetting(ctx, db, user)
	st := stationByID(id)
	if mode != "station" || st == nil {
		return nil
	}
	return &EndOfQueue{StationID: st.ID, Name: st.Name}
}

func (s *Service) armEOQ(user, queue string) {
	s.eoqMu.Lock()
	s.eoq[user] = queue
	s.eoqMu.Unlock()
}

func (s *Service) disarmEOQ(user, queue string) bool {
	s.eoqMu.Lock()
	defer s.eoqMu.Unlock()
	if s.eoq[user] != queue {
		return false
	}
	delete(s.eoq, user)
	return true
}

func (s *Service) armedEOQ(user, queue string) bool {
	s.eoqMu.Lock()
	defer s.eoqMu.Unlock()
	return s.eoq[user] == queue
}

var errSwitchStale = errors.New("end of queue: the finished queue is no longer live")

// endOfQueueSwitch activates the user's configured EOQ station for the finishing device (single-step Connect v2 §4.1).
func (s *Service) endOfQueueSwitch(ctx context.Context, user, holder string, album *row) {
	mode, station := s.EndOfQueue(ctx, user)
	if mode != "station" || album.repeat != "off" || album.stationID() != "" || holder == "" {
		if s.disarmEOQ(user, album.id) {
			s.publishLive(ctx, user, false)
		}
		return
	}
	s.info("end of queue", "queue", album.id, "station", station, "device", s.deviceName(ctx, s.St.R, holder))
	_, _, err := s.startStation(ctx, user, holder, CommandInput{
		Action:      "load",
		StationID:   station,
		forceTarget: holder,
		onlyAfter:   album.id,
	})
	s.disarmEOQ(user, album.id)
	if err != nil {
		s.info("end of queue skipped", "queue", album.id, "err", err)
		s.publishLive(ctx, user, false)
	}
}
