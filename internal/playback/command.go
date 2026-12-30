package playback

import (
	"context"
	"database/sql"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"sort"
	"time"
)

// Connect v2 commands (POST /api/v1/live/command): single-step Play/Transfer/Claim/Pause/Load/Switch/Edits
// returning 200 { live }, or 202 { sent: true, liveRevision } when forwarding next/previous/seek/jump to an
// online activePlayer via queue.control.

type CommandInput struct {
	Action           string    `json:"action"`
	TargetHere       bool      `json:"targetHere"`
	Target           string    `json:"target"` // legacy alias ("here")
	ToDeviceID       string    `json:"toDeviceId"`
	QueueID          string    `json:"queueId"`
	EntryID          string    `json:"entryId"`
	EntryIDs         []string  `json:"entryIds"`
	AfterEntryID     *string   `json:"afterEntryId"`
	At               string    `json:"at"` // edit_insert: "next" | "end"
	BaseItemsVersion int64     `json:"baseItemsVersion"`
	ToIndex          *int      `json:"toIndex"`
	SongID           *string   `json:"songId"`
	Index            *int      `json:"index"`
	PositionMs       *int64    `json:"positionMs"`
	PlayInstanceID   string    `json:"playInstanceId"`
	Enabled          *bool     `json:"enabled"` // set_shuffle
	On               *bool     `json:"on"`      // alias for shuffle
	Mode             string    `json:"mode"`    // set_repeat
	AlbumID          string    `json:"albumId"`
	PlaylistID       string    `json:"playlistId"`
	ArtistID         string    `json:"artistId"`
	SongIDs          *[]string `json:"songIds"`
	StationID        string    `json:"stationId"`
	Order            string    `json:"order"`
	Shuffle          bool      `json:"shuffle"`
	Name             *string   `json:"name"`

	// Internal fields for EOQ station activation.
	forceTarget string
	onlyAfter   string
}

func (in CommandInput) wantsHere() bool {
	return in.TargetHere || in.Target == "here"
}

// CommandResponse is the wire body of POST /api/v1/live/command (200 Applied or 202 Sent).
type CommandResponse struct {
	Live         *Live `json:"live,omitempty"`
	Sent         bool  `json:"sent,omitempty"`
	LiveRevision int64 `json:"liveRevision,omitempty"`
}

// QueueControlData is the WebSocket data payload of `queue.control` (Connect v2 §3).
type QueueControlData struct {
	QueueID string         `json:"queueId"`
	Control map[string]any `json:"control"`
}

var errNoLive = &ErrCode{Status: 404, Code: "not_found", Title: "There is no live queue yet"}

func liveFor(ctx context.Context, db q, user string) (*row, error) {
	r, err := liveRow(ctx, db, user)
	if err == nil && r == nil {
		err = errNoLive
	}
	return r, err
}

// Command executes POST /api/v1/live/command and returns the response body and HTTP status (200 or 202).
func (s *Service) Command(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	var (
		res    *CommandResponse
		status int
		err    error
	)
	switch in.Action {
	case "play":
		res, status, err = s.cmdPlay(ctx, user, device, in)
	case "pause":
		res, status, err = s.cmdPause(ctx, user, device)
	case "transfer":
		res, status, err = s.cmdTransfer(ctx, user, device, in)
	case "claim":
		res, status, err = s.cmdClaim(ctx, user, device, in)
	case "next", "previous", "seek", "jump":
		res, status, err = s.cmdControl(ctx, user, device, in)
	case "load":
		res, status, err = s.cmdLoad(ctx, user, device, in)
	case "switch":
		res, status, err = s.cmdSwitch(ctx, user, device, in)
	case "new_queue", "new":
		res, status, err = s.cmdNewQueue(ctx, user, device, in)
	case "clear":
		res, status, err = s.cmdClear(ctx, user, device)
	case "set_repeat", "repeat":
		res, status, err = s.cmdSetRepeat(ctx, user, device, in)
	case "set_shuffle", "shuffle":
		res, status, err = s.cmdSetShuffle(ctx, user, device, in)
	case "edit_insert":
		res, status, err = s.cmdEditInsert(ctx, user, device, in)
	case "edit_remove":
		res, status, err = s.cmdEditRemove(ctx, user, device, in)
	case "edit_move":
		res, status, err = s.cmdEditMove(ctx, user, device, in)
	case "skipAlbum", "dislike":
		res, status, err = s.djSkip(ctx, user, device, in.Action == "dislike", in)
	default:
		return nil, 0, &ErrBadParam{"action", "unknown action"}
	}
	if err == nil {
		s.info("live command", "action", in.Action, "device", s.deviceName(ctx, s.St.R, device),
			"client", s.deviceClient(ctx, s.St.R, device))
	}
	return res, status, err
}

const LastPlayerSticky = 10 * time.Minute

func (s *Service) resolvePlayTarget(ctx context.Context, db q, user, caller string, in CommandInput, current *row, pausedAt, now int64) (string, error) {
	if in.forceTarget != "" {
		if !s.present(in.forceTarget) || !canPlay(ctx, db, in.forceTarget) {
			return "", s.noPlayer(ctx, db, user, current)
		}
		return in.forceTarget, nil
	}
	cp := canPlay(ctx, db, caller)
	if in.wantsHere() {
		if !cp {
			return "", &ErrCode{Status: 400, Code: "cannot_play", Title: "This device cannot play audio"}
		}
		return caller, nil
	}
	if current != nil && current.leased() && s.present(current.holder()) && canPlay(ctx, db, current.holder()) {
		return current.holder(), nil
	}
	ls := getLiveState(ctx, db, user)
	if ls.lastPlayer != "" && s.present(ls.lastPlayer) && canPlay(ctx, db, ls.lastPlayer) &&
		current != nil && pausedAt > 0 && now-pausedAt <= LastPlayerSticky.Milliseconds() {
		return ls.lastPlayer, nil
	}
	if cp {
		return caller, nil
	}
	if ls.lastPlayer != "" && s.present(ls.lastPlayer) && canPlay(ctx, db, ls.lastPlayer) {
		return ls.lastPlayer, nil
	}
	return "", s.noPlayer(ctx, db, user, current)
}

func (s *Service) noPlayer(ctx context.Context, db q, user string, r *row) error {
	holder := ""
	if r != nil {
		holder = r.holder()
	}
	return &ErrCode{Status: 409, Code: "no_player", Title: "Nothing is playing; pick a device", Devices: s.devices(ctx, db, user, holder)}
}

func (s *Service) cmdPlay(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if len(r.items) == 0 {
			return &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
		}
		target, err := s.resolvePlayTarget(ctx, tx, user, device, in, r, r.posAt, now)
		if err != nil {
			return err
		}
		read := r.version
		if r.finished {
			r.idx, r.pos, r.finished = 0, 0, false
			r.rotatePlayInstance()
		} else {
			r.pos = r.livePos(ctx, tx, now)
		}
		r.posAt = now
		if err := s.activate(ctx, tx, r, target, "play", now, ev); err != nil {
			return err
		}
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if err := setLastPlayer(ctx, tx, user, target, now); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, false)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, false)}
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdPause(ctx context.Context, user, device string) (*CommandResponse, int, error) {
	var resp *CommandResponse
	var pausedQueue, pausedSong, pausedPI string
	var pausedPos, pausedAt int64
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		read := r.version
		r.pos, r.posAt = r.livePos(ctx, tx, now), now
		if r.state == "playing" {
			r.state = "paused"
		}
		r.clearLease()
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, false)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, false)}
		pausedQueue, pausedSong, pausedPI, pausedPos, pausedAt = r.id, r.currentSong(), r.playInstanceID.String, r.pos, now
		return nil
	})
	if err == nil && pausedQueue != "" {
		s.saveLiveResume(context.WithoutCancel(ctx), user, device, pausedQueue, pausedSong, pausedPI, pausedPos, pausedAt, pausedPos >= albumStartThresholdMs)
	}
	return resp, http.StatusOK, err
}

func (s *Service) cmdTransfer(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.ToDeviceID == "" {
		return nil, 0, &ErrBadParam{"toDeviceId", "required"}
	}
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if len(r.items) == 0 {
			return &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
		}
		var owner string
		var cp bool
		if err := tx.QueryRowContext(ctx, "SELECT user_id, can_play FROM devices WHERE id = ? AND token_hash IS NOT NULL", in.ToDeviceID).
			Scan(&owner, &cp); errors.Is(err, sql.ErrNoRows) || (err == nil && owner != user) {
			return &ErrBadParam{"toDeviceId", "unknown device"}
		} else if err != nil {
			return err
		}
		if !cp {
			return &ErrCode{Status: 400, Code: "cannot_play", Title: "Device cannot play audio"}
		}
		if in.ToDeviceID != device && !s.present(in.ToDeviceID) {
			return &ErrCode{Status: 409, Code: "device_offline", Title: "Device is offline", Devices: s.devices(ctx, tx, user, r.holder())}
		}
		read := r.version
		r.pos, r.posAt = r.livePos(ctx, tx, now), now
		if r.finished {
			r.idx, r.pos, r.finished = 0, 0, false
			r.rotatePlayInstance()
		}
		if err := s.activate(ctx, tx, r, in.ToDeviceID, "transfer", now, ev); err != nil {
			return err
		}
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if err := setLastPlayer(ctx, tx, user, in.ToDeviceID, now); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, false)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, false)}
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdClaim(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if !canPlay(ctx, s.St.R, device) {
		return nil, 0, &ErrCode{Status: 400, Code: "cannot_play", Title: "This device cannot play audio"}
	}
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		prevLive, err := liveRow(ctx, tx, user)
		if err != nil {
			return err
		}
		var r *row
		matchedQueue := true
		if in.QueueID != "" {
			r, err = load(ctx, tx, user, in.QueueID)
			if errors.Is(err, ErrNotFound) {
				matchedQueue = false
				r, err = prevLive, nil
			}
		} else {
			r = prevLive
		}
		if err != nil {
			return err
		}
		if r == nil || len(r.items) == 0 {
			return errNoLive
		}
		read := r.version
		// Adopt the mobile's offline cursor/position/playInstanceId ONLY when the claimed queue
		// and entry/song still exist on the server; otherwise keep the fallback queue's consistent cursor.
		matchedCursor := false
		if matchedQueue {
			switch {
			case in.EntryID != "":
				if idx := r.entryIndex(in.EntryID); idx >= 0 && (in.SongID == nil || *in.SongID == "" || r.items[idx] == *in.SongID) {
					r.idx = idx
					matchedCursor = true
				}
			case in.SongID != nil && *in.SongID != "":
				for i, sid := range r.items {
					if sid == *in.SongID {
						r.idx = i
						matchedCursor = true
						break
					}
				}
			default:
				matchedCursor = true
			}
		}
		if matchedCursor {
			if in.PositionMs != nil {
				r.pos = clampPos(ctx, tx, r.currentSong(), *in.PositionMs)
			}
			if in.PlayInstanceID != "" {
				r.playInstanceID = sql.NullString{String: in.PlayInstanceID, Valid: true}
			}
			r.finished = false
		} else if r.finished {
			r.idx, r.pos, r.finished = 0, 0, false
			r.rotatePlayInstance()
		}
		r.posAt = now
		if err := s.activate(ctx, tx, r, device, "play", now, ev); err != nil {
			return err
		}
		if err := setLive(ctx, tx, user, r.id, now); err != nil {
			return err
		}
		if err := setLastPlayer(ctx, tx, user, device, now); err != nil {
			return err
		}
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		queueChanged := prevLive == nil || prevLive.id != r.id
		ev.live(user, queueChanged)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, queueChanged)}
		return nil
	})
	return resp, http.StatusOK, err
}

func previousIndex(idx int, livePos int64) int {
	if livePos > 3000 || idx == 0 {
		return idx
	}
	return idx - 1
}

func (s *Service) cmdControl(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.Action == "seek" && in.PositionMs == nil {
		return nil, 0, &ErrBadParam{"positionMs", "required for seek"}
	}
	if in.Action == "jump" && in.EntryID == "" && in.Index == nil {
		return nil, 0, &ErrBadParam{"entryId", "entryId or index required for jump"}
	}
	var resp *CommandResponse
	status := http.StatusOK
	var refillQueueID string

	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if len(r.items) == 0 {
			return &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
		}
		// Forward remote transport control to online activePlayer unless jump explicitly targets caller.
		if r.leased() && s.present(r.holder()) && !(in.Action == "jump" && in.wantsHere() && r.holder() != device) {
			ctrl := map[string]any{"action": in.Action}
			switch in.Action {
			case "seek":
				ctrl["positionMs"] = *in.PositionMs
			case "jump":
				eid := in.EntryID
				sid := ""
				if in.SongID != nil {
					sid = *in.SongID
				}
				if eid == "" && in.Index != nil && *in.Index >= 0 && *in.Index < len(r.items) {
					eid = r.entryIDs[*in.Index]
					if sid == "" {
						sid = r.items[*in.Index]
					}
				}
				if eid == "" {
					return &ErrBadParam{"entryId", "entry not found"}
				}
				if sid == "" {
					if idx := r.entryIndex(eid); idx >= 0 {
						sid = r.items[idx]
					}
				}
				ctrl["entryId"] = eid
				ctrl["songId"] = sid
				if in.PositionMs != nil {
					ctrl["positionMs"] = *in.PositionMs
				}
			}
			rev := getLiveState(ctx, tx, user).liveRevision
			ev.add(user, r.holder(), "queue.control", QueueControlData{QueueID: r.id, Control: ctrl})
			status = http.StatusAccepted
			resp = &CommandResponse{Sent: true, LiveRevision: rev}
			return nil
		}

		// Paused/stopped (or jump with targetHere): apply directly on the server.
		read := r.version
		prevPosAt := r.posAt
		live := r.livePos(ctx, tx, now)
		last := len(r.items) - 1
		switch in.Action {
		case "seek":
			r.pos = clampPos(ctx, tx, r.currentSong(), *in.PositionMs)
		case "next":
			if r.idx >= last && r.repeat != "all" {
				return &ErrCode{Status: 400, Code: "end_of_queue", Title: "That's the end of the queue"}
			}
			if r.idx < last {
				r.idx++
			} else {
				r.idx = 0
			}
			r.pos = 0
			r.rotatePlayInstance()
		case "previous":
			r.idx = previousIndex(r.idx, live)
			r.pos = 0
			r.rotatePlayInstance()
		case "jump":
			targetIdx := -1
			if in.EntryID != "" {
				targetIdx = r.entryIndex(in.EntryID)
			} else if in.Index != nil {
				targetIdx = *in.Index
			}
			if targetIdx < 0 || targetIdx >= len(r.items) {
				return &ErrBadParam{"index", "outside the items"}
			}
			if in.SongID != nil && *in.SongID != "" && r.items[targetIdx] != *in.SongID {
				return &ErrConflict{Code: "index_mismatch", Current: s.render(ctx, tx, r, device, true)}
			}
			pos := int64(0)
			if in.PositionMs != nil {
				pos = clampPos(ctx, tx, r.items[targetIdx], *in.PositionMs)
			}
			sameTrackNonzero := targetIdx == r.idx && pos > 0
			r.idx, r.pos = targetIdx, pos
			if !sameTrackNonzero {
				r.rotatePlayInstance()
			}
		}
		r.posAt, r.finished = now, false
		if in.Action == "jump" {
			if target, terr := s.resolvePlayTarget(ctx, tx, user, device, in, r, prevPosAt, now); terr == nil {
				if err := s.activate(ctx, tx, r, target, "play", now, ev); err != nil {
					return err
				}
				if err := setLastPlayer(ctx, tx, user, target, now); err != nil {
					return err
				}
			}
		}
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, false)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, false)}
		if in.Action != "seek" && r.stationID() != "" {
			refillQueueID = r.id
		}
		return nil
	})
	if err == nil && refillQueueID != "" {
		s.refill(context.WithoutCancel(ctx), user, device, refillQueueID, true)
	}
	return resp, status, err
}

func (s *Service) cmdLoad(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.QueueID != "" {
		return s.cmdSwitch(ctx, user, device, in)
	}
	n := 0
	for _, set := range []bool{in.AlbumID != "", in.PlaylistID != "", in.ArtistID != "", in.SongIDs != nil, in.StationID != ""} {
		if set {
			n++
		}
	}
	if n != 1 {
		return nil, 0, &ErrBadParam{"load", "exactly one of queueId, albumId, playlistId, artistId, songIds, stationId"}
	}
	if in.StationID != "" {
		return s.startStation(ctx, user, device, in)
	}
	items, name, shuffled, err := s.loadSongs(ctx, user, in)
	if err != nil {
		return nil, 0, err
	}
	if len(items) == 0 {
		return nil, 0, &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
	}
	if in.Name != nil {
		name = *in.Name
		if err := validName(name); err != nil {
			return nil, 0, err
		}
	} else if runes := []rune(name); len(runes) > maxName {
		name = string(runes[:maxName])
	}
	idx, pos := 0, int64(0)
	if in.Index != nil {
		idx = *in.Index
	}
	if in.PositionMs != nil {
		pos = *in.PositionMs
	}
	if err := checkIndex(items, idx); err != nil {
		return nil, 0, err
	}
	var resp *CommandResponse
	err = s.commitNoPlayer(ctx, user, func(tx *sql.Tx, now int64, ev *events) error {
		if err := checkItems(ctx, tx, items); err != nil {
			return err
		}
		if id, err := reusableQueue(ctx, tx, user, device, in, items); err != nil {
			return err
		} else if id != "" {
			sw := in
			sw.QueueID, sw.Index, sw.PositionMs = id, &idx, &pos
			var swResp *CommandResponse
			err := s.switchIn(ctx, tx, user, device, sw, now, ev, &swResp)
			resp = swResp
			return err
		}
		old, err := liveRow(ctx, tx, user)
		if err != nil {
			return err
		}
		r := newRow(user, device, name, items, now)
		r.playlist = sql.NullString{String: in.PlaylistID, Valid: in.PlaylistID != ""}
		r.album = sql.NullString{String: in.AlbumID, Valid: in.AlbumID != ""}
		r.idx = idx
		r.pos = clampPos(ctx, tx, r.currentSong(), pos)
		if in.PlayInstanceID != "" {
			r.playInstanceID = sql.NullString{String: in.PlayInstanceID, Valid: true}
		}
		if shuffled != nil {
			r.ranks = shuffled
		}
		if err := s.create(ctx, tx, r, now, ev); err != nil {
			return err
		}
		return s.startLive(ctx, tx, user, device, in, old, r, now, ev, &resp)
	})
	return resp, http.StatusOK, err
}

func (s *Service) create(ctx context.Context, tx *sql.Tx, r *row, now int64, ev *events) error {
	if err := insert(tx, r); err != nil {
		return err
	}
	if err := setLive(ctx, tx, r.user, r.id, now); err != nil {
		return err
	}
	user := r.user
	ev.then(func(ctx context.Context) {
		_ = s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error { return s.capQueues(ctx, tx, user, ev) })
	})
	return nil
}

var errNoPlayerAfter = errors.New("no player after commit")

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
	return s.noPlayer(ctx, s.St.R, user, r)
}

func (s *Service) startLive(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput, old, r *row,
	now int64, ev *events, out **CommandResponse) error {
	pausedAt := int64(0)
	if old != nil {
		pausedAt = old.posAt
	}
	target, err := s.resolvePlayTarget(ctx, tx, user, device, in, old, pausedAt, now)
	if err != nil {
		// Commit the new live queue paused, clear any old activePlayer, and answer 409 no_player.
		if old != nil && old.id != r.id && old.leased() {
			if derr := s.deactivate(ctx, tx, old, now, ev); derr != nil {
				return derr
			}
		}
		if _, berr := bumpLiveRevision(ctx, tx, user, now); berr != nil {
			return berr
		}
		ev.live(user, true)
		return errNoPlayerAfter
	}
	read := r.version
	if err := s.activate(ctx, tx, r, target, "play", now, ev); err != nil {
		return err
	}
	r.byDevice(device, now)
	if err := save(tx, r, read); err != nil {
		return err
	}
	if err := setLastPlayer(ctx, tx, user, target, now); err != nil {
		return err
	}
	if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
		return err
	}
	ev.live(user, true)
	*out = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, true)}
	return nil
}

func (s *Service) cmdSwitch(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.QueueID == "" {
		return nil, 0, &ErrBadParam{"queueId", "required for switch"}
	}
	var resp *CommandResponse
	err := s.commitNoPlayer(ctx, user, func(tx *sql.Tx, now int64, ev *events) error {
		return s.switchIn(ctx, tx, user, device, in, now, ev, &resp)
	})
	return resp, http.StatusOK, err
}

func (s *Service) switchIn(ctx context.Context, tx *sql.Tx, user, device string, in CommandInput,
	now int64, ev *events, out **CommandResponse) error {
	r, err := load(ctx, tx, user, in.QueueID)
	if err != nil {
		return err
	}
	old, err := liveRow(ctx, tx, user)
	if err != nil {
		return err
	}
	read := r.version
	changedPos := false
	if in.Index != nil {
		if err := checkIndex(r.items, *in.Index); err != nil {
			return err
		}
		r.idx, r.pos, r.posAt, r.finished = *in.Index, 0, now, false
		r.rotatePlayInstance()
		changedPos = true
	} else if r.finished && len(r.items) > 0 {
		r.idx, r.pos, r.posAt, r.finished = 0, 0, now, false
		r.rotatePlayInstance()
		changedPos = true
	}
	if in.PositionMs != nil {
		r.pos, r.posAt = clampPos(ctx, tx, r.currentSong(), *in.PositionMs), now
		changedPos = true
	}
	if in.PlayInstanceID != "" {
		r.playInstanceID = sql.NullString{String: in.PlayInstanceID, Valid: true}
		changedPos = true
	}
	if changedPos {
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
	}
	if err := setLive(ctx, tx, user, r.id, now); err != nil {
		return err
	}
	if len(r.items) == 0 {
		if old != nil && old.id != r.id && old.leased() {
			if err := s.deactivate(ctx, tx, old, now, ev); err != nil {
				return err
			}
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, true)
		*out = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, true)}
		return nil
	}
	return s.startLive(ctx, tx, user, device, in, old, r, now, ev, out)
}

func (s *Service) cmdNewQueue(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.SongIDs != nil && len(*in.SongIDs) > 0 {
		return s.cmdLoad(ctx, user, device, in)
	}
	name := "New queue"
	if in.Name != nil {
		name = *in.Name
	}
	if err := validName(name); err != nil {
		return nil, 0, err
	}
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		old, err := liveRow(ctx, tx, user)
		if err != nil {
			return err
		}
		if old != nil && old.leased() {
			if err := s.deactivate(ctx, tx, old, now, ev); err != nil {
				return err
			}
		}
		r := newRow(user, device, name, []string{}, now)
		if err := s.create(ctx, tx, r, now, ev); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, true)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, true)}
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdClear(ctx context.Context, user, device string) (*CommandResponse, int, error) {
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		read := r.version
		r.items, r.entryIDs, r.ranks = []string{}, []string{}, nil
		r.idx, r.pos, r.posAt, r.state, r.finished = 0, 0, now, "stopped", false
		r.clearLease()
		r.playInstanceID = sql.NullString{}
		r.itemsVersion++
		r.byDevice(device, now)
		if err := save(tx, r, read); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, true)
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, true)}
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdSetRepeat(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	switch in.Mode {
	case "off", "all", "one":
	default:
		return nil, 0, &ErrBadParam{"mode", "off, all or one"}
	}
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if r.repeat != in.Mode {
			read := r.version
			r.repeat = in.Mode
			r.byDevice(device, now)
			if err := save(tx, r, read); err != nil {
				return err
			}
			if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
				return err
			}
			ev.live(user, false)
		}
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, false)}
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdSetShuffle(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	on := in.Enabled
	if on == nil {
		on = in.On
	}
	if on == nil {
		return nil, 0, &ErrBadParam{"enabled", "required for set_shuffle"}
	}
	var resp *CommandResponse
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if *on == (r.ranks != nil) {
			resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, true)}
			return nil
		}
		read := r.version
		if *on {
			shuffleOn(r, rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
		} else {
			shuffleOff(r)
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
		resp = &CommandResponse{Live: s.liveView(ctx, tx, user, device, r, true)}
		return nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdEditInsert(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.At != "" && in.At != "start" && in.At != "next" && in.At != "end" {
		return nil, 0, &ErrBadParam{"at", "must be start, next, or end"}
	}
	if in.At != "" && in.AfterEntryID != nil && *in.AfterEntryID != "" {
		return nil, 0, &ErrBadParam{"at", "not together with afterEntryId"}
	}
	var add []string
	switch {
	case in.ArtistID != "":
		if (in.SongID != nil && *in.SongID != "") || in.SongIDs != nil {
			return nil, 0, &ErrBadParam{"artistId", "not together with songId/songIds"}
		}
		ids, _, _, err := s.loadSongs(ctx, user, CommandInput{ArtistID: in.ArtistID, Order: in.Order, Shuffle: in.Shuffle})
		if err != nil {
			return nil, 0, err
		}
		add = ids
	case in.SongIDs != nil:
		if in.SongID != nil && *in.SongID != "" {
			return nil, 0, &ErrBadParam{"songIds", "not together with songId"}
		}
		if len(*in.SongIDs) == 0 {
			return nil, 0, &ErrBadParam{"songIds", "must not be empty"}
		}
		add = *in.SongIDs
	case in.SongID != nil && *in.SongID != "":
		add = []string{*in.SongID}
	default:
		return nil, 0, &ErrBadParam{"songId", "songId, songIds, or artistId required for edit_insert"}
	}

	resp, err := s.editWith(ctx, user, device, "edit_insert", func(ctx context.Context, tx *sql.Tx, r *row) ([]string, []string, []int64, int, bool, bool, error) {
		if in.BaseItemsVersion > 0 && in.BaseItemsVersion != r.itemsVersion {
			return nil, nil, nil, 0, false, false, s.conflict(ctx, tx, r, device)
		}
		if err := checkItems(ctx, tx, add); err != nil {
			return nil, nil, nil, 0, false, false, err
		}
		if len(r.items)+len(add) > MaxItems {
			return nil, nil, nil, 0, false, false, ErrTooManyItems
		}
		at := len(r.items)
		switch {
		case in.AfterEntryID != nil && *in.AfterEntryID != "":
			idx := r.entryIndex(*in.AfterEntryID)
			if idx < 0 {
				return nil, nil, nil, 0, false, false, errMismatch
			}
			at = idx + 1
		case in.At == "start":
			at = 0
		case in.At == "next":
			if len(r.items) > 0 {
				at = min(r.idx+1, len(r.items))
			} else {
				at = 0
			}
		}
		newIDs := makeEntryIDs(len(add))
		items := slices.Insert(append([]string{}, r.items...), at, add...)
		eids := slices.Insert(append([]string{}, r.entryIDs...), at, newIDs...)
		var ranks []int64
		if r.ranks != nil {
			nextRank := int64(len(r.items))
			for _, rk := range r.ranks {
				nextRank = max(nextRank, rk+1)
			}
			addRanks := make([]int64, len(add))
			for i := range addRanks {
				addRanks[i] = nextRank + int64(i)
			}
			ranks = slices.Insert(append([]int64{}, r.ranks...), at, addRanks...)
		}
		cur := r.idx
		if len(r.items) > 0 && at <= cur {
			cur += len(add)
		}
		return items, eids, ranks, cur, false, true, nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdEditRemove(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.EntryID != "" && len(in.EntryIDs) > 0 {
		return nil, 0, &ErrBadParam{"entryIds", "not together with entryId"}
	}
	targetIDs := in.EntryIDs
	if in.EntryID != "" {
		targetIDs = []string{in.EntryID}
	}
	if len(targetIDs) == 0 {
		return nil, 0, &ErrBadParam{"entryId", "entryId or entryIds required for edit_remove"}
	}
	resp, err := s.editWith(ctx, user, device, "edit_remove", func(ctx context.Context, tx *sql.Tx, r *row) ([]string, []string, []int64, int, bool, bool, error) {
		if in.BaseItemsVersion > 0 && in.BaseItemsVersion != r.itemsVersion {
			return nil, nil, nil, 0, false, false, s.conflict(ctx, tx, r, device)
		}
		drop := map[int]bool{}
		for _, eid := range targetIDs {
			idx := r.entryIndex(eid)
			if idx < 0 {
				return nil, nil, nil, 0, false, false, errMismatch
			}
			drop[idx] = true
		}
		items := make([]string, 0, len(r.items)-len(drop))
		eids := make([]string, 0, len(r.entryIDs)-len(drop))
		var ranks []int64
		if r.ranks != nil {
			ranks = make([]int64, 0, len(r.ranks)-len(drop))
		}
		cur := 0
		curGone := drop[r.idx]
		for i := range r.items {
			if drop[i] {
				continue
			}
			if i < r.idx {
				cur++
			}
			items = append(items, r.items[i])
			eids = append(eids, r.entryIDs[i])
			if ranks != nil {
				ranks = append(ranks, r.ranks[i])
			}
		}
		if curGone {
			cur = min(cur, max(len(items)-1, 0))
		}
		return items, eids, ranks, cur, curGone, true, nil
	})
	return resp, http.StatusOK, err
}

func (s *Service) cmdEditMove(ctx context.Context, user, device string, in CommandInput) (*CommandResponse, int, error) {
	if in.ToIndex == nil {
		return nil, 0, &ErrBadParam{"toIndex", "required for edit_move"}
	}
	if in.EntryID != "" && len(in.EntryIDs) > 0 {
		return nil, 0, &ErrBadParam{"entryIds", "not together with entryId"}
	}
	targetIDs := in.EntryIDs
	if in.EntryID != "" {
		targetIDs = []string{in.EntryID}
	}
	if len(targetIDs) == 0 {
		return nil, 0, &ErrBadParam{"entryId", "entryId or entryIds required for edit_move"}
	}
	to := *in.ToIndex
	resp, err := s.editWith(ctx, user, device, "edit_move", func(ctx context.Context, tx *sql.Tx, r *row) ([]string, []string, []int64, int, bool, bool, error) {
		if in.BaseItemsVersion > 0 && in.BaseItemsVersion != r.itemsVersion {
			return nil, nil, nil, 0, false, false, s.conflict(ctx, tx, r, device)
		}
		picked := map[int]bool{}
		for _, eid := range targetIDs {
			idx := r.entryIndex(eid)
			if idx < 0 {
				return nil, nil, nil, 0, false, false, errMismatch
			}
			if picked[idx] {
				return nil, nil, nil, 0, false, false, &ErrBadParam{"entryIds", "duplicate entryId"}
			}
			picked[idx] = true
		}
		if to < 0 || to > len(r.items)-len(picked) {
			return nil, nil, nil, 0, false, false, errMismatch
		}
		// Partition into kept entries and moved block (preserving queue order inside the block).
		type elem struct {
			song    string
			eid     string
			rank    int64
			current bool
		}
		var kept, block []elem
		for i := range r.items {
			var rk int64
			if r.ranks != nil {
				rk = r.ranks[i]
			}
			el := elem{r.items[i], r.entryIDs[i], rk, i == r.idx}
			if picked[i] {
				block = append(block, el)
			} else {
				kept = append(kept, el)
			}
		}
		merged := make([]elem, 0, len(r.items))
		merged = append(merged, kept[:to]...)
		merged = append(merged, block...)
		merged = append(merged, kept[to:]...)

		changed := false
		items := make([]string, len(merged))
		eids := make([]string, len(merged))
		var ranks []int64
		if r.ranks != nil {
			ranks = make([]int64, len(merged))
		}
		cur := r.idx
		for i, el := range merged {
			items[i], eids[i] = el.song, el.eid
			if ranks != nil {
				ranks[i] = el.rank
			}
			if el.current {
				cur = i
			}
			if eids[i] != r.entryIDs[i] {
				changed = true
			}
		}
		if !changed {
			return r.items, r.entryIDs, r.ranks, r.idx, false, false, nil
		}
		return items, eids, ranks, cur, false, true, nil
	})
	return resp, http.StatusOK, err
}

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

func shuffleOn(r *row, rnd *rand.Rand) {
	r.ranks = make([]int64, len(r.items))
	for i := range r.ranks {
		r.ranks[i] = int64(i)
	}
	from := r.idx + 1
	if len(r.items) == 0 {
		from = 0
	}
	hasIDs := len(r.entryIDs) == len(r.items)
	for i := len(r.items) - 1; i > from; i-- {
		j := from + rnd.IntN(i-from+1)
		r.items[i], r.items[j] = r.items[j], r.items[i]
		if hasIDs {
			r.entryIDs[i], r.entryIDs[j] = r.entryIDs[j], r.entryIDs[i]
		}
		r.ranks[i], r.ranks[j] = r.ranks[j], r.ranks[i]
	}
}

func shuffleOff(r *row) {
	type entry struct {
		song    string
		eid     string
		rank    int64
		current bool
	}
	list := make([]entry, len(r.items))
	for i, song := range r.items {
		list[i] = entry{song, r.entryIDs[i], r.ranks[i], i == r.idx}
	}
	sort.SliceStable(list, func(a, b int) bool { return list[a].rank < list[b].rank })
	for i, e := range list {
		r.items[i], r.entryIDs[i] = e.song, e.eid
		if e.current {
			r.idx = i
		}
	}
	r.ranks = nil
}
