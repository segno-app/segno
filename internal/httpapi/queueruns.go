package httpapi

import (
	"context"
	"net/http"

	"segno/internal/catalog"
	"segno/internal/playback"
)

// Runs on queues (contract §7.1, features.queues 8): the items in play order as album blocks (BP-Q-07) and single
// songs, so a client can show "First · Alpha · 3 songs" without fetching every song.

// QueueRun is one run: an album block (count ≥ catalog.AlbumBlockMinSongs), one song outside a block (count 1, with
// its title), or a run of missing songs (removed, hidden, §7.2: albumId null, no album fields; consecutive missing
// items form one run).
type QueueRun struct {
	AlbumID    *string         `json:"albumId"`
	AlbumName  string          `json:"albumName,omitempty"`
	ArtistName string          `json:"artistName,omitempty"`
	Cover      **catalog.Cover `json:"cover,omitempty"` // present (Cover|null) on album runs, absent on missing runs
	Start      int             `json:"start"`
	Count      int             `json:"count"`
	Title      string          `json:"title,omitempty"` // the song title of a single song
}

// queueRuns splits items into album blocks, single songs and missing runs; songs maps the live song ids (others are
// missing).
func queueRuns(items []string, songs map[string]*catalog.Song) []QueueRun {
	list := make([]*catalog.Song, len(items))
	for i, id := range items {
		list[i] = songs[id]
	}
	blocks := catalog.AlbumBlocks(list)
	runs := []QueueRun{}
	for i := 0; i < len(list); {
		so := list[i]
		if so == nil {
			if n := len(runs); n > 0 && runs[n-1].AlbumID == nil {
				runs[n-1].Count++
			} else {
				runs = append(runs, QueueRun{Start: i, Count: 1})
			}
			i++
			continue
		}
		albumID, cover := so.AlbumID, so.Cover
		run := QueueRun{AlbumID: &albumID, AlbumName: so.AlbumName, ArtistName: so.AlbumArtistName, Cover: &cover,
			Start: i, Count: 1, Title: so.Title}
		if len(blocks) > 0 && blocks[0][0] == i {
			run.Count, run.Title = blocks[0][1]-i, ""
			blocks = blocks[1:]
		}
		runs = append(runs, run)
		i += run.Count
	}
	return runs
}

// songMap reads the live songs among ids in batches of a page (no query per song); removed and hidden songs are absent.
func (s *Server) songMap(ctx context.Context, user string, ids []string) (map[string]*catalog.Song, error) {
	seen := map[string]bool{}
	uniq := []string{}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	out := map[string]*catalog.Song{}
	for start := 0; start < len(uniq); start += catalog.PageSize {
		list, err := s.Cat.Objects(ctx, "song", user, uniq[start:min(start+catalog.PageSize, len(uniq))])
		if err != nil {
			return nil, err
		}
		for _, v := range list {
			if so, ok := v.(*catalog.Song); ok {
				out[so.ID] = so
			}
		}
	}
	return out, nil
}

// hasField reports whether fields= names f; on queue endpoints fields= only adds members (items, runs; §7.2).
func hasField(r *http.Request, f string) bool {
	for _, v := range fieldsParam(r) {
		if v == f {
			return true
		}
	}
	return false
}

// withRuns is a queue with its runs.
type withRuns struct {
	*playback.Queue
	Runs []QueueRun `json:"runs"`
}

// queuesRuns computes the runs of every queue with one batched song lookup; the queues must carry items.
func (s *Server) queuesRuns(ctx context.Context, user string, qs []*playback.Queue) ([][]QueueRun, error) {
	all := []string{}
	for _, q := range qs {
		if q.Items != nil {
			all = append(all, *q.Items...)
		}
	}
	songs, err := s.songMap(ctx, user, all)
	if err != nil {
		return nil, err
	}
	out := make([][]QueueRun, len(qs))
	for i, q := range qs {
		var items []string
		if q.Items != nil {
			items = *q.Items
		}
		out[i] = queueRuns(items, songs)
	}
	return out, nil
}
