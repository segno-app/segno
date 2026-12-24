package playback

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"time"

	"segno/internal/catalog"
)

// Leases (contract §7.9.4, ADR-06): "who plays" markers that only Segno grants, moves and revokes. A lease is columns on
// the queue row; it lasts LeaseTTL after the holder's last write and Segno expires it at that expiresAt (BP-CONN-10).
// Expiry is applied at the start of every write transaction and by one timer (Run), which every grant wakes, so an
// expiry is never later than due.

func newLeaseID() string {
	var b [12]byte
	rand.Read(b[:])
	return "ls_" + base64.RawURLEncoding.EncodeToString(b[:])
}

// Start gives every lease that is not yet due a fresh TTL (ADR-06: a restart must not expire a playing device at once), and rebuilds the resume-window timers. Call it once before serving.
func (s *Service) Start(ctx context.Context) error {
	// Only leases that were not yet due: one that ran out while Segno was down expires at the first sweep.
	now := s.Now()
	if _, err := s.St.W.ExecContext(ctx, "UPDATE queues SET lease_expires_at = max(lease_expires_at, ?) WHERE lease_id IS NOT NULL "+
		"AND lease_expires_at > ?", now.Add(LeaseTTL).UnixMilli(), now.UnixMilli()); err != nil {
		return err
	}
	return s.restoreWindows(ctx)
}

// Run is the expiry timer: it sleeps until the earliest lease is due (or a grant wakes it) and expires due leases.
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
			s.Log.Error("lease expiry", "err", err)
		}
	}
}

// sweepWait is how long Run sleeps: until the earliest lease is due (its expiresAt), at most a minute.
func (s *Service) sweepWait(ctx context.Context) time.Duration {
	var next sql.NullInt64
	if err := s.St.R.QueryRowContext(ctx, "SELECT min(lease_expires_at) FROM queues WHERE lease_id IS NOT NULL").
		Scan(&next); err != nil || !next.Valid {
		return time.Minute
	}
	return min(max(time.UnixMilli(next.Int64).Sub(s.Now()), 0)+5*time.Millisecond, time.Minute)
}

// ExpireDue applies every due expiry now (the timer; tests call it directly).
func (s *Service) ExpireDue(ctx context.Context) error {
	return s.write(ctx, func(*sql.Tx, int64, *events) error { return nil })
}

// poke wakes the expiry timer after a grant (a new earliest expiry).
func (s *Service) poke() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// expireDue: a lease is due at its expiresAt (BP-CONN-10). The queue is paused at the extrapolated
// position, the lease cleared, version +1 without touching updatedBy; the device stays the last player (§2.4). The
// holder is not stopped, online or not (BP-CONN-23): the lease is remembered for its return (regrant), and the next
// grant to another device stops it (grant).
func (s *Service) expireDue(ctx context.Context, tx *sql.Tx, now int64, ev *events) error {
	due, err := scanRows(tx.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE lease_id IS NOT NULL AND lease_expires_at <= ?", now))
	if err != nil {
		return err
	}
	for _, r := range due {
		dev, expires := r.holder(), r.leaseExpires.Int64
		x := expiredLease{user: r.user, device: dev, lease: r.leaseID.String, playing: r.state == "playing", before: r.version}
		var last sql.NullInt64
		tx.QueryRowContext(ctx, "SELECT played_at FROM queues WHERE id = ?", r.id).Scan(&last)
		wasPlaying := r.state == "playing"
		if err := s.drop(ctx, tx, r, now, ev); err != nil {
			return err
		}
		if wasPlaying { // lastPlayer "dropped" (BP-CONN-17); a paused holder stays "paused"
			if err := markDropped(ctx, tx, r.user, dev, r.id, now); err != nil {
				return err
			}
		}
		x.after = r.version
		// No holder is told, online or away (BP-CONN-23): it gets its lease back on return (BP-CONN-10) or lease_lost.
		s.mu.Lock()
		if s.expired == nil {
			s.expired = map[string]expiredLease{}
		}
		s.expired[r.id] = x
		s.mu.Unlock()
		s.info("lease expired", "queue", r.id, "device", s.deviceName(ctx, tx, dev),
			"client", s.deviceClient(ctx, tx, dev), "expiresAt",
			catalog.FormatTime(expires), "lastPlayedAt", fmtOpt(last))
	}
	return nil
}

// expiredLease is a lease that ran out (contract §7.9.4; any holder, BP-CONN-23), with the queue version just
// before and just after the expiry.
type expiredLease struct {
	user, device, lease string
	playing             bool
	before, after       int64
}

// regrant gives a returning holder its expired lease back (BP-CONN-10, contract §7.9.4): the write carries the lease that
// ran out on this queue, nobody else holds or played the queue since (playedBy is still the device), the device holds
// no other lease and the queue is still live. Then the lease is the device's again (the same id), the queue playing
// again if it was, version +1, published like any grant, and the write is applied as usual. It returns the
// remembered lease when it did; the caller forgets it only once the write commits, so a write that fails
// leaves it for the retry. version is the write's If-Match (-1 = none), checked before anything changes with the
// expiry's own version step not counting: If-Match may name the version just before the expiry while the
// expiry is the last change; a write based on anything older gets 409 version_conflict with current (contract §7.9.4), and
// the lease stays remembered for the retry based on current.
func (s *Service) regrant(ctx context.Context, tx *sql.Tx, user, device, id, leaseID string, version, now int64, ev *events) (*expiredLease, error) {
	s.mu.Lock()
	x, ok := s.expired[id]
	pending := s.handoffs[id] != nil
	s.mu.Unlock()
	if !ok || x.device != device || x.lease != leaseID {
		return nil, nil
	}
	if pending { // the user moved playback meanwhile: the transfer wins over a returning heartbeat: lease_lost
		return nil, nil
	}
	r, err := load(ctx, tx, user, id)
	if err != nil || r.leased() || r.playedBy.String != device {
		return nil, err
	}
	if live, _ := liveRow(ctx, tx, user); live == nil || live.id != r.id {
		return nil, nil
	}
	var other int
	tx.QueryRowContext(ctx, "SELECT count(*) FROM queues WHERE user_id = ? AND lease_id IS NOT NULL", user).Scan(&other)
	if other > 0 {
		return nil, nil
	}
	if version >= 0 && version != r.version && (version != x.before || r.version != x.after) {
		// current names r.version, which may never be committed: when this write's own expireDue did the
		// expiry (the sweep had not run yet), the 409 rolls that step back with the write, and the database keeps the
		// version before it. That is fine: the retry based on current runs the same expiry again first (the lease is
		// still on the row, due), which steps to the same version, so its If-Match matches; a sweep that commits in
		// between ends at the same version too. Anything else written meanwhile makes the retry a 409 again.
		return nil, s.conflict(ctx, tx, r, device)
	}
	read := r.version
	r.leaseID = sql.NullString{String: leaseID, Valid: true}
	r.leaseDev = sql.NullString{String: device, Valid: true}
	r.leaseGranted = sql.NullInt64{Int64: now, Valid: true}
	r.renew(now)
	if x.playing && r.state == "paused" {
		r.state = "playing"
	}
	r.version++
	if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
		return nil, err
	}
	s.updated(ctx, tx, ev, r, false)
	ev.then(func(context.Context) { s.poke() })
	s.info("lease regranted", "queue", id, "device", s.deviceName(ctx, tx, device),
		"client", s.deviceClient(ctx, tx, device))
	return &x, nil
}

// forgetExpired drops the remembered lease x of queue id once its re-grant has committed.
func (s *Service) forgetExpired(id string, x *expiredLease) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.expired[id]; ok && cur == *x {
		delete(s.expired, id)
	}
}

// drop ends r's lease as a server action: paused at the live position, version +1, updatedBy kept; the play
// tracking is settled.
func (s *Service) drop(ctx context.Context, tx *sql.Tx, r *row, now int64, ev *events) error {
	read := r.version
	s.settleLater(ev, r, now)
	ev.revoke(r.id, r.holder(), r.leaseID.String)
	r.pos, r.posAt = r.livePos(ctx, tx, now), now
	if r.state == "playing" {
		r.state = "paused"
	}
	r.clearLease()
	r.version++
	if err := s.persist(ctx, tx, r, read, now, ev); err != nil {
		return err
	}
	s.updated(ctx, tx, ev, r, false)
	return nil
}

// grant gives r's lease to device (a fresh lease id, or the device's current one renewed). Any other holder of r is
// stopped with reason; a lease the device holds on another queue is moved here (released there, its queue paused).
// Every remembered expired lease of the user is forgotten once the write commits; an online device other than the
// grantee (it may still play locally) is stopped, naming the expired lease, with reason (new_queue for another queue)
// (BP-CONN-23).
// The caller saves r afterwards.
func (s *Service) grant(ctx context.Context, tx *sql.Tx, r *row, device string, now int64, reason string, ev *events) error {
	others, err := scanRows(tx.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ? AND lease_id IS NOT NULL AND id != ?",
		r.user, r.id))
	if err != nil {
		return err
	}
	for _, o := range others { // one lease per user (contract §7.9.4): every other lease ends here
		dev := o.holder()
		if err := s.drop(ctx, tx, o, now, ev); err != nil {
			return err
		}
		if dev != device {
			s.stop(ctx, ev, r.user, dev, o.id, reason)
		}
	}
	// Every remembered expired lease of the user ends, the grantee's own and away devices' too (BP-CONN-23):
	// none can be re-granted after this grant.
	s.endExpired(ctx, ev, func(_ string, x expiredLease) bool { return x.user == r.user }, func(q string) string {
		if q != r.id {
			return "new_queue"
		}
		return reason
	}, device)
	if r.leased() && r.holder() != device {
		ev.revoke(r.id, r.holder(), r.leaseID.String)
		s.stop(ctx, ev, r.user, r.holder(), r.id, reason)
		r.clearLease()
	}
	if !r.leased() {
		r.leaseID = sql.NullString{String: newLeaseID(), Valid: true}
		r.leaseDev = sql.NullString{String: device, Valid: true}
		r.leaseGranted = sql.NullInt64{Int64: now, Valid: true}
		s.info("lease granted", "queue", r.id, "device", s.deviceName(ctx, tx, device),
			"client", s.deviceClient(ctx, tx, device))
	}
	r.renew(now)
	ev.then(func(context.Context) { s.poke() })
	return nil
}

// endExpired ends the remembered expired leases that match (BP-CONN-23): an online device other than
// except is sent the stop its lease's holder would get (reason by queue, args.leaseId = the expired lease); each is
// forgotten once the write commits, online or away.
func (s *Service) endExpired(ctx context.Context, ev *events, match func(queue string, x expiredLease) bool,
	reason func(queue string) string, except string) {
	s.mu.Lock()
	ended := map[string]expiredLease{}
	for q, x := range s.expired {
		if match(q, x) {
			ended[q] = x
		}
	}
	s.mu.Unlock()
	for q, x := range ended {
		if x.device != except && s.present(x.device) {
			ev.revoke(q, x.device, x.lease)
			s.stop(ctx, ev, x.user, x.device, q, reason(q))
		}
		ev.committed = append(ev.committed, func() { s.forgetExpired(q, &x) })
	}
}

// endExpiredBut ends every remembered expired lease of user except one on queue keep, with reason new_queue: an action
// that makes another queue live (new, a switch to an empty queue, a load nobody plays; BP-CONN-23).
func (s *Service) endExpiredBut(ctx context.Context, ev *events, user, keep string) {
	s.endExpired(ctx, ev, func(q string, x expiredLease) bool { return x.user == user && q != keep },
		func(string) string { return "new_queue" }, "")
}

// leaseFor is the Lease object with its id, for the device Segno granted it to.
func (s *Service) leaseFor(ctx context.Context, db q, r *row) *Lease {
	if !r.leased() {
		return nil
	}
	l := s.render(ctx, db, r, r.holder(), false).Lease
	return l
}

// stop sends queue.command stop to a device that lost its lease (contract §7.9.8), naming that lease in args.leaseId
// (additive: a stop that arrives late is ignored by a device that holds a newer lease); null when unknown.
func (s *Service) stop(ctx context.Context, ev *events, user, device, queue, reason string) {
	if device == "" {
		return
	}
	var lease any
	if l := ev.revoked[queue+"\x00"+device]; l != "" {
		lease = l
	}
	ev.list = append(ev.list, func(n Notifier) {
		s.sendCommand(ctx, user, "", device, map[string]any{"queueId": queue, "action": "stop",
			"args": map[string]any{"reason": reason, "leaseId": lease}})
	})
}

// ReleaseDevice releases every lease of device (login again, logout, device deletion, §3.1, §3.4): stop {signed_out}.
func (s *Service) ReleaseDevice(ctx context.Context, device string) error {
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		list, err := scanRows(tx.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE lease_device = ? AND lease_id IS NOT NULL", device))
		if err != nil {
			return err
		}
		for _, r := range list {
			if err := s.drop(ctx, tx, r, now, ev); err != nil {
				return err
			}
			s.stop(ctx, ev, r.user, device, r.id, "signed_out")
		}
		// and its remembered expired leases (BP-CONN-23)
		s.endExpired(ctx, ev, func(_ string, x expiredLease) bool { return x.device == device },
			func(string) string { return "signed_out" }, "")
		return nil
	})
}

// holderRow loads the queue and checks that leaseID is its current lease (else 409 lease_lost with the lease as it
// is now, §7.5).
func (s *Service) holderRow(ctx context.Context, tx *sql.Tx, user, device, id, leaseID string) (*row, error) {
	r, err := load(ctx, tx, user, id)
	if err != nil {
		return nil, err
	}
	if !r.leased() || r.leaseID.String != leaseID {
		return nil, &ErrConflict{Code: "lease_lost", Lease: s.render(ctx, tx, r, device, false).Lease}
	}
	return r, nil
}

func fmtOpt(v sql.NullInt64) string {
	if !v.Valid {
		return ""
	}
	return catalog.FormatTime(v.Int64)
}

// optTime is v as an event's timestamp: the formatted time, or nil (JSON null) when unset.
func optTime(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return catalog.FormatTime(v.Int64)
}

// expiredOn is the remembered expired lease of queue id, if any (BP-CONN-23).
func (s *Service) expiredOn(id string) (expiredLease, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	x, ok := s.expired[id]
	return x, ok
}

// forgetExpiredOn forgets queue id's remembered expired lease once the write commits, without a stop: its device gets
// lease_lost on its next write and stops (§7.9.4).
func (s *Service) forgetExpiredOn(ev *events, id string) {
	if x, ok := s.expiredOn(id); ok {
		ev.committed = append(ev.committed, func() { s.forgetExpired(id, &x) })
	}
}
