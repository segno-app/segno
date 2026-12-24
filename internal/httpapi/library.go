package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"segno/internal/catalog"
	"segno/internal/playback"
)

func fieldsParam(r *http.Request) []string {
	v := r.URL.Query().Get("fields")
	if v == "" {
		return nil
	}
	return strings.Split(v, ",")
}

func hasInclude(r *http.Request, what string) bool {
	for _, v := range strings.Split(r.URL.Query().Get("include"), ",") {
		if strings.TrimSpace(v) == what {
			return true
		}
	}
	return false
}

// selectAll applies fields= to every item.
func selectAll(items []any, fields []string) ([]any, error) {
	if len(fields) == 0 {
		return items, nil
	}
	out := make([]any, len(items))
	for i, it := range items {
		v, err := catalog.Select(it, fields)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func (s *Server) catalogError(w http.ResponseWriter, r *http.Request, err error) {
	var bad *catalog.ErrBadParam
	switch {
	case errors.As(err, &bad):
		s.badRequest(w, r, bad.Field, bad.Reason)
	case errors.Is(err, catalog.ErrNotFound):
		s.notFound(w, r)
	default:
		s.internal(w, r, err)
	}
}

func (s *Server) library(w http.ResponseWriter, r *http.Request, p *principal) {
	info, err := s.Cat.Library(r.Context(), p.User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	info.Libraries = s.libraryRefs()
	info.Scanning = s.Scans != nil && s.Scans.Scanning()
	s.writeJSON(w, r, http.StatusOK, info)
}

func (s *Server) changes(w http.ResponseWriter, r *http.Request, p *principal) {
	q := r.URL.Query()
	limit := catalog.PageSize
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			s.badRequest(w, r, "limit", "a positive number")
			return
		}
		limit = min(n, catalog.PageSize)
	}
	var types map[string]bool
	if v := q.Get("types"); v != "" {
		types = map[string]bool{}
		for _, t := range strings.Split(v, ",") {
			types[strings.TrimSpace(t)] = true
		}
	}
	cursor := q.Get("cursor")
	feed, err := s.Cat.Changes(r.Context(), p.User.ID, cursor, limit, types)
	if err == nil && cursor != feed.Head {
		// The ETag is the head cursor; only a client that is at the head may get 304, never one mid-snapshot or
		// catching up.
		r.Header.Del("If-None-Match")
	}
	switch {
	case errors.Is(err, catalog.ErrCursorExpired):
		s.problem(w, r, http.StatusGone, "cursor_expired", "Cursor expired", "Start a new snapshot.")
		return
	case errors.Is(err, catalog.ErrBadCursor):
		s.badRequest(w, r, "cursor", "unknown cursor")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	// The feed's ETag is the head cursor (contract §5.1): an idle poll with it answers 304.
	w.Header().Set("ETag", `"`+feed.Head+`"`)
	s.writeJSON(w, r, http.StatusOK, feed)
}

func (s *Server) list(typ string) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p *principal) {
		if typ == "album" && r.URL.Query().Get("sort") == "recent" && s.Play != nil { // BP-CONN-28: a cursor list
			s.recentAlbums(w, r, p)
			return
		}
		page, err := s.Cat.List(r.Context(), typ, p.User.ID, r.URL.Query())
		if err != nil {
			s.catalogError(w, r, err)
			return
		}
		if typ != "album" { // only album pages carry progress and resume
			if page.Items, err = selectAll(page.Items, fieldsParam(r)); err != nil {
				s.internal(w, r, err)
				return
			}
		} else if page.Items, err = s.liveAlbums(r, p, page.Items); err != nil {
			s.m3Error(w, r, err)
			return
		} else if !s.selectAlbumPage(w, r, page, &page.Items) {
			return
		}
		s.writeJSON(w, r, http.StatusOK, page)
	}
}

// liveAlbums adds progress and the caller's resume point to the Albums of a live REST answer (BP-CONN-28).
func (s *Server) liveAlbums(r *http.Request, p *principal, items []any) ([]any, error) {
	if s.Play == nil {
		return items, nil
	}
	return s.Play.LiveAlbums(r.Context(), p.User.ID, items)
}

// selectAlbumPage applies fields= to the page's items and sets the page's ETag from its body without the albums'
// resume members (BP-CONN-28: a point moves with every track; a cached list page stays valid). The ETag is weak, as
// the body can differ in resume under one tag. page is the answer, *items its item list. false: an error
// was written.
func (s *Server) selectAlbumPage(w http.ResponseWriter, r *http.Request, page any, items *[]any) bool {
	all, fields := *items, fieldsParam(r)
	bare, err := selectAll(playback.WithoutResume(all), fields)
	if err == nil {
		*items = bare
		var b []byte
		if b, err = json.Marshal(page); err == nil {
			w.Header().Set("ETag", "W/"+bodyETag(b))
			*items, err = selectAll(all, fields)
		}
	}
	if err != nil {
		s.internal(w, r, err)
		return false
	}
	return true
}

// songsByID is GET /songs?ids=a,b,c (contract §5.2, BP-LIST-03): the songs with those ids in the order asked, each
// once; an unknown, removed or hidden id is left out, as in a queue's include=songs. At most limits.pageSize ids.
func (s *Server) songsByID(w http.ResponseWriter, r *http.Request, p *principal) {
	var ids []string
	for _, id := range strings.Split(r.URL.Query().Get("ids"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		s.badRequest(w, r, "ids", "one or more song ids, comma-separated")
		return
	}
	if len(ids) > catalog.PageSize {
		s.problemExt(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Too many ids", "",
			map[string]any{"limit": catalog.PageSize})
		return
	}
	songs, err := s.songMap(r.Context(), p.User.ID, ids)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	items := []any{}
	for _, id := range ids {
		if so := songs[id]; so != nil {
			items = append(items, so)
			delete(songs, id) // each once
		}
	}
	if items, err = selectAll(items, fieldsParam(r)); err != nil { // fields= selects as on every library GET (§2.9)
		s.internal(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": items})
}

func (s *Server) album(w http.ResponseWriter, r *http.Request, p *principal) {
	withSongs := hasInclude(r, "songs")
	a, songs, err := s.Cat.Album(r.Context(), p.User.ID, r.PathValue("id"), withSongs)
	if err != nil {
		s.catalogError(w, r, err)
		return
	}
	live, err := s.liveAlbums(r, p, []any{a})
	if err != nil {
		s.m3Error(w, r, err)
		return
	}
	sel, err := catalog.Select(live[0], fieldsParam(r))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	body := map[string]any{"album": sel}
	if s.Play != nil { // per-station dislikes of the caller (autodj 3, §10.1); absent when none
		if dis, err := s.Play.Disliked(r.Context(), p.User.ID, a.ID); err == nil && len(dis) > 0 {
			body["dislikedStations"] = dis
		}
	}
	if withSongs {
		items := make([]any, len(songs))
		for i, so := range songs {
			items[i] = so
		}
		body["songs"] = items
	}
	s.writeJSON(w, r, http.StatusOK, body)
}

func (s *Server) artist(w http.ResponseWriter, r *http.Request, p *principal) {
	withAlbums := hasInclude(r, "albums")
	a, albums, err := s.Cat.Artist(r.Context(), p.User.ID, r.PathValue("id"), withAlbums)
	if err != nil {
		s.catalogError(w, r, err)
		return
	}
	sel, err := catalog.Select(a, fieldsParam(r))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	body := map[string]any{"artist": sel}
	if withAlbums {
		items := make([]any, len(albums))
		for i, al := range albums {
			items[i] = al
		}
		if body["albums"], err = s.liveAlbums(r, p, items); err != nil {
			s.m3Error(w, r, err)
			return
		}
	}
	s.writeJSON(w, r, http.StatusOK, body)
}

// albumRating answers PUT /albums/{id}/rating (contract §5.5).
func (s *Server) albumRating(w http.ResponseWriter, r *http.Request, p *principal) {
	var req struct {
		Rating *int `json:"rating"`
	}
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.Rating == nil || *req.Rating < 0 || *req.Rating > 5 {
		s.badRequest(w, r, "rating", "0 to 5")
		return
	}
	if err := s.Cat.SetAlbumRating(r.Context(), p.User.ID, r.PathValue("id"), *req.Rating); err != nil {
		s.catalogError(w, r, err)
		return
	}
	s.userdataUpdated(r, p, r.PathValue("id"))
	s.writeJSON(w, r, http.StatusOK, map[string]int{"rating": *req.Rating})
}

// userdataUpdated publishes userdata.updated right after an album rating write (contract §7.9.10), not
// debounced, to the caller's devices (user data is per user, REQ-LIB-01), and a live.updated when the caller's live
// queue's now block shows the album.
func (s *Server) userdataUpdated(r *http.Request, p *principal, id string) {
	if s.Push == nil {
		return
	}
	rating, at, err := s.Cat.AlbumUserdata(r.Context(), p.User.ID, id)
	if err != nil {
		return
	}
	s.Push.Publish(p.User.ID, "", "userdata.updated", map[string]any{"kind": "album", "id": id, "rating": rating, "starredAt": at,
		"updatedBy": map[string]any{"deviceId": p.Device, "deviceName": p.DeviceName}})
	if s.Play != nil {
		s.Play.NowChanged(r.Context(), p.User.ID, id)
	}
}

// recentAlbums is GET /albums?sort=recent (BP-CONN-28): every album started as an album, newest first, a cursor list.
func (s *Server) recentAlbums(w http.ResponseWriter, r *http.Request, p *principal) {
	page, err := s.Play.RecentAlbums(r.Context(), p.User.ID, r.URL.Query())
	if err != nil {
		var bad *catalog.ErrBadParam
		if errors.As(err, &bad) {
			s.catalogError(w, r, err)
			return
		}
		s.m3Error(w, r, err)
		return
	}
	if !s.selectAlbumPage(w, r, page, &page.Items) {
		return
	}
	s.writeJSON(w, r, http.StatusOK, page)
}
