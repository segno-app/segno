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

// Add an artist to the live queue via POST /api/v1/live/command (edit_insert): takes artistId with order? and
// shuffle? and adds exactly the songs load {artistId, order} puts in its new queue, in the same order.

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

type queueEntryJSON struct {
	EntryID string
	SongID  string
	AlbumID *string
}

type queuePlaybackJSON struct {
	EntryID        string
	SongID         string
	Index          int
	PositionMs     int64
	PlayInstanceID string
}

type editAnswer struct {
	Live struct {
		Queue struct {
			ID           string
			Name         string
			Entries      []queueEntryJSON
			Playback     *queuePlaybackJSON
			ItemsVersion int64
			Version      int64
			Shuffle      bool
			Repeat       string
		}
	}
}

func (a editAnswer) songIDs() []string {
	out := make([]string, len(a.Live.Queue.Entries))
	for i, en := range a.Live.Queue.Entries {
		out[i] = en.SongID
	}
	return out
}

func (e *apiEnv) editCmd(body string, status int) editAnswer {
	e.t.Helper()
	var a editAnswer
	e.do("POST", "/api/v1/live/command", body, status, &a)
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

	want := map[string][]string{}
	for _, order := range []string{"discography", "newest", "best"} {
		want[order] = e.command(`{"action":"load","artistId":"`+omega+`","order":"`+order+`"}`, 200).songIDs()
	}
	if len(want["discography"]) != 6 || len(want["newest"]) != 2 || len(want["best"]) != 6 ||
		reflect.DeepEqual(want["best"], want["discography"]) {
		t.Fatalf("test library: discography %d, newest %d, best %d (best must differ from discography)",
			len(want["discography"]), len(want["newest"]), len(want["best"]))
	}
	reload := func() (string, []queueEntryJSON) {
		a := e.command(`{"action":"load","albumId":"`+e.albumID("First")+`"}`, 200)
		return a.Live.Queue.ID, a.Live.Queue.Entries
	}
	for _, order := range []string{"discography", "newest", "best"} {
		add := `"artistId":"` + omega + `","order":"` + order + `"`
		t.Run("append_"+order, func(t *testing.T) {
			reload()
			a := e.editCmd(`{"action":"edit_insert","at":"end",`+add+`}`, 200)
			got := a.songIDs()
			if len(got) != len(base)+len(want[order]) || !reflect.DeepEqual(got[:len(base)], base) ||
				!reflect.DeepEqual(got[len(base):], want[order]) {
				t.Fatalf("append %s: %v, want %v + %v", order, got, base, want[order])
			}
			if strings.Contains(a.Live.Queue.Name, "Omega") || a.Live.Queue.Shuffle {
				t.Fatalf("name/shuffle changed: %+v", a.Live.Queue)
			}
		})
		t.Run("insert_after_"+order, func(t *testing.T) {
			_, entries := reload()
			a := e.editCmd(`{"action":"edit_insert","afterEntryId":"`+entries[0].EntryID+`",`+add+`}`, 200)
			n := len(want[order])
			got := a.songIDs()
			if len(got) != len(base)+n || got[0] != base[0] || got[1+n] != base[1] ||
				!reflect.DeepEqual(got[1:1+n], want[order]) {
				t.Fatalf("insert %s: %v", order, got)
			}
		})
		t.Run("playNext_"+order, func(t *testing.T) {
			reload()
			a := e.editCmd(`{"action":"edit_insert","at":"next",`+add+`}`, 200)
			n := len(want[order])
			got := a.songIDs()
			if len(got) != len(base)+n || got[0] != base[0] || got[1+n] != base[1] ||
				!reflect.DeepEqual(got[1:1+n], want[order]) || a.Live.Queue.Playback.Index != 0 {
				t.Fatalf("playNext %s: %v (current %+v)", order, got, a.Live.Queue.Playback)
			}
		})
	}

	t.Run("default_order_keeps_name", func(t *testing.T) {
		qid, _ := reload()
		var q struct{ Name string }
		e.do("GET", "/api/v1/queues/"+qid, "", 200, &q)
		a := e.editCmd(`{"action":"edit_insert","artistId":"`+omega+`"}`, 200)
		if !reflect.DeepEqual(a.songIDs()[len(base):], want["discography"]) || a.Live.Queue.Name != q.Name {
			t.Fatalf("default order: %+v, name was %q", a.Live.Queue, q.Name)
		}
	})

	t.Run("shuffle", func(t *testing.T) {
		differs := false
		for range 8 {
			reload()
			a := e.editCmd(`{"action":"edit_insert","at":"end","artistId":"`+omega+`","order":"discography","shuffle":true}`, 200)
			added := a.songIDs()[len(base):]
			if !reflect.DeepEqual(sorted(added), sorted(want["discography"])) || a.Live.Queue.Shuffle {
				t.Fatalf("shuffled add: %v shuffle=%v", added, a.Live.Queue.Shuffle)
			}
			differs = differs || !reflect.DeepEqual(added, want["discography"])
		}
		if !differs {
			t.Fatal("shuffle: true never shuffled the added songs")
		}
	})

	t.Run("errors", func(t *testing.T) {
		reload()
		alpha := e.artistID("Alpha")
		var p struct{ Code string }
		for _, c := range []struct {
			body   string
			status int
			code   string
		}{
			{`{"action":"edit_insert","artistId":"ar_nope"}`, 404, "not_found"},
			{`{"action":"edit_insert","artistId":"` + alpha + `","order":"newest"}`, 409, "single_release"},
			{`{"action":"edit_insert","at":"next","artistId":"` + alpha + `","order":"best"}`, 409, "single_release"},
			{`{"action":"edit_insert","artistId":"` + e.artistID("Gamma") + `"}`, 404, "not_found"},
			{`{"action":"edit_insert","artistId":"` + omega + `","order":"bogus"}`, 400, "invalid_request"},
			{`{"action":"edit_insert","artistId":"` + omega + `","songIds":["` + base[0] + `"]}`, 400, "invalid_request"},
			{`{"action":"edit_insert","artistId":"` + omega + `","songIds":[]}`, 400, "invalid_request"},
			{`{"action":"edit_insert","at":"bogus","artistId":"` + omega + `"}`, 400, "invalid_request"},
		} {
			p.Code = ""
			e.do("POST", "/api/v1/live/command", c.body, c.status, &p)
			if p.Code != c.code && c.code != "" {
				t.Errorf("%s: code %q, want %q", c.body, p.Code, c.code)
			}
		}
		if a := e.editCmd(`{"action":"edit_insert","artistId":"`+alpha+`"}`, 200); len(a.songIDs()) != len(base)+2 {
			t.Errorf("Alpha discography: %v", a.songIDs())
		}
	})

	t.Run("events", func(t *testing.T) {
		srv := httptest.NewServer(e.h)
		defer srv.Close()
		mac := e.device(srv.URL, "22222222-0000-4000-8000-000000000002", "Mac")
		ev := mac.connect("")
		ev.next("hello")
		l := mac.must(200, "POST", "/api/v1/live/command", `{"action":"load","albumId":"`+e.albumID("First")+`","targetHere":true}`)
		q0 := l["live"].(map[string]any)["queue"].(map[string]any)
		iv0 := int64(q0["itemsVersion"].(float64))
		qid := q0["id"].(string)
		a := e.editCmd(`{"action":"edit_insert","at":"end","artistId":"`+omega+`","order":"best"}`, 200)
		if a.Live.Queue.ItemsVersion != iv0+1 {
			t.Fatalf("itemsVersion %d, was %d", a.Live.Queue.ItemsVersion, iv0)
		}
		ev.nextWhere("live.updated", func(m map[string]any) bool {
			q, _ := liveData(m)["queue"].(map[string]any)
			return q != nil && q["id"] == qid && int64(num(q["itemsVersion"])) == iv0+1
		})
	})
}
