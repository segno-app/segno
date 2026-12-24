package httpapi

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// Golden contract files for every Segno Connect shape of api-v1 §7.9 (BP-CONN-01..12): the GET /live view, the outcomes
// of live/command, live/transfer and live/edit, save-as-playlist, the playback write, the events queue.command (every
// action that carries something of its own), command.done, command.failed and userdata.updated, and the problems
// (no_player, device_offline, cannot_play, empty_queue, end_of_queue, single_release, lease_lost,
// version_conflict, precondition_required, unknown_items, invalid_request). The goldens were written from the server's
// output and each checked against the text of api-v1; where the server differs from the text, the golden holds the
// text's shape and the subtest is skipped with "contract mismatch" (SEGNO_FINDINGS=1 runs it and shows the difference).
// Random ids become q_1, ls_2, so_3 ... in the order they first appear; event ids and send times become placeholders.

// idRe finds Segno ids of the kinds that appear in Connect objects.
var idRe = regexp.MustCompile(`\b(q|ls|so|al|ar|pl|cv|cmd)_[A-Za-z0-9_-]+`)

// idNames gives every id a stable name by its first appearance in the test.
type idNames struct {
	seen map[string]string
	n    map[string]int
}

func (n *idNames) apply(s string) string {
	if n.seen == nil {
		n.seen, n.n = map[string]string{}, map[string]int{}
	}
	return idRe.ReplaceAllStringFunc(s, func(id string) string {
		if v, ok := n.seen[id]; ok {
			return v
		}
		prefix := id[:strings.Index(id, "_")]
		n.n[prefix]++
		v := fmt.Sprintf("%s_%d", prefix, n.n[prefix])
		n.seen[id] = v
		return v
	})
}

// cgold is one Connect golden session: its devices, event sockets and id names.
type cgold struct {
	t     *testing.T
	e     *apiEnv
	srv   *httptest.Server
	names idNames
}

// contractMismatch skips the subtest when the server's output differs from the api-v1 text the golden holds.
func contractMismatch(t *testing.T, msg string) {
	t.Helper()
	if msg != "" && os.Getenv("SEGNO_FINDINGS") == "" {
		t.Skip("contract mismatch: " + msg)
	}
}

// check compares rec with the golden file name (ids renamed). mismatch is the finding that makes the golden differ from
// what the server sends ("" = none).
func (g *cgold) check(t *testing.T, rec *httptest.ResponseRecorder, name, mismatch string) {
	t.Helper()
	contractMismatch(t, mismatch)
	// GET /live's ETag is a hash of the body, which holds random ids: not stable, and api-v1 does not document it.
	if et := rec.Header().Get("ETag"); et != "" && !regexp.MustCompile(`^"\d+"$`).MatchString(et) {
		rec.Header().Del("ETag")
	}
	body := g.names.apply(rec.Body.String())
	rec.Body.Reset()
	rec.Body.WriteString(body)
	checkGoldenRec(t, rec, name, nil)
}

// call makes a request as c and records the response.
func (g *cgold) call(c *client, method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	g.t.Helper()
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
		g.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	rec := httptest.NewRecorder()
	for k, v := range res.Header {
		rec.Header()[k] = v
	}
	rec.WriteHeader(res.StatusCode)
	rec.Body.Write(b)
	return rec
}

// asDevice makes the env's own request (the Pixel's token) as a recorded call.
func (g *cgold) pixel(method, path, body string, hdr ...string) *httptest.ResponseRecorder {
	g.t.Helper()
	return g.e.req(method, path, body, hdr...)
}

// event records an event as a golden body: the event id and the send time are placeholders after a check that they
// are there (an id above zero, a time in the contract's format).
func (g *cgold) event(t *testing.T, m map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	if id, _ := m["id"].(float64); id <= 0 {
		t.Fatalf("event without an id: %v", m)
	}
	if st, _ := m["serverTime"].(string); st == "" {
		t.Fatalf("event without serverTime: %v", m)
	} else if _, err := time.Parse("2006-01-02T15:04:05.000Z", st); err != nil {
		t.Fatalf("serverTime %q: %v", st, err)
	}
	m["id"], m["serverTime"] = "<event id>", "<send time>"
	b, _ := json.Marshal(m)
	rec := httptest.NewRecorder()
	rec.WriteHeader(200)
	rec.Body.Write(b)
	return rec
}

// player signs in a player device (Segno-Device player=1) of platform and app.
func (g *cgold) player(id, name, platform, app string) *client {
	g.t.Helper()
	var login struct{ Token string }
	g.e.do("POST", "/api/v1/auth/login", fmt.Sprintf(`{"username":"alice","password":"secret-password",
		"device":{"id":%q}}`, id), 200, &login, "Segno-Device", playerHeader(name, platform, app))
	return &client{t: g.t, base: g.srv.URL, token: login.Token, id: id}
}

func newCGold(t *testing.T) *cgold {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	t.Cleanup(srv.Close)
	return &cgold{t: t, e: e, srv: srv}
}

// leaseIn is the lease id of a play_here answer.
func leaseIn(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var a struct{ Lease struct{ LeaseID string } }
	if err := json.Unmarshal(rec.Body.Bytes(), &a); err != nil || a.Lease.LeaseID == "" {
		t.Fatalf("no lease in %s", rec.Body)
	}
	return a.Lease.LeaseID
}

func isAction(action string) func(map[string]any) bool {
	return func(m map[string]any) bool { return data(m)["action"] == action }
}

func isStop(reason string) func(map[string]any) bool {
	return func(m map[string]any) bool {
		return data(m)["action"] == "stop" && data(m)["args"].(map[string]any)["reason"] == reason
	}
}

// The whole session in order: every step leaves the queue where the next one needs it. Devices: the Pixel (the env's
// own token, an Android player without a push connection: always offline), the Phone and the Mac (players with an
// events socket) and a Script (a device that cannot play).
func TestConnectGolden(t *testing.T) {
	g := newCGold(t)
	e := g.e
	ids := e.someSongs(2)
	songs, _ := json.Marshal(ids)
	phone := g.player("11111111-0000-4000-8000-000000000011", "Phone", "android", "segno-android")
	mac := g.player("22222222-0000-4000-8000-000000000022", "Mac", "macos", "segno-macos")
	script := g.player("33333333-0000-4000-8000-000000000033", "Script", "script", "segno-script")
	pev, mev := phone.connect(""), mac.connect("")
	pev.next("hello")
	mev.next("hello")
	pev.next("live.updated")
	mev.next("live.updated")
	step := func(name string, f func(t *testing.T)) { t.Run(name, f) }
	var qid string

	// 7.9.3: the view of a user with no queue yet.
	step("live_get_empty", func(t *testing.T) {
		g.check(t, g.call(phone, "GET", "/api/v1/live", ""), "live_get_empty", "")
	})

	// The Mac loads here: it holds the lease (golden live_load_play_here is TestQueueGolden's).
	res := mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(songs)+`,"target":"here","commandId":"c_load"}`)
	qid = res["queueId"].(string)
	macLease := res["lease"].(map[string]any)["leaseId"].(string)
	path := "/api/v1/queues/" + qid + "/playback"
	mev.nextWhere("live.updated", func(m map[string]any) bool { return data(m)["liveQueueId"] == qid })

	step("live_get_viewer", func(t *testing.T) {
		g.check(t, g.call(phone, "GET", "/api/v1/live", ""), "live_get_viewer", "")
	})
	step("live_get_holder", func(t *testing.T) {
		g.check(t, g.call(mac, "GET", "/api/v1/live", ""), "live_get_holder", "")
	})

	// 7.9.5: a command to the online holder is sent; the holder confirms with the track write.
	step("live_command_sent", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"next","commandId":"c_next"}`), "live_command_sent", "")
	})
	step("event_queue_command_next", func(t *testing.T) {
		g.check(t, g.event(t, mev.nextWhere("queue.command", isAction("next"))), "event_queue_command_next", "")
	})
	step("playback_track", func(t *testing.T) {
		g.check(t, g.call(mac, "PATCH", path, `{"kind":"track","cause":"next","currentIndex":1,"songId":"`+ids[1]+`","positionMs":0,"state":"playing"}`,
			"Segno-Lease", macLease, "Segno-Command", "c_next"), "playback_track", "")
	})
	step("event_command_done", func(t *testing.T) {
		g.check(t, g.event(t, pev.next("command.done")), "event_command_done", "")
	})

	// The one play-here path: the phone plays here and the Mac is stopped (resumed_elsewhere).
	phone.must(202, "POST", "/api/v1/live/command", `{"action":"play","target":"here","commandId":"c_here"}`)
	step("event_queue_command_stop_resumed_elsewhere", func(t *testing.T) {
		g.check(t, g.event(t, mev.nextWhere("queue.command", isStop("resumed_elsewhere"))), "event_queue_command_stop_resumed_elsewhere", "")
	})

	// 7.9.7 Output menu: the Mac plays here again through its own menu entry.
	step("live_transfer_play_here", func(t *testing.T) {
		rec := g.call(mac, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+mac.id+`","commandId":"c_self"}`)
		macLease = leaseIn(t, rec)
		g.check(t, rec, "live_transfer_play_here", "")
	})
	step("transfer_to_self_stops_the_old_holder_as_transferred", func(t *testing.T) {
		// api-v1 §7.9.7 and §12.1: the old holder gets stop {reason: transferred}.
		stop := pev.nextWhere("queue.command", func(m map[string]any) bool { return data(m)["action"] == "stop" })
		if r := data(stop)["args"].(map[string]any)["reason"]; r != "transferred" {
			t.Fatalf("stop reason %v, want transferred", r)
		}
	})
	step("live_transfer_applied", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+mac.id+`","commandId":"c_has"}`), "live_transfer_applied", "")
	})

	// A transfer to another online device: takeover with a new lease; the old holder plays on.
	phone.must(202, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+phone.id+`","commandId":"c_p"}`) // the phone holds again
	var takeLease string
	step("live_transfer_sent_to_mac", func(t *testing.T) {
		rec := g.call(phone, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+mac.id+`","commandId":"c_take"}`)
		g.check(t, rec, "live_transfer_sent", "")
	})
	step("event_queue_command_takeover", func(t *testing.T) {
		m := mev.nextWhere("queue.command", isAction("takeover"))
		d := data(m)
		takeLease = d["lease"].(map[string]any)["leaseId"].(string)
		g.check(t, g.event(t, m), "event_queue_command_takeover", "")
	})
	// The Mac cannot start: any Segno-Command-Error refuses the hand-off (BP-CONN-02): lease_lost, command.failed.
	step("error_lease_lost", func(t *testing.T) {
		g.check(t, g.call(mac, "PATCH", path, `{"kind":"heartbeat","positionMs":0}`,
			"Segno-Lease", takeLease, "Segno-Command", "c_take", "Segno-Command-Error", "song_unavailable"), "error_lease_lost", "")
	})
	step("event_command_failed", func(t *testing.T) {
		g.check(t, g.event(t, pev.nextWhere("command.failed", func(m map[string]any) bool { return data(m)["commandId"] == "c_take" })),
			"event_command_failed", "")
	})
	// The second transfer is confirmed: the phone gets stop {transferred}, the sender command.done.
	phone.must(202, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+mac.id+`","commandId":"c_take2"}`)
	take := mev.nextWhere("queue.command", func(m map[string]any) bool { return data(m)["commandId"] == "c_take2" })
	macLease = data(take)["lease"].(map[string]any)["leaseId"].(string)
	mac.must(200, "PATCH", path, `{"kind":"state","state":"playing","positionMs":0}`, "Segno-Lease", macLease, "Segno-Command", "c_take2")
	step("event_queue_command_stop_transferred", func(t *testing.T) {
		g.check(t, g.event(t, pev.nextWhere("queue.command", isStop("transferred"))), "event_queue_command_stop_transferred", "")
	})
	pev.nextWhere("command.done", func(m map[string]any) bool { return data(m)["commandId"] == "c_take2" })

	// A routed load: the Mac plays, so it gets switch with the new queue's lease.
	step("live_command_sent_load", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"load","songIds":["`+ids[0]+`"],"commandId":"c_sw"}`),
			"live_command_sent_load", "")
	})
	step("event_queue_command_switch", func(t *testing.T) {
		m := mev.nextWhere("queue.command", isAction("switch"))
		g.check(t, g.event(t, m), "event_queue_command_switch", "")
		d := data(m)
		qid, macLease = d["queueId"].(string), d["lease"].(map[string]any)["leaseId"].(string)
		path = "/api/v1/queues/" + qid + "/playback"
	})
	mac.must(200, "PATCH", path, `{"kind":"state","state":"playing","positionMs":0}`, "Segno-Lease", macLease, "Segno-Command", "c_sw")

	// 7.9.6: an edit by the phone; the holder gets items.
	step("live_edit_append", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/edit", `{"op":"append","songIds":["`+ids[0]+`"],"commandId":"c_edit"}`), "live_edit_append", "")
	})
	step("event_queue_command_items", func(t *testing.T) {
		g.check(t, g.event(t, mev.nextWhere("queue.command", isAction("items"))), "event_queue_command_items", "")
	})
	step("live_command_applied_repeat", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"repeat","mode":"all","commandId":"c_rep"}`), "live_command_applied_repeat", "")
	})
	step("live_save_as_playlist", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/save-as-playlist", `{"name":"From the queue"}`), "live_save_as_playlist", "")
	})
	step("event_userdata_updated", func(t *testing.T) {
		var so struct{ AlbumID string }
		e.song(ids[0], &so)
		g.call(phone, "PUT", "/api/v1/albums/"+so.AlbumID+"/rating", `{"rating":0}`) // unchanged: later goldens stay
		g.check(t, g.event(t, mev.nextWhere("userdata.updated", func(m map[string]any) bool {
			return data(m)["kind"] == "album" && data(m)["updatedBy"] != nil
		})),
			"event_userdata_updated", "")
	})

	// Problems of the live endpoints and the playback write.
	step("error_version_conflict", func(t *testing.T) {
		g.check(t, g.call(mac, "PATCH", path, `{"kind":"heartbeat","positionMs":1}`, "Segno-Lease", macLease, "If-Match", `"1"`), "error_version_conflict", "")
	})
	step("error_precondition_required", func(t *testing.T) {
		g.check(t, g.call(mac, "PATCH", path, `{"kind":"heartbeat","positionMs":1}`), "error_precondition_required", "")
	})
	step("error_unknown_items", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"load","songIds":["so_nope"]}`), "error_unknown_items", "")
	})
	step("error_invalid_request", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"load","songIds":["`+ids[0]+`"],"albumId":"al_x"}`), "error_invalid_request", "")
	})
	step("error_cannot_play", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+script.id+`"}`), "error_cannot_play", "")
	})
	step("error_device_offline", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/transfer", `{"toDeviceId":"0d3c0000-0000-4000-8000-000000000001"}`), "error_device_offline", "")
	})
	step("error_transfer_unknown_device", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/transfer", `{"toDeviceId":"nobody"}`), "error_transfer_unknown_device", "")
	})

	// A queue the Pixel plays (it has no push connection): next at its end, a Play from a device that cannot play.
	one := e.someSongs(1)
	pr := g.pixel("POST", "/api/v1/live/command", `{"action":"load","songIds":["`+one[0]+`"],"target":"here"}`)
	if pr.Code != 202 {
		t.Fatalf("pixel load %d %s", pr.Code, pr.Body)
	}
	step("error_end_of_queue", func(t *testing.T) {
		g.check(t, g.pixel("POST", "/api/v1/live/command", `{"action":"next"}`), "error_end_of_queue", "")
	})
	step("error_no_player", func(t *testing.T) {
		g.check(t, g.call(script, "POST", "/api/v1/live/command", `{"action":"play"}`), "error_no_player", "")
	})
	step("live_command_applied_pause", func(t *testing.T) {
		// The Script, not the Phone: the Phone was stopped a moment ago and its pause would be the stale one.
		g.check(t, g.call(script, "POST", "/api/v1/live/command", `{"action":"pause","commandId":"c_off"}`), "live_command_applied_pause", "")
	})
	step("live_command_applied_new", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"new","commandId":"c_new"}`), "live_command_applied_new", "")
	})
	step("error_empty_queue", func(t *testing.T) {
		g.check(t, g.call(phone, "POST", "/api/v1/live/command", `{"action":"play"}`), "error_empty_queue", "")
	})
}

// The station queue and the artist menu need ratings and the catalog.
func TestConnectGoldenStationAndArtist(t *testing.T) {
	g := newCGold(t)
	e := g.e
	e.do("PUT", "/api/v1/albums/"+e.albumID("First")+"/rating", `{"rating":5}`, 200, nil)
	e.do("PUT", "/api/v1/albums/"+e.albumID("Double")+"/rating", `{"rating":4}`, 200, nil)
	t.Run("error_single_release", func(t *testing.T) {
		var artists struct{ Items []struct{ ID, Name string } }
		e.do("GET", "/api/v1/artists?limit=100", "", 200, &artists)
		for _, a := range artists.Items {
			if a.Name == "Alpha" {
				g.check(t, e.req("POST", "/api/v1/live/command", `{"action":"load","artistId":"`+a.ID+`","order":"newest"}`), "error_single_release", "")
				return
			}
		}
		t.Fatal("no artist Alpha")
	})
}

// The result timeout: a command nobody answers fails with no_answer after 5 s (api-v1 §7.9.9).
func TestConnectGoldenNoAnswer(t *testing.T) {
	g := newCGold(t)
	ids, _ := json.Marshal(g.e.someSongs(2))
	phone := g.player("11111111-0000-4000-8000-000000000011", "Phone", "android", "segno-android")
	mac := g.player("22222222-0000-4000-8000-000000000022", "Mac", "macos", "segno-macos")
	pev := phone.connect("")
	pev.next("hello")
	mac.connect("").next("hello")
	mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"target":"here"}`)
	phone.must(202, "POST", "/api/v1/live/command", `{"action":"pause","commandId":"c_mute"}`)
	m := pev.nextWhere("command.failed", func(m map[string]any) bool { return data(m)["commandId"] == "c_mute" })
	g.check(t, g.event(t, m), "event_command_failed_no_answer", "")
}
