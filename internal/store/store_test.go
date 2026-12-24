package store

import (
	"context"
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
