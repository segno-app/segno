package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"
	"time"

	"segno/internal/auth"
	"segno/internal/config"
)

// "back" is a path on this server; a tab or another control byte, a scheme, a host or a leading // or /\ falls back to
// the default page ("/\t/evil.example/x" would become //evil.example/x in the browser).
func TestBackRedirectStaysLocal(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	a := adminClient(t, srv)
	post := func(back string) string {
		req, _ := http.NewRequest("POST", srv.URL+"/artwork/refetch", strings.NewReader(url.Values{"kind": {"album"}, "id": {"x"}, "back": {back}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", srv.URL)
		for _, c := range a.Jar.Cookies(&url.URL{Path: "/"}) {
			req.AddCookie(c)
		}
		res, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("back %q: %d", back, res.StatusCode)
		}
		return res.Header.Get("Location")
	}
	for _, back := range []string{"/\t/evil.example/x", "/\x01x", "/a\x7fb", "//evil.example", "/\\evil.example", "https://evil.example/", "evil.example", "/a\nb", "/a\rb", " //evil.example"} {
		if loc := post(back); strings.Contains(loc, "evil") || !strings.HasPrefix(loc, "/albums/x") {
			t.Errorf("back %q went to %q", back, loc)
		}
	}
	for _, back := range []string{"/devices", "/albums/al_1?open=3", "/queues#q1"} {
		if loc := post(back); !strings.HasPrefix(loc, strings.SplitN(strings.SplitN(back, "#", 2)[0], "?", 2)[0]) {
			t.Errorf("back %q went to %q", back, loc)
		}
	}
}

// Every user signs in to the web page under a web session of their own (ADR-09, BP-AUTH-06): bob's login leaves
// alice's session alone, bob sees the library but gets 403 on the admin pages and forms, which his menu leaves out.
func TestWebLoginPerUser(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	a := adminClient(t, srv)
	if _, err := e.srv.Auth.AddUser(context.Background(), "bob", "bob-password-1", false); err != nil {
		t.Fatal(err)
	}
	jar := &cookieJar{}
	b := &admin{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, t, srv.URL}
	res := b.post("/login", url.Values{"username": {"bob"}, "password": {"bob-password-1"}})
	if res.Header.Get("Location") != "/" || len(res.Cookies()) == 0 {
		t.Fatalf("bob's web login: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	jar.c = res.Cookies()[0]
	code, body := b.get("/")
	if code != 200 || strings.Contains(body, `href="/overview"`) || strings.Contains(body, `href="/users"`) ||
		!strings.Contains(body, `href="/devices"`) || strings.Contains(body, "<small>Admin</small>") {
		t.Fatalf("bob's albums page: %d", code)
	}
	for _, path := range []string{"/overview", "/inbox", "/trash", "/users", "/artwork/choose?kind=album&id=x"} {
		if code, _ := b.get(path); code != http.StatusForbidden {
			t.Errorf("bob GET %s: %d", path, code)
		}
	}
	for _, path := range []string{"/artwork/refetch", "/inbox/retry", "/users/new", "/users/delete", "/integrity/check"} {
		if res := b.post(path, url.Values{"username": {"alice"}}); res.StatusCode != http.StatusForbidden {
			t.Errorf("bob POST %s: %d", path, res.StatusCode)
		}
	}
	if code, _ := a.get("/overview"); code != http.StatusOK {
		t.Fatalf("alice's web session after bob's login: %d", code)
	}
	if webDeviceOf(t, e, "alice") == webDeviceOf(t, e, "bob") {
		t.Fatal("one web device for two users")
	}
	var n int
	e.st.R.QueryRow("SELECT count(*) FROM devices WHERE id IN (?, ?) AND token_hash IS NOT NULL", webDeviceOf(t, e, "alice"), webDeviceOf(t, e, "bob")).Scan(&n)
	if n != 2 {
		t.Fatalf("signed-in web sessions: %d", n)
	}
	// Bob's Devices page lists his own devices only and offers no user choice.
	if _, _, err := e.srv.Auth.IssueToken(context.Background(), "alice", "Alices Pixel"); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.srv.Auth.IssueToken(context.Background(), "bob", "Bobs Pixel"); err != nil {
		t.Fatal(err)
	}
	if code, body := b.get("/devices"); code != 200 || strings.Contains(body, "Alices Pixel") || !strings.Contains(body, "Bobs Pixel") ||
		strings.Contains(body, `name="user"`) {
		t.Fatalf("bob's devices page: %d", code)
	}
	if _, body := a.get("/devices"); !strings.Contains(body, "Alices Pixel") || !strings.Contains(body, "Bobs Pixel") {
		t.Fatal("alice's devices page lacks a user's device")
	}
}

// The sign-in's device.id ends up in HTML attributes of the web remote, so it is
// limited to printable ASCII without quotes, angle brackets, backslash and spaces, up to 128 bytes (BP-AUTH-07).
func TestLoginRefusesOddDeviceIDs(t *testing.T) {
	e := newAPI(t)
	e.token = ""
	bad := []string{"x\" onmouseover=\"alert(1)", "it's", "a<b", "a>b", "a\\b", "a b", "a\tb", "a\nb", "a\x7fb", "é", strings.Repeat("a", 129)}
	for _, id := range bad {
		body, _ := json.Marshal(map[string]any{"username": "alice", "password": "secret-password",
			"device": map[string]string{"id": id, "name": "Evil", "platform": "android"}})
		var p struct {
			Errors []struct{ Field string }
		}
		e.do("POST", "/api/v1/auth/login", string(body), 400, &p)
		if len(p.Errors) != 1 || p.Errors[0].Field != "device.id" {
			t.Errorf("id %q: problem %+v", id, p)
		}
	}
	// What the clients send keeps working: a UUID in either case, the 128-byte limit, dots, colons and underscores.
	for _, id := range []string{"0d3c0000-0000-4000-8000-000000000001", "0D3C0000-0000-4000-8000-00000000ABCD", strings.Repeat("a", 128), "mac_1.local:7", "d1"} {
		body, _ := json.Marshal(map[string]any{"username": "alice", "password": "secret-password",
			"device": map[string]string{"id": id, "name": "Fine", "platform": "android"}})
		e.do("POST", "/api/v1/auth/login", string(body), 200, nil)
	}
}

// A sign-in with another user's device id (or their web session's) does not take the row over (BP-AUTH-08).
func TestLoginRefusesAnotherUsersDevice(t *testing.T) {
	e := newAPI(t)
	if _, err := e.srv.Auth.AddUser(context.Background(), "bob", "bob-password-1", false); err != nil {
		t.Fatal(err)
	}
	owner := func(id string) string {
		var u string
		e.st.R.QueryRow("SELECT user_id FROM devices WHERE id = ?", id).Scan(&u)
		return u
	}
	aliceTok := e.token
	var me struct{ ID string }
	e.do("GET", "/api/v1/me", "", 200, &me)
	e.token = ""
	// alice's web session row comes from the web login, the only way to get one (BP-AUTH-08).
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	adminClient(t, srv)
	for _, id := range []string{"0d3c0000-0000-4000-8000-000000000001", webDeviceOf(t, e, "alice")} {
		var p struct{ Errors []struct{ Field string } }
		e.do("POST", "/api/v1/auth/login", `{"username":"bob","password":"bob-password-1","device":{"id":"`+id+`","name":"x","platform":"android"}}`, 400, &p)
		if len(p.Errors) != 1 || p.Errors[0].Field != "device.id" {
			t.Errorf("%s: problem %+v", id, p)
		}
		if owner(id) != me.ID {
			t.Errorf("%s: owner changed to %s", id, owner(id))
		}
	}
	// Alice's token still works, and bob signs in with an id of his own.
	e.token = aliceTok
	e.do("GET", "/api/v1/me", "", 200, nil)
	e.token = ""
	e.do("POST", "/api/v1/auth/login", `{"username":"bob","password":"bob-password-1","device":{"id":"bobs-phone","name":"x","platform":"android"}}`, 200, nil)
}

// Web session ids (admin-web, admin-web-<user>) belong to the browser login. The API sign-in refuses them for every
// account, also where no row exists yet, and also for their own user (it would sign the web cookie out) (BP-AUTH-08).
func TestAPILoginRefusesAdminWeb(t *testing.T) {
	e := newAPI(t)
	if _, err := e.srv.Auth.AddUser(context.Background(), "bob", "bob-password-1", false); err != nil {
		t.Fatal(err)
	}
	e.token = ""
	for _, user := range []string{"bob:bob-password-1", "alice:secret-password"} {
		name, pw, _ := strings.Cut(user, ":")
		for _, id := range []string{"admin-web", "admin-web-u_1", "admin-web-x"} {
			var p struct{ Errors []struct{ Field string } }
			e.do("POST", "/api/v1/auth/login", `{"username":"`+name+`","password":"`+pw+`","device":{"id":"`+id+`","name":"x","platform":"web"}}`, 400, &p)
			if len(p.Errors) != 1 || p.Errors[0].Field != "device.id" {
				t.Errorf("%s %s: problem %+v", name, id, p)
			}
		}
	}
	var n int
	e.st.R.QueryRow("SELECT count(*) FROM devices WHERE id LIKE 'admin-web%'").Scan(&n)
	if n != 0 {
		t.Fatalf("admin-web rows after refused sign-ins: %d", n)
	}
	// The admin's web login still works, and an API sign-in of the admin does not sign the web cookie out.
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	a := adminClient(t, srv)
	e.do("POST", "/api/v1/auth/login", `{"username":"alice","password":"secret-password","device":{"id":"admin-web","name":"x","platform":"web"}}`, 400, nil)
	res, err := a.Get(srv.URL + "/overview")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("web session after the refused API sign-in: %d", res.StatusCode)
	}
}

// BP-AUTH-13, BP-SEC-07: behind a trusted proxy the web cookie is Secure and each client has its own sign-in limit;
// pages and API answers carry their security headers.
func TestBehindTrustedProxy(t *testing.T) {
	st, now := testStore(t)
	s := setupServer(st, now, &config.Config{ServerName: "Test", Proxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	post := func(path, from string, form url.Values) *http.Response {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://"+req.URL.Host)
		req.Header.Set("X-Forwarded-For", from)
		req.Header.Set("X-Forwarded-Proto", "https")
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res
	}
	res := post("/setup", "203.0.113.1", url.Values{"username": {"alex"}, "password": {"secret-pass"}, "password2": {"secret-pass"}})
	if c := res.Cookies(); res.StatusCode != http.StatusSeeOther || len(c) == 0 || !c[0].Secure {
		t.Fatalf("setup over HTTPS: %d, cookies %v", res.StatusCode, c)
	}
	for range auth.LimitFailures {
		post("/login", "203.0.113.2", url.Values{"username": {"alex"}, "password": {"wrong-password"}})
	}
	good := url.Values{"username": {"alex"}, "password": {"secret-pass"}}
	if res := post("/login", "203.0.113.2", good); res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("the failing client: %d", res.StatusCode)
	}
	if res := post("/login", "203.0.113.1", good); res.Header.Get("Location") != "/" {
		t.Fatalf("another client behind the proxy: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	for _, path := range []string{"/login", "/api/v1/health"} {
		res, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.Header.Get("X-Content-Type-Options") != "nosniff" || res.Header.Get("Referrer-Policy") != "same-origin" ||
			path == "/login" && !strings.Contains(res.Header.Get("Content-Security-Policy"), "default-src 'self'") {
			t.Errorf("%s: headers %v", path, res.Header)
		}
	}
}

// ADR-09: a web session unused for 30 days is refused also as a bearer token.
func TestIdleWebSessionAsBearer(t *testing.T) {
	st, now := testStore(t)
	s := setupServer(st, now, &config.Config{ServerName: "Test"})
	srv := httptest.NewServer(s.Handler())
	defer srv.Close()
	b := browser(srv, t)
	res := b.post("/setup", url.Values{"username": {"alex"}, "password": {"secret-pass"}, "password2": {"secret-pass"}})
	token := res.Cookies()[0].Value
	me := func() int {
		req, _ := http.NewRequest("GET", srv.URL+"/api/v1/me", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if got := me(); got != http.StatusOK {
		t.Fatalf("fresh session: %d", got)
	}
	*now = now.Add(auth.WebKeep + time.Minute)
	if got := me(); got != http.StatusUnauthorized {
		t.Fatalf("idle session: %d", got)
	}
}
