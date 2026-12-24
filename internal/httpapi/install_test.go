package httpapi

import (
	"context"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"segno/internal/auth"
)

// One entry per installation (BP-AUTH-09): a sign-in with a new device id from an installation Segno knows signs in to
// that entry; the installation's other entries go, and their tokens with them.
func TestSignInReusesTheInstallationsEntry(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	hdr := func(install string) string {
		return "installId=" + install + "; name=Laptop; platform=linux; app=segno-linux; appVersion=0.1.1; kind=laptop; player=1"
	}
	login := func(id, install string) (string, string) {
		e.t.Helper()
		var a struct {
			Token  string
			Device struct{ ID string }
		}
		e.token = ""
		e.do("POST", "/api/v1/auth/login", fmt.Sprintf(`{"username":"alice","password":"secret-password","device":{"id":%q}}`, id),
			200, &a, "Segno-Device", hdr(install))
		return a.Token, a.Device.ID
	}
	rows := func(install string) (n int) {
		e.st.R.QueryRow("SELECT count(*) FROM devices WHERE install_id = ?", install).Scan(&n)
		return
	}
	first, id := login("run-1", "inst-a")
	if id != "run-1" {
		t.Fatalf("first sign-in: device %q", id)
	}
	second, id := login("run-2", "inst-a") // a test tool, or a client that lost its id but kept its install id
	if id != "run-1" || rows("inst-a") != 1 {
		t.Fatalf("second sign-in: device %q, %d entries", id, rows("inst-a"))
	}
	old := &client{t: t, base: srv.URL, token: first}
	if code, _, _ := old.call("GET", "/api/v1/me", ""); code != 401 {
		t.Fatalf("the replaced token: %d", code)
	}
	(&client{t: t, base: srv.URL, token: second}).must(200, "GET", "/api/v1/me", "", "Segno-Device", hdr("inst-a"))

	// Two entries of one installation from before (a client that changed its id scheme): a sign-in with either keeps that one.
	tok, _ := login("plain", "inst-b")
	e.st.W.Exec("INSERT INTO devices(id, user_id, name, token_hash, created_at, last_seen_at, install_id) " +
		"SELECT 'plain-suffix', user_id, 'Laptop', x'0102', 0, 0, install_id FROM devices WHERE id = 'plain'")
	if _, id := login("plain-suffix", "inst-b"); id != "plain-suffix" || rows("inst-b") != 1 {
		t.Fatalf("sign-in with one of two entries: %q, %d entries", id, rows("inst-b"))
	}
	if code, _, _ := (&client{t: t, base: srv.URL, token: tok}).call("GET", "/api/v1/me", ""); code != 401 {
		t.Fatalf("the other entry's token: %d", code)
	}

	// Another account on the same installation keeps its own entry, and bob's sign-in with alice's id is still refused
	// unless bob has an entry of this installation.
	if _, err := e.srv.Auth.AddUser(context.Background(), "bob", "bob-password-1", false); err != nil {
		t.Fatal(err)
	}
	e.token = ""
	e.do("POST", "/api/v1/auth/login", `{"username":"bob","password":"bob-password-1","device":{"id":"run-1"}}`, 400, nil,
		"Segno-Device", hdr("inst-a"))
	var b struct{ Device struct{ ID string } }
	e.do("POST", "/api/v1/auth/login", `{"username":"bob","password":"bob-password-1","device":{"id":"run-1-bob"}}`, 200, &b,
		"Segno-Device", hdr("inst-a"))
	e.do("POST", "/api/v1/auth/login", `{"username":"bob","password":"bob-password-1","device":{"id":"run-1"}}`, 200, &b,
		"Segno-Device", hdr("inst-a"))
	if b.Device.ID != "run-1-bob" || rows("inst-a") != 2 {
		t.Fatalf("bob: device %q, %d entries of the installation", b.Device.ID, rows("inst-a"))
	}
}

// A token made on the Devices page for an installation Segno knows: its first request joins the known entry, which keeps
// its id and reported name and takes the token and the new label; the old token stops working (BP-AUTH-09).
func TestNewTokenJoinsTheInstallationsEntry(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ctx := context.Background()
	hdr := "installId=phone-1; name=Galaxy; platform=android; app=segno-android; appVersion=1.4.2; kind=phone; player=1"
	issue := func(label string) *client {
		tok, d, err := e.srv.Auth.IssueToken(ctx, "alice", label)
		if err != nil {
			t.Fatal(err)
		}
		return &client{t: t, base: srv.URL, token: tok, id: d.ID}
	}
	first := issue("Phone")
	me := first.must(200, "GET", "/api/v1/me", "", "Segno-Device", hdr)
	id := me["device"].(map[string]any)["id"]
	second := issue("Phone after reinstall")
	me = second.must(200, "GET", "/api/v1/me", "", "Segno-Device", hdr)
	if got := me["device"].(map[string]any); got["id"] != id || got["name"] != "Galaxy" {
		t.Fatalf("second token's device: %v, want id %v", got, id)
	}
	if code, _, _ := first.call("GET", "/api/v1/me", ""); code != 401 {
		t.Fatalf("the first token: %d", code)
	}
	var n int
	var label string
	e.st.R.QueryRow("SELECT count(*), max(label) FROM devices WHERE user_id = ? AND id != 'admin-web' AND install_id = 'phone-1'", e.userID()).Scan(&n, &label)
	if n != 1 || label != "Phone after reinstall" {
		t.Fatalf("%d entries, label %q", n, label)
	}
	if second.must(200, "GET", "/api/v1/me", "")["device"].(map[string]any)["id"] != id {
		t.Fatal("a later request without the header")
	}
	// A signed-out entry of the installation is signed in again by a new token.
	second.must(204, "POST", "/api/v1/auth/logout", "")
	third := issue("Phone again")
	third.must(200, "GET", "/api/v1/me", "", "Segno-Device", hdr)
	var at *int64
	var active bool
	e.st.R.QueryRow("SELECT signed_out_at, token_hash IS NOT NULL FROM devices WHERE id = ?", id).Scan(&at, &active)
	if at != nil || !active {
		t.Fatalf("revived entry: signed_out_at %v, active %v", at, active)
	}
	// A token for a new installation stays its own entry.
	other := issue("Tablet")
	if me := other.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=tab-1; name=Tab; platform=android; player=1"); me["device"].(map[string]any)["id"] != other.id {
		t.Fatalf("new installation: %v", me["device"])
	}
}

// Device retention (BP-AUTH-10): a year unused signs a device out; a signed-out device goes 30 days after its sign-out;
// the web page's device is left alone.
func TestDeviceRetention(t *testing.T) {
	e := newAPI(t)
	ctx := context.Background()
	day := int64(24 * time.Hour / time.Millisecond)
	now := time.Now()
	nowMs := now.UnixMilli()
	u := e.userID()
	for _, d := range []struct {
		id        string
		seen      int64
		token     bool
		signedOut any
	}{
		{"fresh", nowMs - 300*day, true, nil},
		{"year", nowMs - 366*day, true, nil},
		{"out-29", nowMs - 400*day, false, nowMs - 29*day},
		{"out-31", nowMs - 31*day, false, nowMs - 31*day},
		{"admin-web", nowMs - 400*day, false, nowMs - 400*day},
	} {
		var th any
		if d.token {
			th = []byte(d.id)
		}
		e.st.W.Exec("DELETE FROM devices WHERE id = ?", d.id)
		if _, err := e.st.W.Exec("INSERT INTO devices(id, user_id, name, token_hash, created_at, last_seen_at, signed_out_at) "+
			"VALUES(?, ?, ?, ?, 0, ?, ?)", d.id, u, d.id, th, d.seen, d.signedOut); err != nil {
			t.Fatal(err)
		}
	}
	a := &auth.Auth{St: e.st, Now: func() time.Time { return now }}
	out, gone, err := a.PruneDevices(ctx)
	if err != nil || out != 1 || gone != 1 {
		t.Fatalf("first pass: signed out %d, deleted %d, %v", out, gone, err)
	}
	state := func() string {
		var s string
		e.st.R.QueryRow("SELECT group_concat(id || ':' || (token_hash IS NOT NULL), ' ') FROM (SELECT * FROM devices " +
			"WHERE id IN ('fresh', 'year', 'out-29', 'out-31', 'admin-web') ORDER BY id)").Scan(&s)
		return s
	}
	if got, want := state(), "admin-web:0 fresh:1 out-29:0 year:0"; got != want {
		t.Fatalf("after the first pass: %q, want %q", got, want)
	}
	now = now.Add(31 * 24 * time.Hour)
	if _, _, err := a.PruneDevices(ctx); err != nil {
		t.Fatal(err)
	}
	if got, want := state(), "admin-web:0 fresh:1"; got != want {
		t.Fatalf("31 days later: %q, want %q", got, want)
	}
	// Sign-out and `segno passwd` set the time; a new sign-in clears it.
	signedOutAt := func(id string) *int64 {
		var at *int64
		e.st.R.QueryRow("SELECT signed_out_at FROM devices WHERE id = ?", id).Scan(&at)
		return at
	}
	e.token = ""
	var a1 struct{ Token string }
	e.do("POST", "/api/v1/auth/login", `{"username":"alice","password":"secret-password","device":{"id":"lap"}}`, 200, &a1)
	e.token = a1.Token
	e.do("POST", "/api/v1/auth/logout", "", 204, nil)
	if signedOutAt("lap") == nil {
		t.Fatal("logout left no signed_out_at")
	}
	e.token = ""
	e.do("POST", "/api/v1/auth/login", `{"username":"alice","password":"secret-password","device":{"id":"lap"}}`, 200, nil)
	if signedOutAt("lap") != nil {
		t.Fatal("a sign-in kept signed_out_at")
	}
	if _, err := e.srv.Auth.SetPassword(ctx, "alice", "secret-password-2"); err != nil {
		t.Fatal(err)
	}
	if signedOutAt("lap") == nil {
		t.Fatal("segno passwd left no signed_out_at")
	}
}

// First requests of a new token at the same moment: one moves the token, the others find it moved; all of them are the
// installation's entry, and none signs the others out (BP-AUTH-09).
func TestNewTokenFirstRequestsAtOnce(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ctx := context.Background()
	hdr := "installId=mac-9; name=Mac; platform=macos; app=segno-macos; appVersion=3.2.0; kind=desktop; player=1"
	tok, d, err := e.srv.Auth.IssueToken(ctx, "alice", "Mac")
	if err != nil {
		t.Fatal(err)
	}
	(&client{t: t, base: srv.URL, token: tok}).must(200, "GET", "/api/v1/me", "", "Segno-Device", hdr)
	tok2, _, err := e.srv.Auth.IssueToken(ctx, "alice", "Mac again")
	if err != nil {
		t.Fatal(err)
	}
	c := &client{t: t, base: srv.URL, token: tok2}
	ids := make(chan any, 6)
	for range 6 {
		go func() {
			code, _, out := c.call("GET", "/api/v1/me", "", "Segno-Device", hdr)
			if code != 200 {
				ids <- code
				return
			}
			ids <- out["device"].(map[string]any)["id"]
		}()
	}
	for range 6 {
		if got := <-ids; got != d.ID {
			t.Errorf("a first request: %v, want %s", got, d.ID)
		}
	}
	var n int
	e.st.R.QueryRow("SELECT count(*) FROM devices WHERE install_id = 'mac-9'").Scan(&n)
	if n != 1 {
		t.Fatalf("%d entries", n)
	}
}
