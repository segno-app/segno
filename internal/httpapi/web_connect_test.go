package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The web remote's cookie routes under Connect v2: GET /live/events, POST /live/command, POST /live/transfer.

func (a *admin) postJSON(path, body string) (int, map[string]any) {
	req, _ := http.NewRequest("POST", a.url+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", a.url)
	res, err := a.Do(req)
	if err != nil {
		a.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func webEvents(t *testing.T, a *admin) *events {
	t.Helper()
	u, _ := url.Parse(a.url + "/")
	ws, _, err := websocket.Dial(context.Background(), "ws://"+u.Host+"/live/events",
		&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {a.Jar.Cookies(u)[0].String()}}})
	if err != nil {
		t.Fatal(err)
	}
	ev := &events{t: t, ws: ws, ch: make(chan map[string]any, 100)}
	go func() {
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				close(ev.ch)
				return
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			ev.ch <- m
		}
	}()
	t.Cleanup(func() { ws.CloseNow() })
	return ev
}

func holderOf(m map[string]any) string {
	if d, ok := m["data"].(map[string]any); ok {
		if l, ok := d["live"].(map[string]any); ok {
			m = l
		} else {
			m = d
		}
	}
	ap, _ := m["activePlayer"].(map[string]any)
	if ap == nil {
		return ""
	}
	id, _ := ap["deviceId"].(string)
	return id
}

func TestWebConnectRemoteTransfer(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000011", "Phone")
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i11; name=Phone; platform=android; app=segno-android; appVersion=1; player=1")
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000022", "Mac")
	mac.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i22; name=Mac; platform=macos; app=segno-macos; appVersion=1; player=1")
	script := e.device(srv.URL, "33333333-0000-4000-8000-000000000033", "Script")
	script.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i33; name=Script; platform=script; app=segno-script; appVersion=1")

	pev, mev := phone.connect(""), mac.connect("")
	pev.next("hello")
	mev.next("hello")
	web := adminClient(t, srv)
	wev := webEvents(t, web)
	wev.next("hello")
	t.Run("live.updated right after hello", func(t *testing.T) {
		start := time.Now()
		wev.nextWhere("live.updated", func(m map[string]any) bool { return true })
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("live.updated came %v after hello", d)
		}
	})

	// Mac plays; web socket follows with live.updated; web session is not listed in devices.
	mac.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"targetHere":true}`)
	u := wev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == mac.id })
	for _, d := range liveData(u)["devices"].([]any) {
		if id, _ := d.(map[string]any)["deviceId"].(string); strings.HasPrefix(id, "admin-web") {
			t.Fatal("the web session is listed in devices")
		}
	}

	// Single-step JSON transfer to phone: 200 { live } immediately with activePlayer = phone (activationKind: transfer).
	code, ans := web.postJSON("/live/transfer", `{"toDeviceId":"`+phone.id+`"}`)
	if code != 200 || holderOf(ans["live"].(map[string]any)) != phone.id {
		t.Fatalf("JSON transfer: %d %v", code, ans)
	}
	wev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == phone.id })
	mev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == phone.id })

	// Form transfer back to Mac: immediate 303 to /queues.
	if l := web.post("/live/transfer", url.Values{"toDeviceId": {mac.id}}).Header.Get("Location"); l != "/queues" {
		t.Fatalf("form transfer: %s", l)
	}
	if h := holderOf(mac.must(200, "GET", "/api/v1/live", "")); h != mac.id {
		t.Fatalf("holder after form transfer: %s", h)
	}

	// Errors: offline device -> 409 device_offline; script (!canPlay) -> 400 cannot_play.
	code, ans = web.postJSON("/live/transfer", `{"toDeviceId":"0d3c0000-0000-4000-8000-000000000001"}`)
	if code != 409 || ans["code"] != "device_offline" || ans["devices"] == nil {
		t.Fatalf("JSON to offline device: %d %v", code, ans)
	}
	code, ans = web.postJSON("/live/transfer", `{"toDeviceId":"`+script.id+`"}`)
	if code != 400 || ans["code"] != "cannot_play" {
		t.Fatalf("JSON to script: %d %v", code, ans)
	}
	if l := web.post("/live/transfer", url.Values{"toDeviceId": {script.id}}).Header.Get("Location"); l != "/queues?error=cannot_play" {
		t.Fatalf("form to script: %s", l)
	}
	if l := web.post("/live/transfer", url.Values{"toDeviceId": {"0d3c0000-0000-4000-8000-000000000001"}}).Header.Get("Location"); !strings.Contains(l, "error=device_offline") {
		t.Fatalf("redirect %s", l)
	}

	// Session and same-origin checks.
	req, _ := http.NewRequest("POST", srv.URL+"/live/transfer", strings.NewReader(`{"toDeviceId":"`+mac.id+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode == 200 {
		t.Fatalf("transfer without session: %v %v", res, err)
	}
	req, _ = http.NewRequest("POST", srv.URL+"/live/transfer", strings.NewReader(`{"toDeviceId":"`+mac.id+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if res, err := web.Do(req); err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("transfer without Origin: %v %v", res, err)
	}
}

func TestWebEndOfQueueSetting(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	web := adminClient(t, srv)
	var uid string
	e.st.R.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid)
	mode := func() string {
		m, st := e.play.EndOfQueue(t.Context(), uid)
		return m + ":" + st
	}
	if m := mode(); m != "stop:" {
		t.Fatalf("default %s", m)
	}
	l := web.post("/settings/end-of-queue", url.Values{"end": {"nonsense"}}).Header.Get("Location")
	if !strings.Contains(l, "bad=1") || !strings.Contains(l, "Not+saved") || mode() != "stop:" {
		t.Fatalf("unknown station: %s, mode %s", l, mode())
	}
	web.post("/settings/end-of-queue", url.Values{"end": {"calm"}})
	if m := mode(); m != "station:calm" {
		t.Fatalf("station %s", m)
	}
	l = web.post("/settings/end-of-queue", url.Values{"end": {"stop"}}).Header.Get("Location")
	if mode() != "stop:" || !strings.Contains(l, "Saved") {
		t.Fatalf("stop: %s %s", l, mode())
	}
}
