package httpapi

import (
	"context"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"segno/internal/synthlib"
)

// Add an artist to the live queue (BP-CONN-15, api-v1 §7.9.6): append, playNext and insert take artistId with order?
// and shuffle? and add exactly the songs load {artistId, order} puts in its new queue, in the same order.

// omegaArtist builds Omega with three albums (2001 One, 2010 Two, 2005 Three), rates them so that best (Two, Three,
// One) differs from discography (One, Three, Two) and newest (Two only), and returns the artist id.
func omegaArtist(e *apiEnv) string {
	e.t.Helper()
	var albums []synthlib.Album
	for i, a := range []struct{ name, date, rating string }{{"One", "2001", "3"}, {"Two", "2010", "5"}, {"Three", "2005", "4"}} {
		al := synthlib.Album{Dir: "Omega/" + a.name}
		for n := 1; n <= 2; n++ {
			al.Tracks = append(al.Tracks, synthlib.Track{File: "0" + itoa(n) + " t.flac", Frequency: 500 + i*40 + n*10,
				Tags: map[string]string{"ARTIST": "Omega", "ALBUMARTIST": "Omega", "ALBUM": "Omega " + a.name,
					"TITLE": a.name + " " + itoa(n), "TRACKNUMBER": itoa(n), "DATE": a.date}})
		}
		albums = append(albums, al)
	}
	if err := synthlib.Build(context.Background(), e.root, albums); err != nil {
		e.t.Fatal(err)
	}
	e.scanAll()
	for _, a := range []struct{ name, rating string }{{"One", "3"}, {"Two", "5"}, {"Three", "4"}} {
		e.do("PUT", "/api/v1/albums/"+e.albumID("Omega "+a.name)+"/rating", `{"rating":`+a.rating+`}`, 200, nil)
	}
	return e.artistID("Omega")
}

func (e *apiEnv) artistID(name string) string {
	e.t.Helper()
	var artists struct{ Items []struct{ ID, Name string } }
	e.do("GET", "/api/v1/artists?limit=100&role=all", "", 200, &artists) // role=all: compilation track artists too
	for _, ar := range artists.Items {
		if ar.Name == name {
			return ar.ID
		}
	}
	e.t.Fatalf("no artist %s", name)
	return ""
}

type editAnswer struct {
	Outcome string
	Target  *struct{ DeviceID string }
	QueueID string
	Queue   struct {
		Name         string
		Items        []string
		CurrentIndex int
		Version      int64
		Shuffle      bool
		Repeat       string
	}
}

func (e *apiEnv) edit(body string, status int) editAnswer {
	e.t.Helper()
	var a editAnswer
	e.do("POST", "/api/v1/live/edit", body, status, &a)
	return a
}

func sorted(s []string) []string {
	c := append([]string(nil), s...)
	sort.Strings(c)
	return c
}

func TestAPIConnectEditArtist(t *testing.T) {
	e := newAPI(t)
	omega := omegaArtist(e)
	base := e.songIDs("First") // two songs: the queue the artist is added to

	// What load puts in its new queue, per order.
	want := map[string][]string{}
	for _, order := range []string{"discography", "newest", "best"} {
		want[order] = e.command(`{"action":"load","artistId":"`+omega+`","order":"`+order+`"}`, 202).Queue.Items
	}
	if len(want["discography"]) != 6 || len(want["newest"]) != 2 || len(want["best"]) != 6 ||
		reflect.DeepEqual(want["best"], want["discography"]) {
		t.Fatalf("test library: discography %d, newest %d, best %d (best must differ from discography)",
			len(want["discography"]), len(want["newest"]), len(want["best"]))
	}
	reload := func() editAnswer { // a fresh queue of two songs, named by its album
		a := e.command(`{"action":"load","albumId":"`+e.albumID("First")+`"}`, 202)
		return editAnswer{QueueID: a.QueueID}
	}
	for _, order := range []string{"discography", "newest", "best"} {
		add := `"artistId":"` + omega + `","order":"` + order + `"`
		t.Run("append_"+order, func(t *testing.T) {
			reload()
			a := e.edit(`{"op":"append",`+add+`}`, 200)
			got := a.Queue.Items
			if len(got) != len(base)+len(want[order]) || !reflect.DeepEqual(got[:len(base)], base) ||
				!reflect.DeepEqual(got[len(base):], want[order]) {
				t.Fatalf("append %s: %v, want %v + %v", order, got, base, want[order])
			}
			if strings.Contains(a.Queue.Name, "Omega") || a.Queue.Shuffle {
				t.Fatalf("name/shuffle changed: %+v", a.Queue)
			}
		})
		t.Run("insert_"+order, func(t *testing.T) {
			reload()
			a := e.edit(`{"op":"insert","at":1,`+add+`}`, 200)
			n := len(want[order])
			got := a.Queue.Items
			if len(got) != len(base)+n || got[0] != base[0] || got[1+n] != base[1] ||
				!reflect.DeepEqual(got[1:1+n], want[order]) {
				t.Fatalf("insert %s: %v", order, got)
			}
		})
		t.Run("playNext_"+order, func(t *testing.T) {
			reload()
			a := e.edit(`{"op":"playNext",`+add+`}`, 200)
			n := len(want[order])
			got := a.Queue.Items
			if len(got) != len(base)+n || got[0] != base[0] || got[1+n] != base[1] ||
				!reflect.DeepEqual(got[1:1+n], want[order]) || a.Queue.CurrentIndex != 0 {
				t.Fatalf("playNext %s: %v (current %d)", order, got, a.Queue.CurrentIndex)
			}
		})
	}

	// The default order is discography; the queue's name stays the album's.
	t.Run("default_order_keeps_name", func(t *testing.T) {
		var q struct{ Name string }
		e.do("GET", "/api/v1/queues/"+reload().QueueID, "", 200, &q)
		a := e.edit(`{"op":"append","artistId":"`+omega+`"}`, 200)
		if !reflect.DeepEqual(a.Queue.Items[len(base):], want["discography"]) || a.Queue.Name != q.Name {
			t.Fatalf("default order: %+v, name was %q", a.Queue, q.Name)
		}
	})

	// shuffle: the same songs as discography in some order; the queue's shuffle mode stays off.
	t.Run("shuffle", func(t *testing.T) {
		differs := false
		for range 8 { // 6 songs: the chance that 8 shuffles all keep the order is 720^-8
			reload()
			a := e.edit(`{"op":"append","artistId":"`+omega+`","order":"discography","shuffle":true}`, 200)
			added := a.Queue.Items[len(base):]
			if !reflect.DeepEqual(sorted(added), sorted(want["discography"])) || a.Queue.Shuffle {
				t.Fatalf("shuffled add: %v shuffle=%v", added, a.Queue.Shuffle)
			}
			differs = differs || !reflect.DeepEqual(added, want["discography"])
		}
		if !differs {
			t.Fatal("shuffle: true never shuffled the added songs")
		}
	})

	// Errors, as for load.
	t.Run("errors", func(t *testing.T) {
		reload()
		alpha := e.artistID("Alpha")
		var p struct{ Code string }
		for _, c := range []struct {
			body   string
			status int
			code   string
		}{
			{`{"op":"append","artistId":"ar_nope"}`, 404, "not_found"},
			{`{"op":"append","artistId":"` + alpha + `","order":"newest"}`, 409, "single_release"},
			{`{"op":"playNext","artistId":"` + alpha + `","order":"best"}`, 409, "single_release"},
			{`{"op":"append","artistId":"` + e.artistID("Gamma") + `"}`, 404, "not_found"}, // only on a compilation
			{`{"op":"append","artistId":"` + omega + `","order":"bogus"}`, 400, "invalid_request"},
			{`{"op":"append","artistId":"` + omega + `","songIds":["` + base[0] + `"]}`, 400, "invalid_request"},
			{`{"op":"append","artistId":"` + omega + `","songIds":[]}`, 400, "invalid_request"},
			{`{"op":"remove","from":0,"artistId":"` + omega + `"}`, 400, "invalid_request"},
			{`{"op":"move","from":0,"at":1,"artistId":"` + omega + `"}`, 400, "invalid_request"},
		} {
			p.Code = ""
			e.do("POST", "/api/v1/live/edit", c.body, c.status, &p)
			if p.Code != c.code && c.code != "" {
				t.Errorf("%s: code %q, want %q", c.body, p.Code, c.code)
			}
		}
		// Alpha has one release: discography works.
		if a := e.edit(`{"op":"append","artistId":"`+alpha+`"}`, 200); len(a.Queue.Items) != len(base)+2 {
			t.Errorf("Alpha discography: %v", a.Queue.Items)
		}
	})

	// Version and events: another device holds the queue; it gets queue.command items and everyone live.updated.
	t.Run("events", func(t *testing.T) {
		srv := httptest.NewServer(e.h)
		defer srv.Close()
		mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
		ev := mac.connect("")
		ev.next("hello")
		l := mac.must(202, "POST", "/api/v1/live/command", `{"action":"load","albumId":"`+e.albumID("First")+`","target":"here"}`)
		v0 := int64(l["queue"].(map[string]any)["version"].(float64))
		qid := l["queueId"].(string)
		a := e.edit(`{"op":"append","artistId":"`+omega+`","order":"best","commandId":"c_art"}`, 200)
		if a.Queue.Version != v0+1 {
			t.Fatalf("version %d, was %d", a.Queue.Version, v0)
		}
		if a.Target == nil || a.Target.DeviceID != "22222222-0000-4000-8000-000000000002" {
			t.Fatalf("target %+v, want the Mac", a.Target)
		}
		// Events in commit order (BP-CONN-14): the holder's queue.command comes before live.updated, as for any edit.
		cmd := ev.nextWhere("queue.command", isAction("items"))
		if data(cmd)["queueId"] != qid {
			t.Fatalf("queue.command %v", cmd)
		}
		ev.nextWhere("live.updated", func(m map[string]any) bool {
			q, _ := data(m)["queue"].(map[string]any)
			return data(m)["liveQueueId"] == qid && q != nil && int64(num(q["version"])) == v0+1
		})
	})
}

// The golden for the answer of an artist add (the contract file live_edit_append_artist.json).
func TestConnectGoldenEditArtist(t *testing.T) {
	g := newCGold(t)
	e := g.e
	phone := g.player("11111111-0000-4000-8000-000000000011", "Phone", "android", "segno-android")
	phone.must(202, "POST", "/api/v1/live/command", `{"action":"load","songIds":`+`["`+e.someSongs(1)[0]+`"]`+`,"target":"here","commandId":"c_load"}`)
	alpha := e.artistID("Alpha")
	g.check(t, g.call(phone, "POST", "/api/v1/live/edit",
		`{"op":"append","artistId":"`+alpha+`","order":"discography","commandId":"c_art"}`), "live_edit_append_artist", "")
}
