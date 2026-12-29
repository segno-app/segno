package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

func TestOpenMigrateServerIDBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.ServerID(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Fatalf("server id %q is not a v4 UUID", id)
	}
	if v, _ := s.SchemaVersion(ctx); v < 1 {
		t.Fatalf("schema version %d", v)
	}
	bak := filepath.Join(t.TempDir(), "copy.db")
	if err := s.Backup(ctx, bak); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// The id survives a reopen, and a restored backup carries the same id.
	for _, d := range []string{dir, filepath.Dir(bak)} {
		if d != dir {
			if err := os.Rename(bak, filepath.Join(d, "segno.db")); err != nil {
				t.Fatal(err)
			}
		}
		s2, err := Open(ctx, d)
		if err != nil {
			t.Fatal(err)
		}
		id2, _ := s2.ServerID(ctx)
		s2.Close()
		if id2 != id {
			t.Fatalf("server id changed: %q -> %q", id, id2)
		}
	}
}

func TestMigration0044PreservesConflictingLegacyPlaysAndInitializesPlayInstance(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "segno.db")

	// Build a populated v1 database at schema version 43 (before migration 0044).
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"migrations/0042_baseline.sql", "migrations/0043_window_colors.sql"} {
		body, err := migrations.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.Exec(string(body)); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if _, err := raw.Exec(`
		PRAGMA user_version = 43;
		INSERT INTO users(id, name, password_hash, is_admin, created_at) VALUES('u_1', 'alice', 'x', 1, 1);
		INSERT INTO devices(id, user_id, name, platform, token_hash, created_at, last_seen_at) VALUES
			('dev_a', 'u_1', 'Phone', 'android', X'01', 1, 1),
			('dev_b', 'u_1', 'Mac', 'macos', X'02', 1, 1);
		INSERT INTO plays(device_id, play_id, user_id, song_id, played_at, played_ms, source) VALUES
			('dev_a', 'local-1', 'u_1', 'so_1', 1000, 180000, 'offline'),
			('dev_b', 'local-1', 'u_1', 'so_2', 2000, 200000, 'offline');
		INSERT INTO queues(id, user_id, name, items, current_index, position_ms, position_at, state, version, updated_at, updated_by, created_at, created_by) VALUES
			('q_legacy', 'u_1', 'Legacy', '["so_1","so_2"]', 1, 5000, 1000, 'paused', 1, 1000, 'dev_a', 1000, 'dev_a');
	`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	// Opening via store.Open applies migration 0044.
	st, err := Open(ctx, dir)
	if err != nil {
		t.Fatalf("Open after v43: %v", err)
	}
	defer st.Close()

	// Both legacy plays must be preserved (no silent deletion), with distinct play_ids.
	var playCount int
	if err := st.R.QueryRow("SELECT count(*) FROM plays WHERE user_id = 'u_1'").Scan(&playCount); err != nil {
		t.Fatal(err)
	}
	if playCount != 2 {
		t.Fatalf("expected 2 preserved plays, got %d", playCount)
	}

	// Legacy queue must have a persisted non-empty play_instance_id.
	var pi sql.NullString
	if err := st.R.QueryRow("SELECT play_instance_id FROM queues WHERE id = 'q_legacy'").Scan(&pi); err != nil {
		t.Fatal(err)
	}
	if !pi.Valid || pi.String == "" {
		t.Fatalf("expected initialized play_instance_id, got %+v", pi)
	}
}
