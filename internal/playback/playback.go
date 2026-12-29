package playback

import (
	"context"
	"database/sql"

	"segno/internal/catalog"
)

// PlaybackPatch is the body of PATCH /api/v1/live/playback (Connect v2 §3, §4.1).
type PlaybackPatch struct {
	QueueID        string  `json:"queueId"`
	EntryID        *string `json:"entryId,omitempty"`
	SongID         *string `json:"songId,omitempty"`
	Index          *int    `json:"index,omitempty"`
	PositionMs     int64   `json:"positionMs"`
	PlayInstanceID *string `json:"playInstanceId,omitempty"`
	Finished       bool    `json:"finished,omitempty"`
}

// PlaybackAck is the 200 response of PATCH /api/v1/live/playback (Connect v2 §3).
type PlaybackAck struct {
	LiveRevision int64  `json:"liveRevision"`
	ItemsVersion int64  `json:"itemsVersion"`
	ExpiresAt    string `json:"expiresAt"`
}

var errNotActive = &ErrCode{Status: 409, Code: "not_active", Title: "Device is not the active player"}

// PatchPlayback handles PATCH /api/v1/live/playback: latest-wins cursor/position update and 30 s heartbeat.
func (s *Service) PatchPlayback(ctx context.Context, user, device string, in PlaybackPatch) (*PlaybackAck, error) {
	if in.QueueID == "" {
		return nil, &ErrBadParam{"queueId", "required"}
	}
	var ack *PlaybackAck
	var trackChanged, seeked, finishedNow bool
	var stationQueueID string
	var finishedRow *row
	var resumeQueueID, resumeSong, resumePI string
	var resumePos, resumeAt int64
	var resumeCreate bool
	var departedQueue, departedSong, departedPI, departedNewSong string
	var departedIdx int
	var departedFinished bool
	var departedAt int64

	err := s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := load(ctx, tx, user, in.QueueID)
		if err != nil {
			return err
		}
		if !r.leased() || r.holder() != device {
			return errNotActive
		}
		read := r.version
		oldIdx := r.idx
		oldSong := r.currentSong()
		oldEntry := r.currentEntryID()
		oldPI := r.playInstanceID.String

		// Resolve latest-wins track cursor if provided (prefer entryId, then index, then songId).
		if in.EntryID != nil && *in.EntryID != "" {
			if idx := r.entryIndex(*in.EntryID); idx >= 0 {
				r.idx = idx
			} else if in.Index != nil && *in.Index >= 0 && *in.Index < len(r.items) {
				r.idx = *in.Index
			}
		} else if in.Index != nil && *in.Index >= 0 && *in.Index < len(r.items) {
			r.idx = *in.Index
		} else if in.SongID != nil && *in.SongID != "" && r.currentSong() != *in.SongID {
			for i, sid := range r.items {
				if sid == *in.SongID {
					r.idx = i
					break
				}
			}
		}
		if in.PlayInstanceID != nil && *in.PlayInstanceID != "" {
			r.playInstanceID = sql.NullString{String: *in.PlayInstanceID, Valid: true}
		} else if r.idx != oldIdx {
			r.rotatePlayInstance()
		}

		expectedPos := r.livePos(ctx, tx, now)
		r.pos = clampPos(ctx, tx, r.currentSong(), in.PositionMs)
		r.posAt = now
		r.played(device, now)

		trackChanged = r.idx != oldIdx || r.currentEntryID() != oldEntry || r.playInstanceID.String != oldPI
		posDelta := r.pos - expectedPos
		if posDelta < 0 {
			posDelta = -posDelta
		}
		seeked = !trackChanged && posDelta > 2500
		finishedNow = in.Finished && !r.finished

		var rev int64
		if in.Finished {
			willEOQ := finishedNow && s.endOfQueueNext(ctx, tx, user, r) != nil
			r.state = "stopped"
			r.finished = true
			r.clearLease()
			r.version++
			if err := save(tx, r, read); err != nil {
				return err
			}
			if rev, err = bumpLiveRevision(ctx, tx, user, now); err != nil {
				return err
			}
			if willEOQ {
				id := r.id
				ev.committed = append(ev.committed, func() { s.armEOQ(user, id) })
			}
			ev.live(user, false)
			cp := *r
			finishedRow = &cp
			departedQueue, departedSong, departedPI, departedIdx, departedFinished, departedAt = r.id, oldSong, oldPI, oldIdx, true, now
			ack = &PlaybackAck{
				LiveRevision: rev,
				ItemsVersion: r.itemsVersion,
				ExpiresAt:    catalog.FormatTime(now),
			}
			return nil
		}

		r.renew(now)
		ev.then(func(context.Context) { s.poke() })
		if trackChanged || seeked {
			r.version++
			if err := save(tx, r, read); err != nil {
				return err
			}
			if rev, err = bumpLiveRevision(ctx, tx, user, now); err != nil {
				return err
			}
			ev.live(user, false)
			if trackChanged && r.stationID() != "" {
				stationQueueID = r.id
			}
			if trackChanged && oldSong != "" && oldSong != r.currentSong() {
				departedQueue, departedSong, departedPI, departedNewSong, departedIdx, departedAt = r.id, oldSong, oldPI, r.currentSong(), oldIdx, now
			}
			resumeQueueID, resumeSong, resumePI, resumePos, resumeAt, resumeCreate = r.id, r.currentSong(), r.playInstanceID.String, r.pos, now, !seeked && r.pos >= albumStartThresholdMs
		} else {
			if err := save(tx, r, read); err != nil {
				return err
			}
			rev = getLiveState(ctx, tx, user).liveRevision
			if r.pos >= albumStartThresholdMs {
				resumeQueueID, resumeSong, resumePI, resumePos, resumeAt, resumeCreate = r.id, r.currentSong(), r.playInstanceID.String, r.pos, now, true
			}
		}
		ack = &PlaybackAck{
			LiveRevision: rev,
			ItemsVersion: r.itemsVersion,
			ExpiresAt:    catalog.FormatTime(r.leaseExpires.Int64),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	bg := context.WithoutCancel(ctx)
	if departedQueue != "" {
		s.reconcileDepartedAlbum(bg, user, device, departedQueue, departedSong, departedPI, departedNewSong, departedIdx, departedFinished, departedAt)
	}
	if resumeQueueID != "" {
		s.saveLiveResume(bg, user, device, resumeQueueID, resumeSong, resumePI, resumePos, resumeAt, resumeCreate)
	}
	if trackChanged && stationQueueID != "" {
		s.refill(bg, user, device, stationQueueID)
	}
	if finishedNow && finishedRow != nil && finishedRow.stationID() == "" {
		if live, _ := liveRow(bg, s.St.R, user); live != nil && live.id == finishedRow.id {
			s.endOfQueueSwitch(bg, user, device, finishedRow)
		} else if s.disarmEOQ(user, finishedRow.id) {
			s.publishLive(bg, user, false)
		}
	}
	return ack, nil
}
