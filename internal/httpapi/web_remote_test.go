package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

// The web remote: the empty live queue has an empty state, the finished card
// counts "songs" like the fold line, and a transfer error of a plain form names the device.
func TestWebRemoteEmptyFinishedAndOfflineTarget(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)

	// Play on a device without a socket names it in the form's error.
	e.command(`{"action":"load","albumId":"`+e.albumID("First")+`"}`, 202)
	e.command(`{"action":"pause"}`, 202)
	off := e.device(srv.URL, "88888888-0000-4000-8000-000000000008", "Pixel 7")
	res := c.post("/live/transfer", url.Values{"toDeviceId": {off.id}})
	if loc := res.Header.Get("Location"); loc != "/queues?device="+off.id+"&error=device_offline" {
		t.Fatalf("J12: transfer to an offline device: %d %s", res.StatusCode, loc)
	}
	if _, body := c.get("/queues?device=" + off.id + "&error=device_offline"); !strings.Contains(body, "Pixel 7 is offline. Pick another device.") {
		t.Fatal("J12: the error does not name the device")
	}

	// The finished card says "songs", with the fold line's formatter.
	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "77777777-0000-4000-8000-000000000007", "Pixel")
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i7; name=Pixel; platform=android; app=x; appVersion=1; player=1")
	ev := phone.connect("")
	ev.next("hello")
	r := phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"index":1,"target":"here"}`)
	lease, qid := r["lease"].(map[string]any)["leaseId"].(string), r["queueId"].(string)
	phone.must(200, "PATCH", "/api/v1/queues/"+qid+"/playback", `{"kind":"state","state":"stopped","finished":true,"release":true}`, "Segno-Lease", lease)
	_, body := c.get("/queues")
	if !regexp.MustCompile(`2 songs · (\d+h )?\d+m · finished just now on Pixel`).MatchString(body) || strings.Contains(body, "tracks ·") {
		t.Fatalf("J10: finished card wording:\n%s", regexp.MustCompile(`live-sub[^\n]*`).FindString(body))
	}

	// An empty live queue is a title and nothing else: no kicker counter, seek bar, transport or dead link.
	phone.must(202, "POST", "/api/v1/live/command", `{"action":"new"}`)
	_, body = c.get("/queues")
	for _, no := range []string{"TRACK ", "data-live-seek", `aria-label="Next"`, "#t-", "Nothing queued"} {
		if strings.Contains(body, no) {
			t.Fatalf("J7: empty live queue still has %q", no)
		}
	}
	if !strings.Contains(body, `LIVE QUEUE</span>`) || !strings.Contains(body, `<span class="live-song">Queue is empty</span>`) {
		t.Fatal("J7: empty live queue: no kicker or title")
	}
	if n := strings.Count(body, "Queue is empty"); n != 1 {
		t.Fatalf("J7: \"Queue is empty\" shown %d times", n)
	}
}
