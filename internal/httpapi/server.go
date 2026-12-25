// Package httpapi is the HTTP surface of /api/v1 (ADR-05): routing, middleware and problem errors. Handlers per
// contract area live in their own files.
package httpapi

import (
	"log/slog"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"segno/internal/app"
	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/config"
	"segno/internal/media"
	"segno/internal/playback"
	"segno/internal/push"
	"segno/internal/web"
)

// Status values of GET /health (contract §3.6).
const (
	StatusStarting     = "starting"
	StatusOK           = "ok"
	StatusShuttingDown = "shuttingDown"
)

// apiVersions are the contract versions this server speaks (contract §2.6), in GET /health and GET /server.
var apiVersions = []int{1}

// Server is the HTTP surface; its services are shared with the web pages (internal/web).
type Server struct {
	*app.Services
	status atomic.Value // string

	noDeviceHeader sync.Map // device id → true: a missing Segno-Device was logged for it

	idemMu sync.Mutex // one create with an Idempotency-Key at a time (§2.8)

	readyMu sync.Mutex
	ready   map[string]map[readyWaiter]bool // transcode key → devices that got 202 for it (media.ready, §11.2)
}

type readyWaiter struct{ user, device, song string }

// New returns a server in state "starting".
func New(log *slog.Logger) *Server {
	s := &Server{Services: &app.Services{Now: time.Now, Log: log, Config: &config.Config{}, SignIn: auth.NewLimiter(time.Now)}}
	s.status.Store(StatusStarting)
	return s
}

// SetStatus switches the health status.
func (s *Server) SetStatus(v string) { s.status.Store(v) }

// Handler returns the root handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	h := func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, fn) }
	a := func(pattern string, fn handlerFunc) { mux.HandleFunc(pattern, s.authed(fn, false)) }
	admin := func(pattern string, fn handlerFunc) { mux.HandleFunc(pattern, s.authed(fn, true)) }

	h("GET /api/v1/health", s.health)
	h("POST /api/v1/auth/login", s.login)
	a("POST /api/v1/auth/logout", s.logout)
	a("GET /api/v1/me", s.me)
	a("GET /api/v1/server", s.server)

	a("GET /api/v1/library", s.library)
	a("GET /api/v1/library/changes", s.changes)
	for _, t := range []string{"album", "artist", "playlist"} {
		a("GET /api/v1/"+t+"s", s.list(t))
	}
	a("PUT /api/v1/albums/{id}/rating", s.albumRating)
	a("GET /api/v1/playlists/{id}", s.getPlaylist)
	a("POST /api/v1/playlists", s.createPlaylist)
	a("PUT /api/v1/playlists/{id}", s.replacePlaylist)
	a("PATCH /api/v1/playlists/{id}", s.patchPlaylist)
	a("DELETE /api/v1/playlists/{id}", s.deletePlaylist)
	a("POST /api/v1/playlists/{id}/songs", s.appendPlaylist)
	a("GET /api/v1/search", s.search)
	a("GET /api/v1/albums/{id}", s.album)
	a("GET /api/v1/artists/{id}", s.artist)
	a("GET /api/v1/songs", s.songsByID)
	a("GET /api/v1/songs/{id}/stream", s.media(false))
	a("GET /api/v1/songs/{id}/download", s.media(true))
	a("GET /api/v1/covers/{id}", s.cover)
	if s.Derived != nil {
		a("POST /api/v1/batch/waveforms", s.batchWaveforms)
		if s.Derived.Covers != nil {
			a("GET /api/v1/covers/{id}/accent", s.coverColors(func(c media.CoverColors) string { return c.Accent }))
			a("GET /api/v1/covers/{id}/window-colors", s.coverColors(func(c media.CoverColors) string { return c.Window }))
		}
	}

	if s.Play != nil && s.Push != nil {
		// Segno Connect (contract §7.9): queues are created and leases granted only by Segno; clients read queues, the
		// holder writes playback, everything else is a command.
		a("GET /api/v1/queues", s.listQueues)
		a("GET /api/v1/queues/{id}", s.getQueue)
		a("PATCH /api/v1/queues/{id}/playback", s.queuePlayback)
		a("GET /api/v1/live", s.live)
		a("POST /api/v1/live/command", s.liveCommand)
		a("POST /api/v1/live/edit", s.liveEdit)
		a("POST /api/v1/live/transfer", s.liveTransfer)
		a("POST /api/v1/live/save-as-playlist", s.saveAsPlaylist)
		a("GET /api/v1/events", s.events)
		a("POST /api/v1/plays", s.uploadPlays)
		a("GET /api/v1/autodj/stations", s.autodjStations)
		a("PUT /api/v1/autodj/{station}/dislikes/{album}", s.autodjDislike(true))
		a("DELETE /api/v1/autodj/{station}/dislikes/{album}", s.autodjDislike(false))
	}

	admin("POST /api/v1/admin/scans", s.startScan)
	admin("GET /api/v1/admin/scans", s.listScans)
	admin("GET /api/v1/admin/scans/{id}", s.getScan)

	if s.Auth != nil { // the web pages (internal/web) share the services
		pages := &web.Pages{Services: s.Services, ServeCover: func(w http.ResponseWriter, r *http.Request, u auth.User, device string) {
			s.cover(w, r, &principal{User: u, Device: device})
		}}
		pages.Routes(mux)
	}
	h("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || s.Auth == nil {
			s.problem(w, r, http.StatusNotFound, "not_found", "Not found", "No such endpoint.")
			return
		}
		// The web pages live at / (contract §7.9.14): an unknown page is an HTML 404.
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Not found · Segno</title></head>` +
			`<body><p>There is no page here. <a href="/">Back to Segno</a></p></body></html>`))
	})
	var proxies []netip.Prefix
	if s.Config != nil {
		proxies = s.Config.Proxies
	}
	return auth.BehindProxy(proxies, s.common(mux))
}

// common sets the headers every response carries (contract §2.2, BP-SEC-07) and caps request bodies (BP-SEC-04).
func (s *Server) common(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Segno-Server-Time", strconv.FormatInt(s.Now().UnixMilli(), 10))
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		if r.Body != nil {
			limit := int64(BodyBytes)
			if r.Method == http.MethodPost && (r.URL.Path == "/artwork/upload" || r.URL.Path == "/playlists/cover") {
				limit = app.CoverUploadBytes + 1<<20 // an image of up to 10 MB plus the form fields
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.writeJSON(w, r, http.StatusOK, struct {
		Status      string `json:"status"`
		ServerTime  string `json:"serverTime"`
		APIVersions []int  `json:"apiVersions"`
	}{s.status.Load().(string), FormatTime(s.Now()), apiVersions})
}

// FormatTime is the contract's timestamp format: RFC 3339, UTC, milliseconds (§2.10).
func FormatTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

// BodyBytes is the request body limit (contract §14).
const BodyBytes = 2 << 20

func (s *Server) server(w http.ResponseWriter, r *http.Request, p *principal) {
	// Only what a client reads (contract §3.6); features lists what depends on the tools found at start.
	type obj = map[string]any
	s.writeJSON(w, r, http.StatusOK, obj{
		"id":           s.ServerID,
		"name":         s.Config.ServerName,
		"software":     obj{"name": "segno", "version": s.Version},
		"apiVersions":  apiVersions,
		"features":     s.features(),
		"push":         obj{"heartbeatMs": push.HeartbeatMs},
		"connect":      obj{"resultTimeoutMs": playback.ResultWait.Milliseconds()},
		"transcode":    s.transcodeInfo(),
		"covers":       s.coverInfo(),
		"accents":      s.colorInfo(media.FallbackAccent()),
		"windowColors": s.colorInfo(media.FallbackWindowColors()),
		"limits": obj{"pageSize": catalog.PageSize, "playsPerUpload": playback.MaxPlaysPerUpload,
			"waveformBatch": WaveformBatch},
	})
}

func (s *Server) coverInfo() map[string]any {
	if s.Covers == nil {
		return map[string]any{"sizes": []int{}}
	}
	// version: the renderer version; a client appends v=<version> to rendition URLs, so a new renderer gives new URLs.
	return map[string]any{"sizes": media.CoverSizes, "version": s.Covers.Version}
}

// features lists what runs only when its tool works (contract §3.6): transcode needs a working Opus encoder, accents
// and windowColors need ImageMagick. Everything else is always there and not listed.
func (s *Server) features() map[string]any {
	f := map[string]any{}
	if s.Trans != nil {
		f["transcode"] = 1
	}
	if s.Derived != nil && s.Derived.Covers != nil {
		f["accents"], f["windowColors"] = 1, 1
	}
	return f
}

func (s *Server) transcodeInfo() map[string]any {
	if s.Trans == nil {
		return map[string]any{"formats": []string{}}
	}
	return map[string]any{"formats": []string{"opus"}}
}

// colorInfo is GET /server accents and windowColors: the object for what has no cover (no coverId; BP-ACC-02, BP-ACC-04);
// null when the feature is off (no ImageMagick).
func (s *Server) colorInfo(fallback any) any {
	if s.Derived == nil || s.Derived.Covers == nil {
		return nil
	}
	return map[string]any{"fallback": fallback}
}
