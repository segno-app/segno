package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
)

// Stations in the live flow (contract §7.9.5, §7.9.12): each station has its own queue per user (BP-CONN-34);
// load {stationId} switches to it at its place, Segno refills it when the last queued album starts, prunes albums
// already played, and does Skip Album and Dislike. A plain live queue that ends switches to the user's end-of-queue
// station the same way (endOfQueueSwitch, contract §7.9.12).

func stationByID(id string) *Station {
	for i := range Stations {
		if Stations[i].ID == id {
			return &Stations[i]
		}
	}
	return nil
}

// errNeedPick ends a station start's write that found nothing left to play in the DJ queue without albums picked
// beforehand (a pick writes, so it runs before the write); errNeedRefill one that found the current album the queue's
// last without the next album picked (also a DJ queue edit's, editWrite, whose errNeedLock asks for refillMu). The
// caller picks and tries again, once.
var (
	errNeedPick   = errors.New("station start: fresh albums needed")
	errNeedRefill = errors.New("station start: the next album needed")
	errNeedLock   = errors.New("edit: a DJ queue's refill needs refillMu")
)

// startStation is load {stationId} (BP-CONN-34): the switch to the station's own queue at its place, after djPlan
// dropped what went stale, through the switch path (switchIn: the song playing until now settled, the Play rule,
// a holder elsewhere taken over); a queue with nothing left to play starts with two fresh albums. Without a queue
// for the station Segno creates one. The live DJ queue while it plays, or with nothing to change, is Play (decided in
// the write). A current album that is the queue's last gets the next album in the switch's own write (the refill, done
// with the switch, so the routed start carries the full list). It holds refillMu from its picks to its write, as the
// refill does, so no album is served that no queue gets; the write's after-work never refills.
func (s *Service) startStation(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	st := stationByID(in.StationID)
	if st == nil {
		return nil, ErrNoStation
	}
	s.refillMu.Lock()
	defer s.refillMu.Unlock()
	var picked, add []string
	pick := false
	for attempt := 0; ; attempt++ {
		cur, err := djQueue(ctx, s.St.R, user, st.ID)
		if err != nil {
			return nil, err
		}
		live, err := liveRow(ctx, s.St.R, user)
		if err != nil {
			return nil, err
		}
		if eoqStale(live, in) { // nothing is picked for a switch that comes too late
			return nil, errSwitchStale
		}
		need := cur == nil
		if cur != nil {
			playing := in.onlyAfter == "" && live != nil && live.id == cur.id && cur.leased() && cur.state == "playing"
			p, err := djPlan(ctx, s.St.R, cur, s.Now().UnixMilli())
			if err != nil {
				return nil, err
			}
			need = p.fresh && !playing
			if p.last && !p.fresh && add == nil && !playing { // picked here, appended in the write if still due
				add = []string{} // tried: an empty pick is no change
				if a, err := s.stationAlbums(ctx, user, st.ID, distinctAlbums(albumIDs(ctx, s.St.R, p.items)), 1); err == nil {
					add = a
				} else if !errors.Is(err, ErrNothingToPlay) {
					return nil, err
				}
			}
		}
		if (need || pick) && picked == nil {
			if picked, err = s.stationAlbums(ctx, user, st.ID, nil, 2); err != nil {
				return nil, err
			}
		}
		if attempt > 0 && add == nil {
			add = []string{} // the last try commits without the next album rather than fail
		}
		res, err := s.switchStation(ctx, user, device, st, in, picked, add)
		if attempt == 0 && (errors.Is(err, errNeedPick) || errors.Is(err, errNeedRefill)) {
			pick = errors.Is(err, errNeedPick)
			continue
		}
		return res, err
	}
}

// eoqStale is true when an end-of-queue switch (in.onlyAfter) comes too late: the user did something else meanwhile.
func eoqStale(live *row, in CommandInput) bool {
	return in.onlyAfter != "" && (live == nil || live.id != in.onlyAfter || !live.finished || live.leased() && live.holder() != in.by)
}

// switchStation is startStation's write: picked are fresh albums' songs, nil when the pre-check found none needed;
// add is the next album's songs for a current album that is the queue's last, nil when not tried, empty when the
// station had none.
func (s *Service) switchStation(ctx context.Context, user, device string, st *Station, in CommandInput, picked, add []string) (*CommandResult, error) {
	res := &CommandResult{CommandID: in.CommandID}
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
			s.cancelHandoff(ctx, ev, user, "", device) // as any load, after its checks (§7.9.7)
			r = newRow(user, in.actor(device), st.Name, picked, now)
			r.station = sql.NullString{String: st.ID, Valid: true}
			if err := s.create(ctx, tx, r, old, now, ev); err != nil {
				return err
			}
			s.resetTrack(r)
			s.info("station started", "queue", r.id, "station", st.ID, "items", len(picked))
			return s.startLive(ctx, tx, user, device, in, old, r, "switch", now, ev, res)
		}
		p, err := djPlan(ctx, tx, r, now)
		if err != nil {
			return err
		}
		isLive := in.onlyAfter == "" && old != nil && old.id == r.id
		if isLive && r.leased() && r.state == "playing" {
			return s.playLive(ctx, tx, user, device, in, r, now, ev, res)
		}
		if p.fresh && picked == nil {
			return errNeedPick
		}
		if !p.fresh && p.last && len(add) > 0 { // the refill (contract §7.9.5): albums already played go, the next is appended
			if start := pruneStart(albumIDs(ctx, tx, p.items), p.idx); start > 0 {
				p.items, p.idx = p.items[start:], p.idx-start
			}
			p.items, p.dropped = append(append([]string{}, p.items...), add...), true
		} else if !p.fresh && p.last && add == nil {
			return errNeedRefill // the current album became the last after the pre-check (a dislike, a play elsewhere)
		}
		if isLive && !p.changed() {
			return s.playLive(ctx, tx, user, device, in, r, now, ev, res)
		}
		s.disarmAfter(ev, user, in)
		if p.changed() {
			read := r.version
			if p.fresh {
				p.items, p.idx, p.pos, p.moved = picked, 0, 0, true
			}
			if p.moved || p.restart { // else the place stays as it is
				r.pos, r.posAt = p.pos, now
			}
			r.items, r.idx, r.finished, r.ranks = p.items, p.idx, false, nil
			r.byDevice(in.actor(device), now)
			if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
				return err
			}
			s.updated(ctx, tx, ev, r, p.dropped || p.fresh)
			// A new item is tracked anew and a restarted song starts its credit anew, after the song playing is
			// settled (BP-CONN-06).
			if p.moved {
				s.resetLater(ev, r, old, now, false)
			} else if p.restart {
				s.restartLater(ev, r, old, now)
			}
		}
		s.info("station resumed", "queue", r.id, "station", st.ID, "index", r.idx, "positionMs", r.pos,
			"dropped", p.dropped, "restart", p.restart, "fresh", p.fresh)
		sw := in
		sw.QueueID, sw.Index, sw.PositionMs = r.id, nil, nil
		return s.switchIn(ctx, tx, user, device, sw, false, now, ev, res)
	})
	return res, err
}

// playLive is a station start of the live DJ queue while it plays or with nothing to change: Play (as switch to the
// live queue), so a playing holder keeps its place; it cancels a transfer as any load.
func (s *Service) playLive(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput, r *row, now int64, ev *events,
	res *CommandResult) error {
	s.cancelHandoff(ctx, ev, user, "", device)
	s.info("station resumed", "queue", r.id, "station", r.stationID(), "play", true)
	return s.playIn(ctx, tx, user, device, in, r, now, ev, res)
}

// disarmAfter clears the end-of-queue switch's mark with the commit, before its events (BP-CONN-19).
func (s *Service) disarmAfter(ev *events, user string, in CommandInput) {
	if in.onlyAfter != "" {
		ev.committed = append(ev.committed, func() { s.disarmEOQ(user, in.onlyAfter) })
	}
}

// stationAlbums asks the station for n albums (excluding exclude) and returns their songs in order.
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

// distinctAlbums lists the albums of the items in order of first appearance.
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

// inLastAlbum reports whether the current item belongs to the queue's last album run.
func inLastAlbum(albums []*string, idx int) bool {
	if idx < 0 || idx >= len(albums) || albums[idx] == nil {
		return false
	}
	_, end := runBounds(albums, idx)
	return end == len(albums)-1
}

// pruneStart is where a refill's prune cuts: the first item of the current album, so the earlier parts of an album
// split by an edit stay while it plays (BP-CONN-40), with what lies between them.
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

// refill appends the next album when the live DJ queue's current item enters its last album (contract §7.9.5), after
// pruning the albums already played (pruneStart); a station start and an edit do the same in their own write
// (switchStation, editWrite). A plain queue is
// never refilled: at its end Segno switches to the end-of-queue station's queue (endOfQueueSwitch, contract §7.9.12).
// One refill at a time (refillMu): two quick track writes would both see it due and both have the station serve an
// album (its cooldown started), of which only the first is appended. Its write's after-work never refills, so the lock
// is not taken twice; the caller holds no trackMu.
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
	due := func(r *row, albums []*string) bool { return inLastAlbum(albums, r.idx) }
	albums := albumIDs(ctx, s.St.R, r.items)
	if !due(r, albums) {
		return
	}
	add, err := s.stationAlbums(ctx, user, station, distinctAlbums(albums), 1)
	if err != nil || len(add) == 0 {
		if err != nil {
			s.info("station refill", "queue", r.id, "station", station, "err", err)
		}
		return
	}
	err = s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := load(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if live, _ := liveRow(ctx, tx, user); live == nil || live.id != r.id {
			return nil // another queue went live meanwhile
		}
		albums := albumIDs(ctx, tx, r.items)
		if !due(r, albums) {
			return nil // another write refilled or moved meanwhile
		}
		read := r.version
		if start := pruneStart(albums, r.idx); start > 0 { // the albums already played go
			r.items, r.idx = r.items[start:], r.idx-start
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
			if r.ranks != nil {
				r.ranks = append(r.ranks, next+int64(i))
			}
		}
		r.version++ // a server action: updatedBy kept
		r.updatedAt = now
		if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
			return err
		}
		s.updated(ctx, tx, ev, r, true)
		if r.leased() && s.present(r.holder()) {
			s.send(ctx, ev, user, "", r.holder(), map[string]any{"queueId": r.id, "action": "items", "version": r.version})
		}
		s.info("station refill", "queue", r.id, "station", station, "added", len(add))
		return nil
	})
	if err != nil {
		s.info("station refill", "queue", id, "err", err)
	}
}

// djSkip is skipAlbum and dislike {albumId?} on the live station or continued queue (§10.1 step 3, done by Segno):
// dislike (on that station) when asked, drop the album from the queue (played tracks too), jump to the next album, append a new
// album from the station (skipped = the album, never for a dislike). The holder gets queue.command load, or items when
// the current item stays (a dislike of another album: the place and the play tracking are kept). The dropped
// album's resume point stays (BP-CONN-28: a point goes only with a listen or its songs).
func (s *Service) djSkip(ctx context.Context, user, device string, dislike bool, in CommandInput) (*CommandResult, error) {
	s.refillMu.Lock() // its pick and a refill's never both land (BP-CONN-11)
	defer s.refillMu.Unlock()
	r, err := liveFor(ctx, s.St.R, user)
	if err != nil {
		return nil, err
	}
	station := r.stationID()
	if station == "" {
		return nil, &ErrCode{Status: 400, Code: "not_station", Title: "The live queue is not a station"}
	}
	albums := albumIDs(ctx, s.St.R, r.items)
	if r.idx >= len(albums) || albums[r.idx] == nil {
		return nil, &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
	}
	album := *albums[r.idx]
	if dislike && in.AlbumID != "" {
		album = in.AlbumID
	}
	if dislike {
		if err := s.SetDislike(ctx, user, station, album, true); err != nil {
			return nil, err
		}
	}
	skipped := album
	if dislike {
		skipped = ""
	}
	exclude := distinctAlbums(albums)
	var add []string
	if _, songs, err := s.AutoDJNext(ctx, user, station, exclude, skipped); err == nil {
		for _, so := range songs {
			add = append(add, so.ID)
		}
	} else if !errors.Is(err, ErrNothingToPlay) {
		return nil, err
	}
	res := &CommandResult{CommandID: in.CommandID, QueueID: r.id, Outcome: "applied"}
	err = s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		cur, err := load(ctx, tx, user, r.id)
		if err != nil {
			return err
		}
		if cur.version != r.version {
			return s.conflict(ctx, tx, cur, device)
		}
		read := cur.version
		// The album goes from the queue, its played tracks too (REQ-CONN-05): every item of it, also parts split off by
		// an edit (BP-CONN-40); skipAlbum only when it is the playing album, dislike also for one named in albumId that is
		// not playing. The cursor stays on the same item when it is kept, else moves to the first item after it, at 0:00.
		drop := func(i int) bool {
			return albums[i] != nil && *albums[i] == album
		}
		items, idx := dropItems(cur.items, cur.idx, drop)
		moved := drop(cur.idx)
		items = append(items, add...)
		cur.items, cur.ranks = items, nil
		cur.idx = min(idx, max(len(items)-1, 0))
		if moved {
			cur.pos, cur.posAt, cur.finished = 0, now, false
		}
		cur.byDevice(device, now)
		if err := s.persist(ctx, tx, cur, read, now, ev); err != nil {
			return err
		}
		s.updated(ctx, tx, ev, cur, true)
		if moved {
			s.resetTrack(cur)
		}
		if cur.leased() && s.present(cur.holder()) { // also to the holder itself
			data := map[string]any{"commandId": in.CommandID, "queueId": cur.id, "action": "items", "version": cur.version}
			if moved {
				data["action"], data["args"] = "load", map[string]any{"index": cur.idx, "positionMs": 0}
			}
			if cur.holder() != device {
				ref := s.deviceRef(ctx, tx, cur.holder())
				res.Target = &ref
				if moved { // a load waits for the holder's answer; items is applied already (§7.9.6)
					res.Outcome = "sent"
				}
			}
			s.send(ctx, ev, user, device, cur.holder(), data)
		}
		res.Queue = s.render(ctx, tx, cur, device, true)
		s.info("station "+in.Action, "queue", cur.id, "station", station, "album", album)
		return nil
	})
	return res, err
}

// capQueues keeps the user's QueueKeep newest non-station queues (by playedAt, else updatedAt) and deletes older
// ones; the live queue, leased queues and DJ queues are never deleted by it (BP-Q-02).
func (s *Service) capQueues(ctx context.Context, tx *sql.Tx, user string, ev *events) error {
	live := getLiveState(ctx, tx, user).queueID
	rows, err := tx.QueryContext(ctx, "SELECT id FROM queues WHERE user_id = ? AND station IS NULL AND lease_id IS NULL AND id != ? "+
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
		s.forgetTrack(id)
		ev.add(user, "", "queue.deleted", map[string]any{"queueId": id})
		s.info("queue.deleted", "queue", id, "reason", "cap")
	}
	return rows.Err()
}

// EndOfQueue is the user's end-of-queue setting (contract §7.9.12): "stop" (default) or "station" with a station id.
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

// SetEndOfQueue stores the setting (the web page; an unknown station is ErrNoStation).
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
	s.PublishLive(context.WithoutCancel(ctx), user) // endOfQueue on the live view (BP-CONN-16)
	return nil
}

// endOfQueueNext is the live view's endOfQueue (BP-CONN-16): the station the end-of-queue switch would start for r,
// the live queue, under the switch's own condition (a station set, a plain queue, repeat off), and not once r is
// finished; nil when nothing follows.
//
// One exception (BP-CONN-19): a finished queue whose end-of-queue switch is under way (armEOQ) keeps it until the
// switch resolves.
func (s *Service) endOfQueueNext(ctx context.Context, db q, user string, r *row) *EndOfQueue {
	if r == nil || len(r.items) == 0 || r.repeat != "off" || r.stationID() != "" || r.finished && !s.armedEOQ(user, r.id) {
		return nil
	}
	mode, id := endOfQueueSetting(ctx, db, user)
	st := stationByID(id)
	if mode != "station" || st == nil {
		return nil
	}
	return &EndOfQueue{StationID: st.ID, Name: st.Name}
}

// armEOQ marks queue as the finished queue whose end-of-queue switch is under way (BP-CONN-19); disarmEOQ clears
// the mark and says whether it was set. In memory: a restart forgets it, as it forgets the switch.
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

// errSwitchStale ends an end-of-queue switch whose finished album queue is no longer the live, unleased one.
var errSwitchStale = errors.New("end of queue: the finished queue is no longer live")

// endOfQueueSwitch is the end of a plain live queue with the end-of-queue setting "Continue with <station>"
// (contract §7.9.12): Segno starts that station like load {stationId} (its DJ queue continued at its place,
// BP-CONN-34) and routes it to the device that was playing, as Segno's own command. If that device answers
// cannot_play or nothing within the result timeout, the finished album queue is live again and nothing plays.
func (s *Service) endOfQueueSwitch(ctx context.Context, user, holder string, album *row) {
	mode, station := s.EndOfQueue(ctx, user)
	if mode != "station" || album.repeat != "off" || album.stationID() != "" || holder == "" {
		if s.disarmEOQ(user, album.id) {
			s.PublishLive(ctx, user) // the setting changed meanwhile: nothing follows
		}
		return
	}
	id := newCommandID()
	key := cmdKey{user, id}
	p := &pendingCommand{user: user, target: holder, done: make(chan struct{})}
	p.then = func(ok bool, reason string) {
		if !ok {
			s.mu.Lock()
			st := p.start // the lease the switch granted (sendTracked)
			s.mu.Unlock()
			s.endOfQueueRevert(context.WithoutCancel(ctx), user, album.id, st, reason)
		}
	}
	s.track(key, p, math.MaxInt64) // sendTracked starts the wait: a slow switch must not use it up
	s.info("end of queue", "queue", album.id, "station", station, "device", s.deviceName(ctx, s.St.R, holder), "commandId", id)
	res, err := s.startStation(ctx, user, "", CommandInput{Action: "load", StationID: station, CommandID: id, by: holder,
		onlyAfter: album.id})
	s.disarmEOQ(user, album.id) // the start committed (disarmed with its commit) or failed: before any revert's publish
	if err == nil && res.Outcome == "sent" && res.Target != nil {
		return // the routed device answers (p.target set by sendStart)
	}
	s.mu.Lock()
	if s.pending[key] == p {
		delete(s.pending, key)
	}
	s.mu.Unlock()
	p.timer.Stop()
	if errors.Is(err, errSwitchStale) {
		s.info("end of queue skipped", "queue", album.id, "reason", "the queue is no longer live") // nothing to revert
		s.PublishLive(ctx, user)                                                                   // as it is now: endOfQueue null on the finished queue
		return
	}
	reason := "no_player"
	if err != nil {
		reason = errString(err)
	}
	var st *routedStart // nil: the switch did not commit, nothing to revert
	if res != nil && res.Queue != nil {
		st = &routedStart{queue: res.QueueID, version: res.Queue.Version, at: s.Now().UnixMilli()} // made live, nobody to play it
	}
	s.endOfQueueRevert(context.WithoutCancel(ctx), user, album.id, st, reason)
}

// endOfQueueRevert makes the finished album queue live again after a failed end-of-queue switch; the DJ queue
// gives its lease back and stays paused. Only while the switch's DJ queue is still live and holds no lease or
// still the switch's lease at the switch's version (as dropUnanswered): a device that played it meanwhile
// (play here on the Mac, a start without Segno-Command) keeps it. A holder that loses the lease here is sent stop
// {expired}, and the version steps (drop): an unanswered start, not a lease expiry, so BP-CONN-23 keeps this stop.
func (s *Service) endOfQueueRevert(ctx context.Context, user, albumID string, st *routedStart, reason string) {
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		ev.live(user) // every path that commits: the finished queue (or what the user made live) with endOfQueue null (BP-CONN-19)
		live, err := liveRow(ctx, tx, user)
		if err != nil || live == nil || st == nil || live.id != st.queue || live.id == albumID || live.stationID() == "" {
			return err // something else became live meanwhile: leave it
		}
		s.mu.Lock()
		moving := s.handoffs[live.id] != nil
		s.mu.Unlock()
		if moving {
			return nil // the user transfers the DJ queue meanwhile: the transfer wins (BP-CONN-19)
		}
		if live.leased() {
			if live.leaseID.String != st.lease || s.startUsed(st, live) {
				return nil // someone plays it
			}
			holder := live.holder()
			if err := s.drop(ctx, tx, live, now, ev); err != nil {
				return err
			}
			if s.present(holder) {
				s.stop(ctx, ev, user, holder, live.id, "expired")
			}
		} else if live.playedAt.Valid && live.playedAt.Int64 > st.at || live.version > st.version+1 {
			return nil // played or changed meanwhile (beyond the refusing release): the user's action wins
		}
		if err := setLive(ctx, tx, user, albumID, now); err != nil {
			return err
		}
		ev.live(user)
		return nil
	})
	s.info("end of queue reverted", "queue", albumID, "reason", reason, "err", errString(err))
}
