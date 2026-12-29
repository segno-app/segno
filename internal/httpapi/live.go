package httpapi

import (
	"errors"
	"net/http"

	"segno/internal/playback"
)

// Segno Connect v2 HTTP endpoints: GET /live, POST /live/command, PATCH /live/playback,
// and POST /live/save-as-playlist.

func (s *Server) live(w http.ResponseWriter, r *http.Request, p *principal) {
	l, err := s.Play.Live(r.Context(), p.User.ID, p.Device)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, l)
}

func (s *Server) liveCommand(w http.ResponseWriter, r *http.Request, p *principal) {
	var in playback.CommandInput
	if !s.readJSON(w, r, &in) {
		return
	}
	res, status, err := s.Play.Command(r.Context(), p.User.ID, p.Device, in)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	s.writeJSON(w, r, status, res)
}

func (s *Server) livePlayback(w http.ResponseWriter, r *http.Request, p *principal) {
	var in playback.PlaybackPatch
	if !s.readJSON(w, r, &in) {
		return
	}
	ack, err := s.Play.PatchPlayback(r.Context(), p.User.ID, p.Device, in)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, ack)
}

func (s *Server) saveAsPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	var in struct {
		Name    string `json:"name"`
		QueueID string `json:"queueId"`
	}
	if !s.readJSON(w, r, &in) {
		return
	}
	pl, err := s.Play.SaveAsPlaylist(r.Context(), p.User.ID, p.Device, in.Name, in.QueueID)
	if err != nil {
		var ec *playback.ErrCode
		if errors.As(err, &ec) || errors.Is(err, playback.ErrNotFound) {
			s.queueError(w, r, err)
			return
		}
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusCreated, pl)
}
