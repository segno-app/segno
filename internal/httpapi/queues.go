package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"segno/internal/playback"
)

// Queues and the holder's playback writes (contract §7, §7.9.4) and the push channel (§11). Queues are
// created and leases granted only by Segno (live.go); clients read queues.

func (s *Server) queueError(w http.ResponseWriter, r *http.Request, err error) {
	var c *playback.ErrConflict
	var bp *playback.ErrBadParam
	var ui *playback.ErrUnknownItems
	var ec *playback.ErrCode
	switch {
	case errors.As(err, &c):
		ext := map[string]any{}
		title := map[string]string{"version_conflict": "The queue changed since you read it",
			"index_mismatch": "The song is not at that index", "lease_lost": "The lease expired or was taken over"}[c.Code]
		if c.Code == "version_conflict" || c.Code == "index_mismatch" {
			ext["current"], ext["currentKind"] = c.Current, "queue" // contract §2.3: conflicts name their type
		} else {
			ext["lease"] = c.Lease
		}
		s.problemExt(w, r, http.StatusConflict, c.Code, title, "", ext)
	case errors.As(err, &ec):
		ext := map[string]any{}
		if ec.Devices != nil {
			ext["devices"] = ec.Devices
		}
		s.problemExt(w, r, ec.Status, ec.Code, ec.Title, "", ext)
	case errors.Is(err, playback.ErrNoStation), errors.Is(err, playback.ErrNoAlbum):
		s.notFound(w, r)
	case errors.Is(err, playback.ErrNothingToPlay):
		s.problem(w, r, http.StatusNotFound, "nothing_to_play", "Nothing to play", "")
	case errors.As(err, &bp):
		s.badRequest(w, r, bp.Field, bp.Reason)
	case errors.As(err, &ui):
		s.problemExt(w, r, http.StatusUnprocessableEntity, "unknown_items", "Unknown songs", "", map[string]any{"ids": ui.IDs})
	case errors.Is(err, playback.ErrNotFound):
		s.notFound(w, r)
	case errors.Is(err, playback.ErrPrecondition):
		s.problem(w, r, http.StatusPreconditionRequired, "precondition_required", "Segno-Lease required", "")
	case errors.Is(err, playback.ErrTooManyItems):
		s.problemExt(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Too many items", "",
			map[string]any{"limit": playback.MaxItems})
	default:
		s.internal(w, r, err)
	}
}

func (s *Server) writeQueue(w http.ResponseWriter, r *http.Request, status int, q *playback.Queue) {
	w.Header().Set("ETag", `"`+strconv.FormatInt(q.Version, 10)+`"`)
	s.writeJSON(w, r, status, q)
}

func (s *Server) listQueues(w http.ResponseWriter, r *http.Request, p *principal) {
	withItems, runs := hasField(r, "items"), hasField(r, "runs")
	withStation := false // station=all adds the DJ queues (§7.2, §10.1)
	switch r.URL.Query().Get("station") {
	case "":
	case "all":
		withStation = true
	default:
		s.badRequest(w, r, "station", "all or absent")
		return
	}
	list, err := s.Play.List(r.Context(), p.User.ID, p.Device, withItems || runs, withStation)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	// ETag = hash of all (id, version) (§7.2): heartbeats and renewals do not change it (§7.3).
	h := sha256.New()
	fmt.Fprintf(h, "%t;%t;%t;", withItems, runs, withStation)
	for _, q := range list {
		fmt.Fprintf(h, "%s:%d,", q.ID, q.Version)
	}
	var body any = list
	if runs {
		// fields=runs: album names and covers change without a new queue version, so the runs go into the ETag.
		rs, err := s.queuesRuns(r.Context(), p.User.ID, list)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		out := make([]withRuns, len(list))
		for i, q := range list {
			if !withItems { // albumIds come with items (§7.1)
				q.Items, q.AlbumIDs = nil, nil
			}
			out[i] = withRuns{q, rs[i]}
		}
		b, _ := json.Marshal(rs)
		h.Write(b)
		body = out
	}
	w.Header().Set("ETag", `"`+hex.EncodeToString(h.Sum(nil)[:16])+`"`)
	s.writeJSON(w, r, http.StatusOK, map[string]any{"items": body})
}

// queueRunsOf is a single queue's runs for fields=runs. The ETag stays the version (it is the If-Match of writes), so
// like include=songs this variant is never answered 304.
func (s *Server) queueRunsOf(r *http.Request, p *principal, q *playback.Queue) ([]QueueRun, error) {
	r.Header.Del("If-None-Match")
	rs, err := s.queuesRuns(r.Context(), p.User.ID, []*playback.Queue{q})
	if err != nil {
		return nil, err
	}
	return rs[0], nil
}

func (s *Server) getQueue(w http.ResponseWriter, r *http.Request, p *principal) {
	q, err := s.Play.Get(r.Context(), p.User.ID, p.Device, r.PathValue("id"))
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	w.Header().Set("ETag", `"`+strconv.FormatInt(q.Version, 10)+`"`)
	include, runs := hasInclude(r, "songs"), hasField(r, "runs")
	if !include && !runs {
		s.writeJSON(w, r, http.StatusOK, q)
		return
	}
	// include=songs: a {songId: Song} map (§7.2); removed songs are left out. Songs change without a new version, so
	// this variant is never answered 304 (like playlists).
	r.Header.Del("If-None-Match")
	// any, so that an empty queue still answers runs: [] and songs: {} when asked for (nil = not asked).
	var rs, songs any
	if runs {
		if rs, err = s.queueRunsOf(r, p, q); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	if include {
		if songs, err = s.songMap(r.Context(), p.User.ID, *q.Items); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	s.writeJSON(w, r, http.StatusOK, struct {
		*playback.Queue
		Runs  any `json:"runs,omitempty"`
		Songs any `json:"songs,omitempty"`
	}{q, rs, songs})
}

func (s *Server) queuePlayback(w http.ResponseWriter, r *http.Request, p *principal) {
	lease := r.Header.Get("Segno-Lease")
	v := int64(-1)
	if n, present, valid := ifMatch(r); present { // contract §7.9.4: a holder write based on an older version is refused
		if !valid {
			s.badRequest(w, r, "If-Match", `"<version>"`)
			return
		}
		v = n
	}
	var in playback.PlaybackInput
	if !s.readJSON(w, r, &in) {
		return
	}
	in.CommandID, in.CommandError = r.Header.Get("Segno-Command"), r.Header.Get("Segno-Command-Error") // contract §7.9.9
	q, err := s.Play.Playback(r.Context(), p.User.ID, p.Device, r.PathValue("id"), lease, v, in)
	if err != nil {
		s.queueError(w, r, err)
		return
	}
	s.writeQueue(w, r, http.StatusOK, q)
}

// events is GET /api/v1/events (§11.1), WebSocket only.
func (s *Server) events(w http.ResponseWriter, r *http.Request, p *principal) {
	if v := r.URL.Query().Get("since"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err != nil || n < 0 {
			s.badRequest(w, r, "since", "an event id")
			return
		}
	}
	s.Push.Serve(w, r, p.User.ID, p.Device)
}
