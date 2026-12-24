package web

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"segno/internal/auth"
	"segno/internal/devkind"
)

// Users (BP-AUTH-06, BP-AUTH-11): an admin lists the users, adds one, sets a password (which signs out all of that
// user's devices, like `segno passwd`) and deletes one with everything that is theirs. The last admin stays.

type userItem struct {
	Name, Created string
	Admin, Self   bool
	Devices       int
}

func (s *Pages) webUsers(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	users, err := s.Auth.Users(ctx)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	devs, err := s.Auth.AllDevices(ctx, "")
	if err != nil {
		s.internal(w, r, err)
		return
	}
	n := map[string]int{}
	for _, d := range devs {
		if d.Active {
			n[d.UserID]++
		}
	}
	items := make([]userItem, 0, len(users))
	for _, x := range users {
		items = append(items, userItem{Name: x.Name, Created: fmtDay(x.CreatedAt), Admin: x.IsAdmin, Self: x.ID == u.ID, Devices: n[x.ID]})
	}
	s.page(w, r, u, "users", "Users", "users", map[string]any{"Items": items, "MinPassword": auth.MinPassword})
}

// userMessage is the page's text for a refused name or password.
func userMessage(err error) string {
	switch {
	case errors.Is(err, auth.ErrUserExists):
		return "A user with that name exists already."
	case errors.Is(err, auth.ErrBadName):
		return "The user name must not be empty, longer than 64 characters or start or end with a space."
	case errors.Is(err, auth.ErrPasswordShort):
		return "The password needs at least 8 characters."
	case errors.Is(err, auth.ErrPasswordLong):
		return "The password can have at most 72 bytes."
	case errors.Is(err, errPasswordMismatch):
		return "The two passwords differ."
	case errors.Is(err, auth.ErrNotFound):
		return "No such user."
	case errors.Is(err, auth.ErrLastAdmin):
		return "The last admin cannot be deleted."
	}
	return ""
}

// formPassword is the form's password when both fields agree.
func formPassword(r *http.Request) (string, error) {
	pw := r.PostFormValue("password")
	if pw != r.PostFormValue("password2") {
		return "", errPasswordMismatch
	}
	return pw, nil
}

func (s *Pages) adminAddUser(w http.ResponseWriter, r *http.Request, u auth.User) {
	name := r.PostFormValue("username")
	pw, err := formPassword(r)
	if err == nil {
		_, err = s.Auth.AddUser(r.Context(), name, pw, r.PostFormValue("admin") != "")
	}
	if msg := userMessage(err); msg != "" {
		s.back(w, r, "/users", msg, true)
		return
	} else if err != nil {
		s.internal(w, r, err)
		return
	}
	s.Log.Info("user added on the web page", "user", name, "by", u.Name)
	s.back(w, r, "/users", "Added “"+name+"”. They can sign in to the apps and this page now.", false)
}

func (s *Pages) adminSetPassword(w http.ResponseWriter, r *http.Request, u auth.User) {
	name := r.PostFormValue("username")
	pw, err := formPassword(r)
	var out []string
	target, devices := s.userDevices(r.Context(), name)
	if err == nil {
		out, err = s.Auth.SetPassword(r.Context(), name, pw)
	}
	if msg := userMessage(err); msg != "" {
		s.back(w, r, "/users", msg, true)
		return
	} else if err != nil {
		s.internal(w, r, err)
		return
	}
	s.Log.Info("password set on the web page", "user", name, "by", u.Name, "signedOut", len(out))
	s.forgetDevices(r.Context(), target, devices) // their tokens are gone: end leases, sockets and presence now
	if name == u.Name {
		setAdminCookie(w, r, "") // this browser's session went with the others
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	msg := "Password set for “" + name + "”. No device was signed in."
	if len(out) > 0 {
		msg = "Password set for “" + name + "”. Signed out: " + strings.Join(out, ", ") + "."
	}
	s.back(w, r, "/users", msg, false)
}

func (s *Pages) adminDeleteUser(w http.ResponseWriter, r *http.Request, u auth.User) {
	name := r.PostFormValue("username")
	if name == u.Name {
		s.back(w, r, "/users", "You cannot delete yourself here.", true)
		return
	}
	// Leases go first, while the user's queues still exist (ReleaseDevice reads them); the last admin is refused
	// before anything is touched.
	target, devices := s.userDevices(r.Context(), name)
	if target != "" && s.lastAdmin(r.Context(), target) {
		s.back(w, r, "/users", userMessage(auth.ErrLastAdmin), true)
		return
	}
	s.forgetDevices(r.Context(), target, devices)
	_, _, err := s.Auth.DeleteUser(r.Context(), name)
	if msg := userMessage(err); msg != "" {
		s.back(w, r, "/users", msg, true)
		return
	} else if err != nil {
		s.internal(w, r, err)
		return
	}
	s.Log.Info("user deleted on the web page", "user", name, "by", u.Name, "devices", len(devices))
	s.back(w, r, "/users", "Deleted “"+name+"” with their devices, ratings, plays, queues and playlists.", false)
}

// userDevices is the id of the user named name and their device ids (the web session included), or "" and none.
func (s *Pages) userDevices(ctx context.Context, name string) (string, []string) {
	users, err := s.Auth.Users(ctx)
	if err != nil {
		return "", nil
	}
	for _, x := range users {
		if x.Name != name {
			continue
		}
		ds, err := s.Auth.Devices(ctx, x.ID)
		if err != nil {
			return x.ID, nil
		}
		ids := make([]string, 0, len(ds))
		for _, d := range ds {
			ids = append(ids, d.ID)
		}
		return x.ID, ids
	}
	return "", nil
}

// lastAdmin reports whether user is the only admin.
func (s *Pages) lastAdmin(ctx context.Context, user string) bool {
	users, err := s.Auth.Users(ctx)
	if err != nil {
		return true
	}
	admins, is := 0, false
	for _, x := range users {
		if x.IsAdmin {
			admins++
			is = is || x.ID == user
		}
	}
	return is && admins <= 1
}

// forgetDevices ends the leases, connections and presence of a deleted user's devices (§3.4, §7.9.7).
func (s *Pages) forgetDevices(ctx context.Context, user string, devices []string) {
	if s.Play == nil || s.Push == nil {
		return
	}
	for _, id := range devices {
		if err := s.Play.ReleaseDevice(ctx, id); err != nil {
			s.Log.Error("release leases", "device", id, "err", err)
		}
		s.Push.Disconnect(id)
		if !devkind.IsWeb(id) {
			s.Play.SignedOut(ctx, user, id)
		}
	}
}
