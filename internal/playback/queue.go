// Package playback holds queues, Connect v2 active-player state, playback updates, plays, resume points, and Auto-DJ.
package playback

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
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

// Connect v2 limits and timings.
const (
	MaxItems      = 10000
	maxName       = 100
	ActiveTTL     = 70 * time.Second
	HeartbeatMs   = 30_000
	FinishedTTL   = 2 * 24 * time.Hour
	IdleTTL       = 14 * 24 * time.Hour
	AlbumPointTTL = 14 * 24 * time.Hour
	QueueKeep     = 200
)

// Notifier is the push hub as the playback service sees it.
type Notifier interface {
	Publish(user, device, typ string, data any)
	Online(device string) bool
}

// Service owns queues, Connect v2 live state, plays, resume points, and Auto-DJ stations.
type Service struct {
	St            *store.Store
	Now           func() time.Time
	Push          Notifier
	Cat           *catalog.Catalog
	Log           *slog.Logger
	PresenceGrace time.Duration

	mu       sync.Mutex
	pubMu    sync.Mutex // serializes DB write + event publish in commit order
	refillMu sync.Mutex // one station refill at a time
	wake     chan struct{}
	liveMu   map[string]*sync.Mutex
	gone     map[string]int64
	eoqMu    sync.Mutex
	eoq      map[string]string
}

// NewService constructs a playback Service; call Start before serving and Run for the TTL expiry loop.
func NewService(st *store.Store, push Notifier, log *slog.Logger) *Service {
	s := &Service{
		St:            st,
		Now:           time.Now,
		Push:          push,
		Log:           log,
		PresenceGrace: 5 * time.Second,
		wake:          make(chan struct{}, 1),
		gone:          map[string]int64{},
		eoq:           map[string]string{},
	}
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
	if h, ok := push.(interface {
		SetLiveRevision(func(user string) int64)
	}); ok {
		h.SetLiveRevision(s.LiveRevision)
	}
	return s
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func newEntryID() string {
	var b [9]byte
	_, _ = rand.Read(b[:])
	return "e_" + base64.RawURLEncoding.EncodeToString(b[:])
}

func makeEntryIDs(n int) []string {
	ids := make([]string, n)
	for i := range ids {
		ids[i] = newEntryID()
	}
	return ids
}

// Errors of queue / Connect v2 operations.
var (
	ErrNotFound     = errors.New("not found")
	ErrTooManyItems = errors.New("too many items")
)

type ErrBadParam struct{ Field, Reason string }

func (e *ErrBadParam) Error() string { return e.Field + ": " + e.Reason }

type ErrCode struct {
	Status  int
	Code    string
	Title   string
	Devices []LiveDevice
}

func (e *ErrCode) Error() string { return e.Code }

type ErrUnknownItems struct{ IDs []string }

func (e *ErrUnknownItems) Error() string { return fmt.Sprintf("unknown items %v", e.IDs) }

type ErrConflict struct {
	Code    string
	Current *Queue
}

func (e *ErrConflict) Error() string { return e.Code }

// QueueEntry is one entry in Queue.entries (Connect v2).
type QueueEntry struct {
	EntryID    string  `json:"entryId"`
	SongID     string  `json:"songId"`
	AlbumID    *string `json:"albumId"`
	DurationMs *int64  `json:"durationMs,omitempty"`
}

// PlaybackRef is the current track cursor inside Queue.playback (Connect v2).
type PlaybackRef struct {
	EntryID        string `json:"entryId"`
	SongID         string `json:"songId"`
	Index          int    `json:"index"`
	PositionMs     int64  `json:"positionMs"`
	PlayInstanceID string `json:"playInstanceId"`
}

// ActivePlayer is the currently playing device on the user's live queue (Connect v2).
type ActivePlayer struct {
	DeviceID       string `json:"deviceId"`
	DeviceName     string `json:"deviceName"`
	ExpiresAt      string `json:"expiresAt"`
	ActivationKind string `json:"activationKind"` // "play" | "transfer"
}

// Queue is the Connect v2 Queue wire object (single authoritative representation via entries[] and playback).
type Queue struct {
	ID           string             `json:"id"`
	Name         string             `json:"name,omitempty"`
	ItemsVersion int64              `json:"itemsVersion"`
	Entries      *[]QueueEntry      `json:"entries,omitempty"`
	ItemsOmitted bool               `json:"itemsOmitted"`
	Playback     *PlaybackRef       `json:"playback"`
	PositionMsAt int64              `json:"positionMsAt"`
	State        string             `json:"state"`
	Finished     bool               `json:"finished"`
	Shuffle      bool               `json:"shuffle"`
	Repeat       string             `json:"repeat"`
	Station      string             `json:"station,omitempty"`
	ItemCount    int                `json:"itemCount"`
	PositionAt   string             `json:"positionAt,omitempty"`
	Version      int64              `json:"version"`
	UpdatedAt    string             `json:"updatedAt,omitempty"`
	UpdatedBy    *catalog.DeviceRef `json:"updatedBy,omitempty"`
	PlayedAt     *string            `json:"playedAt,omitempty"`
	PlayedBy     *PlayerRef         `json:"playedBy,omitempty"`
	CreatedAt    string             `json:"createdAt,omitempty"`
	CreatedBy    *catalog.DeviceRef `json:"createdBy,omitempty"`
	PlaylistID   string             `json:"playlistId,omitempty"`
	Now          *NowBlock          `json:"now,omitempty"`
}

// SongIDs returns the song IDs in queue order when Entries is populated.
func (q *Queue) SongIDs() []string {
	if q == nil || q.Entries == nil {
		return nil
	}
	out := make([]string, len(*q.Entries))
	for i, e := range *q.Entries {
		out[i] = e.SongID
	}
	return out
}

// CurrentIndex returns playback.index or 0 when playback is nil.
func (q *Queue) CurrentIndex() int {
	if q == nil || q.Playback == nil {
		return 0
	}
	return q.Playback.Index
}

// NowBlock is the display metadata for the current song.
type NowBlock struct {
	SongID      string         `json:"songId"`
	Title       string         `json:"title"`
	ArtistName  string         `json:"artistName"`
	ArtistID    *string        `json:"artistId"`
	Year        *int           `json:"year"`
	AlbumID     string         `json:"albumId"`
	AlbumName   string         `json:"albumName"`
	Cover       *catalog.Cover `json:"cover"`
	DurationMs  int64          `json:"durationMs"`
	AlbumRating int            `json:"albumRating"`
}

// row is one queues table row.
type row struct {
	id, user, name string
	items          []string
	entryIDs       []string
	itemsVersion   int64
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
	playlist       sql.NullString
	album          sql.NullString
	playedAt       sql.NullInt64
	playedBy       sql.NullString
	ranks          []int64
	repeat         string
	playInstanceID sql.NullString
	activationKind sql.NullString
}

const rowCols = "id, user_id, name, items, current_index, position_ms, position_at, state, finished, version, " +
	"updated_at, updated_by, created_at, created_by, lease_id, lease_device, lease_granted_at, lease_expires_at, station, " +
	"played_at, played_by, shuffle_ranks, repeat_mode, playlist_id, album_id, items_version, entry_ids, play_instance_id, activation_kind"

type scanner interface{ Scan(...any) error }

func scanRow(s scanner) (*row, error) {
	r := &row{}
	var items string
	var ranks, entryIDs sql.NullString
	if err := s.Scan(&r.id, &r.user, &r.name, &items, &r.idx, &r.pos, &r.posAt, &r.state, &r.finished, &r.version,
		&r.updatedAt, &r.updatedBy, &r.createdAt, &r.createdBy, &r.leaseID, &r.leaseDev, &r.leaseGranted,
		&r.leaseExpires, &r.station, &r.playedAt, &r.playedBy, &ranks, &r.repeat, &r.playlist, &r.album,
		&r.itemsVersion, &entryIDs, &r.playInstanceID, &r.activationKind); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(items), &r.items); err != nil {
		return nil, err
	}
	if entryIDs.Valid {
		_ = json.Unmarshal([]byte(entryIDs.String), &r.entryIDs)
	}
	r.ensureEntries()
	if ranks.Valid {
		if err := json.Unmarshal([]byte(ranks.String), &r.ranks); err != nil || len(r.ranks) != len(r.items) {
			r.ranks = nil
		}
	}
	if r.itemsVersion <= 0 {
		r.itemsVersion = 1
	}
	return r, nil
}

func (r *row) ensureEntries() {
	if len(r.entryIDs) != len(r.items) {
		ids := make([]string, len(r.items))
		for i := range r.items {
			if i < len(r.entryIDs) && r.entryIDs[i] != "" {
				ids[i] = r.entryIDs[i]
			} else {
				ids[i] = fmt.Sprintf("e_%s_%d", r.id, i)
			}
		}
		r.entryIDs = ids
	}
	if len(r.items) > 0 && (!r.playInstanceID.Valid || r.playInstanceID.String == "") {
		r.playInstanceID = sql.NullString{String: fmt.Sprintf("pi_%s_%d", r.id, r.idx), Valid: true}
	}
}

func (r *row) rotatePlayInstance() {
	r.playInstanceID = sql.NullString{String: newUUID(), Valid: true}
}

func (r *row) currentEntryID() string {
	if r.idx >= 0 && r.idx < len(r.entryIDs) {
		return r.entryIDs[r.idx]
	}
	return ""
}

func (r *row) entryIndex(entryID string) int {
	for i, id := range r.entryIDs {
		if id == entryID {
			return i
		}
	}
	return -1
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

func save(tx *sql.Tx, r *row, readVersion int64) error {
	r.ensureEntries()
	items, _ := json.Marshal(r.items)
	eids, _ := json.Marshal(r.entryIDs)
	var ranks any
	if r.ranks != nil {
		b, _ := json.Marshal(r.ranks)
		ranks = string(b)
	}
	if r.repeat == "" {
		r.repeat = "off"
	}
	if r.itemsVersion <= 0 {
		r.itemsVersion = 1
	}
	res, err := tx.Exec("UPDATE queues SET name = ?, items = ?, current_index = ?, position_ms = ?, position_at = ?, "+
		"state = ?, finished = ?, version = ?, updated_at = ?, updated_by = ?, lease_id = ?, lease_device = ?, "+
		"lease_granted_at = ?, lease_expires_at = ?, station = ?, played_at = ?, played_by = ?, shuffle_ranks = ?, "+
		"repeat_mode = ?, playlist_id = ?, album_id = ?, items_version = ?, entry_ids = ?, play_instance_id = ?, activation_kind = ? "+
		"WHERE id = ? AND version = ?",
		r.name, string(items), r.idx, r.pos, r.posAt, r.state, r.finished, r.version, r.updatedAt, r.updatedBy, r.leaseID,
		r.leaseDev, r.leaseGranted, r.leaseExpires, r.station, r.playedAt, r.playedBy, ranks, r.repeat, r.playlist,
		r.album, r.itemsVersion, string(eids), r.playInstanceID, r.activationKind, r.id, readVersion)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("queue %s: version %d changed under the write transaction", r.id, readVersion)
	}
	return nil
}

func insert(tx *sql.Tx, r *row) error {
	r.ensureEntries()
	items, _ := json.Marshal(r.items)
	eids, _ := json.Marshal(r.entryIDs)
	var ranks any
	if r.ranks != nil {
		b, _ := json.Marshal(r.ranks)
		ranks = string(b)
	}
	if r.repeat == "" {
		r.repeat = "off"
	}
	if r.itemsVersion <= 0 {
		r.itemsVersion = 1
	}
	_, err := tx.Exec("INSERT INTO queues("+rowCols+") VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		r.id, r.user, r.name, string(items), r.idx, r.pos, r.posAt, r.state, r.finished, r.version, r.updatedAt, r.updatedBy,
		r.createdAt, r.createdBy, r.leaseID, r.leaseDev, r.leaseGranted, r.leaseExpires, r.station, r.playedAt, r.playedBy,
		ranks, r.repeat, r.playlist, r.album, r.itemsVersion, string(eids), r.playInstanceID, r.activationKind)
	return err
}

func (r *row) leased() bool { return r.leaseDev.Valid && r.leaseDev.String != "" }

func (r *row) holder() string { return r.leaseDev.String }

func (r *row) clearLease() {
	r.leaseID = sql.NullString{}
	r.leaseDev = sql.NullString{}
	r.leaseGranted = sql.NullInt64{}
	r.leaseExpires = sql.NullInt64{}
	r.activationKind = sql.NullString{}
}

func (r *row) currentSong() string {
	if r.idx >= 0 && r.idx < len(r.items) {
		return r.items[r.idx]
	}
	return ""
}

func (r *row) stationID() string { return r.station.String }

func (r *row) played(device string, now int64) {
	r.playedAt = sql.NullInt64{Int64: now, Valid: true}
	r.playedBy = sql.NullString{String: device, Valid: true}
}

func (r *row) renew(now int64) {
	r.leaseExpires = sql.NullInt64{Int64: now + ActiveTTL.Milliseconds(), Valid: true}
}

func (r *row) byDevice(device string, now int64) {
	r.version++
	r.updatedAt = now
	r.updatedBy = sql.NullString{String: device, Valid: device != ""}
}

func duration(ctx context.Context, db q, song string) int64 {
	var d int64
	db.QueryRowContext(ctx, "SELECT duration_ms FROM songs WHERE id = ?", song).Scan(&d)
	return d
}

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

// render builds the Connect v2 Queue wire object.
func (s *Service) render(ctx context.Context, db q, r *row, _ string, withItems bool) *Queue {
	r.ensureEntries()
	devs := map[string]storedDevice{}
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
	posAtNow := r.livePos(ctx, db, s.Now().UnixMilli())
	out := &Queue{
		ID:           r.id,
		Name:         r.name,
		ItemsVersion: r.itemsVersion,
		ItemsOmitted: !withItems,
		PositionMsAt: posAtNow,
		State:        r.state,
		Finished:     r.finished,
		Shuffle:      r.ranks != nil,
		Repeat:       repeat,
		Station:      r.station.String,
		ItemCount:    len(r.items),
		PositionAt:   catalog.FormatTime(r.posAt),
		Version:      r.version,
		UpdatedAt:    catalog.FormatTime(r.updatedAt),
		UpdatedBy:    ref(r.updatedBy),
		CreatedAt:    catalog.FormatTime(r.createdAt),
		CreatedBy:    ref(r.createdBy),
		PlaylistID:   r.playlist.String,
	}
	if r.playedBy.Valid {
		out.PlayedBy = devs[r.playedBy.String].ref(r.playedBy.String)
	}
	if r.playedAt.Valid {
		t := catalog.FormatTime(r.playedAt.Int64)
		out.PlayedAt = &t
	}
	if cur := r.currentSong(); cur != "" {
		out.Playback = &PlaybackRef{
			EntryID:        r.currentEntryID(),
			SongID:         cur,
			Index:          r.idx,
			PositionMs:     r.pos,
			PlayInstanceID: r.playInstanceID.String,
		}
	}
	if withItems {
		entries := queueEntries(ctx, db, r.items, r.entryIDs)
		out.Entries = &entries
	}
	out.Now = s.nowBlock(ctx, db, r.user, r.currentSong())
	return out
}

func queueEntries(ctx context.Context, db q, items, entryIDs []string) []QueueEntry {
	entries := make([]QueueEntry, len(items))
	if len(items) == 0 {
		return entries
	}
	b, _ := json.Marshal(items)
	rows, err := db.QueryContext(ctx, "SELECT id, album_id, duration_ms FROM songs WHERE removed_at IS NULL AND id IN (SELECT value FROM json_each(?))",
		string(b))
	type meta struct {
		album string
		dur   int64
	}
	m := map[string]meta{}
	if err == nil {
		for rows.Next() {
			var id, al string
			var dur int64
			if rows.Scan(&id, &al, &dur) == nil {
				m[id] = meta{album: strings.TrimSpace(al), dur: dur}
			}
		}
		rows.Close()
	}
	for i, sid := range items {
		var al *string
		var dur *int64
		if info, ok := m[sid]; ok {
			if info.album != "" {
				v := info.album
				al = &v
			}
			if info.dur > 0 {
				d := info.dur
				dur = &d
			}
		}
		eid := ""
		if i < len(entryIDs) {
			eid = entryIDs[i]
		}
		entries[i] = QueueEntry{EntryID: eid, SongID: sid, AlbumID: al, DurationMs: dur}
	}
	return entries
}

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

func (s *Service) nowBlock(ctx context.Context, db q, user, song string) *NowBlock {
	if song == "" {
		return nil
	}
	n := &NowBlock{}
	var cid sql.NullString
	var cw, ch, year sql.NullInt64
	var artist sql.NullString
	err := db.QueryRowContext(ctx, "SELECT s.id, s.title, coalesce(json_extract(s.doc, '$.artistName'), ''), a.id, a.name, "+
		"c.id, c.width, c.height, s.duration_ms, coalesce(ua.rating, 0), s.year, "+
		"(SELECT sa.artist_id FROM song_artists sa WHERE sa.song_id = s.id AND sa.role = 0 ORDER BY sa.pos LIMIT 1) FROM songs s "+
		"JOIN albums a ON a.id = s.album_id LEFT JOIN covers c ON c.id = "+library.AlbumCover+catalog.UDJoin("albums", "ua", "a", user)+
		"WHERE s.id = ?", song).
		Scan(&n.SongID, &n.Title, &n.ArtistName, &n.AlbumID, &n.AlbumName, &cid, &cw, &ch, &n.DurationMs, &n.AlbumRating,
			&year, &artist)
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
	if year.Valid {
		y := int(year.Int64)
		n.Year = &y
	}
	if artist.Valid {
		n.ArtistID = &artist.String
	}
	return n
}

// events collects post-commit push frames, per-user live.updated notifications, and after-commit work.
type events struct {
	list      []func(Notifier)
	users     map[string]bool // user → withEntries (true = full entries[], false = slim itemsOmitted)
	after     []func(context.Context)
	committed []func()
}

func (e *events) add(user, device, typ string, data any) {
	e.list = append(e.list, func(n Notifier) { n.Publish(user, device, typ, data) })
}

func (e *events) live(user string, withEntries bool) {
	if e.users == nil {
		e.users = map[string]bool{}
	}
	e.users[user] = e.users[user] || withEntries
}

func (e *events) then(fn func(context.Context)) { e.after = append(e.after, fn) }

func (s *Service) write(ctx context.Context, fn func(tx *sql.Tx, now int64, ev *events) error) error {
	var ev events
	err := func() error {
		s.pubMu.Lock()
		defer s.pubMu.Unlock()
		err := s.St.Write(ctx, func(tx *sql.Tx) error {
			ev = events{}
			now := s.Now().UnixMilli()
			if err := s.expireDue(ctx, tx, now, &ev); err != nil {
				return err
			}
			return fn(tx, now, &ev)
		})
		if err != nil {
			return err
		}
		for _, f := range ev.committed {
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

func (s *Service) publishEvents(ctx context.Context, ev *events) {
	if s.Push == nil {
		return
	}
	for _, f := range ev.list {
		f(s.Push)
	}
	for u, full := range ev.users {
		s.publishLive(ctx, u, full)
	}
}

func validName(n string) error {
	if c := utf8.RuneCountInString(n); c < 1 || c > maxName {
		return &ErrBadParam{"name", fmt.Sprintf("1 to %d characters", maxName)}
	}
	return nil
}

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

func newRow(user, device, name string, items []string, now int64) *row {
	dev := sql.NullString{String: device, Valid: device != ""}
	r := &row{
		id:           library.NewID("q_"),
		user:         user,
		name:         name,
		items:        items,
		entryIDs:     makeEntryIDs(len(items)),
		itemsVersion: 1,
		posAt:        now,
		state:        "paused",
		version:      1,
		updatedAt:    now,
		updatedBy:    dev,
		createdAt:    now,
		createdBy:    dev,
		repeat:       "off",
	}
	if len(items) > 0 {
		r.rotatePlayInstance()
	}
	return r
}

func (s *Service) List(ctx context.Context, user, viewer string, withItems bool) ([]*Queue, error) {
	list, err := scanRows(s.St.R.QueryContext(ctx, "SELECT "+rowCols+" FROM queues WHERE user_id = ?"+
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

func (s *Service) Get(ctx context.Context, user, viewer, id string) (*Queue, error) {
	r, err := load(ctx, s.St.R, user, id)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, s.St.R, r, viewer, true), nil
}

func (s *Service) conflict(ctx context.Context, db q, r *row, viewer string) error {
	return &ErrConflict{Code: "version_conflict", Current: s.render(ctx, db, r, viewer, true)}
}

// Delete deletes a queue (DELETE /api/v1/queues/{id}).
func (s *Service) Delete(ctx context.Context, user, device, id string, version int64, force bool) error {
	return s.write(ctx, func(tx *sql.Tx, now int64, ev *events) error {
		r, err := load(ctx, tx, user, id)
		if err != nil {
			return err
		}
		if r.version != version {
			return s.conflict(ctx, tx, r, device)
		}
		if r.leased() && r.holder() != device && !force {
			return &ErrCode{Status: 409, Code: "lease_held", Title: "Another device is playing this queue"}
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM queues WHERE id = ? AND version = ?", r.id, r.version); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE live_state SET queue_id = NULL WHERE user_id = ? AND queue_id = ?", user, r.id); err != nil {
			return err
		}
		if _, err := bumpLiveRevision(ctx, tx, user, now); err != nil {
			return err
		}
		ev.live(user, true)
		s.info("queue.deleted", "queue", r.id, "by", s.deviceName(ctx, tx, device))
		return nil
	})
}

type PlayerRef struct {
	DeviceID   string  `json:"deviceId"`
	DeviceName string  `json:"deviceName"`
	Kind       *string `json:"kind"`
}

type storedDevice struct {
	Name, Platform, App, Version, Kind string
	Found                              bool
}

func lookupDevice(ctx context.Context, db q, device string) storedDevice {
	var d storedDevice
	if device == "" {
		return d
	}
	var kind string
	d.Found = db.QueryRowContext(ctx, "SELECT name, platform, app, app_version, kind_reported FROM devices WHERE id = ?", device).
		Scan(&d.Name, &d.Platform, &d.App, &d.Version, &kind) == nil
	d.Kind = devkind.Effective(kind)
	return d
}

func (d storedDevice) ref(id string) *PlayerRef {
	r := &PlayerRef{DeviceID: id, DeviceName: d.Name}
	if d.Found {
		k := d.Kind
		r.Kind = &k
	}
	return r
}

func (s *Service) deviceName(ctx context.Context, db q, device string) string {
	return lookupDevice(ctx, db, device).Name
}

func (s *Service) deviceClient(ctx context.Context, db q, device string) string {
	d := lookupDevice(ctx, db, device)
	if !d.Found {
		return ""
	}
	return devkind.Client(d.App, d.Version, d.Kind)
}

func dropEntries(items, entryIDs []string, idx int, drop func(int) bool) ([]string, []string, int) {
	kept := make([]string, 0, len(items))
	keptIDs := make([]string, 0, len(entryIDs))
	at := 0
	for i, it := range items {
		if drop(i) {
			continue
		}
		if i < idx {
			at++
		}
		kept = append(kept, it)
		if i < len(entryIDs) {
			keptIDs = append(keptIDs, entryIDs[i])
		} else {
			keptIDs = append(keptIDs, newEntryID())
		}
	}
	return kept, keptIDs, at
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
