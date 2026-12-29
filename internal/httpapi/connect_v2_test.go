package httpapi

import (
	"encoding/json"
	"net/http/httptest"
	"testing"
)

// End-to-end Connect v2 wire contract test verifying exact JSON compatibility with segno-core/src/api.rs:
// - GET /server advertises apiVersions: [2]
// - WS hello carries { id (string), serverTime, type: "hello", data: { serverId, boot, heartbeatMs, liveRevision } }
// - WS live.updated carries { id (string), serverTime, type: "live.updated", data: { liveRevision, serverTime, live } }
// - WS queue.control carries { id (string), serverTime, type: "queue.control", data: { queueId, control: { action, ... } } }
// - POST /api/v1/live/command returns 200 { live } or 202 { sent: true, liveRevision }
// - PATCH /api/v1/live/playback returns 200 { liveRevision, itemsVersion, expiresAt } or 409 not_active
// - POST /api/v1/plays returns 200 { accepted: [playInstanceId...] }
func TestConnectV2WireContract(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()

	// 1. GET /server advertises apiVersions: [2].
	var srvInfo struct {
		APIVersions []int `json:"apiVersions"`
		Connect     struct {
			HeartbeatMs int64 `json:"heartbeatMs"`
			ActiveTTLMs int64 `json:"activeTtlMs"`
		} `json:"connect"`
	}
	e.do("GET", "/api/v1/server", "", 200, &srvInfo)
	if len(srvInfo.APIVersions) != 1 || srvInfo.APIVersions[0] != 2 || srvInfo.Connect.HeartbeatMs != 30000 || srvInfo.Connect.ActiveTTLMs != 70000 {
		t.Fatalf("GET /server: %+v", srvInfo)
	}

	phone := e.device(srv.URL, "11111111-1111-4000-8000-000000000001", "Phone")
	mac := e.device(srv.URL, "22222222-2222-4000-8000-000000000002", "Mac")
	pev := phone.connect("")
	hello := pev.next("hello")
	if _, ok := hello["id"].(string); !ok {
		t.Fatalf("hello.id must be string for segno-core: %T %v", hello["id"], hello["id"])
	}
	if _, ok := hello["serverTime"].(string); !ok {
		t.Fatalf("hello.serverTime missing: %v", hello)
	}
	hdata := data(hello)
	if hdata["serverId"] == nil || hdata["boot"] == nil || hdata["heartbeatMs"] == nil || hdata["liveRevision"] == nil {
		t.Fatalf("hello.data missing Connect v2 fields: %v", hdata)
	}

	mev := mac.connect("")
	mev.next("hello")

	// 2. Load songs on phone -> 200 { live } with entries[] and activePlayer.
	songs := e.someSongs(3)
	songsJSON, _ := json.Marshal(songs)
	loaded := phone.must(200, "POST", "/api/v1/live/command", `{"action":"new_queue","songIds":`+string(songsJSON)+`,"targetHere":true}`)
	live := loaded["live"].(map[string]any)
	q := live["queue"].(map[string]any)
	qid := q["id"].(string)
	entries := q["entries"].([]any)
	if len(entries) != 3 || q["itemsOmitted"] != false || num(q["itemsVersion"]) != 1 {
		t.Fatalf("loaded queue: %v", q)
	}
	e0 := entries[0].(map[string]any)
	e1 := entries[1].(map[string]any)

	// WS live.updated must carry the wrapper { liveRevision, serverTime, live }.
	luMsg := mev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == phone.id })
	luData := data(luMsg)
	if luData["liveRevision"] == nil || luData["serverTime"] == nil || luData["live"] == nil {
		t.Fatalf("live.updated missing wrapper fields: %v", luData)
	}

	// 3. Remote Next from Mac -> 202 { sent: true, liveRevision } + queue.control pushed to phone.
	sent := mac.must(202, "POST", "/api/v1/live/command", `{"action":"next"}`)
	if sent["sent"] != true || num(sent["liveRevision"]) < 1 {
		t.Fatalf("remote next answer: %v", sent)
	}
	qc := pev.nextWhere("queue.control", func(m map[string]any) bool { return true })
	qcData := data(qc)
	ctrl := qcData["control"].(map[string]any)
	if qcData["queueId"] != qid || ctrl["action"] != "next" {
		t.Fatalf("queue.control payload: %v", qcData)
	}

	// 4. Active player PATCH /api/v1/live/playback -> 200 { liveRevision, itemsVersion, expiresAt }; non-active gets 409 not_active.
	ack := phone.must(200, "PATCH", "/api/v1/live/playback",
		`{"queueId":"`+qid+`","entryId":"`+e1["entryId"].(string)+`","songId":"`+e1["songId"].(string)+`","index":1,"positionMs":1234,"playInstanceId":"pi-v2-1"}`)
	if ack["liveRevision"] == nil || num(ack["itemsVersion"]) != 1 || ack["expiresAt"] == nil {
		t.Fatalf("playback ack: %v", ack)
	}
	status, _, errBody := mac.call("PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":500}`)
	if status != 409 {
		t.Fatalf("non-active patch status %d, want 409", status)
	}
	if errBody["code"] != "not_active" {
		t.Fatalf("non-active patch code %v, want not_active", errBody)
	}

	// 5. POST /api/v1/plays returns { accepted: [playInstanceId...] } idempotently.
	playsRes := phone.must(200, "POST", "/api/v1/plays",
		`{"plays":[{"playInstanceId":"pi-v2-done","songId":"`+e0["songId"].(string)+`","queueId":"`+qid+`","playedAt":"`+FormatTime(e.now)+`"}]}`)
	accepted := playsRes["accepted"].([]any)
	if len(accepted) != 1 || accepted[0] != "pi-v2-done" {
		t.Fatalf("plays accepted: %v", playsRes)
	}
}
