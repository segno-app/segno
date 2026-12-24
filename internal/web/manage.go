package web

import (
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"segno/internal/auth"
	"segno/internal/config"
	"segno/internal/library"
	"segno/internal/media"
)

// Manage pages of the web interface: Overview with the external tools, Inbox, Trash, the
// delete confirmation, the scan detail and the login page.

var processStart = time.Now()

type toolRow struct {
	Name, Status, Use, Without string
	Detail                     string // a second, smaller line under Status (wraps)
	OK                         bool
}

func (s *Pages) toolRows() []toolRow {
	t := s.Tools
	row := func(tl media.Tool, use, without string) toolRow {
		// A short status (the version) and the details below it (where it is, or what is wrong).
		r := toolRow{Name: tl.Name, Use: use, Without: without, OK: tl.OK(), Status: tl.Version, Detail: tl.Path}
		if !r.OK {
			r.Status, r.Detail = "Missing", tl.Err
			if tl.Path != "" {
				r.Status = "Not usable"
			}
		}
		return r
	}
	rows := []toolRow{
		row(t.FFmpeg, "Transcoding for the apps, waveforms, downloads", "No transcoding, waveforms or downloads; originals only"),
		row(t.FFprobe, "Reading audio details", "Durations and formats from tags only"),
		row(t.Magick, "Cover sizes and theme colors", "Covers served as originals only, no theme colors"),
		row(t.Rsgain, "Computing ReplayGain", "Gain from file tags only"),
	}
	if rows[0].Name == "" {
		rows[0].Name, rows[1].Name, rows[2].Name, rows[3].Name = "ffmpeg", "ffprobe", "magick", "rsgain"
	}
	if !s.Config.GainEnabled() {
		rows[3].Status, rows[3].OK, rows[3].Detail = "Off", true, "gain = false in segno.toml: gain from file tags"
	}
	// One row per artwork provider: its role, and whether it works.
	for _, kind := range []struct {
		name, use, without string
		list               []config.ArtworkProvider
	}{
		{"Album", "Fetching covers for new albums", "New albums have no cover until you upload one", s.Config.Artwork.Album.Providers},
		{"Artist", "Fetching artist images", "Artists have no image until you upload one", s.Config.Artwork.Artist.Providers},
	} {
		if len(kind.list) == 0 {
			rows = append(rows, toolRow{Name: kind.name + " artwork provider", Status: "Not configured", Use: kind.use, Without: kind.without,
				Detail: "add [[artwork." + strings.ToLower(kind.name) + ".provider]] to segno.toml"})
		}
		for _, p := range kind.list {
			r := toolRow{Name: kind.name + " artwork: " + p.Builtin + " (" + p.Role + ")", Use: kind.use, Without: kind.without}
			if p.Builtin == "tracker" && os.Getenv(media.TrackerKeyEnv) == "" {
				r.Status, r.Detail = "Not set up", media.TrackerKeyEnv+" missing in /etc/segno/env"
			} else if e := s.providerError(kind.name, p.Builtin); e != "" {
				r.Status, r.Detail = "Failing", e
			} else {
				r.Status, r.OK = "Built in", true
				if p.Builtin == "tracker" {
					r.Detail = s.Config.Tracker.URL
				}
			}
			rows = append(rows, r)
		}
	}
	return rows
}

func (s *Pages) providerError(kind, name string) string {
	if s.Artwork == nil {
		return ""
	}
	return s.Artwork.ProviderError(strings.ToLower(kind), name)
}

type scanRow struct {
	ID, At, Trigger, Result, Took string
	Bad                           bool
}

type deviceRow struct {
	Name, App, Seen string
	Recent          bool
}

func (s *Pages) adminHome(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	d := map[string]any{"Version": s.Version, "Listen": s.Config.Listen, "Server": s.Config.ServerName,
		"Uptime": fmtUptime(time.Since(processStart)), "Inbox": s.Config.Inbox, "Settling": 0, "Failed": 0, "Trash": 0,
		"TrashSize": int64(0)}
	tools := s.toolRows()
	missing := 0
	for _, t := range tools {
		if !t.OK {
			missing++
		}
	}
	d["Tools"], d["Missing"], d["Available"] = tools, missing, len(tools)-missing
	t, _ := s.Cat.Totals(ctx, u.ID)
	d["Albums"], d["Tracks"], d["Artists"], d["Size"] = t.Albums, t.Tracks, t.Artists, t.SizeBytes
	// Artwork: albums and album artists with an image.
	d["WithArt"], d["ArtTotal"], d["NoArt"] = s.Cat.ArtworkCoverage(ctx)
	{
		var settling, failed int
		for _, w := range s.Inbox.Waiting() {
			if w.Failed != "" {
				failed++
			} else {
				settling++
			}
		}
		d["Settling"], d["Failed"] = settling, failed
		if t, err := s.Inbox.Trash(ctx); err == nil {
			var sz int64
			var oldest time.Time
			for _, e := range t {
				sz += e.Size
				if oldest.IsZero() || e.Expires.Before(oldest) {
					oldest = e.Expires
				}
			}
			d["Trash"], d["TrashSize"] = len(t), sz
			if !oldest.IsZero() {
				d["TrashExpires"] = oldest.Local().Format("Jan 2")
			}
		}
	}
	// Recent scans.
	if recs, err := s.Scans.List(ctx, 8); err == nil {
		var rows []scanRow
		for _, rec := range recs {
			sr := scanRow{ID: rec.ID, Trigger: map[string]string{"change": "Inbox / change", "startup": "Startup",
				"daily": "Daily check", "manual": "Manual", "watcher": "Watcher", "overflow": "Watcher overflow"}[rec.Trigger]}
			if sr.Trigger == "" {
				sr.Trigger = rec.Trigger
			}
			if rec.StartedAt != nil {
				t, _ := time.Parse("2006-01-02T15:04:05.000Z", *rec.StartedAt)
				sr.At = fmtDay(t.UnixMilli()) + " " + t.Local().Format("15:04")
				if rec.FinishedAt != nil {
					f, _ := time.Parse("2006-01-02T15:04:05.000Z", *rec.FinishedAt)
					sr.Took = fmt.Sprintf("%.1f s", f.Sub(t).Seconds())
				}
			} else {
				sr.At = rec.State
			}
			var parts []string
			for _, p := range []struct {
				n    int
				what string
			}{{rec.Added, "%d added"}, {rec.Updated, "%d changed"}, {rec.Removed, "%d removed"}, {rec.Revived, "%d back"}} {
				if p.n > 0 {
					parts = append(parts, fmt.Sprintf(p.what, p.n))
				}
			}
			if len(parts) > 0 {
				parts[len(parts)-1] += " tracks"
				if rec.Added+rec.Updated+rec.Removed+rec.Revived == 1 {
					parts[len(parts)-1] = strings.TrimSuffix(parts[len(parts)-1], "s")
				}
			}
			if len(rec.Errors) > 0 {
				parts = append(parts, fmt.Sprintf("%d errors", len(rec.Errors)))
				sr.Bad = true
			}
			if len(rec.Warnings) > 0 {
				parts = append(parts, fmt.Sprintf("%d warnings", len(rec.Warnings)))
			}
			if rec.State == "failed" {
				parts = append(parts, "failed")
				sr.Bad = true
			}
			sr.Result = strings.Join(parts, " · ")
			if sr.Result == "" {
				sr.Result = "no changes"
			}
			rows = append(rows, sr)
		}
		d["Scans"] = rows
	}
	// Devices of this user.
	var devs []deviceRow
	for _, x := range s.Cat.RecentDevices(ctx, u.ID, webDevice(u)) {
		seen := time.Since(time.UnixMilli(x.LastSeen))
		devs = append(devs, deviceRow{Name: x.Name, App: strings.TrimSpace(x.App + " " + x.AppVersion + " · " + x.Platform),
			Seen: fmtAgo(seen), Recent: seen < 15*time.Minute})
	}
	d["Devices"] = devs
	s.page(w, r, u, "overview", "Overview", "overview", d)
}

func fmtUptime(d time.Duration) string {
	h := int(d.Hours())
	switch {
	case h >= 24:
		return fmt.Sprintf("%d d %d h", h/24, h%24)
	case h >= 1:
		return fmt.Sprintf("%d h %d min", h, int(d.Minutes())%60)
	}
	return fmt.Sprintf("%d min", int(d.Minutes()))
}

func fmtAgo(d time.Duration) string {
	switch {
	case d < 2*time.Minute:
		return "now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

func (s *Pages) adminScan(w http.ResponseWriter, r *http.Request, u auth.User) {
	rec, err := s.Scans.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.page(w, r, u, "scan", "Scan "+rec.ID, "overview", rec)
}

// adminIntegrityCheck scans the halted managed library again (it is checked whole); the halt goes when nothing is missing.
func (s *Pages) adminIntegrityCheck(w http.ResponseWriter, r *http.Request, u auth.User) {
	if _, _, err := s.Scans.Request(r.Context(), library.Request{LibraryID: s.Inbox.Root.ID}, library.TriggerManual); err != nil {
		s.back(w, r, "/overview", "Scan not started: "+err.Error(), true)
		return
	}
	s.back(w, r, "/overview", "Checking the library again; reload in a moment.", false)
}

// adminIntegrityAccept is the admin's explicit "the files are lost": the halt's folders become expected changes and a scan
// removes what is missing there (never automatic).
func (s *Pages) adminIntegrityAccept(w http.ResponseWriter, r *http.Request, u auth.User) {
	n, err := library.AcceptMissing(r.Context(), s.Cat.St, s.Inbox.Root.ID, time.Now().UnixMilli())
	if err == nil {
		_, _, err = s.Scans.Request(r.Context(), library.Request{LibraryID: s.Inbox.Root.ID}, library.TriggerManual)
	}
	if err != nil {
		s.back(w, r, "/overview", "Not accepted: "+err.Error(), true)
		return
	}
	if s.Log != nil {
		s.Log.Warn("library: missing files accepted as removed by the admin", "folders", n)
	}
	s.back(w, r, "/overview", fmt.Sprintf("Removing what is missing in %d folders; reload in a moment.", n), false)
}

func (s *Pages) adminInbox(w http.ResponseWriter, r *http.Request, u auth.User) {
	imports, err := s.Cat.Imports(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	type row struct{ At, Source, AlbumID, Kind, Reason, Trash, Album string }
	var list []row
	for _, x := range imports {
		list = append(list, row{At: fmtDay(x.At) + " " + time.UnixMilli(x.At).Local().Format("15:04"), Source: x.Source, AlbumID: x.AlbumID,
			Kind: x.Kind, Reason: x.Reason, Trash: x.Trash, Album: x.Album})
	}
	s.page(w, r, u, "inbox", "Inbox", "inbox", map[string]any{"Dir": s.Config.Inbox, "Settle": s.Config.InboxSettleSeconds,
		"Waiting": s.Inbox.Waiting(), "Rows": list})
}

func (s *Pages) adminRetry(w http.ResponseWriter, r *http.Request, u auth.User) {
	s.Inbox.Retry(r.PostFormValue("dir"))
	http.Redirect(w, r, "/inbox?msg="+url.QueryEscape("Tried again at the next look (within 30 s)."), http.StatusSeeOther)
}

func (s *Pages) adminTrash(w http.ResponseWriter, r *http.Request, u auth.User) {
	list, err := s.Inbox.Trash(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	filter := r.URL.Query().Get("show")
	var shown []library.TrashEntry
	var size int64
	counts := map[string]int{}
	for _, e := range list {
		size += e.Size
		k := "replaced"
		if e.Reason == library.ImportDeleted {
			k = "deleted"
		}
		counts[k]++
		if filter == "" || filter == k {
			shown = append(shown, e)
		}
	}
	s.page(w, r, u, "trash", "Trash", "trash", map[string]any{"Rows": shown, "All": len(list),
		"Replaced": counts["replaced"], "Deleted": counts["deleted"], "Show": filter, "Size": size, "Days": library.TrashDays})
}

func (s *Pages) adminRestore(w http.ResponseWriter, r *http.Request, u auth.User) {
	msg, bad := "Restored; the version it replaced is now in the trash.", false
	if err := s.Inbox.Restore(r.Context(), r.PostFormValue("name")); err != nil {
		msg, bad = "Not restored: "+err.Error(), true
	}
	s.back(w, r, "/trash", msg, bad)
}

// adminDeleteConfirm is the confirmation page of "Delete…" (works without JavaScript).
func (s *Pages) adminDeleteConfirm(w http.ResponseWriter, r *http.Request, u auth.User) {
	al, _, err := s.Cat.Album(r.Context(), u.ID, r.PathValue("id"), false)
	if err != nil || al == nil {
		http.NotFound(w, r)
		return
	}
	dir, _ := s.Cat.AlbumFolder(r.Context(), al.ID)
	s.page(w, r, u, "delete", "Delete "+al.Name, "albums", map[string]any{"Album": al, "Dir": dir,
		"Until": time.Now().Add(library.TrashDays * 24 * time.Hour).Format("Jan 2, 2006")})
}

func (s *Pages) adminDelete(w http.ResponseWriter, r *http.Request, u auth.User) {
	id := r.PathValue("id")
	if err := s.Inbox.Delete(r.Context(), id); err != nil {
		s.back(w, r, "/albums/"+id, "Not deleted: "+err.Error(), true)
		return
	}
	http.Redirect(w, r, "/trash?msg="+url.QueryEscape("Moved to the trash. Apps remove it on their next sync."), http.StatusSeeOther)
}
