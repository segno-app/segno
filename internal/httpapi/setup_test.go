package httpapi

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"segno/internal/auth"
	"segno/internal/config"
	"segno/internal/store"
)

// testStore is an empty store and a settable clock.
func testStore(t *testing.T) (*store.Store, *time.Time) {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	return st, &now
}

func setupServer(st *store.Store, now *time.Time, c *config.Config) *Server {
	clock := func() time.Time { return *now }
	auth.BcryptCost = 4
	s := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	s.Now, s.Config = clock, c
	s.Auth = &auth.Auth{St: st, Now: clock}
	s.SignIn = auth.NewLimiter(clock)
	return s
}

// setupEnv is a server with no user yet (BP-AUTH-04) and a settable clock.
func setupEnv(t *testing.T) (*httptest.Server, *store.Store, *time.Time) {
	t.Helper()
	st, now := testStore(t)
	srv := httptest.NewServer(setupServer(st, now, &config.Config{ServerName: "Test"}).Handler())
	t.Cleanup(srv.Close)
	return srv, st, now
}

func browser(srv *httptest.Server, t *testing.T) *admin {
	return &admin{&http.Client{Jar: &cookieJar{}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, t, srv.URL}
}

func body(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return string(b)
}

// BP-AUTH-04: with no user every page leads to the first-run form; the form creates the admin and signs in; then the
// form is gone.
func TestFirstRunSetup(t *testing.T) {
	srv, st, _ := setupEnv(t)
	b := browser(srv, t)
	for _, p := range []string{"/", "/login", "/overview"} {
		res, err := b.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/setup" {
			t.Fatalf("GET %s: %d %s", p, res.StatusCode, res.Header.Get("Location"))
		}
	}
	res, err := b.Get(srv.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	if page := body(t, res); res.StatusCode != http.StatusOK || !strings.Contains(page, "Create admin") {
		t.Fatalf("setup page: %d", res.StatusCode)
	}
	// Refused forms say why and create nothing.
	for _, c := range []struct{ name, pw, pw2, want string }{
		{"alex", "secret-pass", "secret-pasS", "differ"},
		{"alex", "short", "short", "at least 8"},
		{" alex", "secret-pass", "secret-pass", "user name"},
		{"alex", strings.Repeat("x", 73), strings.Repeat("x", 73), "72 bytes"},
	} {
		res := b.form("/setup", url.Values{"username": {c.name}, "password": {c.pw}, "password2": {c.pw2}})
		if page := body(t, res); res.StatusCode != http.StatusBadRequest || !strings.Contains(page, c.want) {
			t.Errorf("%+v: %d %q", c, res.StatusCode, page)
		}
	}
	// A POST from another origin is refused.
	req, _ := http.NewRequest("POST", srv.URL+"/setup", strings.NewReader(url.Values{"username": {"eve"}, "password": {"secret-pass"},
		"password2": {"secret-pass"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", "http://evil.example")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin setup: %v %v", res, err)
	} else {
		res.Body.Close()
	}
	res = b.post("/setup", url.Values{"username": {"alex"}, "password": {"secret-pass"}, "password2": {"secret-pass"}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/" || len(res.Cookies()) == 0 {
		t.Fatalf("setup: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	if u, d, err := (&auth.Auth{St: st, Now: time.Now}).Authenticate(context.Background(), res.Cookies()[0].Value); err != nil ||
		u.Name != "alex" || d.ID != "admin-web-u_1" {
		t.Fatalf("signed in after setup: %v %v %v", u, d, err)
	}
	var id string
	var admin bool
	if err := st.R.QueryRow("SELECT id, is_admin FROM users WHERE name = 'alex'").Scan(&id, &admin); err != nil || id != "u_1" || !admin {
		t.Fatalf("admin row: %q %v %v", id, admin, err)
	}
	// The form is gone: GET leads to the login, a second POST creates nothing.
	other := browser(srv, t)
	for _, p := range []string{"/setup", "/"} {
		res, err := other.Get(srv.URL + p)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if res.Header.Get("Location") != "/login" {
			t.Fatalf("GET %s after the admin: %d %s", p, res.StatusCode, res.Header.Get("Location"))
		}
	}
	// A form sent afterwards, valid or not, leads to the login and counts no failure.
	for range auth.LimitFailures + 1 {
		if res := other.post("/setup", url.Values{"username": {"eve"}, "password": {"x"}, "password2": {"y"}}); res.Header.Get("Location") != "/login" {
			t.Fatalf("setup form after the admin: %d", res.StatusCode)
		}
	}
	if res := other.post("/login", url.Values{"username": {"alex"}, "password": {"secret-pass"}}); res.Header.Get("Location") != "/" {
		t.Fatalf("login after late forms: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	var n int
	st.R.QueryRow("SELECT count(*) FROM users").Scan(&n)
	if n != 1 {
		t.Fatalf("%d users", n)
	}
}

// Two forms at once make one admin: one browser is signed in, the others are sent to the login.
func TestFirstRunSetupRace(t *testing.T) {
	srv, st, _ := setupEnv(t)
	type answer struct {
		status   int
		location string
		cookie   bool
		err      error
	}
	names := []string{"alex", "eve", "mallory"}
	answers := make([]answer, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			req, _ := http.NewRequest("POST", srv.URL+"/setup", strings.NewReader(url.Values{"username": {name},
				"password": {"secret-pass"}, "password2": {"secret-pass"}}.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", srv.URL)
			res, err := http.DefaultTransport.RoundTrip(req)
			if err != nil {
				answers[i].err = err
				return
			}
			res.Body.Close()
			answers[i] = answer{res.StatusCode, res.Header.Get("Location"), len(res.Cookies()) > 0, nil}
		})
	}
	wg.Wait()
	won := 0
	for _, a := range answers {
		switch {
		case a.err != nil:
			t.Fatal(a.err)
		case a.status == http.StatusSeeOther && a.location == "/" && a.cookie:
			won++
		case a.status == http.StatusSeeOther && a.location == "/login" && !a.cookie:
		default:
			t.Errorf("answer %+v", a)
		}
	}
	var n int
	st.R.QueryRow("SELECT count(*) FROM users").Scan(&n)
	if n != 1 || won != 1 {
		t.Fatalf("%d users, %d signed in", n, won)
	}
}

// BP-AUTH-03: failed sign-ins per address, shared by the web login, the first-run form and POST /auth/login.
func TestSignInRateLimit(t *testing.T) {
	srv, _, now := setupEnv(t)
	b := browser(srv, t)
	for i := range auth.LimitFailures - 1 {
		if res := b.post("/setup", url.Values{"username": {"alex"}, "password": {"short"}, "password2": {"short"}}); res.StatusCode != http.StatusBadRequest {
			t.Fatalf("refused form %d: %d", i, res.StatusCode)
		}
	}
	if res := b.post("/setup", url.Values{"username": {"alex"}, "password": {"secret-pass"}, "password2": {"secret-pass"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("setup with one try left: %d", res.StatusCode)
	}
	if res := b.post("/login", url.Values{"username": {"alex"}, "password": {"wrong-password"}}); res.Header.Get("Location") != "/login?failed=1" {
		t.Fatalf("10th failure: %d", res.StatusCode)
	}
	res := b.form("/login", url.Values{"username": {"alex"}, "password": {"secret-pass"}})
	if page := body(t, res); res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") != "900" ||
		!strings.Contains(page, "15 minutes") {
		t.Fatalf("web login past the limit: %d %q", res.StatusCode, res.Header.Get("Retry-After"))
	}
	login := func() *http.Response {
		res, err := http.Post(srv.URL+"/api/v1/auth/login", "application/json",
			bytes.NewReader([]byte(`{"username":"alex","password":"secret-pass","device":{"id":"d1"}}`)))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if res := login(); res.StatusCode != http.StatusTooManyRequests || res.Header.Get("Retry-After") == "" ||
		!strings.Contains(body(t, res), "rate_limited") {
		t.Fatalf("API login past the limit: %d", res.StatusCode)
	}
	// The oldest failure ages out: one more try.
	*now = now.Add(auth.LimitWindow)
	if res := login(); res.StatusCode != http.StatusOK {
		t.Fatalf("API login after the window: %d %s", res.StatusCode, body(t, res))
	}
}

// BP-AUTH-04: the environment route creates the admin only with both values and only while no user exists.
func TestEnsureAdminFromEnvironment(t *testing.T) {
	_, st, _ := setupEnv(t)
	ctx := context.Background()
	a := &auth.Auth{St: st, Now: time.Now}
	if err := a.EnsureAdmin(ctx, "", ""); err != nil {
		t.Fatalf("neither: %v", err)
	}
	if has, _ := a.HasUser(ctx); has {
		t.Fatal("a user without credentials")
	}
	if err := a.EnsureAdmin(ctx, "alex", ""); err == nil {
		t.Fatal("only the name: no error")
	}
	if err := a.EnsureAdmin(ctx, "alex", "secret-pass"); err != nil {
		t.Fatal(err)
	}
	if err := a.EnsureAdmin(ctx, " bad name", "x"); err != nil { // a user exists: ignored
		t.Fatalf("after the first admin: %v", err)
	}
}

// A user made by another process (`segno useradd`) while the server runs ends the first-run form too.
func TestFirstRunEndsWithUserFromOutside(t *testing.T) {
	srv, st, _ := setupEnv(t)
	if _, err := (&auth.Auth{St: st, Now: time.Now}).AddUser(context.Background(), "alex", "secret-pass", true); err != nil {
		t.Fatal(err)
	}
	res, err := browser(srv, t).Get(srv.URL + "/setup")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.Header.Get("Location") != "/login" {
		t.Fatalf("setup after useradd: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
}
