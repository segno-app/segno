package httpapi

import (
	"regexp"
	"testing"
)

// Golden files for the library objects and lists clients build on (ADR-05): an artist with its
// albums, a playlist with its songs, the genre and tag lists and an incremental change-feed page. Album and Song alone are pinned
// by autodj_next.json. Random ids become placeholders in order of appearance; file facts that depend on the encoder
// (ffmpeg versions differ between machines) and the body-hash ETag are masked.
func TestAPIObjectGoldens(t *testing.T) {
	e := newAPI(t)
	var albums struct{ Items []struct{ ID string } }
	e.do("GET", "/api/v1/albums?sort=name", "", 200, &albums)
	var album struct {
		Album struct{ Artists []struct{ ID string } }
		Songs []struct{ ID string }
	}
	e.do("GET", "/api/v1/albums/"+albums.Items[0].ID+"?include=songs", "", 200, &album)
	var pl struct{ ID string }
	e.do("POST", "/api/v1/playlists", `{"name":"Mix","songIds":["`+album.Songs[0].ID+`"]}`, 201, &pl)
	e.st.W.Exec(`UPDATE albums SET doc = json_set(doc, '$.genres', json('["Thrash"]'), '$.tags', json('["American"]'))`)
	// A changes page from the head: one userdata upsert (a snapshot page lists random ids in id order, so its names
	// would move between runs).
	var head struct{ Cursor string }
	e.do("GET", "/api/v1/library/changes?limit=500", "", 200, nil)
	for page := ""; ; {
		var f struct {
			Cursor  string
			HasMore bool
			Phase   string
		}
		e.do("GET", "/api/v1/library/changes?limit=500"+page, "", 200, &f)
		head.Cursor = f.Cursor
		if !f.HasMore && f.Phase == "changes" {
			break
		}
		page = "&cursor=" + f.Cursor
	}
	e.do("PUT", "/api/v1/albums/"+albums.Items[0].ID+"/rating", `{"rating":4}`, 200, nil)

	for _, c := range []struct{ name, path string }{
		{"artist_albums", "/api/v1/artists/" + album.Album.Artists[0].ID + "?include=albums"},
		{"playlist_songs", "/api/v1/playlists/" + pl.ID + "?include=songs"},
		{"changes_page", "/api/v1/library/changes?cursor=" + head.Cursor},
	} {
		rec := e.req("GET", c.path, "")
		rec.Header().Del("ETag")
		checkGoldenRec(t, rec, c.name, maskVolatile(rec.Body.String()))
	}
}

var (
	goldenIDs    = regexp.MustCompile(`\b(?:al|ar|so|pl|cv)_[A-Za-z0-9_-]+`)
	goldenVolat  = regexp.MustCompile(`"(?:sizeBytes|bitRate|contentHash|etag|cursor)":(?:"[^"]*"|[0-9]+)`)
	goldenPrefix = regexp.MustCompile(`^([a-z]+)_`)
)

// maskVolatile maps every id in body to <prefix>_<n> in order of appearance and the encoder-dependent values to 0.
func maskVolatile(body string) map[string]string {
	repl := map[string]string{}
	n := map[string]int{}
	for _, id := range goldenIDs.FindAllString(body, -1) {
		if _, ok := repl[id]; ok {
			continue
		}
		p := goldenPrefix.FindStringSubmatch(id)[1]
		n[p]++
		repl[id] = p + `_` + string(rune('A'+n[p]-1))
	}
	for _, v := range goldenVolat.FindAllString(body, -1) {
		repl[v] = v[:indexColon(v)] + `:0`
	}
	return repl
}

// indexColon is the end of the quoted key at the start of s.
func indexColon(s string) int {
	for i := 1; i < len(s); i++ {
		if s[i] == '"' {
			return i + 1
		}
	}
	return len(s)
}
