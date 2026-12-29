package playback

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"time"

	"segno/internal/catalog"
	"segno/internal/devkind"
)

// Live view, monotonic liveRevision, and presence (Connect v2 §§2–4).

type LiveDevice struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	Platform   string `json:"platform,omitempty"`
	App        string `json:"app,omitempty"`
	AppName    string `json:"appName,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Online     bool   `json:"online"`
	IsHolder   bool   `json:"isHolder,omitempty"`
	CanPlay    bool   `json:"canPlay"`
	LastSeenAt string `json:"lastSeenAt,omitempty"`
}

type PlayTarget struct {
	DeviceID   *string `json:"deviceId"`
	DeviceName *string `json:"deviceName"`
	Reason     string  `json:"reason,omitempty"`
}

type EndOfQueue struct {
	StationID string `json:"stationId"`
	Name      string `json:"name"`
}

// Live is the GET /api/v1/live snapshot and the payload inside live.updated.
type Live struct {
	LiveRevision      int64         `json:"liveRevision"`
	ServerTime        string        `json:"serverTime"`
	Queue             *Queue        `json:"queue"`
	ActivePlayer      *ActivePlayer `json:"activePlayer"`
	Devices           []LiveDevice  `json:"devices"`
	PlayTarget        *PlayTarget   `json:"playTarget,omitempty"`
	EndOfQueue        *EndOfQueue   `json:"endOfQueue,omitempty"`
	NowPlayingAlbumID *string       `json:"nowPlayingAlbumId,omitempty"`
}

// LiveUpdatedData is the WebSocket data payload for `live.updated` (Connect v2 §3).
type LiveUpdatedData struct {
	LiveRevision int64  `json:"liveRevision"`
	ServerTime   string `json:"serverTime"`
	Live         *Live  `json:"live"`
}

type liveState struct {
	queueID      string
	lastPlayer   string
	liveRevision int64
}

func getLiveState(ctx context.Context, db q, user string) liveState {
	var ls liveState
	var qid, lp sql.NullString
	var rev sql.NullInt64
	_ = db.QueryRowContext(ctx, "SELECT queue_id, last_player, live_revision FROM live_state WHERE user_id = ?", user).
		Scan(&qid, &lp, &rev)
	ls.queueID, ls.lastPlayer = qid.String, lp.String
	if rev.Valid && rev.Int64 > 0 {
		ls.liveRevision = rev.Int64
	} else {
		ls.liveRevision = 1
	}
	return ls
}

func bumpLiveRevision(ctx context.Context, tx *sql.Tx, user string, now int64) (int64, error) {
	var rev int64
	err := tx.QueryRowContext(ctx,
		"INSERT INTO live_state(user_id, set_at, live_revision) VALUES(?, ?, 2) "+
			"ON CONFLICT(user_id) DO UPDATE SET live_revision = live_state.live_revision + 1 "+
			"RETURNING live_revision", user, now).Scan(&rev)
	return rev, err
}

func setLive(ctx context.Context, tx *sql.Tx, user, queue string, now int64) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO live_state(user_id, queue_id, set_at, live_revision) VALUES(?, ?, ?, 1) "+
			"ON CONFLICT(user_id) DO UPDATE SET queue_id = excluded.queue_id, set_at = excluded.set_at",
		user, queue, now)
	return err
}

func setLastPlayer(ctx context.Context, tx *sql.Tx, user, device string, now int64) error {
	_, err := tx.ExecContext(ctx,
		"INSERT INTO live_state(user_id, set_at, last_player, live_revision) VALUES(?, ?, ?, 1) "+
			"ON CONFLICT(user_id) DO UPDATE SET last_player = excluded.last_player",
		user, now, device)
	return err
}

func (s *Service) LiveRevision(user string) int64 {
	return getLiveState(context.Background(), s.St.R, user).liveRevision
}

func liveRow(ctx context.Context, db q, user string) (*row, error) {
	if ls := getLiveState(ctx, db, user); ls.queueID != "" {
		r, err := load(ctx, db, user, ls.queueID)
		if err == nil || !errors.Is(err, ErrNotFound) {
			return r, err
		}
	}
	r, err := scanRow(db.QueryRowContext(ctx,
		"SELECT "+rowCols+" FROM queues WHERE user_id = ? ORDER BY lease_device IS NOT NULL DESC, coalesce(played_at, updated_at) DESC, id LIMIT 1",
		user))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func canPlay(ctx context.Context, db q, device string) bool {
	var cp bool
	_ = db.QueryRowContext(ctx, "SELECT can_play FROM devices WHERE id = ?", device).Scan(&cp)
	return cp
}

func (s *Service) connected(device string) bool {
	return device != "" && s.Push != nil && s.Push.Online(device)
}

func (s *Service) present(device string) bool {
	if s.connected(device) {
		return true
	}
	s.mu.Lock()
	at, ok := s.gone[device]
	s.mu.Unlock()
	return ok && s.Now().UnixMilli()-at < s.PresenceGrace.Milliseconds()
}

func (s *Service) devices(ctx context.Context, db q, user, holder string) []LiveDevice {
	out := []LiveDevice{}
	rows, err := db.QueryContext(ctx,
		"SELECT id, name, platform, app, app_name, last_seen_at, kind_reported, can_play FROM devices "+
			"WHERE user_id = ? AND token_hash IS NOT NULL AND "+devkind.NotWebSQL("id")+" ORDER BY last_seen_at DESC, id",
		user)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var d LiveDevice
		var seen int64
		var kind string
		if rows.Scan(&d.DeviceID, &d.DeviceName, &d.Platform, &d.App, &d.AppName, &seen, &kind, &d.CanPlay) != nil {
			continue
		}
		d.Kind = devkind.Effective(kind)
		d.LastSeenAt = catalog.FormatTime(seen)
		d.Online = s.present(d.DeviceID)
		d.IsHolder = d.DeviceID == holder
		out = append(out, d)
	}
	return out
}

// Live returns the full GET /api/v1/live snapshot (with entries[]).
func (s *Service) Live(ctx context.Context, user, viewer string) (*Live, error) {
	r, err := liveRow(ctx, s.St.R, user)
	if err != nil {
		return nil, err
	}
	return s.liveView(ctx, s.St.R, user, viewer, r, true), nil
}

func (s *Service) liveView(ctx context.Context, db q, user, viewer string, r *row, withEntries bool) *Live {
	ls := getLiveState(ctx, db, user)
	nowMs := s.Now().UnixMilli()
	out := &Live{
		LiveRevision: ls.liveRevision,
		ServerTime:   catalog.FormatTime(nowMs),
		PlayTarget:   &PlayTarget{Reason: "here"},
	}
	holder := ""
	if r != nil {
		out.Queue = s.render(ctx, db, r, viewer, withEntries)
		if r.leased() {
			holder = r.holder()
			kind := r.activationKind.String
			if kind != "transfer" {
				kind = "play"
			}
			out.ActivePlayer = &ActivePlayer{
				DeviceID:       holder,
				DeviceName:     s.deviceName(ctx, db, holder),
				ExpiresAt:      catalog.FormatTime(r.leaseExpires.Int64),
				ActivationKind: kind,
			}
			if s.present(holder) {
				devID, devName := holder, out.ActivePlayer.DeviceName
				out.PlayTarget = &PlayTarget{DeviceID: &devID, DeviceName: &devName, Reason: "activePlayer"}
			}
		}
	}
	out.Devices = s.devices(ctx, db, user, holder)
	if out.ActivePlayer == nil && ls.lastPlayer != "" && s.present(ls.lastPlayer) && canPlay(ctx, db, ls.lastPlayer) {
		nowMs := s.Now().UnixMilli()
		recent := r != nil && r.posAt > 0 && nowMs-r.posAt <= LastPlayerSticky.Milliseconds()
		if recent || !canPlay(ctx, db, viewer) {
			devID := ls.lastPlayer
			devName := s.deviceName(ctx, db, devID)
			out.PlayTarget = &PlayTarget{DeviceID: &devID, DeviceName: &devName, Reason: "lastPlayer"}
		}
	}
	out.EndOfQueue = s.endOfQueueNext(ctx, db, user, r)
	if a := s.nowPlayingAlbum(ctx, db, user, r); a != "" {
		out.NowPlayingAlbumID = &a
	}
	return out
}

// PublishLive sends a full live.updated frame to user's devices.
func (s *Service) PublishLive(ctx context.Context, user string) {
	s.publishLive(ctx, user, true)
}

func (s *Service) publishLive(ctx context.Context, user string, withEntries bool) {
	if s.Push == nil || user == "" {
		return
	}
	mu := s.liveLock(user)
	mu.Lock()
	defer mu.Unlock()
	r, err := liveRow(ctx, s.St.R, user)
	if err != nil {
		return
	}
	l := s.liveView(ctx, s.St.R, user, "", r, withEntries)
	s.Push.Publish(user, "", "live.updated", LiveUpdatedData{
		LiveRevision: l.LiveRevision,
		ServerTime:   l.ServerTime,
		Live:         l,
	})
}

func (s *Service) liveLock(user string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.liveMu == nil {
		s.liveMu = map[string]*sync.Mutex{}
	}
	m := s.liveMu[user]
	if m == nil {
		m = &sync.Mutex{}
		s.liveMu[user] = m
	}
	return m
}

func (s *Service) presenceLog(device string, args ...any) {
	ctx := context.Background()
	if canPlay(ctx, s.St.R, device) {
		s.info("presence", append([]any{"device", s.deviceName(ctx, s.St.R, device),
			"client", s.deviceClient(ctx, s.St.R, device)}, args...)...)
	}
}

func (s *Service) setGrace(device string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.gone[device] = s.Now().UnixMilli()
	} else {
		delete(s.gone, device)
	}
}

func (s *Service) presenceChanged(user, device string, online, left bool) {
	if devkind.IsWeb(device) {
		s.PublishLive(context.Background(), user)
		return
	}
	if online != s.connected(device) {
		return
	}
	if online {
		s.presenceLog(device, "online", true)
		s.PublishLive(context.Background(), user)
		return
	}
	if left || s.PresenceGrace <= 0 {
		s.goneNow(context.Background(), user, device, left)
		return
	}
	s.mu.Lock()
	at, ok := s.gone[device]
	s.mu.Unlock()
	if !ok {
		return
	}
	time.AfterFunc(s.PresenceGrace, func() {
		s.mu.Lock()
		still := s.gone[device] == at
		if still {
			delete(s.gone, device)
		}
		s.mu.Unlock()
		if still && !s.connected(device) {
			s.presenceLog(device, "online", false)
			s.publishLive(context.Background(), user, false)
		}
	})
}

func (s *Service) info(msg string, args ...any) {
	if s.Log != nil {
		s.Log.Info(msg, args...)
	}
}

func (s *Service) NowChanged(ctx context.Context, user, album string) {
	if r, err := liveRow(ctx, s.St.R, user); err == nil && r != nil {
		if n := s.nowBlock(ctx, s.St.R, user, r.currentSong()); n != nil && n.AlbumID == album {
			s.publishLive(ctx, user, false)
		}
	}
}

func (s *Service) Present(device string) bool { return s.present(device) }

func (s *Service) SignedOut(ctx context.Context, user, device string) {
	s.mu.Lock()
	_, grace := s.gone[device]
	s.mu.Unlock()
	if grace && !s.connected(device) {
		s.goneNow(ctx, user, device, true)
	}
}

func (s *Service) goneNow(ctx context.Context, user, device string, left bool) {
	s.mu.Lock()
	delete(s.gone, device)
	s.mu.Unlock()
	if left {
		s.presenceLog(device, "online", false, "left", true)
		_ = s.ReleaseDevice(ctx, device)
	} else {
		s.presenceLog(device, "online", false)
	}
	s.publishLive(ctx, user, false)
}
