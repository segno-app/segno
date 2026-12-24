package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"segno/internal/catalog"
)

// Playlists (contract §5.3) and search (§5.6).

// idempotencyTTL is how long POST responses are kept per Idempotency-Key (BP-IDEM-01).
const idempotencyTTL = 24 * time.Hour

// ifMatch parses If-Match: "<version>" (also W/"…" or a bare number). ok is false when the header is missing.
func ifMatch(r *http.Request) (v int64, present bool, valid bool) {
	h := strings.TrimSpace(r.Header.Get("If-Match"))
	if h == "" {
		return 0, false, false
	}
	h = strings.Trim(strings.TrimPrefix(h, "W/"), `"`)
	n, err := strconv.ParseInt(h, 10, 64)
	return n, true, err == nil
}

// playlistError maps catalog errors of playlist writes to problems.
func (s *Server) playlistError(w http.ResponseWriter, r *http.Request, err error) {
	var vc *catalog.ErrVersionConflict
	var ui *catalog.ErrUnknownItems
	switch {
	case errors.As(err, &vc):
		s.problemExt(w, r, http.StatusConflict, "version_conflict", "The playlist changed since you read it", "",
			map[string]any{"current": vc.Current, "currentKind": "playlist"})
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

// requireVersion reads If-Match; on a missing or bad header it writes the problem and returns false.
func (s *Server) requireVersion(w http.ResponseWriter, r *http.Request) (int64, bool) {
	v, present, valid := ifMatch(r)
	if !present {
		s.problem(w, r, http.StatusPreconditionRequired, "precondition_required", "If-Match required", "")
		return 0, false
	}
	if !valid {
		s.badRequest(w, r, "If-Match", `"<version>"`)
		return 0, false
	}
	return v, true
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
	s.idempotent(w, r, p, func(ctx context.Context, body []byte) (int, string, any, error) {
		var in catalog.PlaylistInput
		if err := decodeBody(body, &in); err != nil {
			return 0, "", nil, &catalog.ErrBadParam{Field: "body", Reason: "not valid JSON: " + err.Error()}
		}
		pl, err := s.Cat.CreatePlaylist(ctx, p.User.ID, p.Device, in)
		if err != nil {
			return 0, "", nil, err
		}
		return http.StatusCreated, `"` + strconv.FormatInt(pl.Version, 10) + `"`, pl, nil
	}, s.playlistError)
}

// idempotent runs a POST create or append with Idempotency-Key (contract §2.8, BP-IDEM-01): a replay of the same key and body
// answers the stored response; the same key with another body is invalid_request. create returns the status, the
// ETag and the resource; onErr writes its errors. Requests with a key run one at a time, and a lost connection does not
// stop one before its answer is stored: a retry, also one sent meanwhile, gets the first one's answer.
func (s *Server) idempotent(w http.ResponseWriter, r *http.Request, p *principal,
	create func(ctx context.Context, body []byte) (int, string, any, error), onErr func(http.ResponseWriter, *http.Request, error)) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.problemExt(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body too large", "",
			map[string]any{"limit": BodyBytes})
		return
	}
	key := r.Header.Get("Idempotency-Key")
	sum := sha256.Sum256(append([]byte(r.URL.Path+"\n"), body...))
	hash := hex.EncodeToString(sum[:])
	ctx, unlock := r.Context(), func() {} // unlock before an answer goes out: a dead connection must not hold up its retry
	if key != "" {
		ctx = context.WithoutCancel(ctx)
		s.idemMu.Lock()
		unlock = sync.OnceFunc(s.idemMu.Unlock)
		defer unlock()
		var status int
		var stored []byte
		var storedHash string
		err := s.Cat.St.R.QueryRowContext(ctx, "SELECT body_hash, status, response FROM idempotency "+
			"WHERE user_id = ? AND key = ? AND created_at > ?", p.User.ID, key, s.Now().Add(-idempotencyTTL).UnixMilli()).
			Scan(&storedHash, &status, &stored)
		if err == nil {
			unlock()
			if storedHash != hash {
				s.badRequest(w, r, "Idempotency-Key", "used before with a different body")
				return
			}
			var v struct {
				Version int64 `json:"version"`
			}
			json.Unmarshal(stored, &v)
			w.Header().Set("ETag", `"`+strconv.FormatInt(v.Version, 10)+`"`)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "private, no-cache")
			w.WriteHeader(status)
			w.Write(stored)
			return
		}
		if !errors.Is(err, sql.ErrNoRows) {
			unlock()
			onErr(w, r, err)
			return
		}
	}
	status, etag, v, err := create(ctx, body)
	if err != nil {
		unlock()
		onErr(w, r, err)
		return
	}
	if key != "" {
		resp, _ := json.Marshal(v)
		now := s.Now().UnixMilli()
		db := s.Cat.St.W
		db.ExecContext(ctx, "DELETE FROM idempotency WHERE created_at <= ?", s.Now().Add(-idempotencyTTL).UnixMilli())
		if _, err := db.ExecContext(ctx, "INSERT OR REPLACE INTO idempotency(user_id, key, body_hash, status, response, "+
			"created_at) VALUES(?, ?, ?, ?, ?, ?)", p.User.ID, key, hash, status, resp, now); err != nil {
			s.Log.Error("idempotency record", "err", err) // a retry of this POST would create a second resource
		}
	}
	unlock()
	w.Header().Set("ETag", etag)
	s.writeJSON(w, r, status, v)
}

// decodeBody decodes a JSON body; an empty body is an empty object.
func decodeBody(body []byte, v any) error {
	if len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return json.NewDecoder(bytes.NewReader(body)).Decode(v)
}

func (s *Server) replacePlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.requireVersion(w, r)
	if !ok {
		return
	}
	var in catalog.PlaylistInput
	if !s.readJSON(w, r, &in) {
		return
	}
	pl, err := s.Cat.ReplacePlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id"), v, in)
	if err != nil {
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusOK, pl)
}

func (s *Server) patchPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.requireVersion(w, r)
	if !ok {
		return
	}
	var in catalog.PlaylistInput
	if !s.readJSON(w, r, &in) {
		return
	}
	in.SongIDs = nil // PATCH never touches the list
	pl, err := s.Cat.PatchPlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id"), v, in)
	if err != nil {
		s.playlistError(w, r, err)
		return
	}
	s.writePlaylist(w, r, http.StatusOK, pl)
}

func (s *Server) appendPlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	s.idempotent(w, r, p, func(ctx context.Context, body []byte) (int, string, any, error) {
		var in struct {
			SongIDs []string `json:"songIds"`
		}
		if err := decodeBody(body, &in); err != nil {
			return 0, "", nil, &catalog.ErrBadParam{Field: "body", Reason: "not valid JSON: " + err.Error()}
		}
		pl, err := s.Cat.AppendPlaylist(ctx, p.User.ID, p.Device, r.PathValue("id"), in.SongIDs)
		if err != nil {
			return 0, "", nil, err
		}
		return http.StatusOK, `"` + strconv.FormatInt(pl.Version, 10) + `"`, pl, nil
	}, s.playlistError)
}

func (s *Server) deletePlaylist(w http.ResponseWriter, r *http.Request, p *principal) {
	v, ok := s.requireVersion(w, r)
	if !ok {
		return
	}
	if err := s.Cat.DeletePlaylist(r.Context(), p.User.ID, p.Device, r.PathValue("id"), v); err != nil {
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
			s.m3Error(w, r, err)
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
