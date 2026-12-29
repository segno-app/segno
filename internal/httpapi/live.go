package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"segno/internal/catalog"
	"segno/internal/playback"
)

// Segno Connect v2 HTTP endpoints: GET /live, POST /live/command, PATCH /live/playback,
// POST /live/edit, and POST /live/save-as-playlist.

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

func (s *Server) liveEdit(w http.ResponseWriter, r *http.Request, p *principal) {
	var in playback.EditInput
	if !s.readJSON(w, r, &in) {
		return
	}
	res, err := s.Play.Edit(r.Context(), p.User.ID, p.Device, in)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, res)
}

func (s *Server) saveAsPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	s.idempotent(w, r, p, func(ctx context.Context, body []byte) (int, string, any, error) {
		var in struct {
			Name    string `json:"name"`
			QueueID string `json:"queueId"`
		}
		if err := decodeBody(body, &in); err != nil {
			return 0, "", nil, &catalog.ErrBadParam{Field: "body", Reason: "not valid JSON: " + err.Error()}
		}
		pl, err := s.Play.SaveAsPlaylist(ctx, p.User.ID, p.Device, in.Name, in.QueueID)
		if err != nil {
			return 0, "", nil, err
		}
		return http.StatusCreated, `"` + strconv.FormatInt(pl.Version, 10) + `"`, pl, nil
	}, func(w http.ResponseWriter, r *http.Request, err error) {
		var ec *playback.ErrCode
		if errors.As(err, &ec) || errors.Is(err, playback.ErrNotFound) {
			s.queueError(w, r, err)
			return
		}
		s.playlistError(w, r, err)
	})
}
