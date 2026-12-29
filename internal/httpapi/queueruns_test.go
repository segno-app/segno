package httpapi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"segno/internal/catalog"
)

// Runs (contract §7.1, features.queues 8): album blocks (BP-Q-07), single songs, missing runs.

func TestQueueRunsGrouping(t *testing.T) {
	cv := &catalog.Cover{ID: "cv_x"}
	so := func(id, album, title string, track int, cover *catalog.Cover) *catalog.Song {
		s := &catalog.Song{ID: id, Title: title, AlbumID: album, AlbumName: "Album " + album, Cover: cover, Track: &track}
		s.AlbumArtistName = "Artist " + album
		return s
	}
	songs := map[string]*catalog.Song{
		"a1": so("a1", "A", "One", 1, cv), "a2": so("a2", "A", "Two", 2, cv), "a3": so("a3", "A", "Three", 3, cv),
		"b1": so("b1", "B", "Bee", 1, nil),
	}
	str := func(s string) *string { return &s }
	var cvA, cvB = cv, (*catalog.Cover)(nil)
	one := func(start int, album, title string) QueueRun {
		c := cvA
		if album == "B" {
			c = cvB
		}
		return QueueRun{AlbumID: str(album), AlbumName: "Album " + album, ArtistName: "Artist " + album, Cover: &c,
			Start: start, Count: 1, Title: title}
	}
	cases := []struct {
		name  string
		items []string
		want  []QueueRun
	}{
		{"empty", nil, []QueueRun{}},
		{"block", []string{"a1", "a2", "a3"}, []QueueRun{
			{AlbumID: str("A"), AlbumName: "Album A", ArtistName: "Artist A", Cover: &cvA, Start: 0, Count: 3}}},
		{"two songs are plain", []string{"a1", "a2"}, []QueueRun{one(0, "A", "One"), one(1, "A", "Two")}},
		{"any track order", []string{"a2", "a3", "a1"}, []QueueRun{
			{AlbumID: str("A"), AlbumName: "Album A", ArtistName: "Artist A", Cover: &cvA, Start: 0, Count: 3}}},
		{"block then plain", []string{"a1", "a2", "a3", "b1", "a2"}, []QueueRun{
			{AlbumID: str("A"), AlbumName: "Album A", ArtistName: "Artist A", Cover: &cvA, Start: 0, Count: 3},
			one(3, "B", "Bee"), one(4, "A", "Two")}},
		{"missing", []string{"x1", "x2", "a1", "x3"}, []QueueRun{{Start: 0, Count: 2}, one(2, "A", "One"),
			{Start: 3, Count: 1}}},
	}
	for _, c := range cases {
		if got := queueRuns(c.items, songs); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %s", c.name, mustJSON(got))
		}
	}
	// Wire shape: album runs always carry cover (null when none), missing runs carry only albumId null, start, count.
	got := mustJSON(queueRuns([]string{"b1", "x1", "a1", "a2", "a3"}, songs))
	want := `[{"albumId":"B","albumName":"Album B","artistName":"Artist B","cover":null,"start":0,"count":1,"title":"Bee"},` +
		`{"albumId":null,"start":1,"count":1},` +
		`{"albumId":"A","albumName":"Album A","artistName":"Artist A","cover":{"id":"cv_x","etag":"","sizes":null,"original":{"width":0,"height":0}},"start":2,"count":3}]`
	if got != want {
		t.Errorf("json:\n got %s\nwant %s", got, want)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type runJSON struct {
	AlbumID    *string
	AlbumName  string
	ArtistName string
	Start      int
	Count      int
	Title      string
}

func TestAPIQueueRuns(t *testing.T) {
	e := newAPI(t)
	first, double := e.songIDs("First"), e.songIDs("Double")
	items := []string{first[0], first[1], double[0], first[0], double[1]}
	b, _ := json.Marshal(items)
	var a liveAnswer
	e.do("POST", "/api/v1/live/command", `{"action":"load","songIds":`+string(b)+`,"name":"Mix"}`, 200, &a)
	q := struct{ ID string }{a.Live.Queue.ID}
	e.do("POST", "/api/v1/live/command", `{"action":"new"}`, 200, nil)

	// Double's second song is removed by a scan: it keeps its place as a missing run.
	e.expect("Beta")
	if err := os.Remove(filepath.Join(e.root, "Beta/Double/CD2/01 B.flac")); err != nil {
		t.Fatal(err)
	}
	e.scanAll()
	check := func(what string, runs []runJSON) {
		t.Helper()
		var got []string
		for _, r := range runs {
			id := "-"
			if r.AlbumID != nil {
				id = r.AlbumName + "/" + r.ArtistName
			}
			got = append(got, id+":"+r.Title+":"+string(rune('0'+r.Start))+string(rune('0'+r.Count)))
		}
		want := "First/Alpha:One:01 First/Alpha:Two:11 Double/Beta:A:21 First/Alpha:One:31 -::41" // no album block (BP-Q-07)
		if strings.Join(got, " ") != want {
			t.Errorf("%s runs: %v", what, got)
		}
	}

	var list struct {
		Items []struct {
			ID      string
			Entries []queueEntryJSON
			Runs    []runJSON
		}
	}
	rec := e.do("GET", "/api/v1/queues?include=runs", "", 200, &list)
	if len(list.Items) != 2 {
		t.Fatalf("queues: %+v", list)
	}
	for _, it := range list.Items {
		if it.Entries != nil {
			t.Error("include=runs added entries")
		}
		if it.ID == q.ID {
			check("GET /queues", it.Runs)
		} else if it.Runs == nil || len(it.Runs) != 0 {
			t.Errorf("empty queue runs: %+v", it.Runs)
		}
	}
	if strings.Contains(rec.Body.String(), `"albumIds"`) {
		t.Error("include=runs added albumIds")
	}
	if !strings.Contains(rec.Body.String(), `"runs":[]`) || !strings.Contains(rec.Body.String(), `{"albumId":null,"start":4,"count":1}`) {
		t.Errorf("body: %s", rec.Body.String())
	}
	if e.req("GET", "/api/v1/queues?include=runs", "", "If-None-Match", rec.Header().Get("ETag")).Code != 304 {
		t.Error("unchanged runs not 304")
	}
	if plain := e.req("GET", "/api/v1/queues", ""); plain.Header().Get("ETag") == rec.Header().Get("ETag") ||
		strings.Contains(plain.Body.String(), `"runs"`) {
		t.Error("runs without include=runs, or same ETag")
	}
	var both struct {
		Items []struct{ Entries []queueEntryJSON }
	}
	e.do("GET", "/api/v1/queues?include=entries,runs", "", 200, &both)
	if both.Items[0].Entries == nil && both.Items[1].Entries == nil {
		t.Error("include=entries,runs lost entries")
	}

	var one struct {
		Entries []queueEntryJSON
		Runs    []runJSON
		Songs   map[string]any
	}
	rec = e.do("GET", "/api/v1/queues/"+q.ID+"?include=runs,songs", "", 200, &one)
	check("GET /queues/{id}", one.Runs)
	if len(one.Entries) != 5 || len(one.Songs) != 3 || rec.Header().Get("ETag") == "" {
		t.Errorf("one: %d entries, %d songs, ETag %s", len(one.Entries), len(one.Songs), rec.Header().Get("ETag"))
	}
	if strings.Contains(e.req("GET", "/api/v1/queues/"+q.ID, "").Body.String(), `"runs"`) {
		t.Error("runs without include=runs")
	}

	var st struct {
		Live struct {
			Queue struct {
				ID string
			}
		}
	}
	var sq struct{ Runs []runJSON }
	e.do("POST", "/api/v1/live/command", `{"action":"load","stationId":"liked"}`, 200, &st)
	e.do("GET", "/api/v1/queues/"+st.Live.Queue.ID+"?include=runs", "", 200, &sq)
	if len(sq.Runs) == 0 || sq.Runs[0].AlbumID == nil {
		t.Errorf("station queue runs %+v", sq.Runs)
	}
}
