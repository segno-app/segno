// Package playback holds queues, leases, playback writes and Segno Connect (contract §7, ADR-06, BP-Q-*, BP-LEASE-*,
// BP-CONN-*). Correctness comes from the database: every write runs in one write transaction
// that checks the version it is based on; the in-memory part (expiry timer, command results, play tracking) only adds
// timing.
package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"segno/internal/catalog"
	"segno/internal/devkind"
	"segno/internal/library"
	"segno/internal/store"
)

// Limits and timings (contract §7.8, §8, §7.9.1, §7.9.4); constants (REQ-OPS-01). ResultWait is published in
// GET /server connect as resultTimeoutMs (contract §3.6).
const (
	MaxItems = 10000
	maxName  = 100 // characters of a queue's name
	// LeaseTTL: a lease lasts this long after the holder's last write and expires exactly at expiresAt (BP-CONN-10):
	// two heartbeat intervals plus 10 s, so one lost heartbeat never stops an online holder.
	LeaseTTL      = 70 * time.Second
	LeaseRenew    = 30 * time.Second // the holder heartbeats this often while it plays (renewMs)
	CommandTTL    = 5 * time.Second  // a queue.command is valid this long (expiresAt)
	FinishedTTL   = 2 * 24 * time.Hour
	IdleTTL       = 14 * 24 * time.Hour
	AlbumPointTTL = 14 * 24 * time.Hour // an album resume point not written for this long expires (BP-CONN-32)
	QueueKeep     = 200                 // non-station queues kept per user: a safety net against a looping client (BP-Q-02)
)

// ResultWait is how long Segno waits for a command's Segno-Command answer before no_answer (and, for a routed start,
// before taking the lease back): 1 s past CommandTTL, so a command acted on just before it expires still answers in
// time. Published as resultTimeoutMs (§3.6).
const ResultWait = CommandTTL + time.Second

// Notifier is the push hub as the queues see it.
type Notifier interface {
	Publish(user, device, typ string, data any)
	Online(device string) bool
}

// Service owns the queues table and the live state.
type Service struct {
	St           *store.Store
	Now          func() time.Time
	Push         Notifier         // nil: no events (tests)
	Cat          *catalog.Catalog // now blocks, resume targets, station albums; nil in some tests
	Log          *slog.Logger
	ResumeWindow time.Duration // a paused last player keeps Play this long (contract §7.9.7; config resume_window_minutes)

	mu       sync.Mutex
	pubMu    sync.Mutex // a write and the publishing of its events, in commit order (write)
	trackMu  sync.Mutex // serializes afterHolderWrite (track.go)
	refillMu sync.Mutex // one station refill at a time, from its check to its write (station.go)
	wake     chan struct{}
	lastLive map[string][2]string       // user → {live queue, play target} last logged
	liveMu   map[string]*sync.Mutex     // one live.updated publish per user at a time
	pending  map[cmdKey]*pendingCommand // user + commandId → result wait (results.go)
	answered map[cmdKey]*pendingCommand // results of the last resultTimeout, for a WaitCommand that comes late
	repeats  map[repeatKey]*repeatable  // requests with a commandId, for a repeat (repeat.go)
	tracks   map[string]*tracker        // queue id → play tracking (track.go)
	listened map[string]string          // queue id → the album whose listen its current run counted (track.go, BP-CONN-22)
	windows  map[string]*time.Timer     // user → resume-window end timer (live.go)
	gone     map[string]int64           // device → when its push connection ended (presence grace, live.go)
	expired  map[string]expiredLease    // queue id → the lease that ran out (re-granted on the holder's return, BP-CONN-10)
	handoffs map[string]*handoff        // queue id → transfer waiting for its target (transfer.go)
	eoqMu    sync.Mutex                 // guards eoq; taken alone (the live view reads it)
	eoq      map[string]string          // user → finished queue whose end-of-queue switch is under way (BP-CONN-19)

	// PresenceGrace: a device whose push connection ended less than this ago still counts as online in the live view
	// (play target, device list), and its going offline is published only once the grace has passed: a reconnect
	// does not flip the play target to "here" and back. An app quit or a sign-out ends presence at once (§7.9.7).
	PresenceGrace time.Duration
}

// NewService returns a service; call Start before serving and Run for the expiry timer.
func NewService(st *store.Store, push Notifier, log *slog.Logger) *Service {
	s := &Service{St: st, Now: time.Now, Push: push, Log: log, ResumeWindow: 10 * time.Minute,
		wake: make(chan struct{}, 1), pending: map[cmdKey]*pendingCommand{}, repeats: map[repeatKey]*repeatable{}, tracks: map[string]*tracker{},
		listened: map[string]string{},
		windows:  map[string]*time.Timer{}, gone: map[string]int64{}, eoq: map[string]string{}, PresenceGrace: 5 * time.Second}
	if h, ok := push.(interface {
		SetPresence(changed func(user, device string, online, left bool), grace func(device string, on bool))
	}); ok {
		h.SetPresence(s.presenceChanged, s.setGrace)
	}
	if h, ok := push.(interface {
		SetDescribe(func(string) (string, string))
	}); ok {
		h.SetDescribe(func(device string) (string, string) {
			ctx := context.Background()
			return s.deviceName(ctx, s.St.R, device), s.deviceClient(ctx, s.St.R, device)
		})
	}
	return s
}

// Errors of queue operations; the HTTP layer maps them to problems (contract §2.3).
var (
	ErrNotFound     = errors.New("not found")
	ErrPrecondition = errors.New("precondition required") // 428: Segno-Lease missing
	ErrTooManyItems = errors.New("too many items")        // 413, limit queueItems
)

// ErrBadParam is 400 invalid_request.
type ErrBadParam struct{ Field, Reason string }

func (e *ErrBadParam) Error() string { return e.Field + ": " + e.Reason }

// ErrCode is a problem with its own code: empty_queue, end_of_queue, no_player, device_offline, single_release,
// cannot_play, not_station (status 400 or 409). Devices is set for no_player and device_offline.
type ErrCode struct {
	Status  int
	Code    string
	Title   string
	Devices []LiveDevice
}

func (e *ErrCode) Error() string { return e.Code }

// ErrUnknownItems is 422 unknown_items.
type ErrUnknownItems struct{ IDs []string }

func (e *ErrUnknownItems) Error() string { return fmt.Sprintf("unknown items %v", e.IDs) }

// ErrConflict is a 409: version_conflict and index_mismatch carry Current; lease_lost carries Lease (nil = no lease).
type ErrConflict struct {
	Code    string
	Current *Queue
	Lease   *Lease
}

func (e *ErrConflict) Error() string { return e.Code }

// Queue is the contract's Queue object (§7.1, §7.9.3); a QueueSummary when Items is nil. ItemsChanged only in
// queue.updated.
type Queue struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Items         *[]string          `json:"items,omitempty"`
	AlbumIDs      *[]*string         `json:"albumIds,omitempty"` // parallel to items: the song's album, null when missing (contract §7.9.15)
	ItemCount     int                `json:"itemCount"`
	CurrentIndex  int                `json:"currentIndex"`
	CurrentSongID *string            `json:"currentSongId"`
	PositionMs    int64              `json:"positionMs"`
	PositionAt    string             `json:"positionAt"`
	PositionMsAt  int64              `json:"positionMsAt"` // positionMs extrapolated to the render time (contract §7.9.2)
	State         string             `json:"state"`
	Finished      bool               `json:"finished"`
	Version       int64              `json:"version"`
	UpdatedAt     string             `json:"updatedAt"`
	UpdatedBy     *catalog.DeviceRef `json:"updatedBy"`
	PlayedAt      *string            `json:"playedAt"`
	PlayedBy      *PlayerRef         `json:"playedBy"` // with the device's kind (BP-CONN-26)
	Lease         *Lease             `json:"lease"`
	CreatedAt     string             `json:"createdAt"`
	CreatedBy     *catalog.DeviceRef `json:"createdBy"`
	Station       string             `json:"station,omitempty"`    // the station of a DJ queue (§10.1); absent = a plain queue
	PlaylistID    string             `json:"playlistId,omitempty"` // the playlist the queue was loaded from (BP-Q-04, §7.1)
	Shuffle       bool               `json:"shuffle"`
	Repeat        string             `json:"repeat"` // off | all | one
	Now           *NowBlock          `json:"now"`    // items[currentIndex]; null when empty
	ItemsChanged  *bool              `json:"itemsChanged,omitempty"`
}

// Lease is the contract's Lease object; LeaseID is shown only to its holder, where Segno grants it (contract §7.9.4).
type Lease struct {
	LeaseID    *string `json:"leaseId"`
	DeviceID   string  `json:"deviceId"`
	DeviceName string  `json:"deviceName"`
	GrantedAt  string  `json:"grantedAt"`
	ExpiresAt  string  `json:"expiresAt"`
	RenewMs    int64   `json:"renewMs"`
}

// NowBlock is what a live view needs for the current item (contract §7.9.3); user data is read at render time.
type NowBlock struct {
	SongID         string         `json:"songId"`
	Title          string         `json:"title"`
	ArtistName     string         `json:"artistName"`
	ArtistID       *string        `json:"artistId"` // the song's first artist
	Year           *int           `json:"year"`
	AlbumID        string         `json:"albumId"`
	AlbumName      string         `json:"albumName"`
	Cover          *catalog.Cover `json:"cover"`
	DurationMs     int64          `json:"durationMs"`
	AlbumRating    int            `json:"albumRating"`
	AlbumStarredAt *string        `json:"albumStarredAt"`
	SongRating     int            `json:"songRating"`
	SongStarredAt  *string        `json:"songStarredAt"`
}

// row is one queues row.
type row struct {
	id, user, name string
	items          []string
	idx            int
	pos, posAt     int64
	state          string
	finished       bool
	version        int64
	updatedAt      int64
	updatedBy      sql.NullString
	createdAt      int64
	createdBy      sql.NullString
	leaseID        sql.NullString
	leaseDev       sql.NullString
	leaseGranted   sql.NullInt64
	leaseExpires   sql.NullInt64
	station        sql.NullString
	playlist       sql.NullString // the playlist load took the songs from (BP-Q-04)
	album          sql.NullString // the album load took the songs from (BP-Q-05)
	playedAt       sql.NullInt64
	playedBy       sql.NullString
	ranks          []int64 // shuffle on: original-order rank per item; nil = shuffle off
	repeat         string
}

const rowCols = "id, user_id, name, items, current_index, position_ms, position_at, state, finished, version, " +
	"updated_at, updated_by, created_at, created_by, lease_id, lease_device, lease_granted_at, lease_expires_at, station, " +
	"played_at, played_by, shuffle_ranks, repeat_mode, playlist_id, album_id"

type scanner interface{ Scan(...any) error }

func scanRow(s scanner) (*row, error) {
	r := &row{}
	var items string
	var ranks sql.NullString
	if err := s.Scan(&r.id, &r.user, &r.name, &items, &r.idx, &r.pos, &r.posAt, &r.state, &r.finished, &r.version,
		&r.updatedAt, &r.updatedBy, &r.createdAt, &r.createdBy, &r.leaseID, &r.leaseDev, &r.leaseGranted,
		&r.leaseExpires, &r.station, &r.playedAt, &r.playedBy, &ranks, &r.repeat, &r.playlist, &r.album); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(items), &r.items); err != nil {
		return nil, err
	}
	if ranks.Valid {
		if err := json.Unmarshal([]byte(ranks.String), &r.ranks); err != nil || len(r.ranks) != len(r.items) {
			r.ranks = nil // a broken rank list turns shuffle off rather than failing the queue
		}
	}
	return r, nil
}

func scanRows(rows *sql.Rows, err error) ([]*row, error) {
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var list []*row
	for rows.Next() {
		r, err := scanRow(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, r)
	}
	return list, rows.Err()
}

type q interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func load(ctx context.Context, db q, user, id string) (*row, error) {
	r, err := scanRow(db.QueryRowContext(ctx, "SELECT "+rowCols+" FROM queues WHERE id = ? AND user_id = ?", id, user))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// save writes r back; the version it was read at is checked again, so two writes can never both succeed (BP-Q-01).
func save(tx *sql.Tx, r *row, readVersion int64) error {
	items, _ := json.Marshal(r.items)
	var ranks any
	if r.ranks != nil {
		b, _ := json.Marshal(r.ranks)
		ranks = string(b)
	}
	if r.repeat == "" {
		r.repeat = "off"
	}
	res, err := tx.Exec("UPDATE queues SET name = ?, items = ?, current_index = ?, position_ms = ?, position_at = ?, "+
		"state = ?, finished = ?, version = ?, updated_at = ?, updated_by = ?, lease_id = ?, lease_device = ?, "+
		"lease_granted_at = ?, lease_expires_at = ?, station = ?, played_at = ?, played_by = ?, shuffle_ranks = ?, "+
		"repeat_mode = ?, playlist_id = ?, album_id = ? WHERE id = ? AND version = ?",
		r.name, string(items), r.idx, r.pos, r.posAt, r.state, r.finished, r.version, r.updatedAt, r.updatedBy, r.leaseID,
		r.leaseDev, r.leaseGranted, r.leaseExpires, r.station, r.playedAt, r.playedBy, ranks, r.repeat, r.playlist,
		r.album, r.id, readVersion)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("queue %s: version %d changed under the write transaction", r.id, readVersion)
	}
	return nil
}

// insert writes a new row (version 1).
func insert(tx *sql.Tx, r *row) error {
	items, _ := json.Marshal(r.items)
	var ranks any
	if r.ranks != nil {
		b, _ := json.Marshal(r.ranks)
		ranks = string(b)
	}
	if r.repeat == "" {
		r.repeat = "off"
	}
	_, err := tx.Exec("INSERT INTO queues("+rowCols+") VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		r.id, r.user, r.name, string(items), r.idx, r.pos, r.posAt, r.state, r.finished, r.version, r.updatedAt, r.updatedBy,
		r.createdAt, r.createdBy, r.leaseID, r.leaseDev, r.leaseGranted, r.leaseExpires, r.station, r.playedAt, r.playedBy,
		ranks, r.repeat, r.playlist, r.album)
	return err
}

func (r *row) leased() bool { return r.leaseID.Valid }

func (r *row) holder() string { return r.leaseDev.String }

func (r *row) clearLease() {
	r.leaseID, r.leaseDev, r.leaseGranted, r.leaseExpires = sql.NullString{}, sql.NullString{}, sql.NullInt64{}, sql.NullInt64{}
}

func (r *row) currentSong() string {
	if r.idx >= 0 && r.idx < len(r.items) {
		return r.items[r.idx]
	}
	return ""
}

// stationID is the station of a DJ queue; "" for a plain queue (refill, Skip Album, Dislike).
func (r *row) stationID() string {
	return r.station.String
}

// played records a playback write by the lease holder (§7.1 playedAt/playedBy).
func (r *row) played(device string, now int64) {
	r.playedAt = sql.NullInt64{Int64: now, Valid: true}
	r.playedBy = sql.NullString{String: device, Valid: true}
}

// renew moves the lease expiry to now + LeaseTTL (every accepted holder write; contract §7.9.4: no TTL wishes).
func (r *row) renew(now int64) {
	r.leaseExpires = sql.NullInt64{Int64: now + LeaseTTL.Milliseconds(), Valid: true}
}

// byDevice records a write by a device (contract §7.3: updatedAt/updatedBy change only then).
func (r *row) byDevice(device string, now int64) {
	r.version++
	r.updatedAt = now
	r.updatedBy = sql.NullString{String: device, Valid: true}
}

func duration(ctx context.Context, db q, song string) int64 {
	var d int64
	db.QueryRowContext(ctx, "SELECT duration_ms FROM songs WHERE id = ?", song).Scan(&d)
	return d
}

// livePos is the extrapolated position at now (§7.1), capped at the current song's duration.
func (r *row) livePos(ctx context.Context, db q, now int64) int64 {
	p := r.pos
	if r.state == "playing" {
		p += max(now-r.posAt, 0)
	}
	return clampPos(ctx, db, r.currentSong(), p)
}

func clampPos(ctx context.Context, db q, song string, p int64) int64 {
	if p < 0 {
		return 0
	}
	if d := duration(ctx, db, song); d > 0 && p > d {
		return d
	}
	return p
}

// render builds the Queue for viewer (leaseId only for the holder; viewer "" = nobody, for events).
func (s *Service) render(ctx context.Context, db q, r *row, viewer string, withItems bool) *Queue {
	devs := map[string]storedDevice{} // one lookup per device id
	for _, d := range []sql.NullString{r.updatedBy, r.createdBy, r.leaseDev, r.playedBy} {
		if _, ok := devs[d.String]; d.Valid && !ok {
			devs[d.String] = lookupDevice(ctx, db, d.String)
		}
	}
	ref := func(d sql.NullString) *catalog.DeviceRef {
		if !d.Valid {
			return nil
		}
		return &catalog.DeviceRef{DeviceID: d.String, DeviceName: devs[d.String].Name}
	}
	repeat := r.repeat
	if repeat == "" {
		repeat = "off"
	}
	out := &Queue{ID: r.id, Name: r.name, ItemCount: len(r.items), CurrentIndex: r.idx, PositionMs: r.pos,
		PositionAt: catalog.FormatTime(r.posAt), State: r.state, Finished: r.finished, Version: r.version,
		UpdatedAt: catalog.FormatTime(r.updatedAt), UpdatedBy: ref(r.updatedBy), CreatedAt: catalog.FormatTime(r.createdAt),
		CreatedBy: ref(r.createdBy), Station: r.station.String, PlaylistID: r.playlist.String, Shuffle: r.ranks != nil,
		Repeat: repeat}
	if r.playedBy.Valid {
		out.PlayedBy = devs[r.playedBy.String].ref(r.playedBy.String)
	}
	out.PositionMsAt = r.livePos(ctx, db, s.Now().UnixMilli())
	if r.playedAt.Valid {
		t := catalog.FormatTime(r.playedAt.Int64)
		out.PlayedAt = &t
	}
	if s := r.currentSong(); s != "" {
		out.CurrentSongID = &s
	}
	if withItems {
		items := append([]string{}, r.items...)
		out.Items = &items
		albums := albumIDs(ctx, db, r.items)
		out.AlbumIDs = &albums
	}
	if r.leased() {
		out.Lease = &Lease{DeviceID: r.leaseDev.String, DeviceName: devs[r.leaseDev.String].Name,
			GrantedAt: catalog.FormatTime(r.leaseGranted.Int64), ExpiresAt: catalog.FormatTime(r.leaseExpires.Int64),
			RenewMs: LeaseRenew.Milliseconds()}
		if viewer != "" && viewer == r.leaseDev.String {
			id := r.leaseID.String
			out.Lease.LeaseID = &id
		}
	}
	out.Now = s.nowBlock(ctx, db, r.user, r.currentSong())
	return out
}

// albumIDs maps items to their songs' albums (null for a song that is removed, hidden or unknown; contract §7.9.15).
func albumIDs(ctx context.Context, db q, items []string) []*string {
	out := make([]*string, len(items))
	if len(items) == 0 {
		return out
	}
	b, _ := json.Marshal(items)
	rows, err := db.QueryContext(ctx, "SELECT id, album_id FROM songs WHERE removed_at IS NULL AND id IN (SELECT value FROM json_each(?))",
		string(b))
	if err != nil {
		return out
	}
	m := map[string]string{}
	for rows.Next() {
		var id, al string
		if rows.Scan(&id, &al) == nil {
			m[id] = al
		}
	}
	rows.Close()
	for i, id := range items {
		if al, ok := m[id]; ok && strings.TrimSpace(al) != "" {
			v := al
			out[i] = &v
		}
	}
	return out
}

// nowBlock is the current song's display data, user's user data read now (contract §7.9.3).
func (s *Service) nowBlock(ctx context.Context, db q, user, song string) *NowBlock {
	if song == "" {
		return nil
	}
	n := &NowBlock{}
	var cid sql.NullString
	var cw, ch, ast, sst, year sql.NullInt64
	var artist sql.NullString
	err := db.QueryRowContext(ctx, "SELECT s.id, s.title, coalesce(json_extract(s.doc, '$.artistName'), ''), a.id, a.name, "+
		"c.id, c.width, c.height, s.duration_ms, coalesce(ua.rating, 0), ua.starred_at, coalesce(us.rating, 0), us.starred_at, s.year, "+
		"(SELECT sa.artist_id FROM song_artists sa WHERE sa.song_id = s.id AND sa.role = 0 ORDER BY sa.pos LIMIT 1) FROM songs s "+
		"JOIN albums a ON a.id = s.album_id LEFT JOIN covers c ON c.id = "+library.AlbumCover+catalog.UDJoin("albums", "ua", "a", user)+
		catalog.UDJoin("songs", "us", "s", user)+"WHERE s.id = ?", song).
		Scan(&n.SongID, &n.Title, &n.ArtistName, &n.AlbumID, &n.AlbumName, &cid, &cw, &ch, &n.DurationMs, &n.AlbumRating,
			&ast, &n.SongRating, &sst, &year, &artist)
	if err != nil {
		return nil
	}
	if cid.Valid {
		if s.Cat != nil {
			n.Cover = s.Cat.CoverObject(cid.String, cw.Int64, ch.Int64)
		} else {
			n.Cover = &catalog.Cover{ID: cid.String, ETag: catalog.CoverETag(cid.String), Sizes: []int{}}
			n.Cover.Original.Width, n.Cover.Original.Height = int(cw.Int64), int(ch.Int64)
		}
	}
	opt := func(v sql.NullInt64) *string {
		if !v.Valid {
			return nil
		}
		t := catalog.FormatTime(v.Int64)
		return &t
	}
	n.AlbumStarredAt, n.SongStarredAt = opt(ast), opt(sst)
	if year.Valid {
		y := int(year.Int64)
		n.Year = &y
	}
	if artist.Valid {
		n.ArtistID = &artist.String
	}
	return n
}

// events collects what one write transaction publishes after its commit: the events, the users whose live view
// changed (one live.updated each), and work that needs its own transaction (resume points, plays, station refill).
type events struct {
	list      []func(Notifier)
	users     map[string]bool
	after     []func(context.Context)
	cancelled []*handoff        // transfers this write cancelled: put back if it fails (cancelHandoff)
	committed []func()          // in-memory state that follows the commit, run before the next write can start
	revoked   map[string]string // queue + device → the lease this write took away, named in stop's args
}

// revoke notes lease as taken from device on queue, for the stop that tells it (args.leaseId).
func (e *events) revoke(queue, device, lease string) {
	if e.revoked == nil {
		e.revoked = map[string]string{}
	}
	e.revoked[queue+"\x00"+device] = lease
}

func (e *events) add(user, device, typ string, data any) {
	e.list = append(e.list, func(n Notifier) { n.Publish(user, device, typ, data) })
	if user != "" {
		e.live(user)
	}
}

// live marks user's live view as changed (live.updated after the commit).
func (e *events) live(user string) {
	if e.users == nil {
		e.users = map[string]bool{}
	}
	e.users[user] = true
}

// then runs fn after the commit and the events (it may write again).
func (e *events) then(fn func(context.Context)) { e.after = append(e.after, fn) }

// updated adds queue.updated (a QueueSummary + itemsChanged, §11.2) for the Queues list.
func (s *Service) updated(ctx context.Context, db q, ev *events, r *row, itemsChanged bool) {
	sum := s.render(ctx, db, r, "", false)
	sum.ItemsChanged = &itemsChanged
	ev.add(r.user, "", "queue.updated", sum)
	s.logQueue(ctx, db, "queue.updated", sum)
}

// write runs fn in one write transaction after applying every due lease expiry, then publishes the events, one
// live.updated per changed user, and runs the after-work.
//
// The events go out in commit order: pubMu is held from before the
// transaction until its events are published, so a stop from an earlier commit never reaches a device after the play
// of a later one. One lock for all users, since write learns its user only inside fn (Segno has one user). It is
// released before the after-work, which may write again; nothing that holds it waits for anything but the write
// connection, the hub and the short service locks (no write, no trackMu), so it cannot deadlock.
func (s *Service) write(ctx context.Context, fn func(tx *sql.Tx, now int64, ev *events) error) error {
	var ev events
	err := func() error {
		s.pubMu.Lock()
		defer s.pubMu.Unlock() // also on a panic, so later writes never hang
		err := s.St.Write(ctx, func(tx *sql.Tx) error {
			ev = events{}
			now := s.Now().UnixMilli()
			if err := s.expireDue(ctx, tx, now, &ev); err != nil {
				return err
			}
			return fn(tx, now, &ev)
		})
		if err != nil {
			s.restoreHandoffs(ev.cancelled) // before the next write can run, so none sees the transfer missing
			return err
		}
		for _, f := range ev.committed { // still under pubMu: no write sees the database ahead of this state
			f()
		}
		s.publishEvents(context.WithoutCancel(ctx), &ev)
		return nil
	}()
	if err != nil {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	for _, fn := range ev.after {
		fn(ctx)
	}
	return nil
}

// publishEvents publishes ev: its events, then one live.updated per changed user.
func (s *Service) publishEvents(ctx context.Context, ev *events) {
	if s.Push == nil {
		return
	}
	for _, f := range ev.list {
		f(s.Push)
	}
	for u := range ev.users {
		s.PublishLive(ctx, u)
	}
}

func validName(n string) error {
	if c := utf8.RuneCountInString(n); c < 1 || c > maxName {
		return &ErrBadParam{"name", fmt.Sprintf("1 to %d characters", maxName)}
	}
	return nil
}

// checkItems enforces the item limit and that every id is a song the server knows, live or removed but still
// remembered (§7.2).
func checkItems(ctx context.Context, db q, items []string) error {
	if len(items) > MaxItems {
		return ErrTooManyItems
	}
	b, _ := json.Marshal(items)
	rows, err := db.QueryContext(ctx, "SELECT DISTINCT j.value FROM json_each(?) j "+
		"WHERE NOT EXISTS (SELECT 1 FROM songs s WHERE s.id = j.value)", string(b))
	if err != nil {
		return err
	}
	defer rows.Close()
	var unknown []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		unknown = append(unknown, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(unknown) > 0 {
		return &ErrUnknownItems{unknown}
	}
	return nil
}

func checkIndex(items []string, idx int) error {
	if idx < 0 || idx >= max(len(items), 1) {
		return &ErrBadParam{"currentIndex", "outside the items"}
	}
	return nil
}

// newRow is a fresh paused queue of user (version 1), created by Segno (contract §7.9.4: only Segno creates queues).
func newRow(user, device, name string, items []string, now int64) *row {
	dev := sql.NullString{String: device, Valid: device != ""}
	return &row{id: library.NewID("q_"), user: user, name: name, items: items, posAt: now, state: "paused", version: 1,
		updatedAt: now, updatedBy: dev, createdAt: now, createdBy: dev, repeat: "off"}
}

// List is GET /queues: the user's queues, last played first (playedAt, else updatedAt); withItems for fields=items.
// withStation includes the DJ queues, which GET /queues leaves out unless station=all (§10.1); the web pages show
// them.
func (s *Service) List(ctx context.Context, user, viewer string, withItems, withStation bool) ([]*Queue, error) {
	cond := " AND station IS NULL"
	if withStation {
		cond = ""
	}
	list, err := scanRows(s.St.R.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ?"+cond+
		" ORDER BY coalesce(played_at, updated_at) DESC, id", user))
	if err != nil {
		return nil, err
	}
	out := make([]*Queue, 0, len(list))
	for _, r := range list {
		out = append(out, s.render(ctx, s.St.R, r, viewer, withItems))
	}
	return out, nil
}

// Get is GET /queues/{id}.
func (s *Service) Get(ctx context.Context, user, viewer, id string) (*Queue, error) {
	r, err := load(ctx, s.St.R, user, id)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, s.St.R, r, viewer, true), nil
}

// conflict is version_conflict with the current queue as viewer sees it.
func (s *Service) conflict(ctx context.Context, db q, r *row, viewer string) error {
	return &ErrConflict{Code: "version_conflict", Current: s.render(ctx, db, r, viewer, true)}
}

// Delete deletes a queue (the web Queues page): 409 lease_held while another device plays it, unless force; then
// the holder gets stop {queue_deleted}. Deleting the live queue leaves the newest queue as the live one.
func (s *Service) Delete(ctx context.Context, user, device, id string, version int64, force bool) error {
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := load(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if r.version != version {
			return s.conflict(ctx, tx, r, device)
		}
		if r.leased() {
			if r.holder() != device && !force {
				return &ErrConflict{Code: "lease_held", Lease: s.render(ctx, tx, r, device, false).Lease}
			}
			ev.revoke(r.id, r.holder(), r.leaseID.String)
			s.stop(ctx, ev, user, r.holder(), r.id, "queue_deleted")
		}
		s.endExpired(ctx, ev, func(q string, x expiredLease) bool { return q == r.id && x.user == user }, // BP-CONN-23
			func(string) string { return "queue_deleted" }, "")
		if live, err := liveRow(ctx, tx, user); err != nil {
			return err
		} else if live != nil && live.id == r.id { // the live queue goes: no lastPlayer shown (BP-CONN-17)
			if err := clearDisplay(ctx, tx, user); err != nil {
				return err
			}
			ev.live(user)
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM queues WHERE id = ? AND version = ?", r.id, r.version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE live_state SET queue_id = NULL WHERE user_id = ? AND queue_id = ?", user, r.id); err != nil {
			return err
		}
		s.forgetTrack(r.id)
		ev.add(user, "", "queue.deleted", map[string]any{"queueId": r.id})
		s.info("queue.deleted", "queue", r.id, "by", s.deviceName(ctx, tx, device))
		return nil
	})
}

// PlayerRef is a device reference with the device's kind (§7.1 playedBy, §8 a resume point's updatedBy; BP-CONN-26):
// kind as Segno last stored it for that id (Segno-Device, §7.9.17), also for an offline or signed-out device; null
// when Segno has no row for the id (revoked or deleted).
type PlayerRef struct {
	DeviceID   string  `json:"deviceId"`
	DeviceName string  `json:"deviceName"`
	Kind       *string `json:"kind"`
}

// storedDevice is what Segno last stored for a device id: name, platform and the effective kind (devkind.Effective);
// found = false when there is no row (all values empty). The one lookup behind PlayerRef and lastPlayer.
type storedDevice struct {
	Name, Platform, Kind string
	Found                bool
}

// lookupDevice reads it; any read error counts as no row (kind null, name ""), as a missing name always did.
func lookupDevice(ctx context.Context, db q, device string) storedDevice {
	var d storedDevice
	var kind string
	d.Found = db.QueryRowContext(ctx, "SELECT name, platform, kind_reported FROM devices WHERE id = ?", device).
		Scan(&d.Name, &d.Platform, &kind) == nil
	d.Kind = devkind.Effective(kind)
	return d
}

// ref is the PlayerRef of the device id.
func (d storedDevice) ref(id string) *PlayerRef {
	r := &PlayerRef{DeviceID: id, DeviceName: d.Name}
	if d.Found {
		k := d.Kind
		r.Kind = &k
	}
	return r
}

func (s *Service) deviceRef(ctx context.Context, db q, device string) catalog.DeviceRef {
	return catalog.DeviceRef{DeviceID: device, DeviceName: s.deviceName(ctx, db, device)}
}

func (s *Service) deviceName(ctx context.Context, db q, device string) string {
	var n string
	db.QueryRowContext(ctx, "SELECT name FROM devices WHERE id = ?", device).Scan(&n)
	return n
}

// deviceClient is the log's "client" of a device, from its stored report (Segno-Device, contract §7.9.17): app/version
// and the effective kind, e.g. "segno-macos/2.4.0 laptop"; "" for no device.
func (s *Service) deviceClient(ctx context.Context, db q, device string) string {
	var app, version, kind string
	if device == "" || db.QueryRowContext(ctx,
		"SELECT app, app_version, kind_reported FROM devices WHERE id = ?", device).Scan(&app, &version, &kind) != nil {
		return ""
	}
	return devkind.Client(app, version, devkind.Effective(kind))
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
