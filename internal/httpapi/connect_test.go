package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"segno/internal/auth"
)

// Segno Connect v2 HTTP & web integration tests over the synthetic library.

type liveAnswer struct {
	Live struct {
		LiveRevision int64
		ActivePlayer *struct {
			DeviceID       string
			DeviceName     string
			ActivationKind string
		}
		Queue struct {
			ID, Name     string
			ItemsVersion int64
			Entries      []queueEntryJSON
			Playback     *queuePlaybackJSON
			Version      int64
			Station      string
		}
	}
}

func (a liveAnswer) songIDs() []string {
	out := make([]string, len(a.Live.Queue.Entries))
	for i, en := range a.Live.Queue.Entries {
		out[i] = en.SongID
	}
	return out
}

func (a liveAnswer) albumIDs() []*string {
	out := make([]*string, len(a.Live.Queue.Entries))
	for i, en := range a.Live.Queue.Entries {
		out[i] = en.AlbumID
	}
	return out
}

func (e *apiEnv) command(body string, status int) liveAnswer {
	e.t.Helper()
	var a liveAnswer
	e.do("POST", "/api/v1/live/command", body, status, &a)
	return a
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

// Continue Listening and album plays via song-end POST /api/v1/plays.
func TestAPIConnectContinueListening(t *testing.T) {
	e := newAPI(t)
	album := e.albumID("First")
	a := e.command(`{"action":"load","albumId":"`+album+`","targetHere":true}`, 200)
	if a.Live.ActivePlayer == nil || len(a.Live.Queue.Entries) != 2 {
		t.Fatalf("load album %+v", a)
	}
	songs := a.songIDs()
	qid := a.Live.Queue.ID

	// Skipping without reporting a play creates no resume point and counts no album play.
	e.do("PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","index":1,"positionMs":0}`, 200, nil)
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

	// Track 1 finishes naturally -> song-end POST /plays creates resume point at track 2.
	e.now = e.now.Add(30 * time.Second)
	e.do("POST", "/api/v1/plays", `{"plays":[{"playInstanceId":"pi-1","songId":"`+songs[0]+`","queueId":"`+qid+`","playedAt":"`+FormatTime(e.now)+`"}]}`, 200, nil)
	if !e.hasResume(album) {
		t.Fatal("no resume point after track 1")
	}
	if got := listened(); got["playCount"] != float64(0) {
		t.Fatalf("an album play with one of two tracks: %v", got)
	}

	// Track 2 finishes naturally -> album play counted and resume point deleted!
	e.now = e.now.Add(30 * time.Second)
	e.do("POST", "/api/v1/plays", `{"plays":[{"playInstanceId":"pi-2","songId":"`+songs[1]+`","queueId":"`+qid+`","playedAt":"`+FormatTime(e.now)+`"}]}`, 200, nil)
	e.do("PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":500,"finished":true}`, 200, nil)
	if e.hasResume(album) {
		t.Fatal("the album play kept the resume point")
	}
	if got := listened(); got["playCount"] != float64(1) || got["lastListenedAt"] == nil {
		t.Fatalf("listened after the queue's end: %v", got)
	}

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
	e.do("GET", "/api/v1/albums?sort=recent&progress=finished", "", 200, &whole)
	if len(whole.Items) != 1 || whole.Items[0]["progress"] != "finished" {
		t.Fatalf("recent without fields: %v", whole.Items)
	}
	e.do("GET", "/api/v1/albums?sort=recent&progress=unfinished", "", 200, &whole)
	if len(whole.Items) != 0 {
		t.Fatalf("unfinished: %v", whole.Items)
	}
	e.do("GET", "/api/v1/albums?sort=recent&progress=playing", "", 400, nil)
	e.do("GET", "/api/v1/albums?sort=recent&offset=1", "", 400, nil)
	e.do("GET", "/api/v1/albums?sort=recent&minRating=9", "", 400, nil)
}

// Stations: load {stationId} fills the station's DJ queue with two albums; entering the last album refills it and prunes the played one.
func TestAPIConnectStationRefill(t *testing.T) {
	e := newAPI(t)
	e.do("PUT", "/api/v1/albums/"+e.albumID("First")+"/rating", `{"rating":5}`, 200, nil)
	e.do("PUT", "/api/v1/albums/"+e.albumID("Double")+"/rating", `{"rating":4}`, 200, nil)
	a := e.command(`{"action":"load","stationId":"liked","targetHere":true}`, 200)
	if a.Live.Queue.Station != "liked" || len(a.Live.Queue.Entries) < 2 {
		t.Fatalf("station start %+v", a)
	}
	aids := a.albumIDs()
	first := aids[0]
	next := 0
	for next < len(aids) && aids[next] != nil && *aids[next] == *first {
		next++
	}
	if next >= len(a.Live.Queue.Entries) {
		t.Fatalf("one album only: %v", aids)
	}
	before := len(a.Live.Queue.Entries)
	e.do("PATCH", "/api/v1/live/playback", `{"queueId":"`+a.Live.Queue.ID+`","index":`+itoa(next)+`,"positionMs":0}`, 200, nil)
	var q struct {
		Entries  []queueEntryJSON
		Playback *queuePlaybackJSON
	}
	e.do("GET", "/api/v1/queues/"+a.Live.Queue.ID, "", 200, &q)
	if q.Playback == nil || q.Playback.Index != 0 || *q.Entries[0].AlbumID == *first || len(q.Entries) == before-next {
		t.Fatalf("after refill and prune: %+v (was %d items, next at %d)", q, before, next)
	}
	e.command(`{"action":"skipAlbum"}`, 200)
	e.do("POST", "/api/v1/live/command", `{"action":"edit_insert","at":"end","songIds":["`+q.Entries[0].SongID+`"]}`, 200, nil)
}

func TestAPIConnectStationDislikeDropsAlbum(t *testing.T) {
	for _, action := range []string{"dislike", "skipAlbum"} {
		t.Run(action, func(t *testing.T) {
			e := newAPI(t)
			e.do("PUT", "/api/v1/albums/"+e.albumID("First")+"/rating", `{"rating":5}`, 200, nil)
			e.do("PUT", "/api/v1/albums/"+e.albumID("Double")+"/rating", `{"rating":4}`, 200, nil)
			a := e.command(`{"action":"load","stationId":"liked","targetHere":true}`, 200)
			aids := a.albumIDs()
			first := *aids[0]
			if aids[1] == nil || *aids[1] != first {
				t.Fatalf("first album has one track: %v", aids)
			}
			e.do("PATCH", "/api/v1/live/playback", `{"queueId":"`+a.Live.Queue.ID+`","index":1,"positionMs":100}`, 200, nil)
			e.command(`{"action":"`+action+`"}`, 200)
			var q struct {
				Entries  []queueEntryJSON
				Playback *queuePlaybackJSON
			}
			e.do("GET", "/api/v1/queues/"+a.Live.Queue.ID, "", 200, &q)
			for i, en := range q.Entries {
				if en.AlbumID != nil && *en.AlbumID == first {
					t.Fatalf("item %d of the dropped album stayed: %+v", i, q)
				}
			}
			if q.Playback == nil || q.Playback.Index != 0 || len(q.Entries) == 0 || q.Playback.PositionMs != 0 {
				t.Fatalf("after %s: %+v", action, q)
			}
		})
	}
}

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
	a := e.command(`{"action":"load","artistId":"`+alpha+`","order":"discography","shuffle":true}`, 200)
	if len(a.Live.Queue.Entries) != 2 {
		t.Fatalf("artist load %+v", a.Live.Queue)
	}
	var pl struct {
		Name    string
		SongIDs []string
	}
	e.do("POST", "/api/v1/live/save-as-playlist", `{"name":"From the queue"}`, 201, &pl)
	if pl.Name != "From the queue" || len(pl.SongIDs) != 2 {
		t.Fatalf("playlist %+v", pl)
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
		q, _ := liveData(m)["queue"].(map[string]any)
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
	e.command(`{"action":"load","albumId":"`+e.albumID("First")+`"}`, 200)
	e.command(`{"action":"pause"}`, 200)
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
	if code != 200 || !strings.Contains(body, `id="live"`) || !strings.Contains(body, "No player is online.") ||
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

func TestDeviceNames(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	name := func(c *client, hdr ...string) string {
		return c.must(200, "GET", "/api/v1/me", "", hdr...)["device"].(map[string]any)["name"].(string)
	}
	phone := e.device(srv.URL, "33333333-0000-4000-8000-000000000003", "Segno on GalaxyS25")
	if n := name(phone); n != "Segno on GalaxyS25" {
		t.Fatalf("sign-in name %q", n)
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
	name(mac, "Segno-Device", "installId=mac-2; name=MacBook; platform=macos; player=1")
	_, body := c.get("/devices")
	for _, want := range []string{`aria-label="laptop"><rect x="4" y="5" width="16" height="11" rx="1.5"/><path d="M2 19h20"/></svg> MacBook`,
		"Segno for Mac 2.4.0", "Label: Alex&#39;s Mac token", "Token used on another install", "Segno for Android 1.3.0 · SM-S931B"} {
		if !strings.Contains(body, want) {
			t.Fatalf("Devices page lacks %q", want)
		}
	}
}

func TestWebHolderWithoutSocket(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "44444444-0000-4000-8000-000000000004", "Pixel")
	phone.call("GET", "/api/v1/me", "", "Segno-Device", "installId=i4; name=Pixel; platform=android; app=segno-android; appVersion=1; player=1")
	phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"targetHere":true}`)
	c := adminClient(t, srv)
	_, body := c.get("/queues")
	row := regexp.MustCompile(`<button class="orow holder"[^>]*>.*?</button>`).FindString(body)
	if !strings.Contains(body, `<summary class="chip playing"`) || !strings.Contains(row, "Playing · Reconnecting…") || strings.Contains(row, "disabled") {
		t.Fatalf("holder without a socket:\n%s", row)
	}
}

func TestPresenceThroughHandover(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	hdr := func(name, platform string) []string {
		return []string{"Segno-Device", "installId=" + name + "-install; name=" + name + "; platform=" + platform + "; app=x; appVersion=1; player=1"}
	}
	mac := e.device(srv.URL, "55555555-0000-4000-8000-000000000005", "Mac")
	mac.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"targetHere":true}`, hdr("Mac", "macos")...)
	mev := mac.connect("")
	mev.next("hello")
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
	phone.must(200, "POST", "/api/v1/live/command", `{"action":"transfer","toDeviceId":"`+phone.id+`"}`, hdr("Galaxy", "android")...)
	online("after phone self-transfer")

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

	mac.must(200, "POST", "/api/v1/live/command", `{"action":"transfer","toDeviceId":"`+mac.id+`"}`, hdr("Mac", "macos")...)
	online("after Mac self-transfer")
	pev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == mac.id })
}

func TestWebFinishedLiveQueue(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	ids, _ := json.Marshal(e.someSongs(2))
	phone := e.device(srv.URL, "77777777-0000-4000-8000-000000000007", "Pixel")
	phone.must(200, "GET", "/api/v1/me", "", "Segno-Device", "installId=i7; name=Pixel; platform=android; app=x; appVersion=1; player=1")
	ev := phone.connect("")
	ev.next("hello")
	res := phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(ids)+`,"index":1,"targetHere":true}`)
	qid := res["live"].(map[string]any)["queue"].(map[string]any)["id"].(string)
	phone.must(200, "PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":500,"finished":true}`)
	c := adminClient(t, srv)
	_, body := c.get("/queues")
	for _, want := range []string{"· FINISHED</span>", `aria-label="Play again"`, `<span class="eoq-label">After every queue</span>`, "Applies to all queues, now and later",
		`value="stop" aria-checked="true"`, `value="liked" aria-checked="false"><span class="oname"><span>Continue with Liked</span>`, "finished just now on Pixel", `<details class="lfold" data-live-fold >`,
		`<span data-live-chiptext>Pixel</span>`} {
		if !strings.Contains(body, want) {
			t.Fatalf("finished card lacks %q", want)
		}
	}
	if strings.Contains(body, "data-live-seek") || strings.Contains(body, `aria-label="Next"`) {
		t.Fatal("finished card with seek bar or next")
	}
	if r := c.post("/live/command", url.Values{"action": {"restart"}}); r.StatusCode != http.StatusSeeOther {
		t.Fatalf("restart %d", r.StatusCode)
	}
	ev.nextWhere("live.updated", func(m map[string]any) bool { return holderOf(m) == phone.id })
	var q struct {
		Playback *queuePlaybackJSON
		Finished bool
	}
	e.do("GET", "/api/v1/queues/"+qid, "", 200, &q)
	if q.Playback == nil || q.Playback.Index != 0 || q.Finished {
		t.Fatalf("after Play again: %+v", q)
	}
}

func TestDeviceKinds(t *testing.T) {
	e := newAPI(t)
	srv := httptest.NewServer(e.h)
	defer srv.Close()
	phone := e.device(srv.URL, "88888888-0000-4000-8000-000000000008", "Pixel")
	ev := phone.connect("")
	ev.next("hello")
	kind := func(m map[string]any) string {
		for _, d := range liveData(m)["devices"].([]any) {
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
	album := e.albumID("First")
	playToEnd := func() (string, int) {
		t.Helper()
		res := phone.must(200, "POST", "/api/v1/live/command", `{"action":"load","albumId":"`+album+`","targetHere":true}`)
		q := res["live"].(map[string]any)["queue"].(map[string]any)
		qid := q["id"].(string)
		n := len(q["entries"].([]any))
		phone.must(200, "PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","index":`+itoa(n-1)+`,"positionMs":0}`)
		phone.must(200, "PATCH", "/api/v1/live/playback", `{"queueId":"`+qid+`","positionMs":500,"finished":true}`)
		return qid, n
	}

	// With EOQ station configured -> server activates the station queue for phone in one step!
	set("station", "liked")
	qid, n := playToEnd()
	ev.nextWhere("live.updated", func(m map[string]any) bool {
		q, _ := liveData(m)["queue"].(map[string]any)
		return q != nil && q["station"] == "liked" && holderOf(m) == phone.id
	})
	live := phone.must(200, "GET", "/api/v1/live", "")
	liveQ := live["queue"].(map[string]any)
	if liveQ["id"] == qid || liveQ["station"] != "liked" {
		t.Fatalf("after EOQ: %v", liveQ)
	}
	var album1 map[string]any
	e.do("GET", "/api/v1/queues/"+qid, "", 200, &album1)
	if len(album1["entries"].([]any)) != n || album1["finished"] != true {
		t.Fatalf("the album queue changed: %v", album1)
	}

	// With Stop -> queue simply finishes.
	set("stop", "")
	qid, _ = playToEnd()
	live = phone.must(200, "GET", "/api/v1/live", "")
	liveQ = live["queue"].(map[string]any)
	if liveQ["id"] != qid || liveQ["finished"] != true {
		t.Fatalf("with Stop: %v", liveQ)
	}
}
