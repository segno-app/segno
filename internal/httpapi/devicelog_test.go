package httpapi

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// lockedBuf collects the JSON log lines of a test.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

// lines are the log lines with message msg (and the Mac's device id when the line has one).
func (l *lockedBuf) lines(msg string) []map[string]any {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []map[string]any
	for _, s := range strings.Split(l.b.String(), "\n") {
		var m map[string]any
		if json.Unmarshal([]byte(s), &m) == nil && m["msg"] == msg && (m["device"] == nil || m["device"] == macID ||
			m["device"] == "MacBook") {
			out = append(out, m)
		}
	}
	return out
}

const macID = "c75098ca-0000-4000-8000-000000000001"

// The log names a device's app, version and kind from its stored Segno-Device report (BP-CONN-21): a
// player's stream request without the header is not logged with client "". Media requests without the header are not
// logged as missing, other requests are, with the path and the stored client.
func TestDeviceLogClient(t *testing.T) {
	e := newAPI(t)
	buf := &lockedBuf{}
	log := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	e.srv.Log, e.hub.Log, e.play.Log = log, log, log
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	mac := e.device(srv.URL, macID, "Mac")
	mac.must(200, "GET", "/api/v1/me", "", "Segno-Device",
		"installId=6f1c2a0e-3b7d-4c55-9a1e-2f0b8d4c7e91; name=MacBook; platform=macos; model=MacBookPro18%2C3; app=segno-macos; appVersion=2.4.0; kind=laptop; player=1")
	const want = "segno-macos/2.4.0 laptop"
	song := e.someSongs(1)[0]
	mac.call("GET", "/api/v1/songs/"+song+"/stream", "", "Range", "bytes=0-3") // mpv: bearer only
	if l := buf.lines("no Segno-Device header"); len(l) != 0 {
		t.Fatalf("media request logged as missing the header: %v", l)
	}
	mac.must(200, "GET", "/api/v1/me", "")
	l := buf.lines("no Segno-Device header")
	if len(l) != 1 || l[0]["client"] != want || l[0]["path"] != "/api/v1/me" || l[0]["name"] != "MacBook" {
		t.Fatalf("missing header line %v", l)
	}

	ev := mac.connect("")
	ev.next("hello")
	mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":["`+song+`"],"target":"here"}`)
	for _, msg := range []string{"socket open", "live command", "queue.updated", "lease granted"} {
		deadline := time.Now().Add(2 * time.Second)
		for len(buf.lines(msg)) == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		l := buf.lines(msg)
		if len(l) == 0 || l[len(l)-1]["client"] != want {
			t.Fatalf("%s: %v, want client %q", msg, l, want)
		}
	}
}

func TestMediaPath(t *testing.T) {
	for p, want := range map[string]bool{
		"/api/v1/songs/so_1/stream": true, "/api/v1/songs/so_1/download": true,
		"/api/v1/covers/co_1": true, "/api/v1/covers/co_1/accent": false, "/api/v1/songs/so_1": false,
		"/api/v1/me": false, "/api/v1/batch/waveforms": false,
	} {
		if mediaPath(p) != want {
			t.Errorf("mediaPath(%q) = %v", p, !want)
		}
	}
}
