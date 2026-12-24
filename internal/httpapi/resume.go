package httpapi

import (
	"errors"
	"net/http"

	"segno/internal/playback"
)

// Plays (§9.2) and Auto-DJ (§10.1).

func (s *Server) m3Error(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, playback.ErrTooManyPlays):
		s.problemExt(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Too many plays", "",
			map[string]any{"limit": playback.MaxPlaysPerUpload})
	default:
		s.queueError(w, r, err)
	}
}

func (s *Server) uploadPlays(w http.ResponseWriter, r *http.Request, p *principal) {
	var in struct {
		ClientNow string               `json:"clientNow"`
		Plays     []playback.PlayInput `json:"plays"`
	}
	if !s.readJSON(w, r, &in) {
		return
	}
	res, err := s.Play.UploadPlays(r.Context(), p.User.ID, p.Device, in.ClientNow, in.Plays)
	if err != nil {
		s.m3Error(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

// Auto-DJ (REQ-DJ-01, BP-DJ-01): one album at a time per station.

func (s *Server) autodjStations(w http.ResponseWriter, r *http.Request, p *principal) {
	list, err := s.Play.StationList(r.Context(), p.User.ID)
	if err != nil {
		s.m3Error(w, r, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store") // counts follow ratings
	s.writeJSON(w, r, http.StatusOK, map[string]any{"stations": list})
}

// autodjDislike is PUT (on) or DELETE /autodj/{station}/dislikes/{albumId} (§10.1): 204 either way, idempotent.
func (s *Server) autodjDislike(on bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p *principal) {
		err := s.Play.SetDislike(r.Context(), p.User.ID, r.PathValue("station"), r.PathValue("album"), on)
		switch {
		case errors.Is(err, playback.ErrNoStation):
			s.problem(w, r, http.StatusNotFound, "not_found", "No such station", "")
		case errors.Is(err, playback.ErrNoAlbum):
			s.problem(w, r, http.StatusNotFound, "not_found", "No such album", "")
		case err != nil:
			s.m3Error(w, r, err)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}
}
