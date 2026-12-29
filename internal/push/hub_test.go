package push

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// Resume (contract §11.1): replay of missed events, device-targeted events only to their device, gap and restart.

func dial(t *testing.T, srv *httptest.Server, device, since string) []Envelope {
	t.Helper()
	u := "ws" + strings.TrimPrefix(srv.URL, "http") + "/?device=" + device
	if since != "" {
		u += "&since=" + since
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	ws, _, err := websocket.Dial(ctx, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	var got []Envelope
	for {
		rctx, rcancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_, b, err := ws.Read(rctx)
		rcancel()
		if err != nil {
			return got
		}
		var e Envelope
		json.Unmarshal(b, &e)
		got = append(got, e)
	}
}

func types(list []Envelope) string {
	var s []string
	for _, e := range list {
		s = append(s, e.Type)
	}
	return strings.Join(s, ",")
}

func TestHubResume(t *testing.T) {
	h := NewHub(3, "srv", nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.Serve(w, r, "u_1", r.URL.Query().Get("device"))
	}))
	defer srv.Close()

	hello := dial(t, srv, "phone", "")
	if types(hello) != "hello" {
		t.Fatalf("first connection: %s", types(hello))
	}
	hdata := hello[0].Data.(map[string]any)
	if hdata["boot"] != float64(3) || hdata["heartbeatMs"] != float64(HeartbeatMs) {
		t.Fatalf("hello data: %+v", hdata)
	}
	since := strconv.FormatInt(hello[0].ID, 10)
	h.Publish("u_1", "", "queue.updated", nil)
	h.Publish("u_1", "mac", "lease.revoked", nil) // for the Mac only
	h.Publish("u_2", "", "queue.updated", nil)    // another user
	if got := types(dial(t, srv, "phone", since)); got != "hello,queue.updated" {
		t.Fatalf("phone replay: %s", got)
	}
	mac := dial(t, srv, "mac", since)
	if got := types(mac); got != "hello,queue.updated,lease.revoked" {
		t.Fatalf("mac replay: %s", got)
	}
	for i := 1; i < len(mac); i++ { // ids increase on a connection, hello included (§11.1)
		if mac[i].ID <= mac[i-1].ID {
			t.Fatalf("ids do not increase: %+v", mac)
		}
	}
	// An id from another boot → resync restart; an id the buffer no longer covers → resync gap.
	if got := dial(t, srv, "phone", "17"); types(got) != "hello,resync" || got[1].Data.(map[string]any)["reason"] != "restart" {
		t.Fatalf("restart: %v", got)
	}
	for i := 0; i < keepEvents+5; i++ {
		h.Publish("u_1", "", "library.changed", nil)
	}
	if got := dial(t, srv, "phone", since); types(got) != "hello,resync" || got[1].Data.(map[string]any)["reason"] != "gap" {
		t.Fatalf("gap: %s", types(got))
	}
	// Ids increase across boots.
	if h2 := NewHub(4, "srv", nil); h2.last <= h.last {
		t.Fatal("ids of a later boot must be larger")
	}
}

// BP-PUSH-02: a device's shared connections (web tabs) are capped, the oldest closed with 4001, and they never
// count against the user's other devices (a phone is not refused with 1013 because of ten tabs).
func TestSharedTabsCappedAndNeverLockOutDevices(t *testing.T) {
	h := NewHub(1, "srv", nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/tab", func(w http.ResponseWriter, r *http.Request) { h.ServeShared(w, r, "u", "admin-web") })
	mux.HandleFunc("/dev", func(w http.ResponseWriter, r *http.Request) { h.Serve(w, r, "u", r.URL.Query().Get("device")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx := context.Background()
	var tabs []*websocket.Conn
	for i := 0; i < 12; i++ {
		c, _, err := websocket.Dial(ctx, url+"/tab", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		if _, m, err := c.Read(ctx); err != nil || !strings.Contains(string(m), `"hello"`) {
			t.Fatalf("tab %d hello: %s %v", i, m, err)
		}
		tabs = append(tabs, c)
	}
	// Eleven devices while the tabs are open: only the first ten are admitted (maxPerUser), whatever the tabs do.
	for i := 0; i < maxPerUser+1; i++ {
		c, _, err := websocket.Dial(ctx, url+"/dev?device=d"+strconv.Itoa(i), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		_, m, err := c.Read(rctx)
		cancel()
		if i < maxPerUser {
			if err != nil || !strings.Contains(string(m), `"hello"`) {
				t.Fatalf("device %d refused: %s %v", i, m, err)
			}
		} else if websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
			t.Fatalf("device %d: %v, want 1013", i, err)
		}
	}
	// The oldest 8 tabs were closed with 4001; the newest 4 are live (a read that times out is not a close).
	for i, c := range tabs {
		rctx, cancel := context.WithTimeout(ctx, time.Second)
		_, _, err := c.Read(rctx)
		cancel()
		if i < 8 && websocket.CloseStatus(err) != closeReplaced {
			t.Errorf("tab %d: %v, want 4001", i, err)
		}
		if i >= 8 && websocket.CloseStatus(err) != -1 {
			t.Errorf("tab %d closed: %v", i, err)
		}
	}
}

// A web tab opens even while the user already has the maximum of devices connected (shared connections are
// never refused, BP-PUSH-02), and it takes nothing from them.
func TestTabOpensWhileUserHasTenDevices(t *testing.T) {
	h := NewHub(1, "srv", nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/tab", func(w http.ResponseWriter, r *http.Request) { h.ServeShared(w, r, "u", "admin-web") })
	mux.HandleFunc("/dev", func(w http.ResponseWriter, r *http.Request) { h.Serve(w, r, "u", r.URL.Query().Get("device")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx := context.Background()
	var devs []*websocket.Conn
	for i := 0; i < maxPerUser; i++ {
		c, _, err := websocket.Dial(ctx, url+"/dev?device=d"+strconv.Itoa(i), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer c.CloseNow()
		if _, m, err := c.Read(ctx); err != nil || !strings.Contains(string(m), `"hello"`) {
			t.Fatalf("device %d hello: %s %v", i, m, err)
		}
		devs = append(devs, c)
	}
	tab, _, err := websocket.Dial(ctx, url+"/tab", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tab.CloseNow()
	if _, m, err := tab.Read(ctx); err != nil || !strings.Contains(string(m), `"hello"`) {
		t.Fatalf("tab with %d devices connected: %s %v", maxPerUser, m, err)
	}
	for i, c := range devs { // none of the ten was closed for the tab
		rctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, _, err := c.Read(rctx)
		cancel()
		if websocket.CloseStatus(err) != -1 {
			t.Errorf("device %d closed: %v", i, err)
		}
	}
}

// ServeShared (the web page's tabs, Segno Connect): two connections of one device coexist; neither replaces the other.
func TestServeSharedTabs(t *testing.T) {
	h := NewHub(1, "srv", nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeShared(w, r, "u", "admin-web") }))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http")
	ctx := context.Background()
	a, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer a.CloseNow()
	b, _, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.CloseNow()
	for _, c := range []*websocket.Conn{a, b} {
		if _, m, err := c.Read(ctx); err != nil || !strings.Contains(string(m), `"hello"`) {
			t.Fatalf("hello: %s %v", m, err)
		}
	}
	h.Publish("u", "admin-web", "x", map[string]any{})
	for _, c := range []*websocket.Conn{a, b} {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, m, err := c.Read(rctx)
		cancel()
		if err != nil || !strings.Contains(string(m), `"type":"x"`) {
			t.Fatalf("both tabs get the event: %s %v", m, err)
		}
	}
}
