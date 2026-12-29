package playback

import (
	"context"
	"database/sql"
	"time"
)

// Active-player TTL management (Connect v2 §4.1): at most one activePlayer per user, expiring after ActiveTTL (70 s)
// without a heartbeat. Expiry pauses the queue at its extrapolated position, clears activePlayer, bumps liveRevision,
// and broadcasts a slim live.updated.

// Start gives every non-expired activePlayer a fresh TTL on server startup so a restart never drops playing devices.
func (s *Service) Start(ctx context.Context) error {
	now := s.Now()
	_, err := s.St.W.ExecContext(ctx,
		"UPDATE queues SET lease_expires_at = max(lease_expires_at, ?) WHERE lease_device IS NOT NULL AND lease_expires_at > ?",
		now.Add(ActiveTTL).UnixMilli(), now.UnixMilli())
	return err
}

// Run sleeps until the earliest activePlayer TTL is due (or a new activation wakes it) and expires due players.
func (s *Service) Run(ctx context.Context) {
	for {
		t := time.NewTimer(s.sweepWait(ctx))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-s.wake:
			t.Stop()
			continue
		case <-t.C:
		}
		if err := s.ExpireDue(ctx); err != nil && ctx.Err() == nil && s.Log != nil {
			s.Log.Error("active player expiry", "err", err)
		}
	}
}

func (s *Service) sweepWait(ctx context.Context) time.Duration {
	var next sql.NullInt64
	if err := s.St.R.QueryRowContext(ctx, "SELECT min(lease_expires_at) FROM queues WHERE lease_device IS NOT NULL").
		Scan(&next); err != nil || !next.Valid {
		return time.Minute
	}
	return min(max(time.UnixMilli(next.Int64).Sub(s.Now()), 0)+5*time.Millisecond, time.Minute)
}

// ExpireDue applies every due activePlayer expiry now.
func (s *Service) ExpireDue(ctx context.Context) error {
	return s.write(ctx, func(*sql.Tx, int64, *events) error { return nil })
}

func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) expireDue(ctx context.Context, tx *sql.Tx, now int64, ev *events) error {
	due, err := scanRows(tx.QueryContext(ctx,
		"SELECT "+rowCols+" FROM queues WHERE lease_device IS NOT NULL AND lease_expires_at <= ?", now))
	if err != nil {
		return err
	}
	for _, r := range due {
		dev := r.holder()
		if err := s.deactivate(ctx, tx, r, now, ev); err != nil {
			return err
		}
		s.info("active player expired", "queue", r.id, "device", s.deviceName(ctx, tx, dev),
			"client", s.deviceClient(ctx, tx, dev))
	}
	return nil
}

// deactivate pauses r at its extrapolated position and clears activePlayer.
func (s *Service) deactivate(ctx context.Context, tx *sql.Tx, r *row, now int64, ev *events) error {
	read := r.version
	prevDev := r.holder()
	r.pos, r.posAt = r.livePos(ctx, tx, now), now
	if r.state == "playing" {
		r.state = "paused"
	}
	r.clearLease()
	r.version++
	if err := save(tx, r, read); err != nil {
		return err
	}
	if _, err := bumpLiveRevision(ctx, tx, r.user, now); err != nil {
		return err
	}
	u, qid, song, pi, pos := r.user, r.id, r.currentSong(), r.playInstanceID.String, r.pos
	ev.then(func(bg context.Context) {
		s.saveLiveResume(bg, u, prevDev, qid, song, pi, pos, now, pos >= albumStartThresholdMs)
	})
	ev.live(r.user, false)
	return nil
}

// activate sets device as activePlayer on r (clearing any other active queue for the user).
func (s *Service) activate(ctx context.Context, tx *sql.Tx, r *row, device, activationKind string, now int64, ev *events) error {
	others, err := scanRows(tx.QueryContext(ctx,
		"SELECT "+rowCols+" FROM queues WHERE user_id = ? AND lease_device IS NOT NULL AND id != ?", r.user, r.id))
	if err != nil {
		return err
	}
	for _, o := range others {
		read := o.version
		prevDev := o.holder()
		o.pos, o.posAt = o.livePos(ctx, tx, now), now
		if o.state == "playing" {
			o.state = "paused"
		}
		o.clearLease()
		o.version++
		if err := save(tx, o, read); err != nil {
			return err
		}
		u, qid, song, pi, pos := o.user, o.id, o.currentSong(), o.playInstanceID.String, o.pos
		ev.then(func(bg context.Context) {
			s.saveLiveResume(bg, u, prevDev, qid, song, pi, pos, now, pos >= albumStartThresholdMs)
		})
	}
	if activationKind != "transfer" {
		activationKind = "play"
	}
	if r.state != "playing" {
		r.posAt = now
	}
	r.leaseID = sql.NullString{String: "ap", Valid: true}
	r.leaseDev = sql.NullString{String: device, Valid: true}
	r.leaseGranted = sql.NullInt64{Int64: now, Valid: true}
	r.renew(now)
	r.activationKind = sql.NullString{String: activationKind, Valid: true}
	r.state = "playing"
	r.finished = false
	r.played(device, now)
	s.info("active player", "queue", r.id, "device", s.deviceName(ctx, tx, device),
		"client", s.deviceClient(ctx, tx, device), "kind", activationKind)
	ev.then(func(context.Context) { s.poke() })
	return nil
}

// ReleaseDevice clears activePlayer on any queue held by device (logout, login replacement, device deletion).
func (s *Service) ReleaseDevice(ctx context.Context, device string) error {
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		list, err := scanRows(tx.QueryContext(ctx,
			"SELECT "+rowCols+" FROM queues WHERE lease_device = ?", device))
		if err != nil {
			return err
		}
		for _, r := range list {
			if err := s.deactivate(ctx, tx, r, now, ev); err != nil {
				return err
			}
		}
		return nil
	})
}
