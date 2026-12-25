package push

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// A replay after a reconnect keeps the order of the events, so a command.done still follows its live.updated (§7.9.9, §11.1).
// When the buffer no longer holds everything since the given id, there is no replay, so never a command.done alone.
func TestReplayKeepsOrder(t *testing.T) {
	h := NewHub(1, "srv", nil)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.Serve(w, r, "u_1", r.URL.Query().Get("device"))
	}))
	defer srv.Close()
	since := strconv.FormatInt(dial(t, srv, "mac", "")[0].ID, 10)
	h.Publish("u_1", "", "live.updated", nil)
	h.Publish("u_1", "mac", "command.done", nil)
	h.Publish("u_1", "", "live.updated", nil)
	if got := types(dial(t, srv, "mac", since)); got != "hello,live.updated,command.done,live.updated" {
		t.Fatalf("replay: %s", got)
	}
	for i := 0; i < keepEvents-2; i++ { // the first live.updated leaves the buffer, command.done is its oldest event
		h.Publish("u_1", "phone", "queue.command", nil)
	}
	if got := types(dial(t, srv, "mac", since)); got != "hello,resync" {
		t.Fatalf("a replay with a hole: %s", got)
	}
}
