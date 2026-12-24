package web

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"segno/internal/app"
	"strconv"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/devkind"
)

// Sign-in and the forms (ADR-09): every user signs in under one pseudo-device of their own (devkind.WebDeviceOf), so
// browser logins do not pile up; the cookie is HttpOnly, SameSite=Strict, Path=/, and every POST must come from the
// server's own origin. The sign-in is remembered: the cookie lasts adminKeep and is renewed on the first use of a day;
// the server refuses a web session token unused for adminKeep, and Sign out, `segno passwd`, a password change or a
// sign-in in another browser revoke it. Admin pages (adminOnly) answer 403 to other users.

// webDevice is u's web session device: not listed on the Devices page, never a player.
func webDevice(u auth.User) string { return devkind.WebDeviceOf(u.ID) }

const (
	adminCookie = "segno_admin"
	adminKeep   = auth.WebKeep
)

// setAdminCookie sets (or, with an empty token, clears) the admin cookie.
func setAdminCookie(w http.ResponseWriter, r *http.Request, token string) {
	age := int(adminKeep / time.Second)
	if token == "" {
		age = -1
	}
	http.SetCookie(w, &http.Cookie{Name: adminCookie, Value: token, Path: "/", MaxAge: age, HttpOnly: true,
		Secure: auth.HTTPS(r), SameSite: http.SameSiteStrictMode})
}

// sameOrigin rejects a POST whose Origin (or Referer) is not this server (ADR-09).
func (s *Pages) sameOrigin(fn http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		o := r.Header.Get("Origin")
		if o == "" {
			o = r.Header.Get("Referer")
		}
		u, err := url.Parse(o)
		if o == "" || err != nil || u.Host != r.Host {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return
		}
		fn(w, r)
	}
}

type adminHandler func(w http.ResponseWriter, r *http.Request, u auth.User)

// adminPage requires the sign-in cookie of any user (else the login page) and, for POST, the same origin.
func (s *Pages) adminPage(fn adminHandler) http.HandlerFunc {
	h := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if u, ok := s.webUser(w, r); ok {
			fn(w, r, u)
			return
		}
		http.Redirect(w, r, s.signInPath(r), http.StatusSeeOther) // also for a POST with a revoked session
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			s.sameOrigin(h)(w, r)
			return
		}
		h(w, r)
	}
}

// webUser is the user of the request's web session, if it has a valid one; it renews the cookie once a day.
func (s *Pages) webUser(w http.ResponseWriter, r *http.Request) (auth.User, bool) {
	c, err := r.Cookie(adminCookie)
	if err != nil {
		return auth.User{}, false
	}
	u, d, err := s.Auth.Authenticate(r.Context(), c.Value)
	if err != nil || d.ID != webDevice(u) {
		return auth.User{}, false
	}
	now, seen := s.Auth.Now().UTC(), time.UnixMilli(d.LastSeenAt).UTC()
	if now.Format(time.DateOnly) != seen.Format(time.DateOnly) {
		setAdminCookie(w, r, c.Value) // renew on the first use of a (UTC) day: it lasts adminKeep from that day
	}
	return u, true
}

// signInPath is /login, or /setup while no user exists (BP-AUTH-04).
func (s *Pages) signInPath(r *http.Request) string {
	if has, err := s.Auth.HasUser(r.Context()); err == nil && !has {
		return "/setup"
	}
	return "/login"
}

// pageSecurity sets a page's headers against framing and foreign content (BP-SEC-07). Styles may be inline: the pages set
// widths and colours that way.
func pageSecurity(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; "+
		"connect-src 'self' ws://"+r.Host+" wss://"+r.Host+"; "+
		"frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
}

// signInPage writes the login or first-run page with the headers both need.
func signInPage(w http.ResponseWriter, r *http.Request, status int, page string, data map[string]any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	pageSecurity(w, r)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	webPages[page].ExecuteTemplate(w, page+".html", data)
}

// signInCheck begins a sign-in check for the request's address (BP-AUTH-03). When the address has too many failed
// attempts it answers 429 on page and returns nil; else the caller must call the returned end, failed or not.
func (s *Pages) signInCheck(w http.ResponseWriter, r *http.Request, page string, data map[string]any) (end func(failed bool)) {
	addr := auth.ClientAddr(r)
	ok, retry := s.SignIn.Begin(addr)
	if ok {
		return func(failed bool) { s.SignIn.End(addr, failed) }
	}
	w.Header().Set("Retry-After", auth.RetryAfter(retry))
	data["Error"] = "Too many failed attempts. Try again in " + minutes(retry) + "."
	signInPage(w, r, http.StatusTooManyRequests, page, data)
	return nil
}

// minutes is d as "1 minute" or "N minutes", rounded up.
func minutes(d time.Duration) string {
	n := int((d + time.Minute - 1) / time.Minute)
	if n <= 1 {
		return "1 minute"
	}
	return strconv.Itoa(n) + " minutes"
}

func (s *Pages) adminLoginPage(w http.ResponseWriter, r *http.Request) {
	if s.signInPath(r) == "/setup" {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	data := map[string]any{"Name": s.Config.ServerName, "Next": nextPage(r.URL.Query().Get("next"))}
	if r.URL.Query().Get("failed") != "" {
		data["Error"] = "Wrong user name or password."
	}
	signInPage(w, r, http.StatusOK, "login", data)
}

func (s *Pages) adminLogin(w http.ResponseWriter, r *http.Request) {
	end := s.signInCheck(w, r, "login", map[string]any{"Name": s.Config.ServerName, "Next": nextPage(r.URL.Query().Get("next"))})
	if end == nil {
		return
	}
	auth.ReadSignIn(w, r)
	next := nextPage(r.PostFormValue("next"))
	failed := false
	defer func() { end(failed) }()
	token, u, _, err := s.Auth.LoginWeb(r.Context(), r.PostFormValue("username"), r.PostFormValue("password"), webSession)
	if err != nil {
		if errors.Is(err, auth.ErrBadCredentials) {
			failed = true
		} else {
			s.Log.Error("admin login", "err", err)
		}
		to := "/login?failed=1"
		if next != "" {
			to += "&next=" + next
		}
		http.Redirect(w, r, to, http.StatusSeeOther)
		return
	}
	if pu, pd, ok := s.player(r); ok && pu.ID != u.ID { // another user's player in this browser (BP-AUTH-12)
		s.playerSignOut(r, pu, pd)
		setPlayerCookie(w, r, "")
	}
	setAdminCookie(w, r, token)
	http.Redirect(w, r, "/"+next, http.StatusSeeOther)
}

// nextPage is where a sign-in leads: the player when it asked for the sign-in, else the start page. Nothing else, so
// a link cannot send anyone elsewhere.
func nextPage(v string) string {
	if v == "player" || v == "player/" {
		return "player/"
	}
	return ""
}

// adminSetupPage is the first-run form (BP-AUTH-04): only while no user exists, else the login.
func (s *Pages) adminSetupPage(w http.ResponseWriter, r *http.Request) {
	if s.signInPath(r) != "/setup" {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	signInPage(w, r, http.StatusOK, "setup", map[string]any{"Name": s.Config.ServerName})
}

// adminSetup creates the first admin and signs the browser in. A refused form counts as a failed sign-in.
func (s *Pages) adminSetup(w http.ResponseWriter, r *http.Request) {
	if s.signInPath(r) != "/setup" {
		http.Redirect(w, r, "/login", http.StatusSeeOther) // gone for good: checks and counts nothing
		return
	}
	data := map[string]any{"Name": s.Config.ServerName}
	end := s.signInCheck(w, r, "setup", data) // before the form is read (BP-AUTH-03)
	if end == nil {
		return
	}
	auth.ReadSignIn(w, r)
	name, pw := r.PostFormValue("username"), r.PostFormValue("password")
	data["User"] = name
	failed := false
	defer func() { end(failed) }()
	err := errPasswordMismatch
	if pw == r.PostFormValue("password2") {
		err = s.Auth.CreateFirstAdmin(r.Context(), name, pw)
	}
	switch {
	case errors.Is(err, auth.ErrSetupDone):
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	case errors.Is(err, auth.ErrBadName), errors.Is(err, auth.ErrPasswordShort), errors.Is(err, auth.ErrPasswordLong),
		errors.Is(err, errPasswordMismatch):
		failed = true
		data["Error"] = userMessage(err)
		signInPage(w, r, http.StatusBadRequest, "setup", data)
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	s.Log.Info("first admin created on the web page", "user", name, "from", auth.ClientAddr(r))
	token, _, _, err := s.Auth.LoginWeb(r.Context(), name, pw, webSession)
	if err != nil {
		s.Log.Error("admin login after setup", "err", err)
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	setAdminCookie(w, r, token)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

var errPasswordMismatch = errors.New("the two passwords differ")

// webSession is the device of a web sign-in (its id is the user's, LoginWeb).
var webSession = auth.Device{Name: "Web page", Platform: "web", App: "segno-admin"}

// adminOnly is fn for admins; other users get 403 (the library, scans, artwork, devices of others, users).
func adminOnly(fn adminHandler) adminHandler {
	return func(w http.ResponseWriter, r *http.Request, u auth.User) {
		if !u.IsAdmin {
			http.Error(w, "Only an admin can do this.", http.StatusForbidden)
			return
		}
		fn(w, r, u)
	}
}

// adminLogout signs this browser out: the web session and the browser's player (BP-AUTH-12), whichever it has.
func (s *Pages) adminLogout(w http.ResponseWriter, r *http.Request) {
	if u, ok := s.webUser(w, r); ok {
		s.Auth.Logout(r.Context(), webDevice(u))
	}
	if u, d, ok := s.player(r); ok {
		s.playerSignOut(r, u, d)
	}
	setAdminCookie(w, r, "")
	setPlayerCookie(w, r, "")
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func (s *Pages) adminRefetch(w http.ResponseWriter, r *http.Request, u auth.User) {
	kind, id := r.PostFormValue("kind"), r.PostFormValue("id")
	msg := "Queued for a new lookup."
	if s.Artwork == nil {
		msg = "Artwork lookups are not running."
	} else if err := s.Artwork.Refetch(r.Context(), kind, id); err != nil {
		msg = "Not found."
	}
	s.back(w, r, itemPage(kind, id), msg, msg == "Not found.")
}

// localPath reports whether to is a path on this server and nothing else: it starts with a single "/", has no control
// byte (browsers drop a tab or newline from a Location, so "/\t/host" would become "//host"), no backslash, and url.Parse
// finds no scheme, host or user in it.
func localPath(to string) bool {
	if !strings.HasPrefix(to, "/") || strings.HasPrefix(to, "//") || strings.HasPrefix(to, "/\\") {
		return false
	}
	for i := 0; i < len(to); i++ {
		if c := to[i]; c < 0x20 || c == 0x7f || c == '\\' {
			return false
		}
	}
	u, err := url.Parse(to)
	return err == nil && u.Scheme == "" && u.Host == "" && u.User == nil
}

// back redirects to the page the form names in "back" (a path on the admin page), else to def, with the message.
func (s *Pages) back(w http.ResponseWriter, r *http.Request, def, msg string, bad bool) {
	to := r.FormValue("back")
	if !localPath(to) {
		to = def
	}
	sep := "?"
	if strings.Contains(to, "?") {
		sep = "&"
	}
	to += sep + "msg=" + url.QueryEscape(msg)
	if bad {
		to += "&bad=1"
	}
	http.Redirect(w, r, to, http.StatusSeeOther)
}

// adminUpload stores the admin's replacement image for an album or artist; "remove" clears it.
func (s *Pages) adminUpload(w http.ResponseWriter, r *http.Request, u auth.User) {
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var tooBig *http.MaxBytesError
		msg := "Choose a JPEG, PNG or WebP image."
		if errors.As(err, &tooBig) {
			msg = "Image too large (at most 10 MB)."
		}
		s.back(w, r, "/albums", msg, true)
		return
	}
	kind, id := r.FormValue("kind"), r.FormValue("id")
	msg := "Image replaced."
	var data []byte
	if r.FormValue("remove") == "1" {
		msg = "Upload removed."
	} else if f, _, err := r.FormFile("image"); err != nil {
		msg = "Choose a JPEG, PNG or WebP image."
	} else {
		data, err = io.ReadAll(io.LimitReader(f, app.CoverUploadBytes+1))
		f.Close()
		if err != nil || len(data) > app.CoverUploadBytes {
			msg, data = "Image too large (at most 10 MB).", nil
		}
	}
	if s.Artwork == nil {
		msg = "Artwork is not running."
	} else if data != nil || r.FormValue("remove") == "1" {
		if err := s.Artwork.SetUpload(r.Context(), kind, id, data); err != nil {
			msg = "Not stored: " + err.Error()
		} else if s.Derived != nil {
			s.Derived.Wake() // its accent
		}
	}
	s.back(w, r, itemPage(kind, id), msg,
		!strings.HasPrefix(msg, "Image replaced") && !strings.HasPrefix(msg, "Upload removed"))
}
