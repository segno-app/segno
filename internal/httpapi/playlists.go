package httpapi

import (
	"errors"
	"net/http"
	"strconv"

	"segno/internal/catalog"
)

// Playlists (contract §5.3) and search (§5.6).

// playlistError maps catalog errors of playlist writes to problems.
func (s *Server) playlistError(w http.ResponseWriter, r *http.Request, err error) {
	var ui *catalog.ErrUnknownItems
	switch {
	case errors.As(err, &ui):
		s.problemExt(w, r, http.StatusUnprocessableEntity, "unknown_items", "Unknown songs", "", map[string]any{"ids": ui.IDs})
	case errors.Is(err, catalog.ErrForbidden):
		s.problem(w, r, http.StatusForbidden, "forbidden", "Not your playlist", "")
	default:
		s.catalogError(w, r, err)
	}
}

func (s *Server) writePlaylist(w http.ResponseWriter, r *http.Request, status int, p *catalog.Playlist) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(p.Version, 10)+`"`)
	s.writeJSON(w, r, status, p)
}

func (s *Server) getPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	withSongs := hasInclude(r, "songs")
	pl, songs, err := s.Cat.Playlist(r.Context(), p.User.ID, r.PathValue("id"), withSongs)
	if err != nil {
		s.catalogError(w, r, err)
		return
	}
	sel, err := catalog.Select(pl, fieldsParam(r))
	if err != nil {
		s.internal(w, r, err)
		return
	}
	body := map[string]any{"playlist": sel}
	// The ETag is the version (contract §2.7). The picture and the songs change without a new version (Segno's picture,
	// a rating, a new cover), so the read is never answered 304.
	w.Header().Set("ETag", `"`+strconv.FormatInt(pl.Version, 10)+`"`)
	r.Header.Del("If-None-Match") // writeJSON would otherwise answer 304 to the version ETag
	if withSongs {
		items := make([]any, len(songs))
		for i, so := range songs {
			items[i] = so
		}
		body["songs"] = items
	}
	s.writeJSON(w, r, http.StatusOK, body)
}

func (s *Server) createPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	var in catalog.PlaylistInput
	if !s.readJSON(w, r, &in) {
		return
	}
	pl, err := s.Cat.CreatePlaylist(r.Context(), p.User.ID, p.Device, in)
	if err != nil {
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusCreated, pl)
}

func (s *Server) replacePlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	var in catalog.PlaylistInput
	if !s.readJSON(w, r, &in) {
		return
	}
	pl, err := s.Cat.ReplacePlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id"), in)
	if err != nil {
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusOK, pl)
}

func (s *Server) patchPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	var in catalog.PlaylistInput
	if !s.readJSON(w, r, &in) {
		return
	}
	in.SongIDs = nil // PATCH never touches the list
	pl, err := s.Cat.PatchPlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id"), in)
	if err != nil {
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusOK, pl)
}

func (s *Server) appendPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	var in struct {
		SongIDs []string `json:"songIds"`
	}
	if !s.readJSON(w, r, &in) {
		return
	}
	pl, err := s.Cat.AppendPlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id"), in.SongIDs)
	if err != nil {
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusOK, pl)
}

func (s *Server) deletePlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	if err := s.Cat.DeletePlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id")); err != nil {
		s.playlistError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, p *principal) {
	res, err := s.Cat.Search(r.Context(), p.User.ID, r.URL.Query())
	if err != nil {
		s.catalogError(w, r, err)
		return
	}
	body := map[string]any{}
	for t, part := range res {
		if part.Items, err = s.liveAlbums(r, p, part.Items); err != nil {
			s.queueError(w, r, err)
			return
		}
		if part.Items, err = selectAll(part.Items, fieldsParam(r)); err != nil {
			s.internal(w, r, err)
			return
		}
		body[t+"s"] = part
	}
	s.writeJSON(w, r, http.StatusOK, body)
}
