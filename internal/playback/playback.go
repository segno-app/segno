package playback

import (
	"context"
	"database/sql"
	"log/slog"
)

// Playback writes (contract §7.6, §7.9.4): only the lease holder writes playback, with Segno-Lease. Every accepted
// write renews the lease. A heartbeat moves the position only (no version step, no events). With If-Match a holder
// write based on an older version is refused (409 version_conflict with current), so a holder that was offline never
// overwrites what Segno wrote meanwhile (contract §7.9.4).

// PlaybackInput is the body of PATCH …/playback.
type PlaybackInput struct {
	Kind         string  `json:"kind"`
	CurrentIndex *int    `json:"currentIndex"`
	SongID       *string `json:"songId"`
	PositionMs   *int64  `json:"positionMs"`
	State        *string `json:"state"`
	Cause        string  `json:"cause"` // kind track: why the current item changed (§7.6)
	Release      bool    `json:"release"`
	Finished     bool    `json:"finished"`

	CommandID    string `json:"-"` // Segno-Command: the queue.command this write carries out (contract §7.9.9)
	CommandError string `json:"-"` // Segno-Command-Error: why it could not
}

// applyPlayback changes r by in (no version bump, no lease change).
func applyPlayback(ctx context.Context, db q, r *row, in PlaybackInput, now int64) error {
	switch in.Kind {
	case "heartbeat", "seek", "track", "state":
	default:
		return &ErrBadParam{"kind", "heartbeat, seek, track or state"}
	}
	if in.State != nil {
		switch *in.State {
		case "playing", "paused", "stopped":
		default:
			return &ErrBadParam{"state", "playing, paused or stopped"}
		}
	}
	if in.Finished && (in.State == nil || *in.State != "stopped") {
		return &ErrBadParam{"finished", "only with state stopped"}
	}
	idx := r.idx
	if in.Kind == "track" {
		if in.CurrentIndex == nil {
			return &ErrBadParam{"currentIndex", "required for kind track"}
		}
		switch in.Cause {
		case "auto", "next", "previous", "jump", "repeat", "resume":
		default:
			return &ErrBadParam{"cause", "auto, next, previous, jump, repeat or resume for kind track"}
		}
		idx = *in.CurrentIndex
		// With songId an index past the end is the song not being there: 409 below (§7.6, BP-CONN-41).
		if in.SongID == nil || idx < 0 {
			if err := checkIndex(r.items, idx); err != nil {
				return err
			}
		}
	} else if in.CurrentIndex != nil && *in.CurrentIndex != r.idx {
		return &ErrBadParam{"currentIndex", "only kind track moves the current item"}
	}
	if in.SongID != nil && (idx >= len(r.items) || r.items[idx] != *in.SongID) {
		return &ErrConflict{Code: "index_mismatch"}
	}
	switch in.Kind {
	case "heartbeat", "seek":
		if in.PositionMs == nil {
			return &ErrBadParam{"positionMs", "required for kind " + in.Kind}
		}
		r.pos = clampPos(ctx, db, r.currentSong(), *in.PositionMs)
	case "track":
		r.idx, r.finished = idx, false
		p := int64(0)
		if in.PositionMs != nil {
			p = *in.PositionMs
		}
		r.pos = clampPos(ctx, db, r.currentSong(), p)
	case "state":
		if in.State == nil {
			return &ErrBadParam{"state", "required for kind state"}
		}
		if in.PositionMs != nil {
			r.pos = clampPos(ctx, db, r.currentSong(), *in.PositionMs)
		} else {
			r.pos = r.livePos(ctx, db, now)
		}
	}
	if in.State != nil && in.Kind != "heartbeat" && in.Kind != "seek" {
		r.state = *in.State
		if *in.State == "stopped" && in.Finished {
			r.finished = true
		}
	}
	r.posAt = now
	return nil
}

// CannotPlay is the Segno-Command-Error of a device that cannot start playback (a routed start or a takeover).
const CannotPlay = "cannot_play"

// Playback is PATCH /queues/{id}/playback by the lease holder. leaseID is Segno-Lease ("" = none: 428); version is
// If-Match (-1 = none).
func (s *Service) Playback(ctx context.Context, user, device, id, leaseID string, version int64, in PlaybackInput) (*Queue, error) {
	if leaseID == "" {
		return nil, ErrPrecondition
	}
	if in.Kind == "" {
		return nil, &ErrBadParam{"kind", "required"}
	}
	// A transfer target that cannot start refuses the takeover with its first write on the new lease carrying any
	// Segno-Command-Error (cannot_play, song_unavailable, …): the takeover is dropped, the old holder keeps
	// its lease and plays on, the sender gets command.failed with that reason at once (also without Segno-Command)
	// and everyone live.updated; the write itself is answered lease_lost.
	if in.CommandError != "" {
		if h := s.peekHandoff(id, device, leaseID); h != nil {
			s.forgetHandoff(h)
			s.info("transfer refused", "queue", id, "to", s.deviceName(ctx, s.St.R, device),
				"toClient", s.deviceClient(ctx, s.St.R, device), "reason", in.CommandError)
			s.resolve(user, h.cmd, device, false, in.CommandError)
			s.PublishLive(ctx, user)
			lost := &ErrConflict{Code: "lease_lost"}
			if r, err := load(ctx, s.St.R, user, id); err == nil {
				lost.Lease = s.render(ctx, s.St.R, r, device, false).Lease // the old holder's
			}
			return nil, lost
		}
	}
	// Any Segno-Command-Error on a routed start that granted this lease gives it back like cannot_play.
	refused := in.CommandError == CannotPlay || in.CommandError != "" && in.CommandID != "" && s.startLease(user, in.CommandID, device) == leaseID
	var out *Queue
	var before, after row
	var confirmed *handoff
	var regranted bool
	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		confirmed, regranted = nil, false
		// A transfer target's first write confirms it; the hand-off is forgotten only when this write commits, so a
		// write that fails leaves it pending.
		if h := s.peekHandoff(id, device, leaseID); h != nil {
			if err := s.completeHandoff(ctx, tx, h, now, ev); err != nil {
				return err
			}
			confirmed = h
			ev.committed = append(ev.committed, func() { s.forgetHandoff(h) }) // with the commit, under pubMu
			version = -1                                                       // it plays from the place it was sent, whatever the old holder wrote meanwhile
			if in.Kind != "track" {
				in.CurrentIndex, in.SongID = nil, nil // a stale index on the confirming write: the takeover's index stands
			}
		}
		if x, err := s.regrant(ctx, tx, user, device, id, leaseID, version, now, ev); err != nil {
			return err
		} else if x != nil {
			regranted = true
			ev.committed = append(ev.committed, func() { s.forgetExpired(id, x) })
			version = -1 // checked by regrant: its place counts, whatever Segno wrote at the expiry
		}
		r, err := s.holderRow(ctx, tx, user, device, id, leaseID)
		if err != nil {
			return err
		}
		if version >= 0 && version != r.version {
			return s.conflict(ctx, tx, r, device)
		}
		before = *r
		read := r.version
		if refused {
			// A routed start (play, load, switch) the device cannot perform (cannot_play, or any error on the start that
			// granted this lease): it gives the lease back and Segno keeps the queue where it was (paused), so the next
			// Play goes elsewhere or waits; the sender gets command.failed.
			r.clearLease()
			if r.state == "playing" {
				r.state = "paused"
			}
			r.posAt = now
			r.version++ // a release steps the version (§7.3)
			s.info("start refused", "queue", r.id, "device", s.deviceName(ctx, tx, device),
				"client", s.deviceClient(ctx, tx, device), "reason", in.CommandError)
			if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
				return err
			}
			after = *r
			out = s.render(ctx, tx, r, device, true)
			s.updated(ctx, tx, ev, r, false)
			return nil
		}
		// The target of a routed start wrote with its lease: it plays, the no-answer give-back leaves it,
		// recorded with the commit so a give-back's write that runs next sees it.
		ev.committed = append(ev.committed, func() { s.markStartUsed(user, leaseID) })
		if err := applyPlayback(ctx, tx, r, in, now); err != nil {
			if c, ok := err.(*ErrConflict); ok {
				c.Current = s.render(ctx, tx, r, device, true)
			}
			return err
		}
		r.renew(now)
		if in.Kind == "heartbeat" {
			if r.playedBy.String != device {
				// the holder plays it, also when it confirmed a transfer or routed start only by heartbeats, so its
				// lease can come back after an outage (regrant; BP-CONN-23)
				r.played(device, now)
			}
			if err := save(tx, r, read); err != nil {
				return err
			}
			if s.Log != nil && s.Log.Enabled(ctx, slog.LevelDebug) {
				s.Log.Debug("heartbeat", "queue", r.id, "device", device,
					"client", s.deviceClient(ctx, tx, device), "positionMs", r.pos, "expiresAt", r.leaseExpires.Int64)
			}
			after = *r
			out = s.render(ctx, tx, r, device, true)
			return nil
		}
		// The kinds that set the state (applyPlayback); a seek's state is ignored.
		pauses := (in.Kind == "state" || in.Kind == "track") && in.State != nil && *in.State == "paused"
		if confirmed == nil && pauses && before.state == "playing" {
			// The holder pausing on its own while its queue's transfer waits cancels it, as the pause command does
			// (§7.9.7): the target must not start after the user paused here.
			s.cancelHandoff(ctx, ev, user, "", device)
		}
		r.played(device, now)
		// A paused write ends the lease (§7.9.4): the device resumes through play and gets a fresh one; release ends it
		// on a stop. A write that only leaves a paused queue paused (a seek after a routed play) keeps the new lease.
		if in.Release || pauses {
			r.clearLease()
			s.info("lease released", "queue", r.id, "device", s.deviceName(ctx, tx, device),
				"client", s.deviceClient(ctx, tx, device), "state", r.state)
		}
		r.byDevice(device, now)
		if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
			return err
		}
		after = *r
		out = s.render(ctx, tx, r, device, true)
		s.updated(ctx, tx, ev, r, false)
		if !before.finished && r.finished && s.endOfQueueNext(ctx, tx, user, &before) != nil {
			// the end-of-queue switch follows: the finished queue's live.updated keeps endOfQueue (BP-CONN-19)
			id := r.id
			ev.committed = append(ev.committed, func() { s.armEOQ(user, id) })
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if confirmed != nil { // forgotten with the commit (ev.committed)
		s.resolve(user, confirmed.cmd, device, true, "") // the sender gets command.done, also without Segno-Command
	}
	if in.CommandID != "" {
		s.CommandResult(user, device, in.CommandID, in.CommandError)
	}
	s.afterHolderWrite(context.WithoutCancel(ctx), user, device, &before, &after, in, regranted)
	if !before.finished && after.finished && after.stationID() == "" {
		if live, _ := liveRow(ctx, s.St.R, user); live != nil && live.id == after.id {
			s.endOfQueueSwitch(context.WithoutCancel(ctx), user, device, &after)
		} else if s.disarmEOQ(user, after.id) {
			s.PublishLive(context.WithoutCancel(ctx), user) // no switch: the finished queue shows endOfQueue null
		}
	}
	return out, nil
}
