package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Two devices hand over in ≤ 3 s; contract §12.2 passes both ways. Over real HTTP and
// WebSocket against the synthetic library.

type client struct {
	t     *testing.T
	base  string
	token string
	id    string
}

func (e *apiEnv) device(base, id, name string) *client {
	e.t.Helper()
	var login struct{ Token string }
	e.do("POST", "/api/v1/auth/login", fmt.Sprintf(`{"username":"alice","password":"secret-password",
		"device":{"id":%q}}`, id), 200, &login, "Segno-Device", playerHeader(name, "macos", "segno-macos"))
	return &client{t: e.t, base: base, token: login.Token, id: id}
}

func (c *client) call(method, path, body string, hdr ...string) (int, http.Header, map[string]any) {
	c.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r, _ := http.NewRequest(method, c.base+path, rd)
	r.Header.Set("Authorization", "Bearer "+c.token)
	for i := 0; i+1 < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	b, _ := io.ReadAll(res.Body)
	json.Unmarshal(b, &out)
	return res.StatusCode, res.Header, out
}

func (c *client) must(status int, method, path, body string, hdr ...string) map[string]any {
	c.t.Helper()
	got, _, out := c.call(method, path, body, hdr...)
	if got != status {
		c.t.Fatalf("%s %s: %d, want %d: %v", method, path, got, status, out)
	}
	return out
}

type events struct {
	t   *testing.T
	ws  *websocket.Conn
	ch  chan map[string]any
	err error // why the connection ended; set before ch closes
}

func (c *client) connect(since string) *events {
	c.t.Helper()
	u := "ws" + strings.TrimPrefix(c.base, "http") + "/api/v1/events"
	if since != "" {
		u += "?since=" + since
	}
	ws, _, err := websocket.Dial(context.Background(), u, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer " + c.token}}})
	if err != nil {
		c.t.Fatal(err)
	}
	ev := &events{t: c.t, ws: ws, ch: make(chan map[string]any, 100)}
	go func() {
		for {
			_, b, err := ws.Read(context.Background())
			if err != nil {
				ev.err = err
				close(ev.ch)
				return
			}
			var m map[string]any
			json.Unmarshal(b, &m)
			ev.ch <- m
		}
	}()
	c.t.Cleanup(func() { ws.CloseNow() })
	return ev
}

// next waits for the next event of type typ (skipping others) and returns it.
func (ev *events) next(typ string) map[string]any {
	ev.t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case m, ok := <-ev.ch:
			if !ok {
				ev.t.Fatalf("connection closed waiting for %s", typ)
			}
			if m["type"] == typ {
				return m
			}
		case <-timeout:
			ev.t.Fatalf("no %s event", typ)
		}
	}
}

// nextWhere waits for the next event of type typ that ok accepts (type and content, not only the type; contract §7.9.8).
func (ev *events) nextWhere(typ string, ok func(map[string]any) bool) map[string]any {
	ev.t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m, open := <-ev.ch:
			if !open {
				ev.t.Fatalf("connection closed waiting for %s", typ)
			}
			if m["type"] == typ && ok(m) {
				return m
			}
		case <-timeout:
			ev.t.Fatalf("no matching %s event", typ)
		}
	}
}

func data(m map[string]any) map[string]any { return m["data"].(map[string]any) }

func num(v any) int64 { return int64(v.(float64)) }

func (e *apiEnv) someSongs(n int) []string {
	rows, err := e.st.R.Query("SELECT id FROM songs WHERE removed_at IS NULL ORDER BY sort_key, id LIMIT ?", n)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	ids := []string{}
	for rows.Next() {
		var id string
		rows.Scan(&id)
		ids = append(ids, id)
	}
	return ids
}

// Segno Connect v2 over real HTTP and WebSocket: live.updated after hello, single-step Play/Transfer,
// latest-wins PATCH /live/playback, and 409 not_active after takeover.
func TestAPIConnectHandover(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	songs, _ := json.Marshal(e.someSongs(3))
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")

	var server map[string]any
	e.do("GET", "/api/v1/server", "", 200, &server)
	conn := server["connect"].(map[string]any)
	if num(conn["heartbeatMs"]) != 30000 || num(conn["activeTtlMs"]) != 70000 || num(server["push"].(map[string]any)["heartbeatMs"]) <= 0 {
		t.Fatalf("server %v", server)
	}

	phoneEv := phone.connect("")
	hello := phoneEv.next("hello")
	if data(hello)["deviceId"] != phone.id || data(hello)["resumed"] != false {
		t.Fatalf("hello %v", hello)
	}
	if l := liveData(phoneEv.next("live.updated")); l["queue"] != nil {
		t.Fatalf("live before any load %v", l)
	}
	macEv := mac.connect("")
	macEv.next("hello")
	macEv.next("live.updated")

	a := phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"targetHere":true}`)
	live := a["live"].(map[string]any)
	q := live["queue"].(map[string]any)
	qid := q["id"].(string)
	if ap := live["activePlayer"].(map[string]any); ap["deviceId"] != phone.id || ap["activationKind"] != "play" {
		t.Fatalf("load activePlayer %v", ap)
	}
	lu := liveData(macEv.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == phone.id }))
	luQ := lu["queue"].(map[string]any)
	if luQ["id"] != qid || len(luQ["entries"].([]any)) != 3 || luQ["now"] == nil {
		t.Fatalf("live.updated %v", lu)
	}

	// GET /queues: 304 while only heartbeats move the position.
	_, lh, _ := mac.call("GET", "/api/v1/queues", "")
	phone.must(200, "PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":81000}`)
	if code, _, _ := mac.call("GET", "/api/v1/queues", "", "If-None-Match", lh.Get("ETag")); code != 304 {
		t.Fatalf("GET /queues after a heartbeat: %d", code)
	}

	// Mac takes over via single-step transfer.
	h := mac.must(200, "POST", "/api/v1/live/command", `{"action":"transfer","toDeviceId":"`+mac.id+`"}`)
	if ap := h["live"].(map[string]any)["activePlayer"].(map[string]any); ap["deviceId"] != mac.id || ap["activationKind"] != "transfer" {
		t.Fatalf("transfer to self %v", h)
	}
	phoneEv.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == mac.id })
	if code, _, out := phone.call("PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":1}`); code != 409 || out["code"] != "not_active" {
		t.Fatalf("old active player: %d %v", code, out)
	}
	// Removed v1 endpoints are gone.
	for _, c := range [][2]string{{"POST", "/api/v1/queues"}, {"POST", "/api/v1/live/transfer"}, {"PATCH", "/api/v1/queues/" + qid + "/playback"}} {
		if code, _, _ := phone.call(c[0], c[1], `{}`); code != 404 && code != 405 {
			t.Errorf("%s %s: %d", c[0], c[1], code)
		}
	}
}

// Offline phone reconnects after another device changed the queue, and claims cleanly when nobody else is playing.
func TestAPIOfflineReconnect(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	songs, _ := json.Marshal(e.someSongs(3))
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	a := phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"targetHere":true}`)
	q := a["live"].(map[string]any)["queue"].(map[string]any)
	qid := q["id"].(string)
	entries := q["entries"].([]any)
	e2 := entries[2].(map[string]any)

	e.srv.Play.PresenceGrace = 0
	ev := phone.connect("")
	last := ev.next("hello")["id"].(string)
	ev.next("live.updated")
	ev.ws.CloseNow()
	waitOffline(t, e, phone.id)

	// Mac pauses while phone is offline -> nobody active.
	mac.must(200, "POST", "/api/v1/live/command", `{"action":"pause"}`)

	// Phone reconnects with since and claims its offline track!
	ev = phone.connect(last)
	if data(ev.next("hello"))["resumed"] != true {
		t.Fatal("not resumed")
	}
	claimed := phone.must(200, "POST", "/api/v1/live/command",
		`{"action":"claim","queueId":"`+qid+`","entryId":"`+e2["entryId"].(string)+`","songId":"`+e2["songId"].(string)+`","positionMs":9000,"playInstanceId":"pi-off-1"}`)
	clive := claimed["live"].(map[string]any)
	if holderOf(clive) != phone.id {
		t.Fatalf("claim holder: %v", clive)
	}
	pb := clive["queue"].(map[string]any)["playback"].(map[string]any)
	if pb["entryId"] != e2["entryId"] || pb["playInstanceId"] != "pi-off-1" {
		t.Fatalf("claim playback: %v", pb)
	}
}

// waitOffline waits until the hub has dropped device's closed connection.
func waitOffline(t *testing.T, e *apiEnv, device string) {
	t.Helper()
	for i := 0; i < 200 && e.hub.Online(device); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if e.hub.Online(device) {
		t.Fatal("still online")
	}
}

func TestAPIPushResync(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	ev := phone.connect("5")
	ev.next("hello")
	if data(ev.next("resync"))["reason"] != "restart" {
		t.Fatal("no resync")
	}
	ev2 := phone.connect("")
	ev2.next("hello")
	for range ev.ch {
	}
	if code := websocket.CloseStatus(ev.ws.Close(websocket.StatusNormalClosure, "")); code != -1 && code != 4001 {
		t.Logf("close status %d", code)
	}
	phone.must(204, "POST", "/api/v1/auth/logout", "")
	for range ev2.ch {
	}
}

func TestEditInsertGuard(t *testing.T) {
	e := newAPI(t)
	ids := e.someSongs(2)
	songs, _ := json.Marshal(ids)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	mac.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"targetHere":true}`)
	if st, _, body := mac.call("POST", "/api/v1/live/command", `{"action":"edit_remove","entryId":"ent_nope"}`); st != 409 || body["code"] != "index_mismatch" || body["current"] == nil {
		t.Fatalf("remove unknown entryId: %d %v", st, body)
	}
	if st, _, body := mac.call("POST", "/api/v1/live/command", `{"action":"edit_insert","afterEntryId":"ent_nope","songIds":["`+ids[0]+`"]}`); st != 409 || body["code"] != "index_mismatch" || body["current"] == nil {
		t.Fatalf("insert unknown afterEntryId: %d %v", st, body)
	}
}
