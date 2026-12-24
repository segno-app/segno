package httpapi

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"segno/internal/auth"
	"segno/internal/devkind"
)

// webDeviceOf is the web session device of the named user (ADR-09).
func webDeviceOf(t *testing.T, e *apiEnv, name string) string {
	t.Helper()
	var id string
	if err := e.st.R.QueryRow("SELECT id FROM users WHERE name = ?", name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return devkind.WebDeviceOf(id)
}

// An issued device token (segno token create) behaves like a login's: it authenticates API requests,
// its device is in GET /devices with the app it reports in Segno-Device, DELETE /devices/{id} revokes it, and so does a password change.
func TestIssuedToken(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ctx := context.Background()
	issue := func(name string) (*client, string) {
		tok, d, err := e.srv.Auth.IssueToken(ctx, "alice", name)
		if err != nil {
			t.Fatal(err)
		}
		return &client{t: t, base: srv.URL, token: tok, id: d.ID}, d.ID
	}
	phone, id := issue("Pixel built-in")
	// GET /me names the calling device (additive), so a built-in token learns its device id.
	if me := phone.must(200, "GET", "/api/v1/me", ""); me["name"] != "alice" ||
		fmt.Sprint(me["device"]) != fmt.Sprint(map[string]any{"id": id, "name": "Pixel built-in"}) {
		t.Fatalf("me: %v", me)
	}
	// Platform, app and version come from Segno-Device (§7.9.17) and follow an update; a report without the platform keeps
	// it.
	listed := func() auth.Device {
		d, err := e.srv.Auth.Device(ctx, e.userID(), id)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := listed(); d.Name != "Pixel built-in" || d.Platform != "" || d.App != "" {
		t.Fatalf("before Segno-Device: %v", d)
	}
	for _, step := range []struct{ hdr, platform, app, version string }{
		{"platform=android; app=segno-android; appVersion=1.1.0-fork; player=1", "android", "segno-android", "1.1.0-fork"},
		{"app=segno-android; appVersion=1.2.0", "android", "segno-android", "1.2.0"},
		{"garbage", "android", "segno-android", "1.2.0"},
	} {
		phone.must(200, "GET", "/api/v1/albums", "", "Segno-Device", step.hdr)
		if d := listed(); d.Platform != step.platform || d.App != step.app || d.AppVersion != step.version {
			t.Fatalf("after %q: %v", step.hdr, d)
		}
	}
}

// The admin Devices page: Create shows the token once in its own answer (no redirect, no-store), the
// token works on the API, the row goes from "Never used" to Active, and Revoke removes it so the token gets 401.
func TestDevicesPage(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	a := adminClient(t, srv)
	if code, body := a.get("/devices"); code != 200 || !strings.Contains(body, "New device token") ||
		strings.Contains(body, devkind.WebDevice) {
		t.Fatalf("devices page %d", code)
	}
	req, _ := http.NewRequest("POST", srv.URL+"/devices/new", strings.NewReader(url.Values{"name": {"Pixel built-in"},
		"user": {"alice"}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", srv.URL)
	res, err := a.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	body := string(b)
	m := regexp.MustCompile(`id="tok-value" type="text" readonly value="([\w-]{43})"`).FindStringSubmatch(body)
	if res.StatusCode != 200 || m == nil || res.Header.Get("Cache-Control") != "no-store" || !strings.Contains(body, "is an admin") ||
		!strings.Contains(body, "<b>segno.url</b>="+srv.URL+"\n<b>segno.token</b>="+m[1]) {
		t.Fatalf("create: %d %q", res.StatusCode, res.Header.Get("Cache-Control"))
	}
	if _, body := a.get("/devices"); strings.Contains(body, m[1]) ||
		!strings.Contains(regexp.MustCompile(`Pixel built-in</span>(?s:.*?)</tr>`).FindString(body), "Never used") {
		t.Fatal("token shown again, or new device not 'Never used'")
	}
	phone := &client{t: t, base: srv.URL, token: m[1]}
	e.now = e.now.Add(time.Second)
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device",
		"platform=android; app=segno-android; appName=Segno%20for%20Android; appVersion=1.1.0; player=1")
	_, body = a.get("/devices")
	row := regexp.MustCompile(`Pixel built-in</span>(?s:.*?)</tr>`).FindString(body)
	if !strings.Contains(row, ">Active<") || !strings.Contains(row, "Segno for Android 1.1.0") {
		t.Fatalf("used device not Active or without its app: %s", row)
	}
	id := regexp.MustCompile(`class="devid">([0-9a-f-]{36})<`).FindStringSubmatch(body)
	if id == nil {
		t.Fatal("no device id on the page")
	}
	if res := a.post("/devices/revoke", url.Values{"id": {id[1]}, "name": {"Pixel built-in"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke %d", res.StatusCode)
	}
	phone.must(401, "GET", "/api/v1/me", "")
	if _, body := a.get("/devices"); strings.Contains(body, id[1]) {
		t.Fatal("revoked device still listed")
	}
	// The admin page's session is not a device: GET /me with its token has device null.
	session := &client{t: t, base: srv.URL, token: a.Jar.(*cookieJar).c.Value}
	if me := session.must(200, "GET", "/api/v1/me", ""); me["device"] != nil {
		t.Fatalf("admin session me.device = %v", me["device"])
	}
	// The admin page's own session cannot be revoked here.
	a.post("/devices/revoke", url.Values{"id": {webDeviceOf(t, e, "alice")}})
	if code, _ := a.get("/devices"); code != 200 {
		t.Fatal("admin session was revoked")
	}
}
