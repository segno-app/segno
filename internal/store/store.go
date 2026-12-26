// Package store owns the SQLite database (ADR-03): one writer connection, a small read pool, embedded numbered
// migrations.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Log gets one Info line per migration step: from, to, the file and the pre-migrate copy. The
// server sets it before Open; nil (tests, the CLI commands) logs nothing.
var Log *slog.Logger

func logger() *slog.Logger {
	if Log != nil {
		return Log
	}
	return slog.New(slog.DiscardHandler)
}

// Store holds the writer and the reader pools.
type Store struct {
	// W has exactly one connection; all writes go through it. Never use W while a transaction from W is open in
	// the same goroutine: it waits for the only connection forever. Use Write for transactions.
	W *sql.DB
	R *sql.DB // read pool
	// OnCommit, when set, runs after every WriteSeq commit that moved the change feed (push: library.changed). It
	// must not block. Set it before the server starts.
	OnCommit func()
}

const pragmas = "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"

// Open opens (creating if needed) dataDir/segno.db and applies pending migrations.
func Open(ctx context.Context, dataDir string) (*Store, error) {
	return open(ctx, dataDir, migrations)
}

func open(ctx context.Context, dataDir string, files fs.FS) (*Store, error) {
	dsn := "file:" + filepath.Join(dataDir, "segno.db") + pragmas
	w, err := sql.Open("sqlite", dsn+"&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	r, err := sql.Open("sqlite", dsn+"&_pragma=query_only(1)")
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	s := &Store{W: w, R: r}
	if err := s.migrate(ctx, files, dataDir, time.Now); err != nil {
		s.Close()
		return nil, err
	}
	if err := s.ensureServerID(ctx); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// Write runs fn in one write transaction (BEGIN IMMEDIATE) and commits if fn returns nil.
func (s *Store) Write(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.W.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Close closes both pools.
func (s *Store) Close() error {
	return errors.Join(s.R.Close(), s.W.Close())
}

// baseline is the first migration file: 0042_baseline.sql creates the schema a fresh database starts with. A database
// at 1..baseline-1 cannot be upgraded.
const baseline = 42

// migrate applies migrations/NNNN_*.sql in order, each in its own transaction, recording user_version (ADR-03:
// an applied file is never edited, a schema change is a new numbered file). The
// files start at the baseline; a database older than it, or newer than this binary, is refused. Before migrating an
// existing database a copy goes to <dataDir>/backups/pre-migrate-<from>-to-<to>-<UTC>.db (the daily pruning leaves
// pre-* copies alone).
func (s *Store) migrate(ctx context.Context, files fs.FS, dataDir string, now func() time.Time) error {
	names, err := fs.Glob(files, "migrations/*.sql")
	if err != nil {
		return err
	}
	sort.Strings(names)
	type step struct {
		n    int
		name string
	}
	var steps []step
	latest := 0
	for _, name := range names {
		base := filepath.Base(name)
		n, err := strconv.Atoi(strings.SplitN(base, "_", 2)[0])
		if err != nil {
			return fmt.Errorf("migration %s: name must start with a number", base)
		}
		steps = append(steps, step{n, name})
		latest = max(latest, n)
	}
	if len(steps) == 0 || steps[0].n != baseline {
		return fmt.Errorf("migrations must start with %04d, the baseline", baseline)
	}
	var current int
	if err := s.W.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current > latest {
		return fmt.Errorf("database schema %d, this binary knows %d: install a newer segno or restore a backup", current, latest)
	}
	if current > 0 && current < baseline {
		return fmt.Errorf("database schema %d is older than this binary's baseline %d and cannot be upgraded", current, baseline)
	}
	backup := "" // a new database has nothing to copy
	if current > 0 && current < latest {
		dir := filepath.Join(dataDir, "backups")
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
		p := filepath.Join(dir, fmt.Sprintf("pre-migrate-%04d-to-%04d-%s.db", current, latest, now().UTC().Format("20060102T150405Z")))
		if err := s.Backup(ctx, p); err != nil {
			return fmt.Errorf("backup before migrating schema %d to %d: %w", current, latest, err)
		}
		backup = p
	}
	for _, st := range steps {
		if st.n <= current {
			continue
		}
		base := filepath.Base(st.name)
		body, err := fs.ReadFile(files, st.name)
		if err != nil {
			return err
		}
		tx, err := s.W.BeginTx(ctx, nil) // BEGIN IMMEDIATE: one process at a time
		if err != nil {
			return err
		}
		var have int // another process (a restart next to `segno passwd`) may have applied it meanwhile
		if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&have); err != nil {
			tx.Rollback()
			return err
		}
		if have >= st.n {
			tx.Rollback()
			current = have
			continue
		}
		if _, err := tx.ExecContext(ctx, string(body)); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s: %w", base, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", st.n)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		logger().Info("migrated", "from", current, "to", st.n, "file", base, "backup", backup)
		current = st.n
	}
	return nil
}

// ensureServerID creates the installation's UUID once (contract §3.6, BP-OPS-03).
func (s *Store) ensureServerID(ctx context.Context) error {
	_, err := s.W.ExecContext(ctx, "INSERT INTO meta(key, value) VALUES('server_id', ?) ON CONFLICT(key) DO NOTHING", newUUID())
	return err
}

// ServerID returns the installation's UUID.
func (s *Store) ServerID(ctx context.Context) (string, error) {
	var id string
	err := s.R.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = 'server_id'").Scan(&id)
	return id, err
}

// SchemaVersion returns the applied migration number.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.R.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

// Backup writes a consistent copy of the database to path with VACUUM INTO (REQ-OPS-02). Safe while the server runs.
// The copy is written to a temporary file and renamed atomically, and gets a fresh feed epoch so after a restore every
// client cursor answers {op: "reset"}.
func (s *Store) Backup(ctx context.Context, path string) error {
	tmp := path + ".tmp"
	os.Remove(tmp)
	if _, err := s.W.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	c, err := sql.Open("sqlite", "file:"+tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if _, err = c.ExecContext(ctx, "UPDATE meta SET value = ? WHERE key = 'feed_epoch'", NewEpoch()); err != nil {
		c.Close()
		os.Remove(tmp)
		return err
	}
	// A restored copy must never reuse a boot number of the runs after the backup (push ids, BP-PUSH-01).
	if _, err = c.ExecContext(ctx, "UPDATE meta SET value = CAST(CAST(value AS INTEGER) + 1000 AS TEXT) WHERE key = 'boot'"); err != nil {
		c.Close()
		os.Remove(tmp)
		return err
	}
	if err = c.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err = os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

func newUUID() string {
	var b [16]byte
	rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// NextBoot increments and returns the persisted boot counter (push event ids, ADR-05).
func (s *Store) NextBoot(ctx context.Context) (int64, error) {
	var n int64
	err := s.W.QueryRowContext(ctx, "INSERT INTO meta(key, value) VALUES('boot', '1') ON CONFLICT(key) DO UPDATE "+
		"SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT) RETURNING CAST(value AS INTEGER)").Scan(&n)
	return n, err
}
