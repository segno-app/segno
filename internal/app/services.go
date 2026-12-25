// Package app holds the services the API (internal/httpapi) and the web pages (internal/web) share; cmd/segno fills
// them.
package app

import (
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/config"
	"segno/internal/library"
	"segno/internal/media"
	"segno/internal/playback"
	"segno/internal/push"
)

// CoverUploadBytes is the limit of an uploaded image (admin page): a playlist cover (contract §6.5) or an artwork upload.
const CoverUploadBytes = 10 << 20

// Services is what the handlers need. Fields are filled by cmd/segno.
type Services struct {
	Now      func() time.Time // injectable clock
	Log      *slog.Logger
	Version  string
	ServerID string
	Config   *config.Config
	Tools    media.Tools
	Auth     *auth.Auth
	SignIn   *auth.Limiter // failed sign-ins per address: web login, first-run form, POST /auth/login (BP-AUTH-03)
	Cat      *catalog.Catalog
	Scans    *library.Manager
	Covers   *media.Renderer   // nil without ImageMagick: size=original only
	Trans    *media.Transcoder // nil: no transcode feature
	Play     *playback.Service // nil: no queues, leases, push (with Push)
	Push     *push.Hub
	Derived  *media.Derived // nil: no waveforms or accents
	Inbox    *library.Inbox
	Artwork  *media.Artwork // nil: no artwork lookups (re-fetch and uploads on the admin page say so)
}

// RootPath returns the configured path of a library root.
func (s *Services) RootPath(id string) string {
	for _, l := range s.Config.Libraries {
		if l.ID == id {
			return l.Path
		}
	}
	return ""
}

// Confined resolves a root-relative path and checks that it stays inside the root, symlinks resolved (BP-SEC-01).
func Confined(root, rel string) (string, bool) {
	if root == "" {
		return "", false
	}
	p := filepath.Join(root, filepath.FromSlash(rel))
	real, err := filepath.EvalSymlinks(p)
	if err != nil {
		return p, true // the stat that follows reports the file as gone
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	r, err := filepath.Rel(realRoot, real)
	return real, err == nil && r != ".." && !strings.HasPrefix(r, "../")
}

// Degraded lists what runs in a reduced mode: missing tools and artwork provider problems (the web page's Degraded list).
func (s *Services) Degraded() []string {
	degraded := []string{}
	for _, t := range []struct {
		ok   bool
		mode string
	}{
		{s.Tools.Magick.OK(), "covers: original only, no accents or window colours"},
		{s.Tools.Rsgain.OK(), "gain: tag values only"},
	} {
		if !t.ok {
			degraded = append(degraded, t.mode)
		}
	}
	degraded = append(degraded, media.ProvidersFrom(s.Config, nil, "").Problems()...)
	if s.Artwork != nil {
		degraded = append(degraded, s.Artwork.ProviderErrors()...)
	}
	return degraded
}
