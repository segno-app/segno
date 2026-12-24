package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The web remote's cookie routes (api-v1 §7.9.14, REQ-CONN-01/02): GET /live/events, POST /live/command and POST
// /live/transfer as the admin-web device. TestWebConnectRemote covers the form play, next, the page and the
// end-of-queue setting; this adds the output menu's transfer (JSON and form), the web's own events socket, the
// results a form post waits for, and the end-of-queue setting's refusals.

// postJSON posts a JSON body to a web route as the script does.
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

// webEvents opens GET /live/events with the web session's cookie, as the Queues page script does.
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
	if d, ok := m["data"].(map[string]any); ok { // an event; else a GET /live answer
		m = d
	}
	q, _ := m["queue"].(map[string]any)
	if q == nil {
		return ""
	}
	l, _ := q["lease"].(map[string]any)
	if l == nil {
		return ""
	}
	return l["deviceId"].(string)
}

func TestWebConnectRemoteTransfer(t *testing.T) {
	g := newCGold(t)
	e := g.e
	ids, _ := json.Marshal(e.someSongs(2))
	phone := g.player("11111111-0000-4000-8000-000000000011", "Phone", "android", "segno-android")
	mac := g.player("22222222-0000-4000-8000-000000000022", "Mac", "macos", "segno-macos")
	script := g.player("33333333-0000-4000-8000-000000000033", "Script", "script", "segno-script")
	pev, mev := phone.connect(""), mac.connect("")
	pev.next("hello")
	mev.next("hello")
	web := adminClient(t, g.srv)
	wev := webEvents(t, web)
	wev.next("hello")
	t.Run("live.updated right after hello", func(t *testing.T) {
		start := time.Now() // not after the presence grace (5 s in the tests): right after hello
		wev.nextWhere("live.updated", func(m map[string]any) bool { return true })
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("live.updated came %v after hello", d)
		}
	})

	// The Mac plays; the web's socket follows it with live.updated, and the web session is not a device in it.
	res := mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"target":"here"}`)
	qid := res["queueId"].(string)
	path := "/api/v1/queues/" + qid + "/playback"
	u := wev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == mac.id })
	for _, d := range data(u)["devices"].([]any) {
		if id, _ := d.(map[string]any)["deviceId"].(string); strings.HasPrefix(id, "admin-web") {
			t.Fatal("the web session is listed in devices")
		}
	}

	// JSON (the page script): the same answer as the API; the target gets takeover; its first write with the lease
	// moves the lease; the web's socket (the sender) hears command.done and the new holder in live.updated.
	code, ans := web.postJSON("/live/transfer", `{"toDeviceId":"`+phone.id+`","commandId":"c_w1"}`)
	if code != 202 || ans["outcome"] != "sent" || ans["target"].(map[string]any)["deviceId"] != phone.id {
		t.Fatalf("JSON transfer: %d %v", code, ans)
	}
	take := data(pev.nextWhere("queue.command", isAction("takeover")))
	lease := take["lease"].(map[string]any)["leaseId"].(string)
	if from := take["from"].(map[string]any); !strings.HasPrefix(from["deviceId"].(string), "admin-web-") {
		t.Fatalf("takeover from %v", from)
	}
	phone.must(200, "PATCH", path, `{"kind":"state","state":"playing","positionMs":0}`, "Segno-Lease", lease, "Segno-Command", "c_w1")
	wev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == phone.id }) // goes out before the result
	if d := data(wev.nextWhere("command.done", func(m map[string]any) bool { return data(m)["commandId"] == "c_w1" })); d["by"].(map[string]any)["deviceId"] != phone.id {
		t.Fatalf("command.done %v", d)
	}
	mev.nextWhere("queue.command", isStop("transferred"))

	// A form post: Play-from-the-menu without JS. It waits for the target's answer, then redirects to /queues.
	var wg sync.WaitGroup
	loc := make(chan string, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		loc <- web.post("/live/transfer", url.Values{"toDeviceId": {mac.id}, "commandId": {"c_w2"}}).Header.Get("Location")
	}()
	take = data(mev.nextWhere("queue.command", isAction("takeover")))
	mac.must(200, "PATCH", path, `{"kind":"state","state":"playing","positionMs":0}`, "Segno-Lease", take["lease"].(map[string]any)["leaseId"].(string),
		"Segno-Command", "c_w2")
	wg.Wait()
	if l := <-loc; l != "/queues" {
		t.Fatalf("form transfer: %s", l)
	}
	if h := holderOf(mac.must(200, "GET", "/api/v1/live", "")); h != "" && h != mac.id {
		t.Fatalf("holder after the form transfer: %s", h)
	}

	// A target that refuses: the form shows its reason and the device; the old holder keeps playing.
	wg.Add(1)
	go func() {
		defer wg.Done()
		loc <- web.post("/live/transfer", url.Values{"toDeviceId": {phone.id}, "commandId": {"c_w3"}}).Header.Get("Location")
	}()
	take = data(pev.nextWhere("queue.command", func(m map[string]any) bool { return data(m)["commandId"] == "c_w3" }))
	phone.call("PATCH", path, `{"kind":"heartbeat","positionMs":0}`, "Segno-Lease", take["lease"].(map[string]any)["leaseId"].(string),
		"Segno-Command", "c_w3", "Segno-Command-Error", "song_unavailable")
	wg.Wait()
	if l := <-loc; l != "/queues?device="+phone.id+"&error=song_unavailable" {
		t.Fatalf("refused form transfer: %s", l)
	}

	// Problems: an offline device (the Pixel has no socket) and a device that cannot play.
	code, ans = web.postJSON("/live/transfer", `{"toDeviceId":"0d3c0000-0000-4000-8000-000000000001"}`)
	if code != 409 || ans["code"] != "device_offline" || ans["devices"] == nil {
		t.Fatalf("JSON to an offline device: %d %v", code, ans)
	}
	code, ans = web.postJSON("/live/transfer", `{"toDeviceId":"`+script.id+`"}`)
	if code != 400 || ans["code"] != "cannot_play" {
		t.Fatalf("JSON to a script: %d %v", code, ans)
	}
	if l := web.post("/live/transfer", url.Values{"toDeviceId": {script.id}}).Header.Get("Location"); l != "/queues?error=cannot_play" {
		t.Fatalf("form to a script: %s", l)
	}
	t.Run("form to an offline device names the device", func(t *testing.T) {
		l := web.post("/live/transfer", url.Values{"toDeviceId": {"0d3c0000-0000-4000-8000-000000000001"}}).Header.Get("Location")
		if !strings.Contains(l, "error=device_offline") || !strings.Contains(l, "device=0d3c0000-0000-4000-8000-000000000001") {
			t.Fatalf("redirect %s", l)
		}
	})

	// The route is behind the session and the same-origin check, like every web POST.
	req, _ := http.NewRequest("POST", g.srv.URL+"/live/transfer", strings.NewReader(`{"toDeviceId":"`+mac.id+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if res, err := http.DefaultClient.Do(req); err != nil || res.StatusCode == 202 {
		t.Fatalf("transfer without a session: %v %v", res, err)
	}
	req, _ = http.NewRequest("POST", g.srv.URL+"/live/transfer", strings.NewReader(`{"toDeviceId":"`+mac.id+`"}`))
	req.Header.Set("Content-Type", "application/json")
	if res, err := web.Do(req); err != nil || res.StatusCode != http.StatusForbidden {
		t.Fatalf("transfer without an Origin: %v %v", res, err)
	}
}

// The end-of-queue setting (api-v1 §7.9.12): an unknown station is refused with a message, Stop and a station are saved,
// the page offers the choice.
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
		t.Fatalf("an unknown station: %s, mode %s", l, mode())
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
