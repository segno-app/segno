package httpapi

import (
	"errors"
	"net/http"
	"net/url"
	"strings"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/devkind"
	"segno/internal/web"
)

type principal struct {
	User       auth.User
	Device     string
	DeviceName string
}

type handlerFunc func(http.ResponseWriter, *http.Request, *principal)

// requestToken is the request's device token: the bearer, or without an Authorization header the web player's cookie
// (BP-AUTH-12), since a browser can put no header on its audio, images and WebSocket.
func requestToken(r *http.Request) (token string, ok bool) {
	h := r.Header.Get("Authorization")
	if h == "" {
		return web.PlayerToken(r)
	}
	token, ok = strings.CutPrefix(h, "Bearer ")
	return strings.TrimSpace(token), ok
}

// authed requires a bearer token (contract §2.1) and, for admin paths, isAdmin (§3.5).
func (s *Server) authed(fn handlerFunc, admin bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		token, ok := requestToken(r)
		if ok && r.Header.Get("Authorization") == "" && !web.SameOrigin(r) {
			s.problem(w, r, http.StatusForbidden, "forbidden", "Forbidden", "cross-origin request refused")
			return
		}
		u, d, err := s.Auth.Authenticate(r.Context(), token)
		if !ok || err != nil {
			if err != nil && !errors.Is(err, auth.ErrBadCredentials) {
				s.internal(w, r, err)
				return
			}
			w.Header().Set("WWW-Authenticate", "Bearer")
			s.problem(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized", "")
			return
		}
		if admin && !u.IsAdmin {
			s.problem(w, r, http.StatusForbidden, "forbidden", "Forbidden", "admin only")
			return
		}
		d = s.deviceReport(r, u, d)
		fn(w, r, &principal{User: u, Device: d.ID, DeviceName: d.Name})
	}
}

// deviceReport records what the device reports about itself (Segno-Device, contract §7.9.17): written
// only on change, live.updated when something changed. A request without the header changes nothing; a
// missing header is logged once per device per run, with the path and the stored report, except on media requests
// (BP-CONN-21): a player's media stack (mpv, ExoPlayer, an image cache) sends only the bearer.
func (s *Server) deviceReport(r *http.Request, u auth.User, d auth.Device) auth.Device {
	rep, ok := parseDevice(r.Header.Get("Segno-Device"))
	if ok && rep.InstallID != "" && d.InstallID == "" {
		// The first report of a device made without an install id: an entry this installation already has takes it
		// over (BP-AUTH-09).
		d.UserID = u.ID
		token, _ := requestToken(r)
		o, err := s.Auth.Adopt(r.Context(), d, rep.InstallID, token)
		if err != nil {
			s.Log.Error("device adopt", "device", d.ID, "err", err)
		} else if o.ID != d.ID {
			if len(o.Retired) > 0 { // this request moved the token; one at the same moment found it moved
				s.Log.Info("device joined its installation's entry", "device", d.ID, "entry", o.ID, "retired", o.Retired)
				s.retired(r, u.ID, o.Retired, o.ID)
			}
			d = o
		}
	}
	if !ok {
		if !mediaPath(r.URL.Path) {
			if _, seen := s.noDeviceHeader.LoadOrStore(d.ID, true); !seen {
				s.Log.Info("no Segno-Device header", "device", d.ID, "name", d.Name, "client",
					devkind.Client(d.App, d.AppVersion, d.Kind()), "method", r.Method, "path", r.URL.Path)
			}
		}
		return d
	}
	shown, other, err := s.Auth.ReportChange(r.Context(), d, rep)
	if err != nil {
		s.Log.Error("device report", "device", d.ID, "err", err)
		return d
	}
	if other {
		s.Log.Warn("token used on another install", "device", d.ID, "name", d.Name, "installId", d.InstallID,
			"otherInstallId", rep.InstallID)
	}
	if shown {
		if n := auth.CleanDeviceName(rep.Name); n != "" {
			d.Name = n
		}
		if rep.Platform != "" {
			d.Platform = rep.Platform
		}
		if s.Play != nil {
			s.Play.PublishLive(r.Context(), u.ID) // the output menus and leases show the new name
		}
	}
	return d
}

// parseDevice reads the Segno-Device header (contract §2.2): "key=value" pairs separated by ";", values
// percent-encoded, e.g. "installId=6F1C…; name=Anna%E2%80%99s%20MacBook; platform=macos; model=MacBookPro18%2C3;
// kind=laptop; app=segno-macos; appName=Segno%20for%20Mac; appVersion=2.4.0; player=1". Unknown keys are ignored; a value longer than 128 bytes is dropped. ok when at least
// one known key has a value.
func parseDevice(h string) (rep auth.Report, ok bool) {
	for _, part := range strings.Split(h, ";") {
		k, v, found := strings.Cut(strings.TrimSpace(part), "=")
		if !found {
			continue
		}
		v, err := url.PathUnescape(strings.TrimSpace(v))
		if err != nil || len(v) > 128 || strings.ContainsFunc(v, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
			continue
		}
		v = strings.TrimSpace(v)
		var dst *string
		switch strings.TrimSpace(k) {
		case "installId":
			dst = &rep.InstallID
		case "name":
			dst = &rep.Name
		case "platform":
			v = strings.ToLower(v)
			dst = &rep.Platform
		case "model":
			dst = &rep.Model
		case "app":
			dst = &rep.App
		case "appName":
			dst = &rep.AppName
		case "appVersion":
			dst = &rep.AppVersion
		case "player": // 1 = plays audio, 0 = a remote or a script
			if v != "1" && v != "0" {
				continue
			}
			dst = &rep.Player
		case "kind": // phone, tablet, laptop, desktop, car, web, other; unknown values are kept as other
			dst = &rep.Kind
		}
		if dst != nil && v != "" {
			*dst, ok = v, true
		}
	}
	if ok && rep.Player == "" {
		rep.Player = "0" // a report without player is no player (§7.9.17, BP-CONN-35)
	}
	return rep, ok
}

// mediaPath is a stream, download or cover request (contract §6), which a player's media stack makes.
func mediaPath(p string) bool {
	if rest, ok := strings.CutPrefix(p, "/api/v1/covers/"); ok {
		return !strings.Contains(rest, "/") // not /covers/{id}/accent, a JSON call
	}
	rest, ok := strings.CutPrefix(p, "/api/v1/songs/")
	_, sub, _ := strings.Cut(rest, "/")
	return ok && (sub == "stream" || sub == "download")
}

type userJSON struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	IsAdmin bool   `json:"isAdmin"`
}

type deviceJSON struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Platform   string `json:"platform"`
	Kind       string `json:"kind"` // the effective kind (internal/devkind)
	App        string `json:"app"`
	AppName    string `json:"appName"`
	AppVersion string `json:"appVersion"`
	CanPlay    bool   `json:"canPlay"`
	CreatedAt  string `json:"createdAt"`
	LastSeenAt string `json:"lastSeenAt"`
	Online     bool   `json:"online"`
}

func (s *Server) toDevice(d auth.Device) deviceJSON {
	return deviceJSON{d.ID, d.Name, d.Platform, d.Kind(), d.App, d.AppName, d.AppVersion, d.CanPlay, catalog.FormatTime(d.CreatedAt),
		catalog.FormatTime(d.LastSeenAt), s.Play != nil && s.Play.Present(d.ID)}
}

// signedOut releases device's leases, closes its push connection and ends its presence at once (logout, a new login,
// §3.1, §7.9.7).
func (s *Server) signedOut(r *http.Request, user, device string) {
	if s.Play == nil || s.Push == nil {
		return
	}
	if err := s.Play.ReleaseDevice(r.Context(), device); err != nil {
		s.Log.Error("release leases", "device", device, "err", err)
	}
	s.Push.Disconnect(device)
	s.Play.SignedOut(r.Context(), user, device)
}

// retired signs out the entries BP-AUTH-09 deleted, and kept, whose old token the installation replaced (empty: none),
// and sends live.updated, whose devices[] lost them.
func (s *Server) retired(r *http.Request, user string, ids []string, kept string) {
	for _, id := range ids {
		s.signedOut(r, user, id)
	}
	if kept != "" {
		s.signedOut(r, user, kept) // its old token's push connection and leases end like a new sign-in's (§3.1)
	}
	if s.Play != nil {
		s.Play.PublishLive(r.Context(), user)
	}
}

// validDeviceID: the id lands in HTML attributes of the web remote, so no quotes, angle brackets, ampersand, backslash,
// spaces, control or non-ASCII bytes, and at most 128 bytes (BP-AUTH-07). UUIDs and the clients' own ids fit.
func validDeviceID(id string) bool {
	if len(id) > 128 {
		return false
	}
	for i := 0; i < len(id); i++ {
		switch c := id[i]; {
		case c <= 0x20 || c >= 0x7f, c == '"', c == '\'', c == '<', c == '>', c == '\\', c == '&':
			return false
		}
	}
	return true
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Username, Password string
		Device             struct{ ID string }
	}
	addr := auth.ClientAddr(r)
	ok, retry := s.SignIn.Begin(addr) // BP-AUTH-03, before the request is read
	if !ok {
		w.Header().Set("Retry-After", auth.RetryAfter(retry))
		s.problem(w, r, http.StatusTooManyRequests, "rate_limited", "Too many failed sign-ins", "")
		return
	}
	failed := false
	defer func() { s.SignIn.End(addr, failed) }()
	auth.ReadSignIn(w, r)
	if !s.readJSON(w, r, &req) {
		return
	}
	if req.Device.ID == "" {
		s.badRequest(w, r, "device.id", "required")
		return
	}
	if !validDeviceID(req.Device.ID) {
		s.badRequest(w, r, "device.id", "printable ASCII without spaces, quotes, < > & or backslash, up to 128 bytes")
		return
	}
	if devkind.IsWeb(req.Device.ID) {
		// A web session's device: an API sign-in would take it from its user (or lock them out of the web page).
		s.badRequest(w, r, "device.id", "reserved for the web page")
		return
	}
	// The device's facts come from Segno-Device on this request, as on every other (§7.9.17): deviceReport records them.
	rep, _ := parseDevice(r.Header.Get("Segno-Device"))
	token, u, d, err := s.Auth.Login(r.Context(), req.Username, req.Password, auth.Device{ID: req.Device.ID, InstallID: rep.InstallID})
	if errors.Is(err, auth.ErrBadCredentials) {
		failed = true
		s.problem(w, r, http.StatusUnauthorized, "unauthorized", "Unauthorized", "")
		return
	}
	if errors.Is(err, auth.ErrDeviceTaken) {
		s.badRequest(w, r, "device.id", "already used by another account")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	s.signedOut(r, u.ID, d.ID) // a login for a known device releases its leases (§3.1)
	if len(d.Retired) > 0 {
		s.Log.Info("sign-in replaced its installation's other entries", "device", d.ID, "retired", d.Retired)
		s.retired(r, u.ID, d.Retired, "")
	}
	d = s.deviceReport(r, u, d)
	if fresh, err := s.Auth.Device(r.Context(), u.ID, d.ID); err == nil {
		d = fresh // the answer shows what the header reported
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"token": token, "user": userJSON{u.ID, u.Name, u.IsAdmin},
		"device": s.toDevice(d), "server": map[string]string{"id": s.ServerID, "name": s.Config.ServerName}})
}

func (s *Server) logout(w http.ResponseWriter, r *http.Request, p *principal) {
	if err := s.Auth.Logout(r.Context(), p.Device); err != nil {
		s.internal(w, r, err)
		return
	}
	s.signedOut(r, p.User.ID, p.Device)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) libraryRefs() []catalog.Ref {
	out := []catalog.Ref{}
	for _, l := range s.Config.Libraries {
		out = append(out, catalog.Ref{ID: l.ID, Name: libName(l.ID, l.Name)})
	}
	return out
}

func libName(id, name string) string {
	if name == "" {
		return id
	}
	return name
}

func (s *Server) me(w http.ResponseWriter, r *http.Request, p *principal) {
	// device: the calling device (§3.2), so an app with a built-in token learns its device id; null for
	// the admin page's session.
	var dev any
	if p.Device != "" && !devkind.IsWeb(p.Device) {
		dev = map[string]string{"id": p.Device, "name": p.DeviceName}
	}
	s.writeJSON(w, r, http.StatusOK, map[string]any{"id": p.User.ID, "name": p.User.Name, "isAdmin": p.User.IsAdmin,
		"libraries": s.libraryRefs(), "createdAt": catalog.FormatTime(p.User.CreatedAt), "device": dev})
}
