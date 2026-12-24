package httpapi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"

	"segno/internal/library"
)

// Admin minimum (contract §3.5): one user, and the library and settings live in the config file, so the admin API is
// the scans.

// startScan is POST /admin/scans (BP-SCAN-06: a second request while one runs answers the running one).
func (s *Server) startScan(w http.ResponseWriter, r *http.Request, p *principal) {
	var req struct {
		LibraryID *string `json:"libraryId"`
		Full      bool    `json:"full"`
	}
	if r.ContentLength != 0 {
		if err := decodeOptional(r, &req); err != nil {
			s.badRequest(w, r, "body", err.Error())
			return
		}
	}
	lib := ""
	if req.LibraryID != nil {
		lib = *req.LibraryID
		if s.RootPath(lib) == "" {
			s.badRequest(w, r, "libraryId", "unknown library")
			return
		}
	}
	id, existing, err := s.Scans.Request(r.Context(), library.Request{LibraryID: lib, Full: req.Full}, library.TriggerManual)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	rec, err := s.Scans.Get(r.Context(), id)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	status := http.StatusAccepted
	if existing {
		status = http.StatusOK
	}
	s.writeJSON(w, r, status, rec)
}

func decodeOptional(r *http.Request, v any) error {
	b, err := io.ReadAll(r.Body)
	if err != nil || len(b) == 0 {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *Server) listScans(w http.ResponseWriter, r *http.Request, p *principal) {
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			s.badRequest(w, r, "limit", "a positive number")
			return
		}
		limit = min(n, 200)
	}
	list, err := s.Scans.List(r.Context(), limit)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": list})
}

func (s *Server) getScan(w http.ResponseWriter, r *http.Request, p *principal) {
	rec, err := s.Scans.Get(r.Context(), r.PathValue("id"))
	if errors.Is(err, library.ErrNoScan) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.writeJSON(w, r, http.StatusOK, rec)
}
