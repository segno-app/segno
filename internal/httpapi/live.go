package httpapi

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"segno/internal/catalog"
	"segno/internal/playback"
)

// Segno Connect (contract §7.9): the live view, commands, edits, the output menu
// and save-as-playlist. Segno decides where playback happens; clients send what the user did.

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
	res, err := s.Play.Command(r.Context(), p.User.ID, p.Device, in)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusAccepted, res)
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

func (s *Server) liveTransfer(w http.ResponseWriter, r *http.Request, p *principal) {
	var in struct {
		ToDeviceID string `json:"toDeviceId"`
		CommandID  string `json:"commandId"`
	}
	if !s.readJSON(w, r, &in) {
		return
	}
	if in.ToDeviceID == "" {
		s.badRequest(w, r, "toDeviceId", "required")
		return
	}
	res, err := s.Play.Transfer(r.Context(), p.User.ID, p.Device, in.ToDeviceID, in.CommandID)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusAccepted, res)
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
		s.playlistError(w, r, err) // name and song checks of the playlist create
	})
}
