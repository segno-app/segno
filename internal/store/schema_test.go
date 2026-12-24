package store

import (
	"context"
	"database/sql"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var updateSchema = flag.Bool("update-schema", false, "rewrite testdata/schema.golden from a fresh database")

// schemaGolden is the schema a fresh database has after every migration. A migration changes the golden on purpose
// (go test ./internal/store -run TestSchemaGolden -update-schema).
const schemaGolden = "testdata/schema.golden"

var (
	sqlComment = regexp.MustCompile(`--[^\n]*`)
	sqlSpace   = regexp.MustCompile(`\s+`)
	sqlPunct   = regexp.MustCompile(` ?([(),]) ?`)
)

// normSQL drops comments and layout, so a reformatted CREATE (a column added by ALTER TABLE moved into the column
// list) compares equal while any change of a name, type, constraint or order does not.
func normSQL(s string) string {
	s = sqlComment.ReplaceAllString(s, "")
	s = sqlSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	return sqlPunct.ReplaceAllString(s, "$1")
}

// schemaDump lists every sqlite_master object (normalised SQL) and every table's columns, sorted.
func schemaDump(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query("SELECT type, name, tbl_name, coalesce(sql, '') FROM sqlite_master ORDER BY type, name")
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	var tables []string
	for rows.Next() {
		var typ, name, tbl, s string
		if err := rows.Scan(&typ, &name, &tbl, &s); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s %s ON %s: %s\n", typ, name, tbl, normSQL(s))
		if typ == "table" {
			tables = append(tables, name)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	for _, tbl := range tables {
		cols, err := db.Query("SELECT cid, name, type, \"notnull\", coalesce(dflt_value, 'NULL'), pk, hidden FROM pragma_table_xinfo(?)", tbl)
		if err != nil {
			t.Fatal(err)
		}
		for cols.Next() {
			var cid, notnull, pk, hidden int
			var name, typ, dflt string
			if err := cols.Scan(&cid, &name, &typ, &notnull, &dflt, &pk, &hidden); err != nil {
				t.Fatal(err)
			}
			fmt.Fprintf(&b, "column %s.%d %s %s notnull=%d default=%s pk=%d hidden=%d\n", tbl, cid, name, typ, notnull, dflt, pk, hidden)
		}
		cols.Close()
	}
	return b.String()
}

func TestSchemaGolden(t *testing.T) {
	s, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got := schemaDump(t, s.R)
	if *updateSchema {
		if err := os.MkdirAll(filepath.Dir(schemaGolden), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(schemaGolden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(schemaGolden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("schema differs from %s (a deliberate change: rerun with -update-schema)\n--- got\n%s", schemaGolden, got)
	}
}
