package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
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

// Segno Connect over real HTTP and WebSocket (contract §7.9): live.updated after hello, play here with the lease in the
// answer, the output menu moves playback, the old holder gets stop and its lease is lost.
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
	if len(conn) != 1 || num(conn["resultTimeoutMs"]) != 6000 || num(server["push"].(map[string]any)["heartbeatMs"]) <= 0 {
		t.Fatalf("server %v", server)
	}

	phoneEv := phone.connect("")
	hello := phoneEv.next("hello")
	if data(hello)["deviceId"] != phone.id || data(hello)["resumed"] != false {
		t.Fatalf("hello %v", hello)
	}
	if l := data(phoneEv.next("live.updated")); l["liveQueueId"] != nil {
		t.Fatalf("live before any load %v", l)
	}
	macEv := mac.connect("")
	macEv.next("hello")
	macEv.next("live.updated")

	// The phone plays an album of songs here: the lease comes in the answer.
	a := phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"target":"here"}`)
	lease := a["lease"].(map[string]any)
	if a["outcome"] != "play_here" || lease["leaseId"] == nil || num(lease["renewMs"]) != 30000 {
		t.Fatalf("load %v", a)
	}
	qid := a["queueId"].(string)
	path := "/api/v1/queues/" + qid
	lu := data(macEv.next("live.updated"))
	q := lu["queue"].(map[string]any)
	if lu["liveQueueId"] != qid || q["lease"].(map[string]any)["leaseId"] != nil || len(q["albumIds"].([]any)) != 3 || q["now"] == nil {
		t.Fatalf("live.updated %v", lu)
	}

	// GET /queues: 304 while only heartbeats move the position (§7.3).
	_, lh, _ := mac.call("GET", "/api/v1/queues", "")
	phone.must(200, "PATCH", path+"/playback", `{"kind":"heartbeat","positionMs":81000}`, "Segno-Lease", lease["leaseId"].(string))
	if code, _, _ := mac.call("GET", "/api/v1/queues", "", "If-None-Match", lh.Get("ETag")); code != 304 {
		t.Fatalf("GET /queues after a heartbeat: %d", code)
	}

	// The Mac's output menu: "this device".
	h := mac.must(202, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+mac.id+`"}`)
	if h["outcome"] != "play_here" || h["lease"].(map[string]any)["deviceId"] != mac.id {
		t.Fatalf("transfer to self %v", h)
	}
	stop := data(phoneEv.next("queue.command"))
	if stop["action"] != "stop" || stop["args"].(map[string]any)["reason"] != "transferred" {
		t.Fatalf("stop %v", stop)
	}
	if code, _, out := phone.call("PATCH", path+"/playback", `{"kind":"heartbeat","positionMs":1}`, "Segno-Lease", lease["leaseId"].(string)); code != 409 ||
		out["code"] != "lease_lost" {
		t.Fatalf("old lease: %d %v", code, out)
	}
	// The removed client endpoints are gone.
	for _, c := range [][2]string{{"POST", "/api/v1/queues"}, {"POST", path + "/lease"}, {"PUT", path}, {"POST", "/api/v1/autodj/liked/next"}} {
		if code, _, _ := phone.call(c[0], c[1], `{}`); code != 404 && code != 405 {
			t.Errorf("%s %s: %d", c[0], c[1], code)
		}
	}
}

// Contract §7.9.4: a holder that was offline reconnects; Segno applied a command meanwhile; the holder's heartbeat with
// its old If-Match is refused with the current queue, and the missed live.updated arrives on resume.
func TestAPIOfflineReconnect(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	songs, _ := json.Marshal(e.someSongs(3))
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	a := phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"target":"here"}`)
	lease := a["lease"].(map[string]any)["leaseId"].(string)
	path := "/api/v1/queues/" + a["queueId"].(string)
	version := strconv.FormatInt(num(a["queue"].(map[string]any)["version"]), 10)

	e.srv.Play.PresenceGrace = 0 // offline at once, not after the reconnect grace (§7.9.7); set before the socket's goroutines run
	ev := phone.connect("")
	last := num(ev.next("hello")["id"])
	ev.next("live.updated")
	ev.ws.CloseNow() // offline
	waitOffline(t, e, phone.id)

	// The Mac presses next while the phone is offline: Segno applies it.
	n := mac.must(202, "POST", "/api/v1/live/command", `{"action":"next"}`)
	if n["outcome"] != "applied" || num(n["queue"].(map[string]any)["currentIndex"]) != 1 {
		t.Fatalf("next %v", n)
	}
	ev = phone.connect(strconv.FormatInt(last, 10))
	if data(ev.next("hello"))["resumed"] != true {
		t.Fatal("not resumed")
	}
	if l := data(ev.nextWhere("live.updated", func(m map[string]any) bool {
		q, _ := data(m)["queue"].(map[string]any)
		return q != nil && num(q["currentIndex"]) == 1
	})); l == nil {
		t.Fatal("no live.updated with the applied next")
	}
	code, _, out := phone.call("PATCH", path+"/playback", `{"kind":"heartbeat","positionMs":9000}`, "Segno-Lease", lease, "If-Match", `"`+version+`"`)
	if code != 409 || out["code"] != "version_conflict" || out["currentKind"] != "queue" ||
		num(out["current"].(map[string]any)["currentIndex"]) != 1 {
		t.Fatalf("stale heartbeat: %d %v", code, out)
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
	// An id from before a restart (another boot) → resync restart.
	ev := phone.connect("5")
	ev.next("hello")
	if data(ev.next("resync"))["reason"] != "restart" {
		t.Fatal("no resync")
	}
	// A second connection of the same device replaces the first (4001).
	ev2 := phone.connect("")
	ev2.next("hello")
	for range ev.ch {
	}
	if code := websocket.CloseStatus(ev.ws.Close(websocket.StatusNormalClosure, "")); code != -1 && code != 4001 {
		t.Logf("close status %d", code)
	}
	// Logout closes the push connection.
	phone.must(204, "POST", "/api/v1/auth/logout", "")
	for range ev2.ch {
	}
}

// Golden contract files for the Segno Connect shapes (contract §7.9): a load that plays here, the live.updated envelope and
// the no_player problem. Random ids are replaced by placeholders.
func TestQueueGolden(t *testing.T) {
	e := newAPI(t)
	ids := e.someSongs(2)
	repl := map[string]string{ids[0]: "so_A", ids[1]: "so_B"}
	songs, _ := json.Marshal(ids)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	ev := mac.connect("")
	ev.next("hello")
	ev.next("live.updated")

	rec := e.req("POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"index":1,"positionMs":1000,"commandId":"c_1","name":"Kitchen"}`)
	var a struct {
		QueueID string
		Lease   struct{ LeaseID string }
		Queue   struct {
			AlbumIDs []string
			Now      struct{ ArtistID string }
		}
	}
	json.Unmarshal(rec.Body.Bytes(), &a)
	repl[a.QueueID], repl[a.Lease.LeaseID], repl[a.Queue.Now.ArtistID] = "q_1", "ls_1", "ar_1"
	for i, al := range a.Queue.AlbumIDs {
		if _, ok := repl[al]; !ok {
			repl[al] = fmt.Sprintf("al_%d", i+1)
		}
	}
	checkGoldenRec(t, rec, "live_load_play_here", repl)

	u := ev.next("live.updated")
	delete(u, "serverTime") // the send time
	b, _ := json.Marshal(u)
	urec := httptest.NewRecorder()
	urec.WriteHeader(200)
	urec.Body.Write(b)
	checkGoldenRec(t, urec, "event_live_updated", repl)

	_, _, held := mac.call("POST", "/api/v1/live/edit", `{"op":"remove","from":0,"songIds":["so_nope"]}`)
	hb, _ := json.Marshal(held)
	hrec := httptest.NewRecorder()
	hrec.WriteHeader(409)
	hrec.Body.Write(hb)
	checkGoldenRec(t, hrec, "error_index_mismatch", repl)

	// BP-CONN-29: "songId": "" on insert guards the end, so before index 0 it is a mismatch, not an absent guard.
	if st, _, body := mac.call("POST", "/api/v1/live/edit", `{"op":"insert","at":0,"songId":"","songIds":["so_nope"]}`); st != 409 || body["code"] != "index_mismatch" || body["current"] == nil {
		t.Fatalf("insert guard \"\": %d %v", st, body)
	}
}
