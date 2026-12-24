package httpapi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"segno/internal/auth"
)

// The web Users page (BP-AUTH-06, BP-AUTH-11): an admin adds a user who can then sign in to the API and the web, sets a
// password (signing the user's devices out), and deletes the user with everything that is theirs. An admin cannot
// delete themselves there, and the last admin cannot be deleted at all.
func TestUsersPage(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	a := adminClient(t, srv)
	if code, body := a.get("/users"); code != 200 || !strings.Contains(body, "alice") {
		t.Fatalf("users page: %d", code)
	}
	add := func(name, pw, pw2 string) string {
		res := a.post("/users/new", url.Values{"username": {name}, "password": {pw}, "password2": {pw2}})
		loc, _ := url.QueryUnescape(res.Header.Get("Location"))
		return loc
	}
	if loc := add("dave", "dave-password", "other-password"); !strings.Contains(loc, "differ") {
		t.Fatalf("mismatch: %s", loc)
	}
	if loc := add(" dave", "dave-password", "dave-password"); !strings.Contains(loc, "bad=1") {
		t.Fatalf("bad name: %s", loc)
	}
	if loc := add("dave", "dave-password", "dave-password"); strings.Contains(loc, "bad=1") {
		t.Fatalf("add: %s", loc)
	}
	if loc := add("dave", "dave-password", "dave-password"); !strings.Contains(loc, "exists") {
		t.Fatalf("duplicate: %s", loc)
	}
	e.token = ""
	var login struct{ Token string }
	e.do("POST", "/api/v1/auth/login", `{"username":"dave","password":"dave-password","device":{"id":"daves-phone","name":"x","platform":"android"}}`, 200, &login)
	e.token = login.Token
	var me struct {
		ID      string
		IsAdmin bool
	}
	e.do("GET", "/api/v1/me", "", 200, &me)
	if me.IsAdmin {
		t.Fatal("dave is an admin")
	}
	// A new password signs dave's devices out.
	res := a.post("/users/password", url.Values{"username": {"dave"}, "password": {"dave-password-2"}, "password2": {"dave-password-2"}})
	if loc, _ := url.QueryUnescape(res.Header.Get("Location")); !strings.Contains(loc, "Signed out") {
		t.Fatalf("set password: %s", loc)
	}
	e.do("GET", "/api/v1/me", "", 401, nil)
	e.token = ""
	e.do("POST", "/api/v1/auth/login", `{"username":"dave","password":"dave-password-2","device":{"id":"daves-phone","name":"x","platform":"android"}}`, 200, &login)
	e.token = login.Token
	// Dave's own state, then the delete takes all of it and nothing of alice's.
	var alice string
	e.st.R.QueryRow("SELECT id FROM users WHERE name = 'alice'").Scan(&alice)
	for _, q := range []string{
		"INSERT INTO user_albums(user_id, album_id, rating, ud_seq) VALUES ('" + me.ID + "', 'al_x', 5, 1), ('" + alice + "', 'al_x', 2, 2)",
		"INSERT INTO user_settings(user_id, key, value) VALUES ('" + me.ID + "', 'k', 'v')",
		"INSERT INTO playlists(id, owner_id, name, sort_key, version, created_at, updated_at, changed_seq) VALUES ('pl_d', '" + me.ID + "', 'D', x'', 1, 0, 0, 1)",
		"INSERT INTO playlist_songs(playlist_id, pos, song_id) VALUES ('pl_d', 0, 'so_x')",
	} {
		if _, err := e.st.W.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	if res := a.post("/users/delete", url.Values{"username": {"alice"}}); !strings.Contains(res.Header.Get("Location"), "bad=1") {
		t.Fatal("alice deleted herself")
	}
	if res := a.post("/users/delete", url.Values{"username": {"dave"}}); strings.Contains(res.Header.Get("Location"), "bad=1") {
		t.Fatalf("delete: %s", res.Header.Get("Location"))
	}
	e.do("GET", "/api/v1/me", "", 401, nil)
	for q, want := range map[string]int{
		"SELECT count(*) FROM users WHERE name = 'dave'":                          0,
		"SELECT count(*) FROM devices WHERE user_id = '" + me.ID + "'":            0,
		"SELECT count(*) FROM user_albums WHERE user_id = '" + me.ID + "'":        0,
		"SELECT count(*) FROM user_settings WHERE user_id = '" + me.ID + "'":      0,
		"SELECT count(*) FROM playlists WHERE id = 'pl_d' AND removed_at IS NULL": 0,
		"SELECT count(*) FROM playlist_songs WHERE playlist_id = 'pl_d'":          0,
		"SELECT count(*) FROM user_albums WHERE user_id = '" + alice + "'":        1,
	} {
		var n int
		if err := e.st.R.QueryRow(q).Scan(&n); err != nil || n != want {
			t.Errorf("%s: %d (%v), want %d", q, n, err, want)
		}
	}
	// The last admin stays, even from the CLI's DeleteUser.
	if _, _, err := e.srv.Auth.DeleteUser(context.Background(), "alice"); !errors.Is(err, auth.ErrLastAdmin) {
		t.Fatalf("last admin: %v", err)
	}
	if _, _, err := e.srv.Auth.DeleteUser(context.Background(), "nobody"); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("unknown user: %v", err)
	}
	if code, _ := a.get("/users"); code != http.StatusOK {
		t.Fatal("alice signed out")
	}
}
