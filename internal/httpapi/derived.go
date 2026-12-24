package httpapi

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"

	"segno/internal/catalog"
	"segno/internal/media"
)

// Waveforms (contract §6.6) and accents (§6.7).

// WaveformBatch is limits.waveformBatch.
const WaveformBatch = 200

type wfState struct {
	blob  []byte
	ready bool // computed for the current bytes (blob nil = undecodable)
	etag  string
}

func (s *Server) waveformStates(r *http.Request, ids []string) (map[string]wfState, error) {
	b, _ := json.Marshal(ids)
	rows, err := s.Cat.St.R.QueryContext(r.Context(), "SELECT id, wf, coalesce(wf_for, ''), content_hash FROM songs "+
		"WHERE removed_at IS NULL AND id IN (SELECT value FROM json_each(?))", string(b))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]wfState{}
	for rows.Next() {
		var id, wfFor, hash string
		var blob []byte
		if err := rows.Scan(&id, &blob, &wfFor, &hash); err != nil {
			return nil, err
		}
		out[id] = wfState{blob, wfFor == media.WaveformFor(hash), catalog.WaveformETag(hash)}
	}
	return out, rows.Err()
}

func (s *Server) wantWaveforms(r *http.Request, p *principal, ids []string) {
	for _, id := range ids {
		s.awaitMedia("wf:"+id, id, p)
	}
	if err := s.Derived.WantWaveforms(r.Context(), ids); err != nil {
		s.Log.Error("waveform request", "err", err)
	}
}

// batchWaveforms is POST /batch/waveforms (§6.6).
func (s *Server) batchWaveforms(w http.ResponseWriter, r *http.Request, p *principal) {
	var in struct {
		SongIDs []string `json:"songIds"`
	}
	if !s.readJSON(w, r, &in) {
		return
	}
	if len(in.SongIDs) > WaveformBatch {
		s.problemExt(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Too many ids", "",
			map[string]any{"limit": WaveformBatch})
		return
	}
	st, err := s.waveformStates(r, in.SongIDs)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	items := map[string]any{}
	pending, missing := []string{}, []string{}
	seen := map[string]bool{}
	for _, id := range in.SongIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		wf, ok := st[id]
		switch {
		case !ok || wf.ready && wf.blob == nil:
			missing = append(missing, id) // unknown, removed or undecodable
		case wf.ready:
			items[id] = map[string]string{"etag": wf.etag, "data": base64.StdEncoding.EncodeToString(wf.blob)}
		default:
			pending = append(pending, id)
		}
	}
	if len(pending) > 0 {
		s.wantWaveforms(r, p, pending)
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": items, "pending": pending, "missing": missing})
}

// coverAccent is GET /covers/{id}/accent: computed now when it is not stored yet.
func (s *Server) coverAccent(w http.ResponseWriter, r *http.Request, p *principal) {
	id := r.PathValue("id")
	var mime, ext string
	var accent, accentFor sql.NullString
	uploaded := false
	err := s.Cat.St.R.QueryRowContext(r.Context(), "SELECT mime, ext, accent, accent_for FROM covers WHERE id = ?", id).
		Scan(&mime, &ext, &accent, &accentFor)
	if errors.Is(err, sql.ErrNoRows) {
		uploaded = true
		err = s.Cat.St.R.QueryRowContext(r.Context(), "SELECT mime, accent, accent_for FROM uploaded_covers WHERE id = ?", id).
			Scan(&mime, &accent, &accentFor)
	}
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	js := accent.String
	if accentFor.String != s.Derived.AccentFor() {
		if js, err = s.Derived.ComputeCoverAccent(r.Context(), id, mime, ext, uploaded); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	if js == "" {
		s.notFound(w, r) // the image cannot be decoded
		return
	}
	s.writeJSON(w, r, http.StatusOK, json.RawMessage(js))
}
