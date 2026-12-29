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

// presenceSetup: the phone plays (holds the lease) with its push open; the Mac watches the live view.
func presenceSetup(t *testing.T) (e *apiEnv, phone, mac *client, phoneEv, macEv *events) {
	e = newAPI(t)
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	songs, _ := json.Marshal(e.someSongs(3))
	phone = e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	mac = e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	phoneEv = phone.connect("")
	phoneEv.next("hello")
	macEv = mac.connect("")
	macEv.next("hello")
	if a := phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"targetHere":true}`); a["live"] == nil {
		t.Fatalf("load %v", a)
	}
	if got := playTarget(mac.must(200, "GET", "/api/v1/live", "")); got != phone.id {
		t.Fatalf("play target before: %q", got)
	}
	// Past the views from before the load, so the next "here" is the phone leaving.
	macEv.nextWhere("live.updated", func(m map[string]any) bool { return playTarget(liveData(m)) == phone.id })
	return
}

// liveData unwraps the Connect v2 live.updated payload `{ liveRevision, serverTime, live }`.
func liveData(m map[string]any) map[string]any {
	d := data(m)
	if l, ok := d["live"].(map[string]any); ok {
		return l
	}
	return d
}

// playTarget is the live view's play target device, "" for "here".
func playTarget(live map[string]any) string {
	pt, _ := live["playTarget"].(map[string]any)
	id, _ := pt["deviceId"].(string)
	return id
}

func targetHere(ev *events) {
	ev.t.Helper()
	timeout := time.After(2 * time.Second)
	for {
		select {
		case m, ok := <-ev.ch:
			if !ok {
				ev.t.Fatal("connection closed")
			}
			if m["type"] == "live.updated" && playTarget(liveData(m)) == "" {
				return
			}
		case <-timeout:
			ev.t.Fatal("play target not here within 2 s")
		}
	}
}

// waitGrace waits until the hub has dropped device's connection: the presence grace starts in the same step, the device
// is never away in between (§7.9.7).
func waitGrace(t *testing.T, e *apiEnv, device string) {
	t.Helper()
	waitOffline(t, e, device)
	if !e.srv.Play.Present(device) {
		t.Fatal("no presence grace")
	}
}

// §7.9.7, §11.1, BP-CONN-37: a push connection the client closes with 4000 (app quit) ends presence at once: the live
// view says "here" and Play from another device plays there, with no 5 s grace.
func TestPresenceQuitEndsAtOnce(t *testing.T) {
	_, _, mac, phoneEv, macEv := presenceSetup(t)
	phoneEv.ws.Close(websocket.StatusCode(4000), "quit")
	targetHere(macEv)
	a := mac.must(200, "POST", "/api/v1/live/command", `{"action":"play"}`)
	ap, _ := a["live"].(map[string]any)["activePlayer"].(map[string]any)
	if ap == nil || ap["deviceId"] != mac.id {
		t.Fatalf("play after the phone quit: %v", a)
	}
}

// §7.9.7, §3.1, BP-CONN-37: logout ends presence at once, with the push connection open ...
func TestPresenceLogoutEndsAtOnce(t *testing.T) {
	_, phone, mac, _, macEv := presenceSetup(t)
	phone.must(204, "POST", "/api/v1/auth/logout", "")
	targetHere(macEv)
	if got := playTarget(mac.must(200, "GET", "/api/v1/live", "")); got != "" {
		t.Fatalf("play target after logout: %q", got)
	}
}

// ... and inside the grace of a connection that had already ended.
func TestPresenceLogoutEndsGrace(t *testing.T) {
	e, phone, _, phoneEv, macEv := presenceSetup(t)
	phoneEv.ws.Close(websocket.StatusNormalClosure, "")
	waitGrace(t, e, phone.id)
	phone.must(204, "POST", "/api/v1/auth/logout", "")
	targetHere(macEv)
	if e.srv.Play.Present(phone.id) {
		t.Fatal("present after logout")
	}
}

// §7.9.7, BP-CONN-37: a 1000 close (a reconnect) and a dropped connection keep the 5 s grace: the play target stays on
// the phone and Play from the Mac is sent there.
func TestPresenceGraceOnCloseAndDrop(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*events)
	}{
		{"close 1000", func(ev *events) { ev.ws.Close(websocket.StatusNormalClosure, "") }},
		{"drop", func(ev *events) { ev.ws.CloseNow() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, phone, mac, phoneEv, _ := presenceSetup(t)
			tc.end(phoneEv)
			waitGrace(t, e, phone.id) // the test clock stands still: the grace does not run out
			if got := playTarget(mac.must(200, "GET", "/api/v1/live", "")); got != phone.id {
				t.Fatalf("play target in the grace: %q", got)
			}
			a := mac.must(200, "POST", "/api/v1/live/command", `{"action":"play"}`)
			ap, _ := a["live"].(map[string]any)["activePlayer"].(map[string]any)
			if ap == nil || ap["deviceId"] != phone.id {
				t.Fatalf("play in the grace: %v", a)
			}
		})
	}
}

// §7.9.7, BP-CONN-37: a sign-out ends presence at once also when the app does not answer Segno's close (frozen, or a
// half-open connection): Segno does not wait for the close handshake.
func TestPresenceLogoutUnansweredClose(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	songs, _ := json.Marshal(e.someSongs(3))
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	// The phone's socket is never read, so it never answers a close.
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/v1/events",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + phone.token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	for i := 0; i < 200 && !e.hub.Online(phone.id); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	macEv := mac.connect("")
	macEv.next("hello")
	phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"targetHere":true}`)
	macEv.nextWhere("live.updated", func(m map[string]any) bool { return playTarget(liveData(m)) == phone.id })
	phone.must(204, "POST", "/api/v1/auth/logout", "")
	targetHere(macEv)
	if e.srv.Play.Present(phone.id) {
		t.Fatal("present after logout")
	}
}

// silentPush opens c's push connection and never reads it, so it never answers a close.
func silentPush(t *testing.T, e *apiEnv, c *client) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(context.Background(), "ws"+strings.TrimPrefix(c.base, "http")+"/api/v1/events",
		&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + c.token}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	for i := 0; i < 200 && !e.hub.Online(c.id); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	return ws
}

// §7.9.7, BP-CONN-37: a replaced connection that ends after the device quit does not make the device present again.
func TestPresenceReplacedConnectionEndsLate(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	phone := e.device(srv.URL, "11111111-0000-4000-8000-000000000001", "Phone")
	old := silentPush(t, e, phone)
	ev := phone.connect("") // replaces old, whose close (4001) waits for an answer
	ev.next("hello")
	ev.ws.Close(websocket.StatusCode(4000), "quit")
	waitOffline(t, e, phone.id)
	if e.srv.Play.Present(phone.id) {
		t.Fatal("present after the quit")
	}
	old.CloseNow() // the old connection's end reaches Segno only now
	for i := 0; i < 40; i++ {
		if e.srv.Play.Present(phone.id) {
			t.Fatal("present again when the replaced connection ended")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// §3.1, §7.9.7, BP-CONN-37: a new login for the device closes its push connection with 1008, ends presence at once and
// answers online false; a revoke on the Devices page ends a running grace too.
func TestPresenceLoginAndRevokeEndAtOnce(t *testing.T) {
	e, phone, _, phoneEv, macEv := presenceSetup(t)
	var login struct{ Device struct{ Online bool } }
	e.do("POST", "/api/v1/auth/login", `{"username":"alice","password":"secret-password","device":{"id":"`+phone.id+`"}}`,
		200, &login, "Segno-Device", playerHeader("Renamed", "macos", "segno-macos"))
	if login.Device.Online || e.srv.Play.Present(phone.id) {
		t.Fatalf("online after a new login: %v", login.Device.Online)
	}
	targetHere(macEv)
	macEv.nextWhere("live.updated", func(m map[string]any) bool { // the sign-in's new name goes out (§7.9.17)
		b, _ := json.Marshal(liveData(m)["devices"])
		return strings.Contains(string(b), `"Renamed"`)
	})
	for range phoneEv.ch { // ends when Segno has closed the connection
	}
	if websocket.CloseStatus(phoneEv.err) != websocket.StatusPolicyViolation {
		t.Fatalf("the old connection ended with %v, want 1008", phoneEv.err)
	}

	phone = e.device(phone.base, phone.id, "Phone")
	phoneEv = phone.connect("")
	phoneEv.next("hello")
	phoneEv.ws.Close(websocket.StatusNormalClosure, "")
	waitGrace(t, e, phone.id)
	a := adminClient(t, &httptest.Server{URL: phone.base})
	if res := a.post("/devices/revoke", url.Values{"id": {phone.id}, "name": {"Phone"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("revoke %d", res.StatusCode)
	}
	if e.srv.Play.Present(phone.id) {
		t.Fatal("present after the revoke")
	}
}

// §11.1: a data message from the client closes the connection with 1008; the presence grace applies.
func TestPresenceDataMessageKeepsGrace(t *testing.T) {
	e, phone, _, phoneEv, _ := presenceSetup(t)
	if err := phoneEv.ws.Write(context.Background(), websocket.MessageText, []byte("{}")); err != nil {
		t.Fatal(err)
	}
	for range phoneEv.ch {
	}
	if websocket.CloseStatus(phoneEv.err) != websocket.StatusPolicyViolation {
		t.Fatalf("closed with %v, want 1008", phoneEv.err)
	}
	waitGrace(t, e, phone.id)
}

// §7.9.7: the grace holds for a device that is no player too.
func TestPresenceGraceForNonPlayer(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	remote := e.device(srv.URL, "33333333-0000-4000-8000-000000000003", "Remote")
	remote.must(200, "GET", "/api/v1/live", "", "Segno-Device", playerHeader("Remote", "script", "remote"))
	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	ev := remote.connect("")
	ev.next("hello")
	macEv := mac.connect("")
	macEv.next("live.updated")
	ev.ws.Close(websocket.StatusNormalClosure, "")
	waitGrace(t, e, remote.id)
	for _, d := range mac.must(200, "GET", "/api/v1/live", "")["devices"].([]any) {
		if d := d.(map[string]any); d["deviceId"] == remote.id && (d["online"] != true || d["canPlay"] != false) {
			t.Fatalf("the remote in its grace: %v", d)
		}
	}
}
