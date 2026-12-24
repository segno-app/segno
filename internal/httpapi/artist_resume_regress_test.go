package httpapi

import (
	"strings"
	"testing"
)

// A play of a song with two artists (track artist + album artist) gives both artist rows the same ud_seq;
// a feed page boundary between them loses the second one.
func TestArtistSeqPageBoundary(t *testing.T) {
	e := newAPI(t)
	e.longSongs()
	ids := e.songIDs("Mix")
	cur, _ := e.sync("", "500")
	body := `{"clientNow":"` + FormatTime(e.now) + `","plays":[{"playId":"r1","songId":"` + ids[0] +
		`","clientPlayedAt":"` + FormatTime(e.now) + `","playedMs":150000}]}`
	e.do("POST", "/api/v1/plays", body, 200, nil)
	_, all := e.sync(cur, "500")
	_, paged := e.sync(cur, "3")
	count := func(s []string) int {
		n := 0
		for _, x := range s {
			if strings.HasPrefix(x, "upsert userdata artist:") {
				n++
			}
		}
		return n
	}
	t.Logf("limit 500: %v", all)
	t.Logf("limit 3:   %v", paged)
	if count(all) != count(paged) {
		t.Fatalf("artist userdata changes: %d with limit 500, %d with limit 3", count(all), count(paged))
	}
}

// An artist that is both track and album artist counts once per play.
func TestArtistCountedOncePerPlay(t *testing.T) {
	e := newAPI(t)
	e.longSongs()
	ids := e.songIDs("First")
	body := `{"clientNow":"` + FormatTime(e.now) + `","plays":[{"playId":"r1","songId":"` + ids[0] +
		`","clientPlayedAt":"` + FormatTime(e.now) + `","playedMs":150000}]}`
	e.do("POST", "/api/v1/plays", body, 200, nil)
	var s struct {
		Artists []struct{ ID string }
	}
	e.song(ids[0], &s)
	var ar struct{ Artist struct{ PlayCount int } }
	e.do("GET", "/api/v1/artists/"+s.Artists[0].ID, "", 200, &ar)
	if ar.Artist.PlayCount != 1 {
		t.Fatalf("artist playCount %d after one play", ar.Artist.PlayCount)
	}
}
