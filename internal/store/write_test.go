package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestWrite(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	boom := errors.New("boom")
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO meta VALUES ('a', '1')"); err != nil {
			return err
		}
		return boom
	}); err != boom {
		t.Fatalf("err = %v", err)
	}
	if err := s.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec("INSERT INTO meta VALUES ('b', '2')")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var n int
	s.R.QueryRow("SELECT count(*) FROM meta WHERE key IN ('a', 'b')").Scan(&n)
	if n != 1 {
		t.Fatalf("rolled-back row visible or committed row missing: %d", n)
	}
}
