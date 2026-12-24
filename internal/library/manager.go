package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Scan triggers (contract §3.5).
const (
	TriggerManual  = "manual"
	TriggerChange  = "change" // Segno changed a folder itself: an import, restore, delete or a changed file it served
	TriggerDaily   = "daily"  // the daily integrity check
	TriggerStartup = "startup"
)

// keptScans is how many scan records are kept (REQ-SCAN-03).
const keptScans = 200

// ScanRecord is the contract's Scan object.
type ScanRecord struct {
	ID         string  `json:"id"`
	LibraryID  *string `json:"libraryId"`
	Trigger    string  `json:"trigger"`
	Full       bool    `json:"full"`
	State      string  `json:"state"`
	StartedAt  *string `json:"startedAt"`
	FinishedAt *string `json:"finishedAt"`
	FilesSeen  int     `json:"filesSeen"`
	Added      int     `json:"added"`
	Updated    int     `json:"updated"`
	Removed    int     `json:"removed"`
	Revived    int     `json:"revived"`
	Errors     []Issue `json:"errors"`
	Warnings   []Issue `json:"warnings"`
}

type job struct {
	prune   bool // prune tombstones instead of scanning (no scan record)
	id      int64
	req     Request
	trigger string
}

// Manager runs scans one at a time (BP-SCAN-06) and records each one (REQ-SCAN-03).
type Manager struct {
	Sc       *Scanner
	Log      *slog.Logger
	OnCommit func() // after each finished scan that changed something (search index, push)
	OnPrune  func() // after each tombstone pruning (queues drop the forgotten ids, contract §7.2)

	mu      sync.Mutex
	queue   []*job
	running *job
	wake    chan struct{}
}

// NewManager returns a manager; call Run to start it.
func NewManager(sc *Scanner, log *slog.Logger) *Manager {
	return &Manager{Sc: sc, Log: log, wake: make(chan struct{}, 1)}
}

// Interrupted marks scans that a previous process left running or queued as failed ("interrupted"), so they do not
// show as running forever after a restart or an upgrade. Call it before Run.
func (m *Manager) Interrupted(ctx context.Context) error {
	errs, _ := json.Marshal([]Issue{{Path: "", Reason: "interrupted: Segno stopped before the scan finished"}})
	_, err := m.Sc.St.W.ExecContext(ctx, "UPDATE scans SET state = 'failed', finished_at = ?, errors = ? WHERE state IN ('running', 'queued')",
		m.Sc.Now().UnixMilli(), string(errs))
	return err
}

// Scanning reports whether a scan is running or queued.
func (m *Manager) Scanning() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.running != nil || len(m.queue) > 0
}

// covers reports whether a scan with request a covers everything request b would do.
func covers(a, b Request) bool {
	return (a.LibraryID == "" || a.LibraryID == b.LibraryID) && a.Scopes == nil && (a.Full || !b.Full)
}

// Request queues a scan and returns its record id. A manual request that a running or queued scan already covers
// returns that scan (existing = true). Change requests for the same library merge into one queued scan.
func (m *Manager) Request(ctx context.Context, req Request, trigger string) (id string, existing bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// A change request queues behind a running scan (BP-SCAN-06): that scan listed the directories when it started
	// and may not see what changed since.
	candidates := m.queue
	if trigger != TriggerChange {
		candidates = append([]*job{m.running}, m.queue...)
	}
	for _, j := range candidates {
		if j != nil && !j.prune && covers(j.req, req) {
			return itoa64(j.id), true, nil
		}
	}
	if trigger == TriggerChange {
		for _, j := range m.queue {
			if !j.prune && j.trigger == TriggerChange && j.req.LibraryID == req.LibraryID && j.req.Scopes != nil {
				seen := map[string]bool{}
				for _, s := range j.req.Scopes {
					seen[s] = true
				}
				for _, s := range req.Scopes {
					if !seen[s] {
						j.req.Scopes = append(j.req.Scopes, s)
					}
				}
				return itoa64(j.id), true, nil
			}
		}
	}
	var lib any
	if req.LibraryID != "" {
		lib = req.LibraryID
	}
	res, err := m.Sc.St.W.ExecContext(ctx, "INSERT INTO scans(library_id, trigger, full, state) VALUES(?, ?, ?, 'queued')",
		lib, trigger, req.Full)
	if err != nil {
		return "", false, err
	}
	n, _ := res.LastInsertId()
	m.queue = append(m.queue, &job{id: n, req: req, trigger: trigger})
	select {
	case m.wake <- struct{}{}:
	default:
	}
	return itoa64(n), false, nil
}

// Prune queues the tombstone pruning (BP-FEED-02) as a job, so it never runs between a scan's plan and its commit.
func (m *Manager) Prune() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queue = append(m.queue, &job{prune: true})
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

// Run processes the queue until ctx ends.
func (m *Manager) Run(ctx context.Context) {
	for {
		m.mu.Lock()
		if len(m.queue) == 0 {
			m.mu.Unlock()
			select {
			case <-ctx.Done():
				return
			case <-m.wake:
				continue
			}
		}
		j := m.queue[0]
		m.queue = m.queue[1:]
		m.running = j
		m.mu.Unlock()
		if j.prune {
			if err := m.Sc.Prune(ctx); err != nil && m.Log != nil {
				m.Log.Error("prune", "err", err)
			}
			if m.OnPrune != nil {
				m.OnPrune()
			}
		} else {
			m.run(ctx, j)
		}
		m.mu.Lock()
		m.running = nil
		m.mu.Unlock()
		if ctx.Err() != nil {
			return
		}
	}
}

func (m *Manager) run(ctx context.Context, j *job) {
	db := m.Sc.St.W
	start := m.Sc.Now().UnixMilli()
	db.ExecContext(ctx, "UPDATE scans SET state = 'running', started_at = ? WHERE id = ?", start, j.id)
	// Live progress for the admin page and GET /scans (filesSeen counts during the scan), written
	// at most once a second.
	var last time.Time
	rep := &Report{Progress: func(r *Report) {
		if now := time.Now(); now.Sub(last) >= time.Second {
			last = now
			db.ExecContext(ctx, "UPDATE scans SET files_seen = ?, added = ?, updated = ?, removed = ?, revived = ? WHERE id = ?",
				r.FilesSeen, r.Added, r.Updated, r.Removed, r.Revived, j.id)
		}
	}}
	err := m.Sc.Scan(ctx, j.req, rep)
	state := "done"
	if err != nil || rep.Failed {
		state = "failed"
		if err != nil && !errors.Is(err, context.Canceled) {
			rep.err("", err.Error())
		}
	}
	if m.Log != nil {
		m.Log.Info("scan", "id", j.id, "trigger", j.trigger, "state", state, "files", rep.FilesSeen, "added", rep.Added,
			"updated", rep.Updated, "removed", rep.Removed, "revived", rep.Revived, "errors", len(rep.Errors),
			"warnings", len(rep.Warnings))
		// Each problem in the journal too, not only on the admin page, so a sidecar typo is noticed;
		// the first 100 of each, like the stored report.
		for _, l := range []struct {
			kind string
			list []Issue
		}{{"scan error", rep.Errors}, {"scan warning", rep.Warnings}} {
			for _, x := range firstIssues(l.list) {
				m.Log.Warn(l.kind, "scan", j.id, "path", x.Path, "reason", x.Reason)
			}
		}
	}
	errs, _ := json.Marshal(firstIssues(rep.Errors))
	warns, _ := json.Marshal(firstIssues(rep.Warnings))
	// A cancelled scan still records its outcome.
	bg := context.WithoutCancel(ctx)
	db.ExecContext(bg, "UPDATE scans SET state = ?, finished_at = ?, files_seen = ?, added = ?, updated = ?, removed = ?, "+
		"revived = ?, errors = ?, warnings = ? WHERE id = ?", state, m.Sc.Now().UnixMilli(), rep.FilesSeen, rep.Added,
		rep.Updated, rep.Removed, rep.Revived, string(errs), string(warns), j.id)
	db.ExecContext(bg, "DELETE FROM scans WHERE id <= (SELECT id FROM scans ORDER BY id DESC LIMIT 1 OFFSET ?)", keptScans)
	if m.OnCommit != nil && rep.Added+rep.Updated+rep.Removed+rep.Revived > 0 {
		m.OnCommit()
	}
}

func firstIssues(list []Issue) []Issue {
	if list == nil {
		return []Issue{}
	}
	return list[:min(len(list), 100)]
}

func itoa64(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}

const scanCols = "id, library_id, trigger, full, state, started_at, finished_at, files_seen, added, updated, removed, revived, " +
	"errors, warnings"

func scanRecord(row interface{ Scan(...any) error }) (*ScanRecord, error) {
	r := &ScanRecord{}
	var id int64
	var lib sql.NullString
	var started, finished sql.NullInt64
	var errs, warns string
	if err := row.Scan(&id, &lib, &r.Trigger, &r.Full, &r.State, &started, &finished, &r.FilesSeen, &r.Added, &r.Updated,
		&r.Removed, &r.Revived, &errs, &warns); err != nil {
		return nil, err
	}
	r.ID = itoa64(id)
	if lib.Valid {
		r.LibraryID = &lib.String
	}
	ts := func(v sql.NullInt64) *string {
		if !v.Valid {
			return nil
		}
		s := time.UnixMilli(v.Int64).UTC().Format("2006-01-02T15:04:05.000Z")
		return &s
	}
	r.StartedAt, r.FinishedAt = ts(started), ts(finished)
	json.Unmarshal([]byte(errs), &r.Errors)
	json.Unmarshal([]byte(warns), &r.Warnings)
	return r, nil
}

// ErrNoScan is returned for an unknown scan id.
var ErrNoScan = errors.New("no such scan")

// Get returns one scan record.
func (m *Manager) Get(ctx context.Context, id string) (*ScanRecord, error) {
	r, err := scanRecord(m.Sc.St.R.QueryRowContext(ctx, "SELECT "+scanCols+" FROM scans WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoScan
	}
	return r, err
}

// List returns the most recent scans, newest first.
func (m *Manager) List(ctx context.Context, limit int) ([]*ScanRecord, error) {
	rows, err := m.Sc.St.R.QueryContext(ctx, "SELECT "+scanCols+" FROM scans ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ScanRecord{}
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
