package playback

import (
	"context"
	"database/sql"
	"errors"
	"segno/internal/devkind"
	"sync"
	"time"

	"segno/internal/catalog"
)

// The live view (contract §7.9.3, §7.9.4, §7.9.7): one live queue per user, the user's devices with presence, and where Play
// goes. The live queue, the last player and when it paused are persisted in live_state, written in the
// same transaction as the queue write that changes them.

// LiveDevice is one entry of the output menu.
type LiveDevice struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	Platform   string `json:"platform"`
	App        string `json:"app"`     // the client app's id ("segno-android", "segno-macos")
	AppName    string `json:"appName"` // its display name ("Segno for Android"), for the output menu's sub line; "" = not reported
	Kind       string `json:"kind"`    // phone, tablet, laptop, desktop, car, web or other: the icon (internal/devkind)
	Online     bool   `json:"online"`
	IsHolder   bool   `json:"isHolder"`
	CanPlay    bool   `json:"canPlay"` // the device reported player=1; false: listed, never a play target (§7.9.17)
	LastSeenAt string `json:"lastSeenAt"`
}

// PlayTarget is where Play goes now: reason "lastPlayer" names a device, "here" (ids null) means whoever presses Play.
type PlayTarget struct {
	DeviceID   *string `json:"deviceId"`
	DeviceName *string `json:"deviceName"`
	Reason     string  `json:"reason"`
}

// Live is GET /live and the live.updated event.
type Live struct {
	LiveQueueID        *string      `json:"liveQueueId"`
	Queue              *Queue       `json:"queue"`
	Devices            []LiveDevice `json:"devices"`
	PlayTarget         *PlayTarget  `json:"playTarget"`
	ResumeWindowEndsAt *string      `json:"resumeWindowEndsAt"`
	LastPlayer         *LastPlayer  `json:"lastPlayer"`        // the device that played the live queue last, also when offline
	EndOfQueue         *EndOfQueue  `json:"endOfQueue"`        // the station that follows the live queue (BP-CONN-16), or null
	NowPlayingAlbumID  *string      `json:"nowPlayingAlbumId"` // the album now playing (BP-CONN-22), or null
}

// LastPlayer is the last player for display (BP-CONN-17): its presence and what it is doing since when. The Play rule
// does not read it.
type LastPlayer struct {
	DeviceID   string `json:"deviceId"`
	DeviceName string `json:"deviceName"`
	Platform   string `json:"platform"`
	Kind       string `json:"kind"` // the device's kind (internal/devkind): the icon to show
	Online     bool   `json:"online"`
	State      string `json:"state"` // playing | paused | dropped (Segno ended its lease while the queue played)
	Since      string `json:"since"`
}

// EndOfQueue is the station Segno switches to when the live queue runs out (BP-CONN-16).
type EndOfQueue struct {
	StationID string `json:"stationId"`
	Name      string `json:"name"`
}

// liveState is a user's live_state row. lastPlayer and pausedAt are the Play rule's (the resume window starts at
// pausedAt); playerState and playerSince are the display's (BP-CONN-17), written in the same place.
type liveState struct {
	queueID     string
	lastPlayer  string
	pausedAt    sql.NullInt64
	playerState string
	playerSince sql.NullInt64
}

func getLiveState(ctx context.Context, db q, user string) liveState {
	var ls liveState
	var qid, lp, ps sql.NullString
	db.QueryRowContext(ctx, "SELECT queue_id, last_player, paused_at, player_state, player_since FROM live_state WHERE user_id = ?", user).
		Scan(&qid, &lp, &ls.pausedAt, &ps, &ls.playerSince)
	ls.queueID, ls.lastPlayer, ls.playerState = qid.String, lp.String, ps.String
	return ls
}

// setLive makes queue the user's live queue (load, new, switch, a grant; contract §7.9.4).
func setLive(ctx context.Context, tx *sql.Tx, user, queue string, now int64) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO live_state(user_id, queue_id, set_at) VALUES(?, ?, ?) "+
		"ON CONFLICT(user_id) DO UPDATE SET queue_id = excluded.queue_id, set_at = excluded.set_at", user, queue, now)
	return err
}

// liveRow is the user's live queue: the stored one, else the newest queue; nil when the user has none.
func liveRow(ctx context.Context, db q, user string) (*row, error) {
	if ls := getLiveState(ctx, db, user); ls.queueID != "" {
		r, err := load(ctx, db, user, ls.queueID)
		if err == nil || !errors.Is(err, ErrNotFound) {
			return r, err
		}
	}
	r, err := scanRow(db.QueryRowContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ? ORDER BY lease_id IS NOT NULL DESC, "+
		"coalesce(played_at, updated_at) DESC, id LIMIT 1", user))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

// persist saves r and keeps live_state in step when r is the live queue: a playing holder is the last player
// (pausedAt cleared, shown playing); a live queue that stops playing records pausedAt for its last player (the resume
// window), shown paused (markDropped turns that into dropped). A finished or empty live queue clears the display only.
func (s *Service) persist(ctx context.Context, tx *sql.Tx, r *row, read, now int64, ev *events) error {
	if err := save(tx, r, read); err != nil {
		return err
	}
	live, err := liveRow(ctx, tx, r.user)
	if err != nil || live == nil || live.id != r.id {
		return err
	}
	ev.live(r.user)
	ls := getLiveState(ctx, tx, r.user)
	switch {
	case r.leased() && r.state == "playing":
		if ls.lastPlayer != r.holder() || ls.pausedAt.Valid || ls.playerState != "playing" {
			if err := setPlayer(ctx, tx, r.user, r.holder(), nil, "playing", now); err != nil {
				return err
			}
		}
	case ls.lastPlayer != "" && !ls.pausedAt.Valid:
		if err := setPlayer(ctx, tx, r.user, ls.lastPlayer, &now, "paused", now); err != nil {
			return err
		}
		if ls.playerState == "" { // cleared (the playing live queue was deleted): stays hidden until a device plays
			if err := clearDisplay(ctx, tx, r.user); err != nil {
				return err
			}
		}
		user, at := r.user, now
		ev.then(func(context.Context) { s.scheduleWindow(user, at) })
	}
	if r.finished || len(r.items) == 0 {
		return clearDisplay(ctx, tx, r.user)
	}
	return nil
}

// markDropped shows device as dropped since now (BP-CONN-17) when queue is the live queue and device its last player:
// Segno ended its lease while the queue played (expiry) or it never answered a routed start. Display only: the
// rule's last_player and paused_at are left alone.
func markDropped(ctx context.Context, tx *sql.Tx, user, device, queue string, now int64) error {
	if live, err := liveRow(ctx, tx, user); err != nil || live == nil || live.id != queue {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE live_state SET player_state = 'dropped', player_since = ? "+
		"WHERE user_id = ? AND last_player = ?", now, user, device)
	return err
}

// clearDisplay hides lastPlayer (BP-CONN-17: the live queue finished, was cleared or deleted) until someone plays.
// The rule's last_player and paused_at are left alone.
func clearDisplay(ctx context.Context, tx *sql.Tx, user string) error {
	_, err := tx.ExecContext(ctx, "UPDATE live_state SET player_state = NULL, player_since = NULL WHERE user_id = ?", user)
	return err
}

// shownState is the display state of lp for the live queue r: the stored one, corrected by the lease as it is now, so
// the view never says playing while lp does not hold a playing lease, nor dropped while lp holds the lease again. A
// corrected since is r's last position write, a best guess (r may be a queue lp never played: a web load, old rows).
func shownState(ls liveState, r *row) (string, int64) {
	st, since := ls.playerState, ls.playerSince.Int64
	holds := r.leased() && r.holder() == ls.lastPlayer
	switch {
	case holds && r.state == "playing" && st != "playing":
		return "playing", r.posAt
	case holds && r.state != "playing" && st != "paused":
		return "paused", r.posAt
	case !holds && st == "playing":
		return "paused", r.posAt
	}
	return st, since
}

// setPlayer stores the last player: pausedAt for the Play rule (nil = playing), state and since for the display.
func setPlayer(ctx context.Context, tx *sql.Tx, user, device string, pausedAt *int64, state string, since int64) error {
	var p any
	if pausedAt != nil {
		p = *pausedAt
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO live_state(user_id, set_at, last_player, paused_at, player_state, player_since) "+
		"VALUES(?, 0, ?, ?, ?, ?) ON CONFLICT(user_id) DO UPDATE SET last_player = excluded.last_player, "+
		"paused_at = excluded.paused_at, player_state = excluded.player_state, player_since = excluded.player_since",
		user, device, p, state, since)
	return err
}

// canPlay reports whether device plays audio: it reported player=1 in Segno-Device (contract §7.9.17). The web page,
// scripts and devices that never reported it do not; Segno never routes, transfers or answers play_here to them.
func canPlay(ctx context.Context, db q, device string) bool {
	var cp bool
	db.QueryRowContext(ctx, "SELECT can_play FROM devices WHERE id = ?", device).Scan(&cp)
	return cp
}

// connected reports whether device has an open push connection now (presence tracking only).
func (s *Service) connected(device string) bool {
	return device != "" && s.Push != nil && s.Push.Online(device)
}

// present is the one presence rule (§7.9.7, BP-CONN-37): an open push connection, or one that ended less than
// PresenceGrace ago, unless it ended with an app quit or a sign-out.
// The live view shows it as online and every routed command uses it; a command sent inside the grace reaches the device
// from the event window when it reconnects (§11.1), or answers no_answer.
func (s *Service) present(device string) bool {
	if s.connected(device) {
		return true
	}
	s.mu.Lock()
	at, ok := s.gone[device]
	s.mu.Unlock()
	return ok && s.Now().UnixMilli()-at < s.PresenceGrace.Milliseconds()
}

// playTarget is the device Play goes to (contract §7.9.7): the last player while it is online and playing, or paused less
// than ResumeWindow ago; "" = the presser. ends is the window's end while it is paused inside it. anyWindow ignores
// the window (a presser that cannot play).
func (s *Service) playTarget(ctx context.Context, db q, user string, r *row, now int64, anyWindow bool) (string, *int64) {
	ls := getLiveState(ctx, db, user)
	lp := ls.lastPlayer
	if lp == "" || !s.present(lp) || !canPlay(ctx, db, lp) {
		return "", nil
	}
	if r != nil && r.leased() && r.holder() == lp { // the holder keeps Play in every state of its lease
		if ls.pausedAt.Valid && r.state != "playing" {
			if ends := ls.pausedAt.Int64 + s.ResumeWindow.Milliseconds(); now < ends {
				return lp, &ends
			}
		}
		return lp, nil
	}
	if anyWindow {
		return lp, nil
	}
	if !ls.pausedAt.Valid {
		return "", nil
	}
	ends := ls.pausedAt.Int64 + s.ResumeWindow.Milliseconds()
	if now >= ends {
		return "", nil
	}
	return lp, &ends
}

// devices lists the user's signed-in devices that can play, most recently seen first (the output menu).
func (s *Service) devices(ctx context.Context, db q, user, holder string) []LiveDevice {
	out := []LiveDevice{}
	rows, err := db.QueryContext(ctx, "SELECT id, name, platform, app, app_name, last_seen_at, kind_reported, can_play FROM devices "+
		"WHERE user_id = ? AND token_hash IS NOT NULL AND "+devkind.NotWebSQL("id")+" ORDER BY last_seen_at DESC, id", user)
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

// Live is GET /live for viewer (leaseId only for the holder).
func (s *Service) Live(ctx context.Context, user, viewer string) (*Live, error) {
	r, err := liveRow(ctx, s.St.R, user)
	if err != nil {
		return nil, err
	}
	return s.liveView(ctx, s.St.R, user, viewer, r), nil
}

func (s *Service) liveView(ctx context.Context, db q, user, viewer string, r *row) *Live {
	out := &Live{PlayTarget: &PlayTarget{Reason: "here"}}
	holder := ""
	if r != nil {
		id := r.id
		out.LiveQueueID = &id
		out.Queue = s.render(ctx, db, r, viewer, true)
		holder = r.holder()
	}
	out.Devices = s.devices(ctx, db, user, holder)
	// The display's last player (BP-CONN-17): gone once the live queue is finished or cleared; the rule's is not.
	if ls := getLiveState(ctx, db, user); ls.lastPlayer != "" && ls.playerState != "" && r != nil && !r.finished && len(r.items) > 0 {
		st, since := shownState(ls, r)
		lp := &LastPlayer{DeviceID: ls.lastPlayer, Online: s.present(ls.lastPlayer), State: st, Since: catalog.FormatTime(since)}
		d := lookupDevice(ctx, db, ls.lastPlayer)
		lp.DeviceName, lp.Platform, lp.Kind = d.Name, d.Platform, d.Kind
		out.LastPlayer = lp
	}
	out.EndOfQueue = s.endOfQueueNext(ctx, db, user, r)
	if a := s.nowPlayingAlbum(ctx, db, user, r); a != "" {
		out.NowPlayingAlbumID = &a
	}
	if dev, ends := s.playTarget(ctx, db, user, r, s.Now().UnixMilli(), false); dev != "" {
		name := s.deviceName(ctx, db, dev)
		out.PlayTarget = &PlayTarget{DeviceID: &dev, DeviceName: &name, Reason: "lastPlayer"}
		if ends != nil {
			t := catalog.FormatTime(*ends)
			out.ResumeWindowEndsAt = &t
		}
	}
	return out
}

// PublishLive sends live.updated to the user's devices and logs a change of the live queue or the play target.
func (s *Service) PublishLive(ctx context.Context, user string) {
	if s.Push == nil || user == "" {
		return
	}
	// One publish per user at a time: reading the view and sending it are one step, so a newer view never
	// goes out before an older one that was read first.
	mu := s.liveLock(user)
	mu.Lock()
	defer mu.Unlock()
	l, err := s.Live(ctx, user, "")
	if err != nil {
		return
	}
	s.Push.Publish(user, "", "live.updated", l)
	id, target := "", "here"
	if l.LiveQueueID != nil {
		id = *l.LiveQueueID
	}
	if l.PlayTarget.DeviceName != nil {
		target = *l.PlayTarget.DeviceName
	}
	s.mu.Lock()
	if s.lastLive == nil {
		s.lastLive = map[string][2]string{}
	}
	old := s.lastLive[user]
	s.lastLive[user] = [2]string{id, target}
	s.mu.Unlock()
	if old[0] != id {
		s.info("live queue changed", "user", user, "from", old[0], "to", id)
	}
	if old[1] != target {
		s.info("play target changed", "user", user, "from", old[1], "to", target)
	}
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

// presenceLog logs a player's presence change (the web page's tabs and scripts are left out).
func (s *Service) presenceLog(device string, args ...any) {
	ctx := context.Background()
	if canPlay(ctx, s.St.R, device) {
		s.info("presence", append([]any{"device", s.deviceName(ctx, s.St.R, device),
			"client", s.deviceClient(ctx, s.St.R, device)},
			args...)...)
	}
}

// setGrace starts device's presence grace as its push connection ends (on) or ends it as a new one opens. The push hub
// calls it under its lock in the same step, so it must not call the hub.
func (s *Service) setGrace(device string, on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if on {
		s.gone[device] = s.Now().UnixMilli()
	} else {
		delete(s.gone, device)
	}
}

// presenceChanged is the push hub's connect/disconnect hook: a new connection (online) gets the live view right after
// hello, and every viewer sees the device come or go. A connection that ends (setGrace has started the grace) is
// published only when the device is still away after PresenceGrace; one that ends with an app quit or a sign-out (left)
// is published at once (§7.9.7, BP-CONN-37).
func (s *Service) presenceChanged(user, device string, online, left bool) {
	if devkind.IsWeb(device) {
		// The web page's tabs are never a device's presence: nothing to wait out, and the new connection gets the live
		// view right after hello (api-v1 §7.9.3, §7.9.14).
		s.PublishLive(context.Background(), user)
		return
	}
	if online != s.connected(device) {
		return // a newer connection or end of the device has come since; it reports itself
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
	if !ok { // a sign-out has ended the grace already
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
			s.PublishLive(context.Background(), user)
		}
	})
}

// scheduleWindow sends live.updated when the resume window that started at pausedAt ends (contract §7.9.3).
func (s *Service) scheduleWindow(user string, pausedAt int64) {
	at := time.UnixMilli(pausedAt + s.ResumeWindow.Milliseconds())
	d := at.Sub(s.Now()) + 50*time.Millisecond
	if d < 0 {
		return
	}
	s.mu.Lock()
	if t := s.windows[user]; t != nil {
		t.Stop()
	}
	s.windows[user] = time.AfterFunc(d, func() {
		ctx := context.Background()
		ls := getLiveState(ctx, s.St.R, user)
		if ls.pausedAt.Valid && ls.pausedAt.Int64 == pausedAt {
			s.PublishLive(ctx, user)
			if r, err := liveRow(ctx, s.St.R, user); err == nil && r != nil && !r.finished {
				s.nudgeResume(ctx, user, runAlbum(ctx, s.St.R, r)) // abandoned now: back in Continue (BP-CONN-22)
			}
		}
	})
	s.mu.Unlock()
}

// restoreWindows re-arms the window timers after a restart.
func (s *Service) restoreWindows(ctx context.Context) error {
	rows, err := s.St.R.QueryContext(ctx, "SELECT user_id, paused_at FROM live_state WHERE paused_at IS NOT NULL AND paused_at > ?",
		s.Now().Add(-s.ResumeWindow).UnixMilli())
	if err != nil {
		return err
	}
	type w struct {
		user string
		at   int64
	}
	var list []w
	for rows.Next() {
		var x w
		if rows.Scan(&x.user, &x.at) == nil {
			list = append(list, x)
		}
	}
	rows.Close()
	for _, x := range list {
		s.scheduleWindow(x.user, x.at)
	}
	return rows.Err()
}

func (s *Service) info(msg string, args ...any) {
	if s.Log != nil {
		s.Log.Info(msg, args...)
	}
}

// logQueue is the info line of a queue event (BP-CONN-21).
func (s *Service) logQueue(ctx context.Context, db q, typ string, qu *Queue) {
	if s.Log == nil {
		return
	}
	holder, by, client := "", "", ""
	if qu.Lease != nil {
		holder = qu.Lease.DeviceName
	}
	if qu.UpdatedBy != nil {
		by, client = qu.UpdatedBy.DeviceName, s.deviceClient(ctx, db, qu.UpdatedBy.DeviceID)
	}
	changed := qu.ItemsChanged != nil && *qu.ItemsChanged
	s.Log.Info(typ, "queue", qu.ID, "version", qu.Version, "items", qu.ItemCount, "index", qu.CurrentIndex,
		"state", qu.State, "positionMs", qu.PositionMs, "updatedBy", by, "client", client, "holder", holder, "itemsChanged", changed)
}

// NowChanged sends live.updated to user when the current item of their live queue is a song of album (their rating
// changed the now block; contract §7.9.10).
func (s *Service) NowChanged(ctx context.Context, user, album string) {
	if r, err := liveRow(ctx, s.St.R, user); err == nil && r != nil {
		if n := s.nowBlock(ctx, s.St.R, user, r.currentSong()); n != nil && n.AlbumID == album {
			s.PublishLive(ctx, user)
		}
	}
}

// Present is the presence rule for other packages (the Device object's online, §3.4).
func (s *Service) Present(device string) bool { return s.present(device) }

// SignedOut ends the presence grace of user's device at once (logout, a new login, device revoke; §7.9.7,
// BP-CONN-37), for a device whose push connection had already ended when it signed out. An open connection ends
// through the hub's Disconnect instead.
func (s *Service) SignedOut(ctx context.Context, user, device string) {
	s.mu.Lock()
	_, grace := s.gone[device]
	s.mu.Unlock()
	if grace && !s.connected(device) {
		s.goneNow(ctx, user, device, true)
	}
}

// goneNow publishes device as offline without waiting out the grace; a grace still running from an earlier drop ends
// too. left: an app quit or a sign-out (§7.9.7).
func (s *Service) goneNow(ctx context.Context, user, device string, left bool) {
	s.mu.Lock()
	delete(s.gone, device)
	s.mu.Unlock()
	if left {
		s.presenceLog(device, "online", false, "left", true)
	} else {
		s.presenceLog(device, "online", false)
	}
	s.PublishLive(ctx, user)
}
