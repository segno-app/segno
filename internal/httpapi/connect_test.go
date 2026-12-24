package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/coder/websocket"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"segno/internal/auth"
	"strings"
	"testing"
	"time"
)

// Segno Connect behaviours that need the catalog (contract §7.9.5, §7.9.13, §7.9.15), over HTTP against the synthetic library.

type liveAnswer struct {
	Outcome, QueueID string
	Lease            struct{ LeaseID string }
	Queue            struct {
		ID, Name     string
		Items        []string
		AlbumIDs     []*string
		CurrentIndex int
		Version      int64
		Station      string
	}
}

func (e *apiEnv) command(body string, status int) liveAnswer {
	e.t.Helper()
	var a liveAnswer
	e.do("POST", "/api/v1/live/command", body, status, &a)
	return a
}

func (e *apiEnv) holderWrite(a liveAnswer, body string) {
	e.t.Helper()
	e.do("PATCH", "/api/v1/queues/"+a.QueueID+"/playback", body, 200, nil, "Segno-Lease", a.Lease.LeaseID)
}

func (e *apiEnv) albumID(name string) string {
	e.t.Helper()
	var page struct {
		Items []struct{ ID, Name string }
	}
	e.do("GET", "/api/v1/albums?limit=100", "", 200, &page)
	for _, a := range page.Items {
		if a.Name == name {
			return a.ID
		}
	}
	e.t.Fatalf("no album %s", name)
	return ""
}

// Continue Listening by Segno (contract §7.9.15) and album plays (BP-CONN-31): a track change with no counted play starts
// no resume point; every track counted is an album play.
func TestAPIConnectContinueListening(t *testing.T) {
	e := newAPI(t)
	album := e.albumID("First")
	a := e.command(`{"action":"load","albumId":"`+album+`"}`, 202)
	if a.Outcome != "play_here" || len(a.Queue.Items) != 2 {
		t.Fatalf("load album %+v", a)
	}
	e.holderWrite(a, `{"kind":"track","cause":"next","currentIndex":1}`) // track 1 left at once: no play
	if e.hasResume(album) {
		t.Fatal("a resume point without a counted play")
	}
	listened := func() map[string]any {
		var r struct{ Album map[string]any }
		e.do("GET", "/api/v1/albums/"+album, "", 200, &r)
		return r.Album
	}
	if got := listened(); got["playCount"] != float64(0) || got["lastListenedAt"] != nil {
		t.Fatalf("listened before a listen: %v", got)
	}

	a = e.command(`{"action":"load","albumId":"`+album+`"}`, 202)
	e.now = e.now.Add(30 * time.Second) // track 1 heard to its end: started, its point moves to track 2
	e.holderWrite(a, `{"kind":"track","cause":"next","currentIndex":1}`)
	if !e.hasResume(album) {
		t.Fatal("no resume point after track 1")
	}
	if got := listened(); got["playCount"] != float64(0) {
		t.Fatalf("an album play with one of two tracks: %v", got)
	}
	e.now = e.now.Add(time.Second) // track 2 heard to its end: the album play, the point goes
	e.holderWrite(a, `{"kind":"state","state":"stopped","finished":true,"release":true}`)
	if e.hasResume(album) {
		t.Fatal("the album play kept the resume point")
	}
	if got := listened(); got["playCount"] != float64(1) || got["lastListenedAt"] == nil {
		t.Fatalf("listened after the queue's end: %v", got)
	}
	// sort=recent (BP-CONN-28): the same album, started and finished, a cursor list; fields= selects as usual.
	var recent struct {
		Items   []map[string]any
		Cursor  string
		HasMore bool
	}
	e.do("GET", "/api/v1/albums?sort=recent&limit=24&fields=name,progress,resume,lastStartedAt", "", 200, &recent)
	if len(recent.Items) != 1 || recent.Items[0]["id"] != album || recent.HasMore || recent.Cursor == "" {
		t.Fatalf("recent: %+v", recent)
	}
	if it := recent.Items[0]; it["progress"] != "finished" || it["lastStartedAt"] == nil || it["resume"] != nil || it["songCount"] != nil {
		t.Fatalf("recent entry: %v", it)
	}
	var whole struct{ Items []map[string]any }
	e.do("GET", "/api/v1/albums?sort=recent&progress=finished", "", 200, &whole) // the Album's members and progress side by side
	if len(whole.Items) != 1 || whole.Items[0]["name"] == nil || whole.Items[0]["songCount"] == nil || whole.Items[0]["progress"] != "finished" {
		t.Fatalf("recent without fields: %v", whole.Items)
	}
	e.do("GET", "/api/v1/albums?sort=recent&progress=unfinished", "", 200, &whole)
	if len(whole.Items) != 0 {
		t.Fatalf("unfinished: %v", whole.Items)
	}
	e.do("GET", "/api/v1/albums?sort=recent&progress=playing", "", 400, nil)
	e.do("GET", "/api/v1/albums?sort=recent&offset=1", "", 400, nil)
	e.do("GET", "/api/v1/albums?sort=recent&minRating=9", "", 400, nil) // a catalog filter error
}

// Stations as a mode (contract §7.9.5): load {stationId} fills the station's DJ queue with two albums; entering the last
// album refills it and prunes the played one; leaving an album early with nothing heard records a skip.
func TestAPIConnectStationRefill(t *testing.T) {
	e := newAPI(t)
	// Liked = the two two-song albums, so the first album can be left early.
	e.do("PUT", "/api/v1/albums/"+e.albumID("First")+"/rating", `{"rating":5}`, 200, nil)
	e.do("PUT", "/api/v1/albums/"+e.albumID("Double")+"/rating", `{"rating":4}`, 200, nil)
	a := e.command(`{"action":"load","stationId":"liked"}`, 202)
	if a.Queue.Station != "liked" || len(a.Queue.Items) < 2 {
		t.Fatalf("station start %+v", a)
	}
	first := a.Queue.AlbumIDs[0]
	next := 0
	for next < len(a.Queue.AlbumIDs) && a.Queue.AlbumIDs[next] != nil && *a.Queue.AlbumIDs[next] == *first {
		next++
	}
	if next >= len(a.Queue.Items) {
		t.Fatalf("one album only: %v", a.Queue.AlbumIDs)
	}
	before := len(a.Queue.Items)
	// The holder jumps to the second (last) album at once: the first was left early with nothing heard.
	e.holderWrite(a, `{"kind":"track","cause":"next","currentIndex":`+itoa(next)+`}`)
	var q struct {
		Items        []string
		AlbumIDs     []*string
		CurrentIndex int
	}
	e.do("GET", "/api/v1/queues/"+a.QueueID, "", 200, &q)
	if q.CurrentIndex != 0 || *q.AlbumIDs[0] == *first || len(q.Items) == before-next {
		t.Fatalf("after refill and prune: %+v (was %d items, next at %d)", q, before, next)
	}
	var skips int
	e.st.R.QueryRow("SELECT count(*) FROM autodj_served WHERE album_id = ? AND skipped_at IS NOT NULL", *first).Scan(&skips)
	if skips != 1 {
		t.Fatalf("left early: %d skips", skips)
	}
	// skipAlbum works on the station, and so do edits (BP-CONN-40).
	e.command(`{"action":"skipAlbum"}`, 202)
	e.do("POST", "/api/v1/live/edit", `{"op":"append","songIds":["`+q.Items[0]+`"]}`, 200, nil)
}

// Dislike and skipAlbum drop the whole album from the station queue, its played tracks too, and
// jump to the next album at 0:00.
func TestAPIConnectStationDislikeDropsAlbum(t *testing.T) {
	for _, action := range []string{"dislike", "skipAlbum"} {
		t.Run(action, func(t *testing.T) {
			e := newAPI(t)
			e.do("PUT", "/api/v1/albums/"+e.albumID("First")+"/rating", `{"rating":5}`, 200, nil)
			e.do("PUT", "/api/v1/albums/"+e.albumID("Double")+"/rating", `{"rating":4}`, 200, nil)
			a := e.command(`{"action":"load","stationId":"liked"}`, 202)
			first := *a.Queue.AlbumIDs[0]
			if a.Queue.AlbumIDs[1] == nil || *a.Queue.AlbumIDs[1] != first {
				t.Fatalf("first album has one track: %v", a.Queue.AlbumIDs)
			}
			e.holderWrite(a, `{"kind":"track","cause":"next","currentIndex":1,"positionMs":100}`) // the first track is played
			e.command(`{"action":"`+action+`"}`, 202)
			var q struct {
				Items        []string
				AlbumIDs     []*string
				CurrentIndex int
				PositionMs   int64
			}
			e.do("GET", "/api/v1/queues/"+a.QueueID, "", 200, &q)
			for i, al := range q.AlbumIDs {
				if al != nil && *al == first {
					t.Fatalf("item %d of the dropped album stayed: %+v", i, q)
				}
			}
			if q.CurrentIndex != 0 || len(q.Items) == 0 || q.PositionMs != 0 {
				t.Fatalf("after %s: %+v", action, q)
			}
		})
	}
}

// The artist menu (contract §7.9.15): one release → single_release for newest and best; discography plays it. Save the
// live queue as a playlist. A rating sends userdata.updated and the live view.
func TestAPIConnectArtistSaveRating(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	var artists struct {
		Items []struct {
			ID, Name     string
			ReleaseCount int
		}
	}
	e.do("GET", "/api/v1/artists?limit=100", "", 200, &artists)
	var alpha string
	for _, ar := range artists.Items {
		if ar.Name == "Alpha" {
			alpha = ar.ID
			if ar.ReleaseCount != 1 {
				t.Fatalf("releaseCount %d", ar.ReleaseCount)
			}
		}
	}
	var problem struct{ Code string }
	e.do("POST", "/api/v1/live/command", `{"action":"load","artistId":"`+alpha+`","order":"newest"}`, 409, &problem)
	if problem.Code != "single_release" {
		t.Fatalf("%+v", problem)
	}
	a := e.command(`{"action":"load","artistId":"`+alpha+`","order":"discography","shuffle":true}`, 202)
	if len(a.Queue.Items) != 2 {
		t.Fatalf("artist load %+v", a.Queue)
	}
	var pl struct {
		Name    string
		SongIDs []string
	}
	e.do("POST", "/api/v1/live/save-as-playlist", `{"name":"From the queue"}`, 201, &pl)
	if pl.Name != "From the queue" || len(pl.SongIDs) != 2 {
		t.Fatalf("playlist %+v", pl)
	}
	// Idempotency-Key (§2.8), as on every create: the same playlist, not a second one.
	var first, again struct{ ID string }
	for _, out := range []any{&first, &again} {
		e.do("POST", "/api/v1/live/save-as-playlist", `{"name":"Once"}`, 201, out, "Idempotency-Key", "save-1")
	}
	if first.ID == "" || first.ID != again.ID {
		t.Fatalf("saved twice: %q %q", first.ID, again.ID)
	}

	mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
	ev := mac.connect("")
	ev.next("hello")
	ev.next("live.updated")
	album := e.albumID("First")
	e.do("PUT", "/api/v1/albums/"+album+"/rating", `{"rating":4}`, 200, nil)
	u := data(ev.next("userdata.updated"))
	if u["kind"] != "album" || u["id"] != album || num(u["rating"]) != 4 {
		t.Fatalf("userdata.updated %v", u)
	}
	l := ev.nextWhere("live.updated", func(m map[string]any) bool {
		q, _ := data(m)["queue"].(map[string]any)
		now, _ := q["now"].(map[string]any)
		return now != nil && num(now["albumRating"]) == 4
	})
	if l == nil {
		t.Fatal("no live.updated with the new rating")
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

// The web page at / (contract §7.9.14): HTML 404 outside /api, JSON 404 under it; the Connect remote's cookie routes answer
// a plain form with 303 (output=no_player when nothing can play) and the script with JSON; the end-of-queue setting.
func TestWebConnectRemote(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	c := adminClient(t, srv)
	if code, body := c.get("/nope"); code != 404 || !strings.Contains(body, "<html") {
		t.Fatalf("/nope: %d %s", code, body)
	}
	if code, body := c.get("/api/v1/nope"); code != 404 || !strings.Contains(body, "not_found") {
		t.Fatalf("/api/v1/nope: %d %s", code, body)
	}
	if code, _ := c.get("/admin"); code != 404 {
		t.Fatalf("/admin still served: %d", code)
	}
	// A queue (made by an app's load), nobody online: the web's Play answers no_player.
	e.command(`{"action":"load","albumId":"`+e.albumID("First")+`"}`, 202)
	e.command(`{"action":"pause"}`, 202)
	res := c.post("/live/command", url.Values{"action": {"play"}})
	if res.StatusCode != http.StatusSeeOther || res.Header.Get("Location") != "/queues?output=no_player" {
		t.Fatalf("form play: %d %s", res.StatusCode, res.Header.Get("Location"))
	}
	req, _ := http.NewRequest("POST", srv.URL+"/live/command", strings.NewReader(`{"action":"play"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", srv.URL)
	jr, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var problem struct {
		Code    string
		Devices []any
	}
	json.NewDecoder(jr.Body).Decode(&problem)
	jr.Body.Close()
	if jr.StatusCode != 409 || problem.Code != "no_player" || problem.Devices == nil {
		t.Fatalf("JSON play: %d %+v", jr.StatusCode, problem)
	}
	if res := c.post("/live/command", url.Values{"action": {"next"}}); res.Header.Get("Location") != "/queues" {
		t.Fatalf("form next: %s", res.Header.Get("Location"))
	}
	if res := c.post("/live/command", url.Values{"action": {"next"}}); res.Header.Get("Location") != "/queues?error=end_of_queue" {
		t.Fatalf("form next at the end: %s", res.Header.Get("Location"))
	}
	code, body := c.get("/queues?output=no_player")
	if code != 200 || !strings.Contains(body, `id="live"`) || !strings.Contains(body, "No player is online.") || // the paused phone holds no lease (§7.9.4) and has no socket
		!strings.Contains(body, `class="trow solo cur"`) || !strings.Contains(body, "<details class=\"output\" id=\"output\" open") {
		t.Fatalf("queues page: %d\n%s", code, body)
	}
	if _, body := c.get("/queues?error=end_of_queue"); !strings.Contains(body, "the end of the queue.") || strings.Contains(body, "end_of_queue") {
		t.Fatal("no error sentence")
	}
	if res := c.post("/settings/end-of-queue", url.Values{"end": {"liked"}}); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("setting: %d", res.StatusCode)
	}
	var uid string
	e.st.R.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid)
	if mode, st := e.play.EndOfQueue(t.Context(), uid); mode != "station" || st != "liked" {
		t.Fatalf("end of queue %s %s", mode, st)
	}
}

// Device info (§7.9.17): the name every surface shows is the one the device reports (sign-in, then Segno-Device on
// every request); the token label is the admin's note and the name only until the device reports one; a second
// installId on one token is warned about, not blocked; a name change sends live.updated.
func TestDeviceNames(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	name := func(c *client, hdr ...string) string {
		return c.must(200, "GET", "/api/v1/me", "", hdr...)["device"].(map[string]any)["name"].(string)
	}
	phone := e.device(srv.URL, "33333333-0000-4000-8000-000000000003", "Segno on GalaxyS25")
	if n := name(phone); n != "Segno on GalaxyS25" {
		t.Fatalf("sign-in name %q", n) // no cleanup: the app sends its own name
	}
	ev := phone.connect("")
	hdr := "installId=inst-1; name=Alex%E2%80%99s%20Galaxy; platform=android; model=SM-S931B; app=segno-android; appVersion=1.3.0; appName=Segno%20for%20Android; player=1"
	if n := name(phone, "Segno-Device", hdr); n != "Alex’s Galaxy" {
		t.Fatalf("reported name %q", n)
	}
	ev.nextWhere("live.updated", func(m map[string]any) bool { return strings.Contains(fmt.Sprint(m), "Galaxy") })
	var plat, model, app, inst string
	e.st.R.QueryRow("SELECT platform, model, app || ' ' || app_version, install_id FROM devices WHERE id = ?", phone.id).Scan(&plat, &model, &app, &inst)
	if plat != "android" || model != "SM-S931B" || app != "segno-android 1.3.0" || inst != "inst-1" {
		t.Fatalf("stored %s %s %s %s", plat, model, app, inst)
	}

	// An issued token: the label is the name until the device reports one; then the label stays on the Devices page.
	c := adminClient(t, srv)
	tok, d, err := (&auth.Auth{St: e.st, Now: time.Now}).IssueToken(t.Context(), "alice", "Alex's token")
	if err != nil {
		t.Fatal(err)
	}
	mac := &client{t: t, base: srv.URL, token: tok, id: d.ID}
	if n := name(mac); n != "Alex's token" {
		t.Fatalf("fallback %q", n)
	}
	if n := name(mac, "Segno-Device", "installId=mac-1; name=MacBook; platform=macos; model=MacBookPro18%2C3; app=segno-macos; appVersion=2.4.0; kind=laptop; appName=Segno%20for%20Mac; player=1"); n != "MacBook" {
		t.Fatalf("mac reported %q", n)
	}
	c.post("/devices/rename", url.Values{"id": {mac.id}, "name": {"Alex's Mac token"}})
	if n := name(mac); n != "MacBook" {
		t.Fatalf("a label changed the reported name: %q", n)
	}
	name(mac, "Segno-Device", "installId=mac-2; name=MacBook; platform=macos; player=1") // another install with the same token
	_, body := c.get("/devices")
	for _, want := range []string{`aria-label="laptop"><rect x="4" y="5" width="16" height="11" rx="1.5"/><path d="M2 19h20"/></svg> MacBook`,
		"Segno for Mac 2.4.0", "Label: Alex&#39;s Mac token", "Token used on another install", "Segno for Android 1.3.0 · SM-S931B"} {
		if !strings.Contains(body, want) {
			t.Fatalf("Devices page lacks %q", want)
		}
	}
}

// The chip and the output menu's check both follow the lease holder; a holder without a push connection still shows as
// playing, with "Reconnecting…", never "Offline" (a phone can play over REST with its socket down).
func TestWebHolderWithoutSocket(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "44444444-0000-4000-8000-000000000004", "Pixel")
	phone.call("GET", "/api/v1/me", "", "Segno-Device", "installId=i4; name=Pixel; platform=android; app=segno-android; appVersion=1; player=1")
	res := phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"target":"here"}`)
	lease := res["lease"].(map[string]any)["leaseId"].(string)
	phone.must(200, "PATCH", "/api/v1/queues/"+res["queueId"].(string)+"/playback", `{"kind":"state","state":"playing"}`, "Segno-Lease", lease)
	c := adminClient(t, srv)
	_, body := c.get("/queues")
	row := regexp.MustCompile(`<button class="orow holder"[^>]*>.*?</button>`).FindString(body)
	if !strings.Contains(body, `<summary class="chip playing"`) || !strings.Contains(row, "Playing · Reconnecting…") || strings.Contains(row, "disabled") {
		t.Fatalf("holder without a socket:\n%s", row)
	}
}

// A handover sequence: the phone opens its events socket with
// Segno-Device, takes the lease with a self-transfer, a web tab opens and closes its own socket, then the Mac takes the
// lease with a self-transfer. The phone counts as online the whole time and gets stop over its socket.
func TestPresenceThroughHandover(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	hdr := func(name, platform string) []string {
		return []string{"Segno-Device", "installId=" + name + "-install; name=" + name + "; platform=" + platform + "; app=x; appVersion=1; player=1"}
	}
	mac := e.device(srv.URL, "55555555-0000-4000-8000-000000000005", "Mac")
	mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"target":"here"}`, hdr("Mac", "macos")...)
	phone := e.device(srv.URL, "66666666-0000-4000-8000-000000000006", "Galaxy")
	phone.must(200, "GET", "/api/v1/me", "", hdr("Galaxy", "android")...)
	pev := phone.connect("")
	pev.next("hello")
	online := func(when string) {
		t.Helper()
		l := mac.must(200, "GET", "/api/v1/live", "")
		for _, d := range l["devices"].([]any) {
			d := d.(map[string]any)
			if d["deviceId"] == phone.id && d["online"] != true {
				t.Fatalf("%s: phone not online: %v", when, d)
			}
		}
	}
	phone.must(202, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+phone.id+`"}`, hdr("Galaxy", "android")...)
	online("after the phone's self-transfer")
	// A web tab's socket opens and closes (ServeShared, the admin device).
	c := adminClient(t, srv)
	u, _ := url.Parse(srv.URL + "/")
	ws, _, err := websocket.Dial(context.Background(), "ws://"+u.Host+"/live/events",
		&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {c.Jar.Cookies(u)[0].String()}}})
	if err != nil {
		t.Fatal(err)
	}
	ws.Close(websocket.StatusNormalClosure, "")
	time.Sleep(50 * time.Millisecond)
	online("after a web tab came and went")
	mac.must(202, "POST", "/api/v1/live/transfer", `{"toDeviceId":"`+mac.id+`"}`, hdr("Mac", "macos")...)
	online("after the Mac's self-transfer")
	stop := pev.nextWhere("queue.command", func(m map[string]any) bool {
		return m["data"].(map[string]any)["action"] == "stop"
	})
	if r := stop["data"].(map[string]any)["args"].(map[string]any)["reason"]; r != "transferred" {
		t.Fatalf("stop reason %v", r)
	}
}

// A finished live queue: the card shows the queue, not its last song; no seek bar or previous/next;
// Play again goes back to the first item and plays by the Play rule; every row is played, the list starts shut.
func TestWebFinishedLiveQueue(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "77777777-0000-4000-8000-000000000007", "Pixel")
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i7; name=Pixel; platform=android; app=x; appVersion=1; player=1")
	ev := phone.connect("")
	ev.next("hello")
	res := phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"index":1,"target":"here"}`)
	lease, qid := res["lease"].(map[string]any)["leaseId"].(string), res["queueId"].(string)
	phone.must(200, "PATCH", "/api/v1/queues/"+qid+"/playback", `{"kind":"state","state":"stopped","finished":true,"release":true}`, "Segno-Lease", lease)
	c := adminClient(t, srv)
	_, body := c.get("/queues")
	for _, want := range []string{"· FINISHED</span>", `aria-label="Play again"`, `<span class="eoq-label">After every queue</span>`, "Applies to all queues, now and later",
		`value="stop" aria-checked="true"`, `value="liked" aria-checked="false"><span class="oname"><span>Continue with Liked</span>`, "finished just now on Pixel", `<details class="lfold" data-live-fold >`,
		`<span data-live-chiptext>Pixel</span>`} {
		if !strings.Contains(body, want) {
			t.Fatalf("finished card lacks %q", want)
		}
	}
	if strings.Contains(body, "data-live-seek") || strings.Contains(body, `aria-label="Next"`) || strings.Contains(body, "lrow is-now") ||
		strings.Contains(body, "lrow cursor") {
		t.Fatal("finished card with a seek bar, next or a current row")
	}
	if r := c.post("/live/command", url.Values{"action": {"restart"}}); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("restart %d", r.StatusCode)
	}
	cmd := ev.nextWhere("queue.command", func(m map[string]any) bool { return m["data"].(map[string]any)["action"] == "play" })
	var q struct {
		CurrentIndex int
		Finished     bool
	}
	e.do("GET", "/api/v1/queues/"+qid, "", 200, &q)
	if q.CurrentIndex != 0 || q.Finished || cmd == nil {
		t.Fatalf("after Play again: %+v", q)
	}
}

// Device kinds: Segno decides the icon. Without a report the kind is derived (android →
// phone); the latest reported kind counts (car in Android Auto, then phone again); an unknown value is other; a change
// sends live.updated with the kind in devices[].
func TestDeviceKinds(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	phone := e.device(srv.URL, "88888888-0000-4000-8000-000000000008", "Pixel")
	ev := phone.connect("")
	ev.next("hello")
	kind := func(m map[string]any) string {
		for _, d := range m["data"].(map[string]any)["devices"].([]any) {
			if d := d.(map[string]any); d["deviceId"] == phone.id {
				return d["kind"].(string)
			}
		}
		return ""
	}
	dev := func(extra string) {
		phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=k8; name=Pixel; platform=android; app=x; appVersion=1; player=1"+extra)
	}
	dev("; kind=phone")
	if k := kind(ev.nextWhere("live.updated", func(m map[string]any) bool { return kind(m) == "phone" })); k != "phone" {
		t.Fatalf("reported %s", k)
	}
	dev("; kind=car")
	ev.nextWhere("live.updated", func(m map[string]any) bool { return kind(m) == "car" })
	dev("; kind=toaster")
	ev.nextWhere("live.updated", func(m map[string]any) bool { return kind(m) == "other" })
	dev("; kind=phone")
	ev.nextWhere("live.updated", func(m map[string]any) bool { return kind(m) == "phone" })
	d, err := e.srv.Auth.Device(context.Background(), e.userID(), phone.id)
	if err != nil || d.Kind() != "phone" {
		t.Fatalf("device without the kind: %+v %v", d, err)
	}
}

// The end of a plain live queue with "Continue with <station>" (§7.9.12): Segno switches to the station
// queue and routes it to the device that was playing; nothing is appended to the album queue. A device that answers
// cannot_play leaves the finished album queue live; with Stop the queue just finishes.
func TestEndOfQueueSwitch(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	e.do("PUT", "/api/v1/albums/"+e.albumID("First")+"/rating", `{"rating":5}`, 200, nil)
	e.do("PUT", "/api/v1/albums/"+e.albumID("Double")+"/rating", `{"rating":4}`, 200, nil)
	var uid string
	e.st.R.QueryRow("SELECT id FROM users LIMIT 1").Scan(&uid)
	set := func(mode, station string) {
		t.Helper()
		if err := e.play.SetEndOfQueue(t.Context(), uid, mode, station); err != nil {
			t.Fatal(err)
		}
	}
	phone := e.device(srv.URL, "abababab-0000-4000-8000-00000000000a", "Phone")
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=ia; name=Phone; platform=android; app=x; appVersion=1; player=1")
	ev := phone.connect("")
	ev.next("hello")
	var live struct {
		LiveQueueID string
		Queue       map[string]any
	}
	album := e.albumID("First")
	// play loads the album here, plays to its last track and ends.
	play := func() (string, int) {
		t.Helper()
		res := phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","albumId":"`+album+`","target":"here"}`)
		qid, lease := res["queueId"].(string), res["lease"].(map[string]any)["leaseId"].(string)
		n := len(res["queue"].(map[string]any)["items"].([]any))
		phone.must(200, "PATCH", "/api/v1/queues/"+qid+"/playback", `{"kind":"track","cause":"next","currentIndex":`+itoa(n-1)+`,"state":"playing"}`, "Segno-Lease", lease)
		phone.must(200, "PATCH", "/api/v1/queues/"+qid+"/playback", `{"kind":"state","state":"stopped","finished":true,"release":true}`, "Segno-Lease", lease)
		return qid, n
	}

	set("station", "liked")
	qid, n := play()
	cmd := ev.nextWhere("queue.command", func(m map[string]any) bool {
		a := m["data"].(map[string]any)["action"]
		return a == "load" || a == "switch"
	})["data"].(map[string]any)
	e.do("GET", "/api/v1/live", "", 200, &live)
	if live.LiveQueueID == qid || live.Queue["station"] != "liked" || cmd["lease"] == nil || cmd["queueId"] != live.LiveQueueID {
		t.Fatalf("after the end: live %s %v, command %v", live.LiveQueueID, live.Queue["station"], cmd)
	}
	// Segno's own switch names the device that was playing as updatedBy, not an empty device.
	if by, _ := live.Queue["updatedBy"].(map[string]any); by == nil || by["deviceName"] != "Phone" || by["deviceId"] == "" {
		t.Fatalf("updatedBy of the station queue: %v", live.Queue["updatedBy"])
	}
	var album1 map[string]any
	e.do("GET", "/api/v1/queues/"+qid, "", 200, &album1)
	if len(album1["items"].([]any)) != n || album1["finished"] != true || album1["continuation"] != nil || album1["upNext"] != nil {
		t.Fatalf("the album queue changed: %v", album1)
	}
	var list struct {
		Items []struct{ ID, Station string }
	}
	e.do("GET", "/api/v1/queues", "", 200, &list)
	for _, q := range list.Items {
		if q.ID == live.LiveQueueID || q.Station != "" {
			t.Fatal("GET /queues lists the station queue")
		}
	}
	// The phone starts it: its write carries the command id.
	stLease := cmd["lease"].(map[string]any)["leaseId"].(string)
	phone.must(200, "PATCH", "/api/v1/queues/"+live.LiveQueueID+"/playback", `{"kind":"state","state":"playing"}`,
		"Segno-Lease", stLease, "Segno-Command", cmd["commandId"].(string))

	// cannot_play: the finished album queue is live again.
	qid, _ = play()
	cmd = ev.nextWhere("queue.command", func(m map[string]any) bool {
		d := m["data"].(map[string]any)
		return (d["action"] == "load" || d["action"] == "switch") && d["commandId"] != nil && d["lease"] != nil && d["queueId"] != qid
	})["data"].(map[string]any)
	stLease = cmd["lease"].(map[string]any)["leaseId"].(string)
	phone.call("PATCH", "/api/v1/queues/"+cmd["queueId"].(string)+"/playback", `{"kind":"heartbeat","positionMs":0}`,
		"Segno-Lease", stLease, "Segno-Command", cmd["commandId"].(string), "Segno-Command-Error", "cannot_play")
	e.do("GET", "/api/v1/live", "", 200, &live)
	if live.LiveQueueID != qid || live.Queue["finished"] != true {
		t.Fatalf("after cannot_play: live %s (album %s) %v", live.LiveQueueID, qid, live.Queue["finished"])
	}

	// Stop: the queue just finishes.
	set("stop", "")
	qid, _ = play()
	e.do("GET", "/api/v1/live", "", 200, &live)
	if live.LiveQueueID != qid || live.Queue["finished"] != true {
		t.Fatalf("with Stop: live %s (album %s)", live.LiveQueueID, qid)
	}
}
