package httpapi

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/coder/websocket"
)

// playerBrowser signs in at /login and keeps all of its cookies, like a real one.
func playerBrowser(t *testing.T, srv *httptest.Server, user, password string) *admin {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	b := &admin{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, t, srv.URL}
	res := b.post("/login", url.Values{"username": {user}, "password": {password}, "next": {"player"}})
	if loc := res.Header.Get("Location"); loc != "/player/" {
		t.Fatalf("sign-in leads to %q", loc)
	}
	return b
}

// api calls an API path with the browser's cookies; origin as given.
func (a *admin) api(method, path, body, origin string, header ...string) int {
	req, _ := http.NewRequest(method, a.url+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	if len(header) == 2 {
		req.Header.Set(header[0], header[1])
	}
	res, err := a.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	io.Copy(io.Discard, res.Body)
	res.Body.Close()
	return res.StatusCode
}

func (a *admin) cookie(name string) string {
	u, _ := url.Parse(a.url)
	for _, c := range a.Jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

func deviceIDs(t *testing.T, e *apiEnv) []string {
	t.Helper()
	rows, err := e.st.R.Query("SELECT id FROM devices WHERE id LIKE 'web-%' AND signed_out_at IS NULL ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

// The web player's sign-in (BP-AUTH-12): a browser with a web session gets a device of its own, the API takes its cookie
// from the same origin only, and Sign out ends both.
func TestPlayerSignIn(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()

	// Without a session: to the sign-in and back, nowhere else.
	jar, _ := cookiejar.New(nil)
	b := &admin{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, t, srv.URL}
	res, err := b.Get(srv.URL + "/player/")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != 303 || loc != "/login?next=player" {
		t.Fatalf("signed out: %d %q", res.StatusCode, loc)
	}
	bad := b.post("/login", url.Values{"username": {"alice"}, "password": {"secret-password"}, "next": {"//evil.example"}})
	if loc := bad.Header.Get("Location"); loc != "/" {
		t.Fatalf("a foreign next leads to %q", loc)
	}

	b = playerBrowser(t, srv, "alice", "secret-password")
	if code := b.api("GET", "/api/v1/me", "", ""); code != 401 {
		t.Fatalf("the web session's cookie opened the API: %d", code)
	}
	code, page := b.get("/player/")
	ids := deviceIDs(t, e)
	if code != 200 || len(ids) != 1 || !strings.Contains(page, ids[0]) {
		t.Fatalf("player page: %d, devices %v", code, ids)
	}
	token := b.cookie("segno_player")
	if token == "" || strings.Contains(page, token) {
		t.Fatal("the token must be in the cookie, not in the page")
	}
	req, _ := http.NewRequest("GET", srv.URL+"/player/", nil) // from a link in another app: without the strict web session cookie
	req.Header.Set("Cookie", "segno_player="+token)
	res, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if ck := res.Cookies(); res.StatusCode != 200 || len(ck) != 1 || ck[0].SameSite != http.SameSiteLaxMode || !ck[0].HttpOnly {
		t.Fatalf("player page from a link: %d %v", res.StatusCode, ck)
	}
	if b.get("/player/"); len(deviceIDs(t, e)) != 1 {
		t.Fatal("a second visit made a second device")
	}

	// Reads need no origin; a change needs this server's.
	const cmd = `{"action":"new"}`
	for _, c := range []struct {
		method, path, body, origin string
		want                       int
	}{
		{"GET", "/api/v1/me", "", "", 200},
		{"POST", "/api/v1/live/command", cmd, srv.URL, 202},
		{"POST", "/api/v1/live/command", cmd, "", 403},
		{"POST", "/api/v1/live/command", cmd, "null", 403},
		{"POST", "/api/v1/live/command", cmd, "http://evil.example", 403},
	} {
		if got := b.api(c.method, c.path, c.body, c.origin); got != c.want {
			t.Errorf("%s %s from %q: %d, want %d", c.method, c.path, c.origin, got, c.want)
		}
	}
	// An Authorization header wins over the cookie, also a wrong one.
	if got := b.api("GET", "/api/v1/me", "", "", "Authorization", "Bearer wrong"); got != 401 {
		t.Errorf("wrong bearer with a good cookie: %d", got)
	}
	ws := func(origin string) error {
		c, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/v1/events",
			&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {"segno_player=" + token}, "Origin": {origin}}})
		if err == nil {
			c.CloseNow()
		}
		return err
	}
	if err := ws(srv.URL); err != nil {
		t.Errorf("events: %v", err)
	}
	if ws("http://evil.example") == nil {
		t.Error("events opened from another origin")
	}

	// Sign out ends the web session and the player; the next sign-in finds the same device.
	b.post("/logout", nil)
	if b.cookie("segno_player") != "" || b.api("GET", "/api/v1/me", "", "", "Authorization", "Bearer "+token) != 401 {
		t.Fatal("the player is still signed in")
	}
	b.post("/login", url.Values{"username": {"alice"}, "password": {"secret-password"}, "next": {"player"}})
	b.get("/player/")
	if again := deviceIDs(t, e); len(again) != 1 || again[0] != ids[0] {
		t.Fatalf("devices after signing in again: %v, was %v", again, ids)
	}
}

// Another user in the same browser gets a device of their own, and the first user's is signed out (BP-AUTH-12). Two
// browsers of one user are two devices.
func TestPlayerDevicePerBrowserAndUser(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	one := playerBrowser(t, srv, "alice", "secret-password")
	one.get("/player/")
	if res := one.post("/users/new", url.Values{"username": {"dave"}, "password": {"dave-password"}, "password2": {"dave-password"}}); res.StatusCode != 303 {
		t.Fatalf("add user: %d", res.StatusCode)
	}
	playerBrowser(t, srv, "alice", "secret-password").get("/player/")
	first := one.cookie("segno_player")
	if n := len(deviceIDs(t, e)); n != 2 {
		t.Fatalf("%d devices for two browsers", n)
	}
	one.post("/login", url.Values{"username": {"dave"}, "password": {"dave-password"}, "next": {"player"}})
	if one.api("GET", "/api/v1/me", "", "", "Authorization", "Bearer "+first) != 401 {
		t.Fatal("the first user's player is still signed in")
	}
	if _, page := one.get("/player/"); !strings.Contains(page, `data-user="dave"`) {
		t.Fatal("the player still belongs to the user before")
	}
}

// The player's files come with their type, are revalidated, and nothing but them is served.
func TestPlayerFiles(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	for name, want := range map[string]string{"main.js": "text/javascript", "player.css": "text/css", "icon.svg": "image/svg", "index.html": "",
		"nope.js": "", "..%2fplayer.go": ""} {
		res, err := http.Get(srv.URL + "/player/" + name)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		if want == "" {
			if res.StatusCode != 404 {
				t.Errorf("%s: %d", name, res.StatusCode)
			}
			continue
		}
		if !strings.HasPrefix(res.Header.Get("Content-Type"), want) || res.Header.Get("ETag") == "" {
			t.Errorf("%s: %v", name, res.Header)
		}
		req, _ := http.NewRequest("GET", srv.URL+"/player/"+name, nil)
		req.Header.Set("If-None-Match", res.Header.Get("ETag"))
		if again, err := http.DefaultClient.Do(req); err != nil || again.StatusCode != 304 {
			t.Errorf("%s again: %v %v", name, again, err)
		}
	}
}
