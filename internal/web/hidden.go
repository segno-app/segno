package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/library"
)

// Hidden tracks on the admin page (contract §4.4): the album page shows hidden tracks dimmed and
// "Choose tracks…" picks which tracks the apps see; a disc's box ticks or unticks all of its tracks.
// Segno suggests nothing: which tracks are bonus tracks is the admin's choice alone.

// trackRow is one track on the album page.
type trackRow struct {
	*catalog.Song
	Hidden bool
}

// albumTrackRows returns the album's tracks with their hidden state.
func (s *Pages) albumTrackRows(ctx context.Context, user string, al *catalog.Album) ([]trackRow, error) {
	songs, hidden, err := s.Cat.AlbumTracks(ctx, user, al.ID)
	if err != nil {
		return nil, err
	}
	rows := make([]trackRow, len(songs))
	for i, so := range songs {
		rows[i] = trackRow{Song: so, Hidden: hidden[so.ID]}
	}
	return rows, nil
}

// adminAlbumTracks saves the album page's choice (do=choose): the checked "show" ids stay visible, the rest are hidden.
func (s *Pages) adminAlbumTracks(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	id := r.PathValue("id")
	page := "/albums/" + url.PathEscape(id)
	al, _, err := s.Cat.Album(ctx, u.ID, id, false)
	if err != nil || al == nil {
		http.NotFound(w, r)
		return
	}
	rows, err := s.albumTrackRows(ctx, u.ID, al)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	r.ParseForm()
	if r.PostForm.Get("do") != "choose" {
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	show := map[string]bool{}
	for _, v := range r.PostForm["show"] {
		show[v] = true
	}
	hide := map[string]bool{}
	for _, t := range rows {
		hide[t.ID] = !show[t.ID]
	}
	if err := s.Scans.Sc.SetHidden(ctx, id, hide); err != nil {
		if errors.Is(err, library.ErrAllHidden) {
			s.back(w, r, page, "Not saved: at least one track has to stay visible. To remove the whole album, delete it.", true)
			return
		}
		s.internal(w, r, err)
		return
	}
	s.kick()
	s.back(w, r, page, "Saved. Apps pick up the change on their next sync.", false)
}

// kick lets the workers that follow scan commits look for work (the album's gain is recomputed over the tracks the
// apps see).
func (s *Pages) kick() {
	if s.Scans.OnCommit != nil {
		go s.Scans.OnCommit()
	}
}
