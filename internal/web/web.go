package web

import (
	"net/http"

	"segno/internal/app"
	"segno/internal/auth"
)

// Pages is the web interface under / (ADR-09, ADR-14): server-rendered pages for library management,
// separate from the /api/v1 contract. It shares the services with the API.
type Pages struct {
	*app.Services
	// ServeCover serves a cover like GET /api/v1/covers/{id} for a signed-in browser (the API's handler).
	ServeCover func(w http.ResponseWriter, r *http.Request, user auth.User, device string)
}

// Routes registers every page and form on mux (one table). GET pages render HTML; POST forms answer with a
// redirect (back) and need the server's own origin (sameOrigin in adminPage).
func (s *Pages) Routes(mux *http.ServeMux) {
	page := func(pattern string, fn adminHandler) { mux.HandleFunc(pattern, s.adminPage(fn)) }
	admin := func(pattern string, fn adminHandler) { page(pattern, adminOnly(fn)) } // 403 for other users
	// Sign-in and assets.
	mux.HandleFunc("GET /login", s.adminLoginPage)
	mux.HandleFunc("POST /login", s.sameOrigin(s.adminLogin))
	mux.HandleFunc("GET /setup", s.adminSetupPage) // first run only (BP-AUTH-04)
	mux.HandleFunc("POST /setup", s.sameOrigin(s.adminSetup))
	mux.HandleFunc("POST /logout", s.sameOrigin(s.adminLogout))
	// The web player (ADR-17): a client of /api/v1 in the browser.
	mux.HandleFunc("GET /player/{$}", s.playerPage)
	mux.HandleFunc("GET /player/{file...}", s.playerFile)
	mux.HandleFunc("GET /static/{file}", s.webStatic)
	mux.HandleFunc("GET /favicon.ico", s.webStatic)
	page("GET /covers/{id}", func(w http.ResponseWriter, r *http.Request, u auth.User) {
		s.ServeCover(w, r, u, webDevice(u)) // the browser sends the cookie, not a bearer token
	})
	// Library: albums (the landing page), artists, one album or artist.
	page("GET /{$}", s.webAlbums)
	page("GET /artists", s.webArtists)
	page("GET /artists/{id}", s.webArtist)
	page("GET /albums/{id}", s.webAlbum)
	page("GET /albums/{id}/download", s.adminAlbumDownload)
	admin("GET /albums/{id}/delete", s.adminDeleteConfirm)
	admin("POST /albums/{id}/delete", s.adminDelete)
	admin("POST /albums/{id}/tracks", s.adminAlbumTracks)
	page("GET /stats", s.webStats)
	// Artwork.
	admin("POST /artwork/refetch", s.adminRefetch)
	admin("POST /artwork/upload", s.adminUpload)
	admin("POST /artwork/find", s.adminFind)
	admin("GET /artwork/choose", s.webChoose)
	admin("GET /artwork/candidate", s.adminCandidate)
	admin("POST /artwork/pick", s.adminPick)
	admin("POST /artwork/cancel", s.adminCancelFind)
	// Managing the library: overview, inbox, trash, scans and the integrity check.
	admin("GET /overview", s.adminHome)
	admin("GET /inbox", s.adminInbox)
	admin("POST /inbox/retry", s.adminRetry)
	admin("GET /trash", s.adminTrash)
	admin("POST /trash/restore", s.adminRestore)
	admin("GET /scans/{id}", s.adminScan)
	admin("POST /integrity/check", s.adminIntegrityCheck)
	admin("POST /integrity/accept", s.adminIntegrityAccept)
	// Playback settings and devices: end-of-queue behaviour, device tokens, list, revoke (a user their own, an admin anyone's).
	page("POST /settings/end-of-queue", s.endOfQueue)
	page("GET /devices", s.webDevices)
	page("POST /devices/new", s.adminIssueToken)
	page("POST /devices/revoke", s.adminRevokeDevice)
	page("POST /devices/rename", s.adminRenameDevice)
	// Users (admins): add, set a password, delete.
	admin("GET /users", s.webUsers)
	admin("POST /users/new", s.adminAddUser)
	admin("POST /users/password", s.adminSetPassword)
	admin("POST /users/delete", s.adminDeleteUser)
}

// internal logs err and answers 500.
func (s *Pages) internal(w http.ResponseWriter, r *http.Request, err error) {
	if s.Log != nil {
		s.Log.Error("request", "path", r.URL.Path, "err", err)
	}
	http.Error(w, "Internal error", http.StatusInternalServerError)
}
