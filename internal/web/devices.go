package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/devkind"
	"segno/internal/playback"
)

// Devices: an admin issues a device token for a user without the app's login (for an app build that
// has the server address and token built in), lists every user's devices and revokes or labels any; any other user
// sees, revokes and labels their own. An issued token is an ordinary
// device token (Authorization: Bearer, contract §2.1); it is shown once, in the answer to the form, never in a URL; the
// server keeps only its hash. The app fills platform, app and version with its first request (Segno-Device).

const idleAfter = 30 * 24 * time.Hour

type deviceItem struct {
	ID, Name, User, App, Created, Seen string
	Platform, Kind, Label              string // Label: the admin's note, shown when it differs from the name; Kind: the icon
	OtherInstall                       bool   // the token was used by another installation
	Player                             bool   // plays audio (reported player=1); others never get the music
	Admin, Active                      bool
	State, StateClass                  string // Active, Never used, Idle (30+ days), Signed out
}

type issuedToken struct {
	Name, ID, User, Token, BaseURL string
	Admin                          bool
}

func (s *Pages) webDevices(w http.ResponseWriter, r *http.Request, u auth.User) {
	s.devicesPage(w, r, u, nil)
}

// devicesPage renders the page; issued, when set, is the new token (shown this once).
func (s *Pages) devicesPage(w http.ResponseWriter, r *http.Request, u auth.User, issued *issuedToken) {
	ctx := r.Context()
	of := u.ID // a user sees their own devices, an admin everyone's
	if u.IsAdmin {
		of = ""
	}
	list, err := s.Auth.AllDevices(ctx, of)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	users, err := s.Auth.Users(ctx)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	now := s.Auth.Now()
	var items []deviceItem
	users2 := map[string]bool{}
	signedIn := 0
	for _, d := range list {
		users2[d.UserID] = true
		app := "" // the client, apart from the device's name: "Segno for Mac 2.4.0"
		if d.App != "" || d.AppName != "" {
			app = strings.TrimSpace(appLabel(d.AppName, d.App) + " " + d.AppVersion)
		}
		if d.Model != "" {
			app = strings.TrimPrefix(app+" · "+d.Model, " · ")
		}
		label := ""
		if d.Label != "" && d.Label != d.Name {
			label = d.Label
		}
		it := deviceItem{ID: d.ID, Name: d.Name, Platform: d.Platform, Kind: d.Kind(), User: d.UserName, Admin: d.UserAdmin, App: app, Label: label, OtherInstall: d.OtherInstall != "", Player: d.CanPlay, Active: d.Active,
			Created: fmtDay(d.CreatedAt), Seen: fmtAgo(now.Sub(time.UnixMilli(d.LastSeenAt))), State: "Active", StateClass: "ok"}
		switch {
		case !d.Active:
			it.State, it.StateClass = "Signed out", ""
		case d.LastSeenAt == d.CreatedAt:
			it.State, it.StateClass, it.Seen = "Never used", "info", "not yet"
		case now.Sub(time.UnixMilli(d.LastSeenAt)) > idleAfter:
			it.State, it.StateClass = "Idle (30+ days)", "warn"
		}
		if d.Active {
			signedIn++
		}
		items = append(items, it)
	}
	var admins []string
	for _, x := range users {
		if x.IsAdmin {
			admins = append(admins, x.Name)
		}
	}
	mode, station := s.Play.EndOfQueue(ctx, u.ID)
	if mode == "stop" {
		station = ""
	}
	s.page(w, r, u, "devices", "Devices", "devices", map[string]any{"Items": items, "Users": users, "UserCount": len(users2),
		"SignedIn": signedIn, "Admins": strings.Join(admins, ", "), "Issued": issued,
		"Stations": playback.Stations, "EndStation": station})
}

func (s *Pages) adminIssueToken(w http.ResponseWriter, r *http.Request, u auth.User) {
	name := strings.TrimSpace(r.PostFormValue("name"))
	if name == "" {
		s.back(w, r, "/devices", "Give the device a name.", true)
		return
	}
	owner := r.PostFormValue("user")
	if !u.IsAdmin {
		owner = u.Name // a token for oneself only
	}
	token, d, err := s.Auth.IssueToken(r.Context(), owner, name)
	if errors.Is(err, auth.ErrNotFound) {
		s.back(w, r, "/devices", "No such user.", true)
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	ou, _ := s.Auth.User(r.Context(), d.UserID)
	scheme := "http"
	if auth.HTTPS(r) {
		scheme = "https"
	}
	base := (&url.URL{Scheme: scheme, Host: r.Host}).String()
	// Rendered here, not redirected: the token must not end up in a URL or the history (the page is no-store).
	s.devicesPage(w, r, u, &issuedToken{Name: d.Name, ID: d.ID, User: ou.Name, Admin: ou.IsAdmin, Token: token, BaseURL: base})
}

func (s *Pages) adminRevokeDevice(w http.ResponseWriter, r *http.Request, u auth.User) {
	id, name := r.PostFormValue("id"), r.PostFormValue("name")
	msg, bad := "Revoked “"+name+"”. Its token no longer works.", false
	owner, _ := s.Auth.DeviceOwner(r.Context(), id) // before the row goes
	if devkind.IsWeb(id) {
		msg, bad = "The web page signs out with Sign out.", true
	} else if !u.IsAdmin && owner != u.ID {
		msg, bad = "No such device.", true
	} else if err := s.Auth.RevokeDevice(r.Context(), id); errors.Is(err, auth.ErrNotFound) {
		msg, bad = "No such device.", true
	} else if err != nil {
		s.internal(w, r, err)
		return
	} else {
		s.forgetDevices(r.Context(), owner, []string{id})
	}
	s.back(w, r, "/devices", msg, bad)
}

// adminRenameDevice sets a device's label: the admin's note, shown on this page only; the name
// everywhere else is the one the device reports, the label only until it reports one.
func (s *Pages) adminRenameDevice(w http.ResponseWriter, r *http.Request, u auth.User) {
	id, name := r.PostFormValue("id"), strings.TrimSpace(r.PostFormValue("name"))
	if name == "" || len([]rune(name)) > 100 {
		s.back(w, r, "/devices", "A label has 1 to 100 characters.", true)
		return
	}
	if owner, _ := s.Auth.DeviceOwner(r.Context(), id); !u.IsAdmin && owner != u.ID {
		s.back(w, r, "/devices", "No such device.", true)
		return
	}
	if err := s.Auth.SetLabel(r.Context(), id, name); errors.Is(err, auth.ErrNotFound) {
		s.back(w, r, "/devices", "No such device.", true)
		return
	} else if err != nil {
		s.internal(w, r, err)
		return
	}
	if s.Play != nil {
		if owner, err := s.Auth.DeviceOwner(r.Context(), id); err == nil {
			s.Play.PublishLive(r.Context(), owner) // the output menus show the new name
		}
	}
	s.back(w, r, "/devices", "Label set to “"+name+"”.", false)
}

// endOfQueue is POST /settings/end-of-queue: "After every queue: Stop / Continue with [station]" (contract §7.9.12).
func (s *Pages) endOfQueue(w http.ResponseWriter, r *http.Request, u auth.User) {
	mode, station := "stop", ""
	if v := r.PostFormValue("end"); v != "" && v != "stop" {
		mode, station = "station", v
	}
	msg, bad := "Saved: after every queue Segno stops.", false
	if mode == "station" {
		msg = "Saved: after every queue Segno continues with the station."
	}
	if err := s.Play.SetEndOfQueue(r.Context(), u.ID, mode, station); err != nil {
		msg, bad = "Not saved: "+err.Error(), true
	}
	s.back(w, r, "/devices", msg, bad)
}

// appLabel is the app as the device names it (Segno-Device appName, §7.9.17), else its id.
func appLabel(appName, app string) string {
	if appName != "" {
		return appName
	}
	return app
}
