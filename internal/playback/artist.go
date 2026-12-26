package playback

import (
	"context"
	"errors"
	"math/rand/v2"
	"sort"

	"segno/internal/catalog"
)

// What load plays (contract §7.9.5, §7.9.15): an album, a playlist, songs, or the artist menu (Play / Play newest / Play
// best, the Android app's rules).

// loadSongs resolves a load's source to song ids, a default queue name, and the shuffle ranks when the artist list is
// shuffled (nil = shuffle off).
func (s *Service) loadSongs(ctx context.Context, user string, in CommandInput) ([]string, string, []int64, error) {
	if s.Cat == nil && in.SongIDs == nil {
		return nil, "", nil, ErrNotFound
	}
	switch {
	case in.SongIDs != nil:
		return append([]string{}, (*in.SongIDs)...), "Queue", nil, nil
	case in.AlbumID != "":
		a, songs, err := s.Cat.Album(ctx, user, in.AlbumID, true)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) {
				return nil, "", nil, ErrNotFound
			}
			return nil, "", nil, err
		}
		return songIDs(songs), a.Name, nil, nil
	case in.PlaylistID != "":
		p, _, err := s.Cat.Playlist(ctx, user, in.PlaylistID, false)
		if err != nil {
			if errors.Is(err, catalog.ErrNotFound) {
				return nil, "", nil, ErrNotFound
			}
			return nil, "", nil, err
		}
		if p.SongIDs == nil {
			return nil, "", nil, ErrNotFound
		}
		return append([]string{}, (*p.SongIDs)...), p.Name, nil, nil
	}
	return s.artistSongs(ctx, user, in)
}

func songIDs(songs []*catalog.Song) []string {
	out := make([]string, 0, len(songs))
	for _, so := range songs {
		out = append(out, so.ID)
	}
	return out
}

// artistSongs is the artist menu. Albums = the artist's own albums (album artist; appears-on left out, compilations
// only as album artist), in Segno's include=albums order (oldest first).
//   - discography: all of them; shuffle = all their songs shuffled flat (shuffle mode on).
//   - newest: the newest release (dated newest first, undated last).
//   - best: from the newest-first list the albums the user rated 3–5, else the unrated ones (1–2 never); by rating, then
//     playCount, then release year, all descending (stable); no limit.
//
// newest and best need two releases at least (409 single_release).
func (s *Service) artistSongs(ctx context.Context, user string, in CommandInput) ([]string, string, []int64, error) {
	name, albums, err := s.Cat.ArtistPlayAlbums(ctx, user, in.ArtistID)
	if err != nil {
		if errors.Is(err, catalog.ErrNotFound) {
			return nil, "", nil, ErrNotFound
		}
		return nil, "", nil, err
	}
	order := in.Order
	if order == "" {
		order = "discography"
	}
	if order != "discography" && len(albums) < 2 {
		return nil, "", nil, &ErrCode{Status: 409, Code: "single_release", Title: "The artist has only one release"}
	}
	pick, err := pickArtistAlbums(order, albums)
	if err != nil {
		return nil, "", nil, err
	}
	var items []string
	for _, a := range pick {
		ids, err := s.Cat.AlbumSongIDs(ctx, a.ID)
		if err != nil {
			return nil, "", nil, err
		}
		items = append(items, ids...)
	}
	if len(items) == 0 {
		return nil, "", nil, ErrNotFound
	}
	var ranks []int64
	if in.Shuffle {
		r := &row{items: items}
		r.idx = -1 // shuffle everything, flat
		shuffleOn(r, rand.New(rand.NewPCG(rand.Uint64(), rand.Uint64())))
		items, ranks = r.items, r.ranks
	}
	return items, name, ranks, nil
}

// pickArtistAlbums applies the artist menu's order to the own albums (oldest first).
func pickArtistAlbums(order string, albums []catalog.PlayAlbum) ([]catalog.PlayAlbum, error) {
	newestFirst := func() []catalog.PlayAlbum {
		out := append([]catalog.PlayAlbum{}, albums...)
		sort.SliceStable(out, func(a, b int) bool {
			da, db := out[a].DateKey, out[b].DateKey
			if (da == 0) != (db == 0) {
				return da != 0 // dated first
			}
			return da > db
		})
		return out
	}
	switch order {
	case "discography":
		return albums, nil
	case "newest":
		return newestFirst()[:1], nil
	case "best":
		var pick []catalog.PlayAlbum
		nf := newestFirst()
		for _, a := range nf {
			if a.Rating >= 3 {
				pick = append(pick, a)
			}
		}
		if len(pick) == 0 {
			for _, a := range nf {
				if a.Rating == 0 {
					pick = append(pick, a)
				}
			}
		}
		sort.SliceStable(pick, func(a, b int) bool {
			x, y := pick[a], pick[b]
			if x.Rating != y.Rating {
				return x.Rating > y.Rating
			}
			if x.PlayCount != y.PlayCount {
				return x.PlayCount > y.PlayCount
			}
			return x.Year > y.Year
		})
		return pick, nil
	}
	return nil, &ErrBadParam{"order", "discography, newest or best"}
}

// SaveAsPlaylist is POST /live/save-as-playlist (contract §7.9.15): a playlist (owner = caller) from the queue's items in
// order, the live queue by default.
func (s *Service) SaveAsPlaylist(ctx context.Context, user, device, name, queueID string) (*catalog.Playlist, error) {
	if s.Cat == nil {
		return nil, ErrNotFound
	}
	var r *row
	var err error
	if queueID != "" {
		r, err = load(ctx, s.St.R, user, queueID)
	} else {
		r, err = liveFor(ctx, s.St.R, user)
	}
	if err != nil {
		return nil, err
	}
	// Removed songs are left out: a playlist holds live songs only.
	live := []string{}
	albums := albumIDs(ctx, s.St.R, r.items)
	for i, id := range r.items {
		if albums[i] != nil {
			live = append(live, id)
		}
	}
	p, err := s.Cat.CreatePlaylist(ctx, user, device, catalog.PlaylistInput{Name: &name, SongIDs: &live})
	if err == nil {
		s.info("saved as playlist", "queue", r.id, "playlist", p.ID, "songs", len(live))
	}
	return p, err
}
