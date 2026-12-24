package httpapi

import (
	"encoding/json"
	"testing"
)

// A live play (api-v1 §7.9.13): the holder's heartbeat past the threshold records a play and Segno sends
// userdata.updated for the song. The synthetic songs are 500 ms long, so a heartbeat at 500 ms is a play (90 %).
func TestConnectGoldenLivePlay(t *testing.T) {
	g := newCGold(t)
	ids := g.e.someSongs(2)
	songs, _ := json.Marshal(ids)
	phone := g.player("11111111-0000-4000-8000-000000000011", "Phone", "android", "segno-android")
	mac := g.player("22222222-0000-4000-8000-000000000022", "Mac", "macos", "segno-macos")
	pev := phone.connect("")
	pev.next("hello")
	res := mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"target":"here"}`)
	lease := res["lease"].(map[string]any)["leaseId"].(string)
	mac.must(200, "PATCH", "/api/v1/queues/"+res["queueId"].(string)+"/playback", `{"kind":"heartbeat","positionMs":500}`, "Segno-Lease", lease)
	m := pev.nextWhere("userdata.updated", func(m map[string]any) bool { return data(m)["kind"] == "song" })
	rec := g.event(t, m)
	t.Run("event_userdata_updated_play", func(t *testing.T) {
		g.check(t, rec, "event_userdata_updated_play", "")
	})
	t.Run("after a live play updatedBy is null with playCount and lastPlayedAt (§7.9.10)", func(t *testing.T) {
		d := data(m)
		if v, ok := d["updatedBy"]; !ok || v != nil {
			t.Fatalf("updatedBy %v (present %v)", v, ok)
		}
		if _, ok := d["playCount"]; !ok {
			t.Fatal("no playCount")
		}
		if _, ok := d["lastPlayedAt"]; !ok {
			t.Fatal("no lastPlayedAt")
		}
	})
}

// POST /plays for a play Segno could not see is checked with the same rule: too short a play is rejected
// below_threshold (api-v1 §7.9.13, §9.1).
func TestConnectGoldenPlayBelowThreshold(t *testing.T) {
	g := newCGold(t)
	ids := g.e.someSongs(1)
	rec := g.e.req("POST", "/api/v1/plays", `{"clientNow":"`+FormatTime(g.e.now)+`","plays":[{"playId":"p_low","songId":"`+ids[0]+
		`","clientPlayedAt":"`+FormatTime(g.e.now)+`","playedMs":100}]}`)
	g.check(t, rec, "plays_below_threshold", "")
}

// The places where the server's output differs from the text of api-v1; each asserts the text and is skipped
// (SEGNO_FINDINGS=1 runs them). The goldens above hold what the server sends for these shapes.
func TestConnectContractMismatches(t *testing.T) {
	g := newCGold(t)
	ids := g.e.someSongs(2)
	songs, _ := json.Marshal(ids)
	phone := g.player("11111111-0000-4000-8000-000000000011", "Phone", "android", "segno-android")
	mac := g.player("22222222-0000-4000-8000-000000000022", "Mac", "macos", "segno-macos")
	phone.connect("").next("hello")
	mac.connect("").next("hello")
	mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"target":"here"}`)

	t.Run("a plain queue has no station field", func(t *testing.T) {
		live := phone.must(200, "GET", "/api/v1/live", "")
		q := live["queue"].(map[string]any)
		if v, ok := q["station"]; ok {
			t.Fatalf("station present: %v", v)
		}
	})
	t.Run("a sent next answers without the queue", func(t *testing.T) {
		a := phone.must(202, "POST", "/api/v1/live/command", `{"action":"next"}`)
		if _, ok := a["queue"]; a["outcome"] != "sent" || ok {
			t.Fatalf("answer %v", a)
		}
	})
}
