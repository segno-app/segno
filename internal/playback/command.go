package playback

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"slices"
	"sort"

	"segno/internal/catalog"
)

// Commands (contract §7.9.5, §7.9.7): POST /live/command. Every command acts on the user's live queue. Segno decides where
// playback happens: a command goes to the playing device as queue.command (outcome sent), Segno writes the queue
// itself (applied), or the caller gets the lease in the answer (play_here).

// CommandInput is the body of POST /live/command.
type CommandInput struct {
	Action     string    `json:"action"`
	CommandID  string    `json:"commandId"`
	Target     string    `json:"target"` // "here": play on the calling device (play, load, switch)
	PositionMs *int64    `json:"positionMs"`
	Index      *int      `json:"index"`
	SongID     *string   `json:"songId"`
	QueueID    string    `json:"queueId"` // switch
	On         *bool     `json:"on"`      // shuffle
	Mode       string    `json:"mode"`    // repeat
	AlbumID    string    `json:"albumId"` // load: exactly one source
	PlaylistID string    `json:"playlistId"`
	ArtistID   string    `json:"artistId"`
	SongIDs    *[]string `json:"songIds"`
	StationID  string    `json:"stationId"`
	Order      string    `json:"order"`   // load artistId: discography | newest | best
	Shuffle    bool      `json:"shuffle"` // load artistId
	Name       *string   `json:"name"`    // load, new

	by string // Segno's own command (device ""): the device it acts for, as updatedBy
	// onlyAfter (the end-of-queue switch): the station starts only while this finished queue is still live and
	// unleased, checked inside the write.
	onlyAfter string
}

// actor is the device a command's writes name as updatedBy: the caller, or for Segno's own command the device it acts
// for.
func (in CommandInput) actor(device string) string {
	if device == "" {
		return in.by
	}
	return device
}

// CommandResult is the 202 answer of POST /live/command and /live/transfer (200 for /live/edit).
type CommandResult struct {
	CommandID string             `json:"commandId"`
	QueueID   string             `json:"queueId"`
	Outcome   string             `json:"outcome"` // sent | play_here | applied
	Target    *catalog.DeviceRef `json:"target"`
	Lease     *Lease             `json:"lease,omitempty"` // play_here: the caller's lease
	Queue     *Queue             `json:"queue,omitempty"`
}

// Command is POST /live/command.
func (s *Service) Command(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	return s.once(ctx, user, device, in.CommandID, "command", in, func(ctx context.Context) (*CommandResult, error) {
		return s.runCommand(ctx, user, device, in)
	})
}

func (s *Service) runCommand(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	in.CommandID = s.commandID(user, in.CommandID)
	res, err := s.command(ctx, user, device, in)
	outcome := ""
	if res != nil {
		outcome = res.Outcome
	}
	s.info("live command", "action", in.Action, "device", s.deviceName(ctx, s.St.R, device),
		"client", s.deviceClient(ctx, s.St.R, device), "commandId", in.CommandID,
		"outcome", outcome, "err", errString(err))
	return res, err
}

func (s *Service) command(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	switch in.Action {
	case "play":
		return s.play(ctx, user, device, in)
	case "pause":
		return s.pause(ctx, user, device, in)
	case "next", "previous", "seek", "jump":
		return s.move(ctx, user, device, in)
	case "load":
		return s.load(ctx, user, device, in)
	case "new":
		return s.newQueue(ctx, user, device, in)
	case "switch":
		return s.switchTo(ctx, user, device, in)
	case "skipAlbum", "dislike":
		return s.djSkip(ctx, user, device, in.Action == "dislike", in)
	case "shuffle":
		return s.setShuffle(ctx, user, device, in)
	case "repeat":
		return s.setRepeat(ctx, user, device, in)
	}
	return nil, &ErrBadParam{"action", "play, pause, next, previous, seek, jump, load, new, switch, skipAlbum, dislike, shuffle or repeat"}
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

var errNoLive = &ErrCode{Status: 404, Code: "not_found", Title: "There is no live queue yet"}

// liveFor loads the live queue for a command (404 when the user has none).
func liveFor(ctx context.Context, db q, user string) (*row, error) {
	r, err := liveRow(ctx, db, user)
	if err == nil && r == nil {
		err = errNoLive
	}
	return r, err
}

// playHere gives device the lease on r and starts it playing at pos (nil = the live position): the one play-here path
// (contract §7.9.7). Any other holder is stopped with reason; a pending transfer is cancelled, or completed when it goes to
// device.
func (s *Service) playHere(ctx context.Context, tx *sql.Tx, r *row, device string, pos *int64, now int64, reason string, ev *events) error {
	read, finished := r.version, r.finished
	live := r.livePos(ctx, tx, now)
	s.cancelHandoff(ctx, ev, r.user, device, device)
	if err := s.grant(ctx, tx, r, device, now, reason, ev); err != nil {
		return err
	}
	if pos != nil {
		live = clampPos(ctx, tx, r.currentSong(), *pos)
	}
	r.pos, r.posAt, r.state, r.finished = live, now, "playing", false
	r.played(device, now)
	r.byDevice(device, now)
	if err := setLive(ctx, tx, r.user, r.id, now); err != nil {
		return err
	}
	if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
		return err
	}
	s.updated(ctx, tx, ev, r, false)
	s.playTrack(ev, r, finished)
	return nil
}

// grantTo gives target the lease on r without changing playback (it starts playing with its own write). by is the
// device that caused it (updatedBy). A pending transfer is cancelled, or completed when it goes to target.
func (s *Service) grantTo(ctx context.Context, tx *sql.Tx, r *row, target, by string, now int64, reason string, ev *events) error {
	read := r.version
	s.cancelHandoff(ctx, ev, r.user, target, by)
	if err := s.grant(ctx, tx, r, target, now, reason, ev); err != nil {
		return err
	}
	r.byDevice(by, now)
	if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
		return err
	}
	s.updated(ctx, tx, ev, r, false)
	return nil
}

// send queues a queue.command after the commit's events (so the target sees the lease and version it refers to).
func (s *Service) send(ctx context.Context, ev *events, user, sender, target string, data map[string]any) {
	ev.list = append(ev.list, func(Notifier) { s.sendCommand(ctx, user, sender, target, data) })
}

// sendStart sends a routed start (play, load, switch) that granted target a lease. Without an answer within the result
// timeout the lease is taken back, as for cannot_play: the queue is left paused, not held by a device that
// does not play. A target that wrote with the lease meanwhile (version moved) keeps it. Any Segno-Command-Error on it
// gives the lease back at once. Segno's own start (end of queue) has its own revert.
func (s *Service) sendStart(ctx context.Context, ev *events, user, sender, target string, data map[string]any) {
	var start *routedStart
	if l, _ := data["lease"].(*Lease); l != nil && l.LeaseID != nil {
		version, _ := data["version"].(int64)
		queue, _ := data["queueId"].(string)
		start = &routedStart{queue: queue, lease: *l.LeaseID, version: version, at: s.Now().UnixMilli()}
	}
	ev.list = append(ev.list, func(Notifier) { s.sendTracked(ctx, user, sender, target, data, start) })
}

func (s *Service) dropUnanswered(ctx context.Context, user, target string, st *routedStart) {
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := load(ctx, tx, user, st.queue)
		if err != nil || !r.leased() || r.leaseID.String != st.lease || s.startUsed(st, r) {
			return nil
		}
		s.info("start not answered", "queue", st.queue, "device", s.deviceName(ctx, tx, target))
		if err := s.drop(ctx, tx, r, now, ev); err != nil {
			return err
		}
		return markDropped(ctx, tx, user, target, r.id, now) // the queue was paused for the start: shown dropped anyway
	})
	if err != nil {
		s.info("start not answered", "queue", st.queue, "err", err)
	}
}

// cancelHandoff ends the user's pending transfer from inside the write that supersedes it, after that write's checks
// (§7.9.7): pause, load, new and switch, the holder's own pause, a newer transfer, and every grant
// (play here, "this device", a routed start). grantee is that grant's device ("" = not a grant). A grant
// to another device than the transfer's target cancels it: after the commit the target gets stop
// {transfer_cancelled} (not a device in quiet: the one that caused it, or a newer transfer's target) and the sender
// command.failed {superseded}. A grant to the target itself completes it: the hand-off is dropped quietly,
// the target plays with the grant's lease (the takeover's is dead) and the sender gets command.done. Either way a
// write that fails puts the transfer back (restoreHandoffs).
func (s *Service) cancelHandoff(ctx context.Context, ev *events, user, grantee string, quiet ...string) {
	s.mu.Lock()
	var h *handoff
	for q, x := range s.handoffs {
		if x.user == user {
			h = x
			delete(s.handoffs, q)
		}
	}
	s.mu.Unlock()
	if h == nil {
		return
	}
	ev.cancelled = append(ev.cancelled, h)
	if grantee != "" && h.to == grantee {
		ev.then(func(ctx context.Context) {
			s.info("transfer completed by a grant", "queue", h.queue, "to", s.deviceName(ctx, s.St.R, h.to))
			s.resolve(h.user, h.cmd, "", true, "")
		})
		return
	}
	stop := !slices.Contains(quiet, h.to)
	ev.then(func(ctx context.Context) { // after the events: a result may run follow-up work
		s.info("transfer cancelled", "queue", h.queue, "to", s.deviceName(ctx, s.St.R, h.to))
		s.resolve(h.user, h.cmd, "", false, "superseded")
	})
	if stop {
		ev.revoke(h.queue, h.to, h.lease)
		s.stop(ctx, ev, user, h.to, h.queue, "transfer_cancelled")
	}
}

// restoreHandoffs puts back the transfers a failed write had cancelled.
func (s *Service) restoreHandoffs(list []*handoff) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, h := range list {
		if s.handoffs[h.queue] == nil {
			s.handoffs[h.queue] = h
		}
	}
}

// play is the Play rule (contract §7.9.7).
func (s *Service) play(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	res := &CommandResult{CommandID: in.CommandID}
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if len(r.items) == 0 {
			return &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
		}
		if in.Action == "switch" { // a switch to the live queue cancels a transfer as every switch does
			s.cancelHandoff(ctx, ev, user, "", device)
		}
		return s.playIn(ctx, tx, user, device, in, r, now, ev, res)
	})
	return res, err
}

// playIn is play's write on r, the live queue with items (also a station start of the live DJ queue, BP-CONN-34).
func (s *Service) playIn(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput, r *row, now int64, ev *events,
	res *CommandResult) error {
	res.QueueID = r.id
	cp := canPlay(ctx, tx, device)
	if in.Target == "here" && cp {
		return s.answerHere(ctx, tx, r, device, nil, now, "resumed_elsewhere", ev, res)
	}
	dev, _ := s.playTarget(ctx, tx, user, r, now, !cp)
	switch {
	case dev != "" && dev != device:
		ref := s.deviceRef(ctx, tx, dev)
		res.Target, res.Outcome = &ref, "sent"
		data := map[string]any{"commandId": in.CommandID, "queueId": r.id, "action": "play"}
		if r.leased() && r.holder() == dev {
			// The target holds a lease on the paused queue (a routed start it has not written yet); the play renews it, so it
			// does not run out before its write.
			read := r.version
			r.renew(now)
			if err := save(tx, r, read); err != nil {
				return err
			}
			ev.then(func(context.Context) { s.poke() })
		} else {
			if err := s.grantTo(ctx, tx, r, dev, device, now, "resumed_elsewhere", ev); err != nil {
				return err
			}
			data["lease"], data["version"] = s.leaseFor(ctx, tx, r), r.version
		}
		if data["lease"] != nil {
			s.sendStart(ctx, ev, user, device, dev, data)
		} else {
			s.send(ctx, ev, user, device, dev, data)
		}
		return nil
	case cp:
		return s.answerHere(ctx, tx, r, device, nil, now, "resumed_elsewhere", ev, res)
	}
	return s.noPlayer(ctx, tx, user, r)
}

// answerHere is the play_here answer; the old holder is stopped with reason.
func (s *Service) answerHere(ctx context.Context, tx *sql.Tx, r *row, device string, pos *int64, now int64, reason string, ev *events,
	res *CommandResult) error {
	prev := r.holder()
	s.info("play here", "queue", r.id, "device", s.deviceName(ctx, tx, device),
		"client", s.deviceClient(ctx, tx, device), "previousHolder", s.deviceName(ctx, tx, prev),
		"commandId", res.CommandID)
	if err := s.playHere(ctx, tx, r, device, pos, now, reason, ev); err != nil {
		return err
	}
	ref := s.deviceRef(ctx, tx, device)
	res.QueueID, res.Target, res.Outcome = r.id, &ref, "play_here"
	res.Queue = s.render(ctx, tx, r, device, true)
	res.Lease = res.Queue.Lease
	return nil
}

func (s *Service) noPlayer(ctx context.Context, db q, user string, r *row) error {
	return &ErrCode{Status: 409, Code: "no_player", Title: "Nothing is playing; pick a device", Devices: s.devices(ctx, db, user, r.holder())}
}

// pause: to the holder when it is present, or to a present device that plays on after its lease expired (it pauses
// with its old lease, which comes back and ends with that write, BP-CONN-23); else Segno pauses the queue itself and
// ends the lease, as the holder's own paused write does (§7.9.4), and forgets an expired one: a device that comes
// back gets lease_lost and stops.
func (s *Service) pause(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	res := &CommandResult{CommandID: in.CommandID, Outcome: "applied"}
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		res.QueueID = r.id
		s.cancelHandoff(ctx, ev, user, "", device)
		if r.leased() && r.holder() != device && s.present(r.holder()) {
			ref := s.deviceRef(ctx, tx, r.holder())
			res.Target, res.Outcome = &ref, "sent"
			s.send(ctx, ev, user, device, r.holder(), map[string]any{"commandId": in.CommandID, "queueId": r.id, "action": "pause"})
			return nil
		}
		if x, ok := s.expiredOn(r.id); ok && !r.leased() && x.device != device && s.present(x.device) {
			ref := s.deviceRef(ctx, tx, x.device)
			res.Target, res.Outcome = &ref, "sent"
			s.send(ctx, ev, user, device, x.device, map[string]any{"commandId": in.CommandID, "queueId": r.id, "action": "pause"})
			return nil
		}
		s.forgetExpiredOn(ev, r.id)
		if r.state == "playing" || r.leased() { // a routed start still waiting for its first write holds a lease too
			read := r.version
			pos := r.livePos(ctx, tx, now)
			if r.state == "playing" { // a finished queue stays stopped
				s.settleLater(ev, r, now)
				r.state = "paused"
			}
			r.pos, r.posAt = pos, now
			r.clearLease()
			r.byDevice(device, now)
			if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
				return err
			}
			s.updated(ctx, tx, ev, r, false)
		}
		res.Queue = s.render(ctx, tx, r, device, true)
		return nil
	})
	return res, err
}

// previousRule: restart the song when more than 3 s have played or it is the first item, else the item before.
func previousIndex(idx int, livePos int64) (int, bool) {
	if livePos > 3000 || idx == 0 {
		return idx, true
	}
	return idx - 1, false
}

// move is next, previous, seek and jump: to the holder when it is online, else Segno moves the live queue itself.
func (s *Service) move(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	if in.Action == "seek" && in.PositionMs == nil {
		return nil, &ErrBadParam{"positionMs", "required for seek"}
	}
	if in.Action == "jump" && in.Index == nil {
		return nil, &ErrBadParam{"index", "required for jump"}
	}
	res := &CommandResult{CommandID: in.CommandID, Outcome: "applied"}
	var moved *row
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		res.QueueID = r.id
		if len(r.items) == 0 {
			return &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
		}
		last := len(r.items) - 1
		switch in.Action {
		case "next":
			if r.idx >= last && r.repeat != "all" {
				return &ErrCode{Status: 400, Code: "end_of_queue", Title: "That's the end of the queue"}
			}
		case "jump":
			// With songId an index past the end is the song not being there: 409 below (§7.9.5, BP-CONN-41).
			if in.SongID == nil || *in.Index < 0 {
				if err := checkIndex(r.items, *in.Index); err != nil {
					return err
				}
			}
			if in.SongID != nil && (*in.Index >= len(r.items) || r.items[*in.Index] != *in.SongID) {
				return &ErrConflict{Code: "index_mismatch", Current: s.render(ctx, tx, r, device, true)}
			}
		}
		if r.leased() && r.holder() != device && s.present(r.holder()) {
			args := map[string]any{}
			if in.PositionMs != nil {
				args["positionMs"] = *in.PositionMs
			}
			if in.Index != nil {
				args["index"] = *in.Index
			}
			if in.SongID != nil {
				args["songId"] = *in.SongID
			}
			ref := s.deviceRef(ctx, tx, r.holder())
			res.Target, res.Outcome = &ref, "sent"
			s.send(ctx, ev, user, device, r.holder(), map[string]any{"commandId": in.CommandID, "queueId": r.id,
				"action": in.Action, "args": args})
			return nil
		}
		read := r.version
		live := r.livePos(ctx, tx, now)
		switch in.Action {
		case "seek":
			r.pos = clampPos(ctx, tx, r.currentSong(), *in.PositionMs)
		case "next":
			r.idx, r.pos = r.idx+1, 0
			if r.idx > last {
				r.idx = 0 // repeat all
			}
		case "previous":
			r.idx, _ = previousIndex(r.idx, live)
			r.pos = 0
		case "jump":
			r.idx, r.pos = *in.Index, 0
			if in.PositionMs != nil {
				r.pos = clampPos(ctx, tx, r.currentSong(), *in.PositionMs)
			}
		}
		r.posAt, r.finished = now, false
		r.byDevice(device, now)
		if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
			return err
		}
		s.updated(ctx, tx, ev, r, false)
		s.resetTrack(r)
		res.Queue = s.render(ctx, tx, r, device, true)
		cp := *r
		moved = &cp
		return nil
	})
	if err == nil && moved != nil && in.Action != "seek" {
		s.refill(context.WithoutCancel(ctx), user, device, moved.id)
	}
	return res, err
}

// startLive plays r, which the caller has just made live, by the Play rule (load, new station, switch): play here
// for target "here", else to the play target (computed on the queue that was live before, old), else here; a device
// that cannot play gets no_player. routedAction is the queue.command action for a routed start.
func (s *Service) startLive(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput, old, r *row, routedAction string,
	now int64, ev *events, res *CommandResult) error {
	res.QueueID = r.id
	cp := canPlay(ctx, tx, device)
	if in.Target == "here" && cp {
		return s.answerHere(ctx, tx, r, device, nil, now, "resumed_elsewhere", ev, res)
	}
	dev, _ := s.playTarget(ctx, tx, user, old, now, !cp)
	switch {
	case dev != "" && dev != device:
		ref := s.deviceRef(ctx, tx, dev)
		res.Target, res.Outcome = &ref, "sent"
		if err := s.grantTo(ctx, tx, r, dev, in.actor(device), now, "resumed_elsewhere", ev); err != nil {
			return err
		}
		res.Queue = s.render(ctx, tx, r, device, true)
		s.sendStart(ctx, ev, user, device, dev, map[string]any{"commandId": in.CommandID, "queueId": r.id, "action": routedAction,
			"version": r.version, "lease": s.leaseFor(ctx, tx, r), "args": map[string]any{"index": r.idx, "positionMs": r.pos}})
		return nil
	case cp:
		return s.answerHere(ctx, tx, r, device, nil, now, "resumed_elsewhere", ev, res)
	}
	// Nobody to play the new live queue: a lease left on the old one would split playing from the live queue (the
	// holder's socket is gone but its lease runs): it ends, the holder is stopped (it may not hear it; its
	// next write gets lease_lost).
	if old != nil && old.id != r.id && old.leased() {
		holder := old.holder()
		wasPlaying := old.state == "playing"
		if err := s.drop(ctx, tx, old, now, ev); err != nil {
			return err
		}
		s.stop(ctx, ev, user, holder, old.id, "new_queue")
		if ls := getLiveState(ctx, tx, user); wasPlaying && ls.lastPlayer == holder && !ls.pausedAt.Valid {
			// as new does: the stopped holder keeps its resume window (old was no longer live for persist)
			if err := setPlayer(ctx, tx, user, holder, &now, "paused", now); err != nil {
				return err
			}
			at := now
			ev.then(func(context.Context) { s.scheduleWindow(user, at) })
		}
	}
	s.endExpiredBut(ctx, ev, user, r.id) // r is live now: no other expired lease can come back (BP-CONN-23)
	res.Outcome = "applied"
	res.Queue = s.render(ctx, tx, r, device, true)
	return errNoPlayerAfter
}

// errNoPlayerAfter makes a write commit and then answer no_player (load/switch from the web with nobody to play).
var errNoPlayerAfter = errors.New("no player after commit")

// commitNoPlayer runs a write whose fn may end in errNoPlayerAfter: the write commits, the answer is no_player.
func (s *Service) commitNoPlayer(ctx context.Context, user string, fn func(tx *sql.Tx, now int64, ev *events) error) error {
	noPlayer := false
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		noPlayer = false
		err := fn(tx, now, ev)
		if errors.Is(err, errNoPlayerAfter) {
			noPlayer = true
			return nil
		}
		return err
	})
	if err != nil || !noPlayer {
		return err
	}
	r, _ := liveRow(ctx, s.St.R, user)
	if r == nil {
		r = &row{}
	}
	return s.noPlayer(ctx, s.St.R, user, r)
}

// load creates a new live queue from an album, playlist, artist or songs, or continues a station's DJ queue, then
// plays it by the Play rule (contract §7.9.5). An album or playlist whose plain queue is still kept is switched to instead
// (reusableQueue, BP-Q-05).
func (s *Service) load(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	n := 0
	for _, set := range []bool{in.AlbumID != "", in.PlaylistID != "", in.ArtistID != "", in.SongIDs != nil, in.StationID != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return nil, &ErrBadParam{"load", "exactly one of albumId, playlistId, artistId, songIds, stationId"}
	}
	if in.StationID != "" {
		return s.startStation(ctx, user, device, in)
	}
	items, name, shuffled, err := s.loadSongs(ctx, user, in)
	if err != nil {
		return nil, err
	}
	if len(items) == 0 { // nothing to play: no empty live queue with a playing lease
		return nil, &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
	}
	if in.Name != nil {
		name = *in.Name
		if err := validName(name); err != nil {
			return nil, err
		}
	} else if r := []rune(name); len(r) > maxName { // the item's own name has no limit
		name = string(r[:maxName])
	}
	idx, pos := 0, int64(0)
	if in.Index != nil {
		idx = *in.Index
	}
	if in.PositionMs != nil {
		pos = *in.PositionMs
	}
	if err := checkIndex(items, idx); err != nil {
		return nil, err
	}
	res := &CommandResult{CommandID: in.CommandID}
	err = s.commitNoPlayer(ctx, user, func(tx *sql.Tx, now int64, ev *events) error {
		if err := checkItems(ctx, tx, items); err != nil {
			return err
		}
		// in this write, after expireDue: the queue found is still plain and its lease is current (BP-Q-05)
		id, err := reusableQueue(ctx, tx, user, device, in, items)
		if err != nil {
			return err
		}
		if id != "" {
			sw := in
			sw.QueueID, sw.Index, sw.PositionMs = id, &idx, &pos
			return s.switchIn(ctx, tx, user, device, sw, true, now, ev, res)
		}
		old, err := liveRow(ctx, tx, user)
		if err != nil {
			return err
		}
		s.cancelHandoff(ctx, ev, user, "", device)
		r := newRow(user, device, name, items, now)
		r.playlist = sql.NullString{String: in.PlaylistID, Valid: in.PlaylistID != ""}
		r.album = sql.NullString{String: in.AlbumID, Valid: in.AlbumID != ""}
		r.idx = idx
		r.pos = clampPos(ctx, tx, r.currentSong(), pos)
		if shuffled != nil {
			r.ranks = shuffled
		}
		if err := s.create(ctx, tx, r, old, now, ev); err != nil {
			return err
		}
		return s.startLive(ctx, tx, user, device, in, old, r, "switch", now, ev, res)
	})
	return res, err
}

// create inserts r as the user's new live queue: the old live queue's lease (if any) is dropped there and moves with
// the Play rule; the safety cap applies (BP-Q-02).
func (s *Service) create(ctx context.Context, tx *sql.Tx, r, old *row, now int64, ev *events) error {
	if err := insert(tx, r); err != nil {
		return err
	}
	if err := setLive(ctx, tx, r.user, r.id, now); err != nil {
		return err
	}
	ev.add(r.user, "", "queue.created", s.render(ctx, tx, r, "", false))
	s.info("queue.created", "queue", r.id, "items", len(r.items), "by", s.deviceName(ctx, tx, r.createdBy.String))
	user := r.user
	ev.then(func(ctx context.Context) { // after the lease moved off the old queue
		if err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error { return s.capQueues(ctx, tx, user, ev) }); err != nil {
			s.info("queue cap", "err", err)
		}
	})
	return nil
}

// newQueue is "new" (Clear / New Queue): an empty live queue; the playing device stops but stays last player.
func (s *Service) newQueue(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	name := "New queue"
	if in.Name != nil {
		name = *in.Name
	}
	if err := validName(name); err != nil {
		return nil, err
	}
	res := &CommandResult{CommandID: in.CommandID, Outcome: "applied"}
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		old, err := liveRow(ctx, tx, user)
		if err != nil {
			return err
		}
		s.cancelHandoff(ctx, ev, user, "", device)
		if old != nil && old.leased() {
			holder := old.holder()
			if err := s.drop(ctx, tx, old, now, ev); err != nil { // pausedAt for the last player while old is live
				return err
			}
			s.stop(ctx, ev, user, holder, old.id, "new_queue")
		}
		s.endExpiredBut(ctx, ev, user, "") // BP-CONN-23
		r := newRow(user, device, name, []string{}, now)
		if err := s.create(ctx, tx, r, old, now, ev); err != nil {
			return err
		}
		if err := clearDisplay(ctx, tx, user); err != nil { // cleared: no lastPlayer shown (BP-CONN-17)
			return err
		}
		ev.live(user)
		res.QueueID = r.id
		res.Queue = s.render(ctx, tx, r, device, true)
		return nil
	})
	return res, err
}

// reusableQueue is the queue a load of an album or playlist plays instead of a new one (BP-Q-05): the newest queue
// loaded from the same album or playlist that is still plain (its items are items, the album's or playlist's songs now,
// in order; not shuffled) and not leased by another device; finished ones too. "" when there is none (then load
// creates one).
func reusableQueue(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput, items []string) (string, error) {
	col, id := "album_id", in.AlbumID
	if in.PlaylistID != "" {
		col, id = "playlist_id", in.PlaylistID
	}
	if id == "" {
		return "", nil
	}
	list, err := scanRows(tx.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ? AND "+col+" = ? "+
		"AND station IS NULL AND shuffle_ranks IS NULL ORDER BY coalesce(played_at, updated_at) DESC, id DESC", user, id))
	if err != nil {
		return "", err
	}
	for _, r := range list {
		if equal(r.items, items) && (!r.leased() || r.holder() == device) {
			return r.id, nil
		}
	}
	return "", nil
}

// switchTo makes another queue live (the Queues list), moving the lease, then the Play rule.
func (s *Service) switchTo(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	if in.QueueID == "" {
		return nil, &ErrBadParam{"queueId", "required for switch"}
	}
	if in.Index == nil && in.PositionMs == nil {
		// switch to the queue that is live already: that is Play, so a playing holder keeps its place
		// instead of being sent back to the last stored position.
		if live, err := liveRow(ctx, s.St.R, user); err == nil && live != nil && live.id == in.QueueID && len(live.items) > 0 {
			return s.play(ctx, user, device, in)
		}
	}
	res := &CommandResult{CommandID: in.CommandID}
	err := s.commitNoPlayer(ctx, user, func(tx *sql.Tx, now int64, ev *events) error {
		return s.switchIn(ctx, tx, user, device, in, false, now, ev, res)
	})
	return res, err
}

// switchIn is switchTo's write. visit: a load reusing the queue (BP-Q-05), a new visit of its album or playlist.
func (s *Service) switchIn(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput, visit bool, now int64,
	ev *events, res *CommandResult) error {
	r, err := load(ctx, tx, user, in.QueueID)
	if err != nil {
		return err
	}
	old, err := liveRow(ctx, tx, user)
	if err != nil {
		return err
	}
	read := r.version
	wasFinished := r.finished
	if in.Index != nil {
		if err := checkIndex(r.items, *in.Index); err != nil {
			return err
		}
		r.idx, r.pos, r.posAt, r.finished = *in.Index, 0, now, false
	}
	if in.PositionMs != nil {
		r.pos, r.posAt = clampPos(ctx, tx, r.currentSong(), *in.PositionMs), now
	}
	s.cancelHandoff(ctx, ev, user, "", device)
	if r.version != read || in.Index != nil || in.PositionMs != nil {
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
	}
	if in.Index != nil || in.PositionMs != nil {
		s.resetLater(ev, r, old, now, visit || wasFinished) // a place given is a new start (contract §7.9.13)
	}
	if len(r.items) == 0 && old != nil && old.id != r.id && old.leased() {
		// switch to an empty queue is like new: the playing device stops but stays last player
		holder := old.holder()
		if err := s.drop(ctx, tx, old, now, ev); err != nil { // while old is still live: the resume window
			return err
		}
		s.stop(ctx, ev, user, holder, old.id, "new_queue")
	}
	if len(r.items) == 0 {
		s.endExpiredBut(ctx, ev, user, r.id) // BP-CONN-23
	}
	if err := setLive(ctx, tx, user, r.id, now); err != nil {
		return err
	}
	ev.live(user)
	if len(r.items) == 0 {
		if err := clearDisplay(ctx, tx, user); err != nil { // as new: no lastPlayer shown (BP-CONN-17)
			return err
		}
		res.QueueID, res.Outcome, res.Queue = r.id, "applied", s.render(ctx, tx, r, device, true)
		return nil
	}
	action := "switch"
	if old != nil && old.id == r.id {
		action = "load"
	}
	return s.startLive(ctx, tx, user, device, in, old, r, action, now, ev, res)
}

// setShuffle turns the live queue's shuffle mode on or off (contract §7.9.15): the items after the current one are
// shuffled; off sorts back by rank. The current song stays current.
func (s *Service) setShuffle(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	if in.On == nil {
		return nil, &ErrBadParam{"on", "required for shuffle"}
	}
	res := &CommandResult{CommandID: in.CommandID, Outcome: "applied"}
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		res.QueueID = r.id
		read := r.version
		if *in.On == (r.ranks != nil) {
			res.Queue = s.render(ctx, tx, r, device, true)
			return nil
		}
		if *in.On {
			shuffleOn(r, rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
		} else {
			shuffleOff(r)
		}
		r.byDevice(device, now)
		if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
			return err
		}
		s.updated(ctx, tx, ev, r, true)
		if r.leased() && s.present(r.holder()) { // also to the holder itself
			s.send(ctx, ev, user, device, r.holder(), map[string]any{"queueId": r.id, "action": "items", "version": r.version})
		}
		res.Queue = s.render(ctx, tx, r, device, true)
		return nil
	})
	return res, err
}

// shuffleOn ranks the items in their current order and shuffles those after the current one.
func shuffleOn(r *row, rnd *rand.Rand) {
	r.ranks = make([]int64, len(r.items))
	for i := range r.ranks {
		r.ranks[i] = int64(i)
	}
	from := r.idx + 1
	if len(r.items) == 0 {
		from = 0
	}
	for i := len(r.items) - 1; i > from; i-- {
		j := from + rnd.IntN(i-from+1)
		r.items[i], r.items[j] = r.items[j], r.items[i]
		r.ranks[i], r.ranks[j] = r.ranks[j], r.ranks[i]
	}
}

// shuffleOff sorts the items back by rank; the current entry keeps being current.
func shuffleOff(r *row) {
	type entry struct {
		id      string
		rank    int64
		current bool
	}
	list := make([]entry, len(r.items))
	for i, id := range r.items {
		list[i] = entry{id, r.ranks[i], i == r.idx}
	}
	sort.SliceStable(list, func(a, b int) bool { return list[a].rank < list[b].rank })
	for i, e := range list {
		r.items[i] = e.id
		if e.current {
			r.idx = i
		}
	}
	r.ranks = nil
}

// setRepeat sets the live queue's repeat mode (contract §7.9.15).
func (s *Service) setRepeat(ctx context.Context, user, device string, in CommandInput) (*CommandResult, error) {
	switch in.Mode {
	case "off", "all", "one":
	default:
		return nil, &ErrBadParam{"mode", "off, all or one"}
	}
	res := &CommandResult{CommandID: in.CommandID, Outcome: "applied"}
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		res.QueueID = r.id
		if r.repeat != in.Mode {
			read := r.version
			r.repeat = in.Mode
			r.byDevice(device, now)
			if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
				return err
			}
			s.updated(ctx, tx, ev, r, false)
			// The version moved: the holder (also when it set the mode) learns of it at once, so its next write does not
			// conflict. items = "read the queue again", as for any other change.
			if r.leased() && s.present(r.holder()) {
				s.send(ctx, ev, user, device, r.holder(), map[string]any{"queueId": r.id, "action": "items", "version": r.version})
			}
		}
		res.Queue = s.render(ctx, tx, r, device, true)
		return nil
	})
	return res, err
}
