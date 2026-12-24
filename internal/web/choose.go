package web

import (
	"net/http"
	"net/url"
	"path/filepath"

	"segno/internal/auth"
)

// "Find artwork": ask every provider of the kind, show the candidates, store the one picked like an upload.

func itemPage(kind, id string) string {
	if kind == "artist" {
		return "/artists/" + url.PathEscape(id)
	}
	return "/albums/" + url.PathEscape(id)
}

func (s *Pages) adminFind(w http.ResponseWriter, r *http.Request, u auth.User) {
	kind, id := r.PostFormValue("kind"), r.PostFormValue("id")
	if s.Artwork == nil {
		s.back(w, r, itemPage(kind, id), "Artwork lookups are not running.", true)
		return
	}
	if err := s.Artwork.Find(r.Context(), kind, id); err != nil {
		s.back(w, r, itemPage(kind, id), "Cannot search: "+err.Error(), true)
		return
	}
	http.Redirect(w, r, "/artwork/choose?kind="+url.QueryEscape(kind)+"&id="+url.QueryEscape(id), http.StatusSeeOther)
}

func (s *Pages) webChoose(w http.ResponseWriter, r *http.Request, u auth.User) {
	kind, id := r.URL.Query().Get("kind"), r.URL.Query().Get("id")
	if s.Artwork == nil {
		http.NotFound(w, r)
		return
	}
	search, err := s.Artwork.LoadSearch(kind, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	name := s.Cat.Label(r.Context(), kind, id)
	if name == "" {
		name = id
	}
	if search != nil && !search.Done {
		w.Header().Set("Refresh", "3") // no JavaScript needed: the page reloads until every provider has answered
	}
	s.page(w, r, u, "choose", "Find artwork", kind+"s", map[string]any{"Kind": kind, "ID": id, "Name": name,
		"Search": search, "Back": itemPage(kind, id)})
}

func (s *Pages) adminCandidate(w http.ResponseWriter, r *http.Request, u auth.User) {
	q := r.URL.Query()
	if s.Artwork == nil {
		http.NotFound(w, r)
		return
	}
	p, err := s.Artwork.CandidatePath(q.Get("kind"), q.Get("id"), q.Get("file"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".webp": "image/webp"}[filepath.Ext(p)]
	if ct == "" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, p)
}

func (s *Pages) adminPick(w http.ResponseWriter, r *http.Request, u auth.User) {
	kind, id := r.PostFormValue("kind"), r.PostFormValue("id")
	if s.Artwork == nil {
		s.back(w, r, itemPage(kind, id), "Artwork lookups are not running.", true)
		return
	}
	if err := s.Artwork.Pick(r.Context(), kind, id, r.PostFormValue("file")); err != nil {
		s.back(w, r, itemPage(kind, id), "Not stored: "+err.Error(), true)
		return
	}
	if s.Derived != nil {
		s.Derived.Wake() // its accent
	}
	s.back(w, r, itemPage(kind, id), "Image chosen. It counts as your upload.", false)
}

func (s *Pages) adminCancelFind(w http.ResponseWriter, r *http.Request, u auth.User) {
	kind, id := r.PostFormValue("kind"), r.PostFormValue("id")
	if s.Artwork != nil {
		s.Artwork.EndSearch(kind, id)
	}
	http.Redirect(w, r, itemPage(kind, id), http.StatusSeeOther)
}
