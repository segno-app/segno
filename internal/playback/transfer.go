package playback

import (
	"context"
	"database/sql"

	"segno/internal/catalog"
)

// Transfer is POST /live/transfer {toDeviceId} (contract §7.9.7, the output menu). To the caller itself it is the
// play-here path, at once. To another online device that can play, Segno sends takeover with a new lease and the
// current place, and the old holder keeps playing until the target confirms (§7.9.7): its first write
// with the new lease, or Segno-Command for the takeover. Only then does the lease move and the old holder get stop
// {transferred}. Without a confirmation within ResultWait the new lease is dropped, the old holder keeps its lease,
// the target gets stop {transfer_cancelled} and the sender command.failed {no_answer}: the music never stops because
// a target did not start.
func (s *Service) Transfer(ctx context.Context, user, device, to, cmdID string) (*CommandResult, error) {
	return s.once(ctx, user, device, cmdID, "transfer", to, func(ctx context.Context) (*CommandResult, error) {
		return s.runTransfer(ctx, user, device, to, cmdID)
	})
}

func (s *Service) runTransfer(ctx context.Context, user, device, to, cmdID string) (*CommandResult, error) {
	prev := ""
	if r, err := liveRow(ctx, s.St.R, user); err == nil && r != nil {
		prev = r.holder()
	}
	res, err := s.transfer(ctx, user, device, to, cmdID)
	msg := "live transfer"
	if to == device {
		msg = "transfer here"
	}
	s.info(msg, "device", s.deviceName(ctx, s.St.R, device), "client", s.deviceClient(ctx, s.St.R, device),
		"to", s.deviceName(ctx, s.St.R, to), "toClient", s.deviceClient(ctx, s.St.R, to),
		"previousHolder", s.deviceName(ctx, s.St.R, prev), "commandId", res.CommandID, "outcome", res.Outcome, "err", errString(err))
	return res, err
}

func (s *Service) transfer(ctx context.Context, user, device, to, cmdID string) (*CommandResult, error) {
	res := &CommandResult{CommandID: s.commandID(user, cmdID)}
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		var name string
		var cp bool
		if err := tx.QueryRowContext(ctx, "SELECT name, can_play FROM devices WHERE id = ? AND user_id = ?", to, user).
			Scan(&name, &cp); err != nil {
			return &ErrBadParam{"toDeviceId", "not one of your devices"}
		}
		if !cp {
			return &ErrCode{Status: 400, Code: "cannot_play", Title: "That device does not play audio"}
		}
		r, err := liveFor(ctx, tx, user)
		if err != nil {
			return err
		}
		if len(r.items) == 0 {
			return &ErrCode{Status: 400, Code: "empty_queue", Title: "The queue is empty"}
		}
		res.QueueID = r.id
		if to == device { // "this device": the old holder is told transferred (§7.9.7, §12.1)
			return s.answerHere(ctx, tx, r, device, nil, now, "transferred", ev, res)
		}
		if !s.present(to) {
			return &ErrCode{Status: 409, Code: "device_offline", Title: "The device has no connection",
				Devices: s.devices(ctx, tx, user, r.holder())}
		}
		// A newer transfer replaces a pending one: its sender hears superseded at once, not no_answer 5 s later,
		// and its target is stopped unless it is this transfer's target too.
		s.cancelHandoff(ctx, ev, user, "", device, to)
		ref := catalog.DeviceRef{DeviceID: to, DeviceName: name}
		res.Target, res.Queue = &ref, s.render(ctx, tx, r, device, true)
		if r.leased() && r.holder() == to {
			res.Outcome = "applied" // it plays there already
			return nil
		}
		// The lease the target gets once it confirms; the row keeps the old holder's until then.
		pend := *r
		pend.leaseID = sql.NullString{String: newLeaseID(), Valid: true}
		pend.leaseDev = sql.NullString{String: to, Valid: true}
		pend.leaseGranted = sql.NullInt64{Int64: now, Valid: true}
		pend.renew(now)
		live := r.livePos(ctx, tx, now)
		h := &handoff{user: user, queue: r.id, to: to, lease: pend.leaseID.String, cmd: res.CommandID,
			idx: r.idx, song: r.currentSong(), pos: live, at: now}
		ev.committed = append(ev.committed, func() { // only once the write commits
			s.mu.Lock()
			if s.handoffs == nil {
				s.handoffs = map[string]*handoff{}
			}
			s.handoffs[h.queue] = h
			s.mu.Unlock()
		})
		res.Outcome = "sent"
		pb := map[string]any{"currentIndex": r.idx, "songId": r.currentSong(), "positionMs": live}
		s.send(ctx, ev, user, device, to, map[string]any{"commandId": res.CommandID, "queueId": r.id, "action": "takeover",
			"version": r.version, "lease": s.leaseFor(ctx, tx, &pend), "playback": pb})
		s.info("transfer sent", "queue", r.id, "to", name, "holder", s.deviceName(ctx, tx, r.holder()))
		return nil
	})
	return res, err
}

// handoff is a transfer waiting for the target's confirmation (one per queue; a newer transfer replaces it), with the
// place the takeover sent.
type handoff struct {
	user, queue, to, lease, cmd string
	idx                         int
	song                        string
	pos, at                     int64 // positionMs at the time at
}

// peekHandoff returns the queue's pending transfer when device writes with its lease (it stays pending).
func (s *Service) peekHandoff(queue, device, lease string) *handoff {
	s.mu.Lock()
	defer s.mu.Unlock()
	h := s.handoffs[queue]
	if h == nil || h.to != device || h.lease != lease {
		return nil
	}
	return h
}

// forgetHandoff drops h if it is still the queue's pending transfer.
func (s *Service) forgetHandoff(h *handoff) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.handoffs[h.queue] == h {
		delete(s.handoffs, h.queue)
	}
}

// handoffResult is the takeover command's result (Segno-Command, its error, or no_answer after ResultWait).
func (s *Service) handoffResult(user, cmd string, ok bool, reason string) {
	s.mu.Lock()
	var h *handoff
	for q, x := range s.handoffs {
		if x.user == user && x.cmd == cmd {
			h = x
			delete(s.handoffs, q)
		}
	}
	s.mu.Unlock()
	if h == nil {
		return // confirmed by its first write already, or replaced
	}
	ctx := context.Background()
	if !ok {
		s.info("transfer not confirmed", "queue", h.queue, "to", s.deviceName(ctx, s.St.R, h.to))
		if reason == "no_answer" {
			s.stopUnconfirmed(ctx, h)
		}
		return // the old holder keeps the lease and plays on
	}
	if err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		return s.completeHandoff(ctx, tx, h, now, ev)
	}); err != nil {
		s.info("transfer", "queue", h.queue, "err", err)
	}
}

// stopUnconfirmed sends stop {transfer_cancelled} to a target that never confirmed h: it may have started without
// managing to say so (§7.9.7). A target that holds a lease by now is left alone: its confirming write committed just as
// the time ran out, or a grant went to it since.
func (s *Service) stopUnconfirmed(ctx context.Context, h *handoff) {
	if err := s.write(ctx, func(tx *sql.Tx, _ int64, ev *events) error {
		var holds bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM queues WHERE lease_device = ? AND lease_id IS NOT NULL)",
			h.to).Scan(&holds); err != nil || holds {
			return err
		}
		ev.revoke(h.queue, h.to, h.lease)
		s.stop(ctx, ev, h.user, h.to, h.queue, "transfer_cancelled")
		return nil
	}); err != nil {
		s.info("stop to unconfirmed transfer target", "queue", h.queue, "err", err)
	}
}

// completeHandoff moves the lease to the confirmed target (with the lease id it was sent) and stops the old holder.
// The queue takes the place the takeover sent, which is where the target plays, whatever the old holder wrote meanwhile
// (a track change inside the window), unless an edit moved that song. A take-over steps the version (§7.3); the target's confirming write is not checked against If-Match.
func (s *Service) completeHandoff(ctx context.Context, tx *sql.Tx, h *handoff, now int64, ev *events) error {
	r, err := load(ctx, tx, h.user, h.queue)
	if err != nil {
		return err
	}
	if r.leased() && r.leaseID.String == h.lease {
		return nil
	}
	read := r.version
	if r.leased() && r.holder() == h.to {
		r.clearLease()
	}
	if err := s.grant(ctx, tx, r, h.to, now, "transferred", ev); err != nil {
		return err
	}
	r.leaseID = sql.NullString{String: h.lease, Valid: true}
	if h.song != "" && h.idx < len(r.items) && r.items[h.idx] == h.song {
		r.idx, r.pos, r.posAt, r.finished = h.idx, h.pos, h.at, false
	}
	r.version++
	if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
		return err
	}
	s.info("transfer confirmed", "queue", r.id, "to", s.deviceName(ctx, tx, h.to))
	if live, _ := liveRow(ctx, tx, h.user); live != nil && live.id == r.id {
		state := "paused" // display only; the rule's pausedAt stays nil as before
		if r.state == "playing" {
			state = "playing"
		}
		if err := setPlayer(ctx, tx, h.user, h.to, nil, state, now); err != nil { // the target is the last player from now on
			return err
		}
	}
	s.updated(ctx, tx, ev, r, false)
	return nil
}
