package web

import (
	"crypto/rand"
	"embed"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"html/template"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/devkind"
)

// The web player (ADR-17): static files that use /api/v1 like every client. Each browser is a device of its own, a
// Connect player, with its token in an HttpOnly cookie the API reads (BP-AUTH-12). The page gets it from the user's web
// session, so there is one sign-in for the web pages and the player.

//go:embed player
var playerFS embed.FS

const (
	playerCookie  = "segno_player"  // the browser's device token
	installCookie = "segno_install" // the browser's install id (§7.9.17); it outlives a sign-out
	playerKeep    = 365 * 24 * time.Hour
)

var playerIndex = template.Must(template.ParseFS(playerFS, "player/index.html"))

// Lax, so that a link in another app or page opens the player signed in: a browser sends such a cookie from elsewhere only
// when a page is opened, never with a request that changes something, an image or the push channel.
func setBrowserCookie(w http.ResponseWriter, r *http.Request, name, value string) {
	age := int(playerKeep / time.Second)
	if value == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: "/", MaxAge: age, HttpOnly: true, Secure: auth.HTTPS(r),
		SameSite: http.SameSiteLaxMode})
}

func setPlayerCookie(w http.ResponseWriter, r *http.Request, token string) {
	setBrowserCookie(w, r, playerCookie, token)
}

// PlayerToken is the device token of the request's web player cookie.
func PlayerToken(r *http.Request) (string, bool) {
	c, err := r.Cookie(playerCookie)
	if err != nil || c.Value == "" {
		return "", false
	}
	return c.Value, true
}

// SameOrigin reports whether a request that signs in by cookie may be carried out: one that can change something must
// name this server as its origin. The player's cookie comes along when a page elsewhere opens an address here, so no GET
// may change anything. A read may come without one (an image, audio); the push channel checks its own.
func SameOrigin(r *http.Request) bool {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return true
	}
	u, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && u.Host != "" && u.Host == r.Host
}

// playerPage serves the player to a signed-in browser. A browser with a web session but no player device gets
// one; one without either goes to the sign-in and comes back.
func (s *Pages) playerPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	token, _ := PlayerToken(r)
	u, d, signedIn := s.player(r)
	if !signedIn {
		wu, ok := s.webUser(w, r)
		if !ok {
			to := s.signInPath(r)
			if to == "/login" {
				to += "?next=player"
			}
			http.Redirect(w, r, to, http.StatusSeeOther)
			return
		}
		id := browserID(r)
		nt, nd, err := s.Auth.SignInBrowser(r.Context(), wu, auth.Device{ID: "web-" + newBrowserID(), InstallID: id, Platform: "web",
			App: "segno-web"})
		if err != nil {
			s.internal(w, r, err)
			return
		}
		s.forgetDevices(r.Context(), wu.ID, append(nd.Retired, nd.ID)) // like any new sign-in of a known device (§3.1)
		setBrowserCookie(w, r, installCookie, id)
		u, d, token = wu, nd, nt
	}
	setPlayerCookie(w, r, token) // lasts playerKeep from the last visit
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; media-src 'self' data:; "+
		"connect-src 'self' ws://"+r.Host+" wss://"+r.Host+"; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	if err := playerIndex.Execute(w, map[string]any{"Install": d.InstallID, "Device": d.ID, "User": u.Name, "Server": s.Config.ServerName,
		"Version": s.Version}); err != nil {
		s.Log.Error("player page", "err", err)
	}
}

// player is the request's player device and its user, if its cookie is a valid one.
func (s *Pages) player(r *http.Request) (auth.User, auth.Device, bool) {
	token, ok := PlayerToken(r)
	if !ok {
		return auth.User{}, auth.Device{}, false
	}
	u, d, err := s.Auth.Authenticate(r.Context(), token)
	return u, d, err == nil && !devkind.IsWeb(d.ID)
}

// playerSignOut ends the browser's player device d of u: token, lease, push connection and presence.
func (s *Pages) playerSignOut(r *http.Request, u auth.User, d auth.Device) {
	if err := s.Auth.Logout(r.Context(), d.ID); err != nil {
		s.Log.Error("player sign-out", "device", d.ID, "err", err)
		return
	}
	s.forgetDevices(r.Context(), u.ID, []string{d.ID})
}

// browserID is the browser's install id, a new one when it has none.
func browserID(r *http.Request) string {
	if c, err := r.Cookie(installCookie); err == nil && len(c.Value) == 32 && strings.Trim(c.Value, "0123456789abcdef") == "" {
		return c.Value
	}
	return newBrowserID()
}

func newBrowserID() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// playerFile serves the player's scripts and styles (nothing private in them). The browser asks each time whether they
// changed, so all modules of one version load together after an update.
func (s *Pages) playerFile(w http.ResponseWriter, r *http.Request) {
	name := path.Clean("/" + r.PathValue("file"))[1:]
	ct := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml"}[path.Ext(name)]
	data, err := playerFS.ReadFile("player/" + name)
	if err != nil || ct == "" {
		http.NotFound(w, r)
		return
	}
	etag := fmt.Sprintf(`"%x"`, crc32.ChecksumIEEE(data))
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Write(data)
}
