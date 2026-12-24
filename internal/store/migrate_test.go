package store

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// withTestMigration is the embedded migrations plus a throwaway 0099 that is never committed as a file.
func withTestMigration(t *testing.T) fstest.MapFS {
	t.Helper()
	m := fstest.MapFS{}
	names, _ := fs.Glob(migrations, "migrations/*.sql")
	for _, n := range names {
		b, err := fs.ReadFile(migrations, n)
		if err != nil {
			t.Fatal(err)
		}
		m[n] = &fstest.MapFile{Data: b}
	}
	m["migrations/0099_test.sql"] = &fstest.MapFile{Data: []byte("CREATE TABLE migrate_test (x INTEGER) STRICT;")}
	return m
}

// atBaseline opens a database in dir with only the baseline applied (user_version 42).
func atBaseline(t *testing.T, dir string) *Store {
	t.Helper()
	b, err := fs.ReadFile(migrations, "migrations/0042_baseline.sql")
	if err != nil {
		t.Fatal(err)
	}
	s, err := open(context.Background(), dir, fstest.MapFS{"migrations/0042_baseline.sql": {Data: b}})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMigratePendingWritesPreMigrateBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	from, _ := s.SchemaVersion(ctx)
	id, _ := s.ServerID(ctx)
	s.Close()

	s, err = open(ctx, dir, withTestMigration(t))
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := s.SchemaVersion(ctx); v != 99 {
		t.Fatalf("schema %d after migrating, want 99", v)
	}
	if _, err := s.R.ExecContext(ctx, "SELECT x FROM migrate_test"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	baks, _ := filepath.Glob(filepath.Join(dir, "backups", "pre-migrate-*.db"))
	if len(baks) != 1 || !strings.HasPrefix(filepath.Base(baks[0]), "pre-migrate-"+pad4(from)+"-to-0099-") {
		t.Fatalf("pre-migrate backups %v", baks)
	}
	// The copy is the old schema with the same server id.
	b, err := Open(ctx, filepath.Dir(renameTo(t, baks[0], filepath.Join(t.TempDir(), "segno.db"))))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if v, _ := b.SchemaVersion(ctx); v != from {
		t.Fatalf("backup schema %d, want %d", v, from)
	}
	if id2, _ := b.ServerID(ctx); id2 != id {
		t.Fatalf("backup server id %q, want %q", id2, id)
	}
}

func TestMigrateFreshAndCurrentWriteNoBackup(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for range 2 { // fresh database, then one already at the newest schema
		s, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		s.Close()
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("backups/ written without a migration: %v", err)
	}
}

// A fresh database runs the baseline (42) and the steps after it, with the meta rows the baseline seeds.
func TestMigrateFreshIsBaseline(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if v, _ := s.SchemaVersion(ctx); v != latestSchema(t) || baseline != 42 {
		t.Fatalf("schema %d, baseline %d, want %d and 42", v, baseline, latestSchema(t))
	}
	var keys string
	if err := s.R.QueryRow("SELECT group_concat(key, ' ') FROM (SELECT key FROM meta ORDER BY key)").Scan(&keys); err != nil {
		t.Fatal(err)
	}
	if keys != "feed_epoch generation pruned_through_seq seq server_id" {
		t.Fatalf("meta keys %q", keys)
	}
}

// A database at the baseline runs nothing: the baseline body never sees it.
func TestMigrateBaselineDatabaseIsNoOp(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := atBaseline(t, dir)
	if _, err := s.W.ExecContext(ctx, "INSERT INTO users VALUES ('u1', 'alex', 'x', 1, 1)"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	m := fstest.MapFS{"migrations/0042_baseline.sql": {Data: []byte("SELECT no_such_function();")}}
	s, err := open(ctx, dir, m)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var n int
	if err := s.R.QueryRow("SELECT count(*) FROM users").Scan(&n); err != nil || n != 1 {
		t.Fatalf("users %d %v", n, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("backups/ written without a migration: %v", err)
	}
}

// A database from before the baseline (1..41) is refused untouched.
func TestMigrateRefusesPreBaselineDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.W.ExecContext(ctx, "PRAGMA user_version = 41"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, err = Open(ctx, dir)
	if err == nil || !strings.Contains(err.Error(), "database schema 41 is older than this binary's baseline 42") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "backups")); !os.IsNotExist(err) {
		t.Fatalf("backups/ written for a refused database: %v", err)
	}
	var v int
	if err := openRaw(t, dir).QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 41 {
		t.Fatalf("refused database changed: user_version %d %v", v, err)
	}
}

// Every version from 1 to 41 is refused the same way.
func TestMigrateRefusesEveryOlderVersion(t *testing.T) {
	ctx := context.Background()
	for v := 1; v < baseline; v++ {
		dir := t.TempDir()
		s, err := Open(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.W.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
			t.Fatal(err)
		}
		s.Close()
		if _, err := Open(ctx, dir); err == nil || !strings.Contains(err.Error(), fmt.Sprintf("database schema %d is older", v)) {
			t.Fatalf("version %d: err = %v", v, err)
		}
	}
}

func TestMigrateFilesStartAtBaseline(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m := fstest.MapFS{"migrations/0041_x.sql": {Data: []byte("SELECT 1;")}, "migrations/0042_baseline.sql": {Data: []byte("SELECT 1;")}}
	if err := s.migrate(ctx, m, dir, time.Now); err == nil || !strings.Contains(err.Error(), "must start with 0042") {
		t.Fatalf("err = %v", err)
	}
}

func TestMigrateRefusesNewerDatabase(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := open(ctx, dir, withTestMigration(t))
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	_, err = Open(ctx, dir)
	if err == nil || !strings.Contains(err.Error(), "database schema 99, this binary knows") ||
		!strings.Contains(err.Error(), "install a newer segno or restore a backup") {
		t.Fatalf("err = %v", err)
	}
}

func TestMigrateBackupName(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := atBaseline(t, dir)
	m := fstest.MapFS{"migrations/0042_baseline.sql": {Data: []byte("SELECT 1;")}, "migrations/0043_x.sql": {Data: []byte("SELECT 1;")}}
	at := time.Date(2026, 11, 12, 15, 4, 5, 0, time.FixedZone("CET", 3600))
	if err := s.migrate(ctx, m, dir, func() time.Time { return at }); err != nil {
		t.Fatal(err)
	}
	s.Close()
	if _, err := os.Stat(filepath.Join(dir, "backups", "pre-migrate-0042-to-0043-20261112T140405Z.db")); err != nil {
		t.Fatal(err)
	}
}

// TestMigrateLogs: one Info line per step with from, to, the file and the pre-migrate copy.
func TestMigrateLogs(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s := atBaseline(t, dir)
	defer s.Close()
	var buf bytes.Buffer
	Log = slog.New(slog.NewTextHandler(&buf, nil))
	defer func() { Log = nil }()
	m := fstest.MapFS{"migrations/0042_baseline.sql": {Data: []byte("SELECT 1;")},
		"migrations/0043_x.sql": {Data: []byte("SELECT 1;")}, "migrations/0044_y.sql": {Data: []byte("SELECT 1;")}}
	at := time.Date(2026, 11, 26, 9, 0, 0, 0, time.UTC)
	if err := s.migrate(ctx, m, dir, func() time.Time { return at }); err != nil {
		t.Fatal(err)
	}
	backup := filepath.Join(dir, "backups", "pre-migrate-0042-to-0044-20261126T090000Z.db")
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	want := []string{"msg=migrated from=42 to=43 file=0043_x.sql backup=" + backup, "msg=migrated from=43 to=44 file=0044_y.sql backup=" + backup}
	if len(lines) != len(want) {
		t.Fatalf("log:\n%s", buf.String())
	}
	for i, w := range want {
		if !strings.Contains(lines[i], w) {
			t.Errorf("line %d = %q, want %q", i, lines[i], w)
		}
	}
	buf.Reset()
	if err := s.migrate(ctx, m, dir, time.Now); err != nil || buf.Len() != 0 {
		t.Fatalf("up to date: err %v, log %q", err, buf.String())
	}
}

func pad4(n int) string { return fmt.Sprintf("%04d", n) }

func renameTo(t *testing.T, from, to string) string {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
	return to
}

// openRaw opens dir/segno.db without the runner, to look at a database the runner refused.
func openRaw(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "segno.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

// latestSchema is the number of the newest embedded migration.
func latestSchema(t *testing.T) int {
	t.Helper()
	names, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil || len(names) == 0 {
		t.Fatal(names, err)
	}
	var n int
	if _, err := fmt.Sscanf(filepath.Base(names[len(names)-1]), "%04d", &n); err != nil {
		t.Fatal(err)
	}
	return n
}
