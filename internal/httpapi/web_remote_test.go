package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The web remote: empty live queue, finished card wording, and transfer error naming an offline device.
func TestWebRemoteEmptyFinishedAndOfflineTarget(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)

	e.command(`{"action":"load","albumId":"`+e.albumID("First")+`"}`, 200)
	e.command(`{"action":"pause"}`, 200)
	off := e.device(srv.URL, "88888888-0000-4000-8000-000000000008", "Pixel 7")
	res := c.post("/live/transfer", url.Values{"toDeviceId": {off.id}})
	if loc := res.Header.Get("Location"); loc != "/queues?device="+off.id+"&error=device_offline" {
		t.Fatalf("transfer to an offline device: %d %s", res.StatusCode, loc)
	}
	if _, body := c.get("/queues?device=" + off.id + "&error=device_offline"); !strings.Contains(body, "Pixel 7 is offline. Pick another device.") {
		t.Fatal("the error does not name the device")
	}

	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "77777777-0000-4000-8000-000000000007", "Pixel")
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i7; name=Pixel; platform=android; app=x; appVersion=1; player=1")
	ev := phone.connect("")
	ev.next("hello")
	r := phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"index":1,"targetHere":true}`)
	qid := r["live"].(map[string]any)["queue"].(map[string]any)["id"].(string)
	phone.must(200, "PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":500,"finished":true}`)
	_, body := c.get("/queues")
	if !regexp.MustCompile(`2 songs · (\d+h )?\d+m · finished just now on Pixel`).MatchString(body) || strings.Contains(body, "tracks ·") {
		t.Fatalf("finished card wording:\n%s", regexp.MustCompile(`live-sub[^\n]*`).FindString(body))
	}

	phone.must(200, "POST", "/api/v1/live/command", `{"action":"new"}`)
	_, body = c.get("/queues")
	for _, no := range []string{"TRACK ", "data-live-seek", `aria-label="Next"`, "#t-", "Nothing queued"} {
		if strings.Contains(body, no) {
			t.Fatalf("empty live queue still has %q", no)
		}
	}
	if !strings.Contains(body, `LIVE QUEUE</span>`) || !strings.Contains(body, `<span class="live-song">Queue is empty</span>`) {
		t.Fatal("empty live queue: no kicker or title")
	}
	if n := strings.Count(body, "Queue is empty"); n != 1 {
		t.Fatalf("\"Queue is empty\" shown %d times", n)
	}
}
