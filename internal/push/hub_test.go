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
