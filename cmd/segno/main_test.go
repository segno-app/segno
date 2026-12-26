package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"segno/internal/auth"
	"segno/internal/store"
)

// The daily pruning keeps 7 segno-YYYY-MM-DD.db copies and never touches the pre-migrate/pre-upgrade copies.
func TestDailyBackupPrunesOnlyDailyCopies(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	dir := t.TempDir()
	keep := []string{"pre-migrate-0002-to-0003-20261101T000000Z.db", "pre-upgrade-0.10.2.db"}
	for _, n := range keep {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o640); err != nil {
			t.Fatal(err)
		}
	}
	day := time.Date(2026, 11, 1, 4, 0, 0, 0, time.Local)
	for i := range 10 {
		if err := dailyBackup(ctx, st, dir, day.AddDate(0, 0, i)); err != nil {
			t.Fatal(err)
		}
	}
	daily, _ := filepath.Glob(filepath.Join(dir, "segno-*.db"))
	if len(daily) != keptBackups || filepath.Base(daily[0]) != "segno-2026-11-04.db" {
		t.Fatalf("daily copies %v", daily)
	}
	for _, n := range keep {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Fatal(err)
		}
	}
	// Atomic backup leaves no .tmp file and replaces any stale .tmp left from an interrupted run.
	stale := filepath.Join(dir, "segno-2026-11-20.db.tmp")
	if err := os.WriteFile(stale, []byte("partial"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := dailyBackup(ctx, st, dir, time.Date(2026, 11, 20, 4, 0, 0, 0, time.Local)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("leftover temp file %s", stale)
	}
	if _, err := os.Stat(filepath.Join(dir, "segno-2026-11-20.db")); err != nil {
		t.Fatal(err)
	}
}

// autodj-dislike imports a file of album ids: comments and blanks skipped, idempotent, unknown ids counted.
func TestImportDislikes(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.W.Exec("INSERT INTO users(id, name, password_hash, created_at) VALUES('us_1', 'alex', 'x', 0)")
	for _, id := range []string{"al_a", "al_b", "al_gone"} {
		if _, err := st.W.Exec("INSERT INTO albums(id, library_id, dir, name, sort_name, sort_key, letter, artist_sort_key, "+
			"name_key, artist_key, doc, created_at, updated_at, changed_seq, song_count) "+
			"VALUES(?, 'main', ?, ?, ?, x'00', 'A', x'00', '', '', '{}', 0, 0, 1, 1)", id, id, id, id); err != nil {
			t.Fatal(err)
		}
	}
	st.W.Exec("UPDATE albums SET removed_at = 1 WHERE id = 'al_gone'")
	file := "# first pass\nal_a\n\n  al_b  # loud\nal_gone\nal_nope\n"
	r, err := importDislikes(ctx, st, "alex", "calm", file)
	if err != nil || r.added != 2 || r.present != 0 || !slices.Equal(r.unknown, []string{"al_gone", "al_nope"}) {
		t.Fatalf("first run %+v %v", r, err)
	}
	if r, err = importDislikes(ctx, st, "alex", "calm", file); err != nil || r.added != 0 || r.present != 2 {
		t.Fatalf("second run %+v %v", r, err)
	}
	if _, err := importDislikes(ctx, st, "nobody", "work", file); err == nil {
		t.Fatal("unknown user accepted")
	}
	if _, err := importDislikes(ctx, st, "alex", "workout", file); err == nil {
		t.Fatal("unknown station accepted")
	}
}

// useradd creates a non-admin user by default (or an admin with --admin) who can log in; a taken name is refused.
func TestUseradd(t *testing.T) {
	if admin, name, err := useraddArgs([]string{"qatester"}); err != nil || admin || name != "qatester" {
		t.Fatalf("args %v %q %v", admin, name, err)
	}
	if admin, name, err := useraddArgs([]string{"--admin", "boss"}); err != nil || !admin || name != "boss" {
		t.Fatalf("args %v %q %v", admin, name, err)
	}
	for _, bad := range [][]string{nil, {"--admin"}, {"a", "b"}, {"--root", "a"}} {
		if _, _, err := useraddArgs(bad); err == nil {
			t.Fatalf("args %q accepted", bad)
		}
	}
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	auth.BcryptCost = 4
	a := &auth.Auth{St: st, Now: time.Now}
	if err := a.EnsureAdmin(ctx, "alex", "secret-password"); err != nil {
		t.Fatal(err)
	}
	u, err := a.AddUser(ctx, "qatester", "qa-password", false)
	if err != nil || u.IsAdmin || u.ID == "u_1" {
		t.Fatalf("add %+v %v", u, err)
	}
	if _, got, _, err := a.Login(ctx, "qatester", "qa-password", auth.Device{ID: "dv_qa", Name: "qa"}); err != nil || got.ID != u.ID || got.IsAdmin {
		t.Fatalf("login %+v %v", got, err)
	}
	if _, err := a.AddUser(ctx, "qatester", "qa-password", true); err != auth.ErrUserExists {
		t.Fatalf("duplicate: %v", err)
	}
	if _, err := a.AddUser(ctx, "alex", "qa-password", false); err != auth.ErrUserExists {
		t.Fatalf("duplicate of admin: %v", err)
	}
	if _, err := a.AddUser(ctx, "short", "1234567", false); err != auth.ErrPasswordShort {
		t.Fatalf("short password: %v", err)
	}
	if u, err := a.AddUser(ctx, "boss", "boss-password", true); err != nil || !u.IsAdmin {
		t.Fatalf("admin %+v %v", u, err)
	}
}

// segno token: create prints only the token on stdout and it authenticates; list shows the device with
// its user; revoke removes it and the token is refused; an unknown user or device is an error.
func TestTokenCommand(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	auth.BcryptCost = 4
	a := &auth.Auth{St: st, Now: time.Now}
	if err := a.EnsureAdmin(ctx, "alex", "secret-password"); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, error) {
		var out, info strings.Builder
		err := tokenCmd(ctx, a, &out, &info, args, "usage")
		return out.String(), err
	}
	out, err := run("create", "Pixel built-in")
	tok := strings.TrimSpace(out)
	if err != nil || len(tok) != 43 || strings.Contains(tok, "\n") {
		t.Fatalf("create: %q %v", out, err)
	}
	u, d, err := a.Authenticate(ctx, tok)
	if err != nil || u.Name != "alex" {
		t.Fatalf("authenticate: %+v %v", u, err)
	}
	if list, _ := run("list"); !strings.Contains(list, d.ID) || !strings.Contains(list, "Pixel built-in") ||
		!strings.Contains(list, "active") {
		t.Fatalf("list:\n%s", list)
	}
	if _, err := run("create", "--user", "nobody", "x"); err == nil {
		t.Fatal("unknown user accepted")
	}
	for _, bad := range [][]string{{"create"}, {"create", "--user"}, {"create", "--platform", "android", "x"}, {"revoke"}, {"list", "x"}, {"rotate"}} {
		if _, err := run(bad...); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if names, err := a.SetPassword(ctx, "alex", "new-password"); err != nil || len(names) != 1 || names[0] != "Pixel built-in" ||
		!strings.Contains(signedOutLine(names), "Pixel built-in") {
		t.Fatalf("passwd signed out %q %v", names, err)
	}
	if _, _, err := a.Authenticate(ctx, tok); err == nil {
		t.Fatal("token works after a password change")
	}
	if _, err := run("revoke", d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Authenticate(ctx, tok); err == nil {
		t.Fatal("revoked token still works")
	}
	if _, err := run("revoke", d.ID); err == nil {
		t.Fatal("second revoke accepted")
	}
}

// BP-AUTH-04: the first admin's password from the environment or from a file (container secrets).
func TestAdminPassword(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(f, []byte("from-the-file\n"), 0o600)
	t.Setenv("SEGNO_ADMIN_PASSWORD", "")
	t.Setenv("SEGNO_ADMIN_PASSWORD_FILE", f)
	if pw, err := adminPassword(); err != nil || pw != "from-the-file" {
		t.Errorf("file: %q %v", pw, err)
	}
	t.Setenv("SEGNO_ADMIN_PASSWORD", "x")
	if _, err := adminPassword(); err == nil {
		t.Error("both set: no error")
	}
	t.Setenv("SEGNO_ADMIN_PASSWORD_FILE", "")
	if pw, err := adminPassword(); err != nil || pw != "x" {
		t.Errorf("variable: %q %v", pw, err)
	}
}

// An empty password file is an error, not "no admin".
func TestAdminPasswordEmptyFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "pw")
	os.WriteFile(f, []byte("\n"), 0o600)
	t.Setenv("SEGNO_ADMIN_PASSWORD", "")
	t.Setenv("SEGNO_ADMIN_PASSWORD_FILE", f)
	if _, err := adminPassword(); err == nil {
		t.Error("empty file: no error")
	}
}
