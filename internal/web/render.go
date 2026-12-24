package web

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/library"
	"segno/internal/media"
)

// The web page: server-rendered HTML with one stylesheet and a little
// JavaScript for conveniences (drag and drop, the image viewer, "/" for search); every action also works as a plain
// form (ADR-09). Templates and assets are embedded in the binary.

//go:embed pages/*.html static/*
var webFS embed.FS

// pageData is what every page template gets: the layout's needs plus the page's own data in D.
type pageData struct {
	Title, Active, User, Server, Q, Msg string
	Bad, Admin                          bool // Admin: the signed-in user manages the library (adminOnly pages and forms)
	Badges                              badges
	Live                                liveNav         // whether something plays (nav glyph, the album page's playing row)
	Halted                              []library.Issue // the managed library is missing files (top of every page)
	D                                   any
}

type badges struct{ Inbox, Trash, Degraded int }

var webFuncs = template.FuncMap{
	"starsOn":  func(n int) string { return strings.Repeat("★", min(max(n, 0), 5)) },
	"starsOff": func(n int) string { return strings.Repeat("★", 5-min(max(n, 0), 5)) },
	"dur":      fmtDur,
	"hours":    fmtHours,
	"hm":       fmtHM, // "42m", "1h 9m": blocks, discs, queues (ADR-14)
	"rowCtx":   rowCtx,
	"soloCtx":  soloCtx,
	"initial": func(s string) string {
		for _, r := range s {
			return strings.ToUpper(string(r))
		}
		return "?"
	},
	"initials": initials,
	"bytes":    fmtBytes,
	"day":      fmtDay,
	"cardMeta": cardMeta,
	"accent":   accentHex,
	// artMenu is the data of the picture menu on the album and artist pages.
	"artMenu": func(kind, id, name string, cover *catalog.Cover, size int, info, accent, back string, admin bool) map[string]any {
		m := map[string]any{"Kind": kind, "ID": id, "Name": name, "Size": size, "Info": info, "Accent": accent, "Back": back,
			"Admin": admin} // the menu changes the picture: admins only
		if cover != nil {
			m["CoverID"] = cover.ID
		}
		return m
	},
	"deref": func(p any) any {
		switch v := p.(type) {
		case *int:
			if v != nil {
				return *v
			}
		case *string:
			if v != nil {
				return *v
			}
		}
		return ""
	},
	"pct": func(n, of int) int {
		if of <= 0 {
			return 0
		}
		return n * 100 / of
	},
	"add": func(a, b int) int { return a + b },
	"pct64": func(n, of int64) int64 {
		if of <= 0 {
			return 0
		}
		return min(100, n*100/of)
	},
	"round": func(f float64) int { return int(f + 0.5) },
	"asset": assetURL,
	"title": func(s string) string {
		if s == "" {
			return s
		}
		return strings.ToUpper(s[:1]) + s[1:]
	},
	"daysLeft": func(t time.Time) int { return max(0, int(time.Until(t).Hours()/24+0.99)) },
	"leftPct": func(t time.Time) int {
		return min(100, max(0, int(100*time.Until(t).Hours()/(30*24))))
	},
	"year": func(a *catalog.Album) string {
		if y := yearOf(a); y != 9999 {
			return strconv.Itoa(y)
		}
		return ""
	},
	// Bound per server in page() (renditions need ImageMagick).
	"coverURL": func(string, int) string { return "" },
	// deviceIcon is the small icon next to a device name, by the device's kind.
	"deviceIcon": deviceIcon,
}

var webPages = map[string]*template.Template{}

func init() {
	base := template.Must(template.New("").Funcs(webFuncs).ParseFS(webFS, "pages/layout.html"))
	names, _ := fs.Glob(webFS, "pages/*.html")
	for _, n := range names {
		name := strings.TrimSuffix(path.Base(n), ".html")
		if name == "layout" {
			continue
		}
		webPages[name] = template.Must(template.Must(base.Clone()).ParseFS(webFS, n))
	}
}

// coverURL is filled per server (renditions only with ImageMagick); the template func is bound in page(). Size 0 is
// the original (the image viewer); other sizes are written as the offered size the server would serve for them.
func (s *Pages) coverURL(id string, size int) string {
	if s.Covers == nil || size <= 0 {
		return "/covers/" + id + "?size=original"
	}
	return fmt.Sprintf("/covers/%s?size=%d", id, media.SnapCoverSize(size))
}

// page renders a page template inside the layout.
func (s *Pages) page(w http.ResponseWriter, r *http.Request, u auth.User, name, title, active string, d any) {
	t, ok := webPages[name]
	if !ok {
		http.Error(w, "no page "+name, http.StatusInternalServerError)
		return
	}
	t, err := t.Clone()
	if err == nil {
		t = t.Funcs(template.FuncMap{"coverURL": s.coverURL})
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	pd := pageData{Title: title, Active: active, User: u.Name, Admin: u.IsAdmin, Server: s.Config.ServerName, Q: r.URL.Query().Get("q"),
		Msg: r.URL.Query().Get("msg"), Bad: r.URL.Query().Get("bad") != "", Live: s.liveNav(r, u), D: d}
	if u.IsAdmin { // the inbox, trash, problems and a halted library are the admin's to see and fix
		pd.Badges = s.badges(r.Context())
		pd.Halted = library.Halted(r.Context(), s.Cat.St, s.Inbox.Root.ID)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	pageSecurity(w, r)
	w.Header().Set("Cache-Control", "no-store")
	if err := t.ExecuteTemplate(w, name+".html", pd); err != nil {
		s.Log.Error("web page", "page", name, "err", err)
	}
}

func (s *Pages) badges(ctx context.Context) badges {
	var b badges
	b.Inbox = len(s.Inbox.Waiting())
	if t, err := s.Inbox.Trash(ctx); err == nil {
		b.Trash = len(t)
	}
	b.Degraded = len(s.Degraded())
	return b
}

// webStatic serves the stylesheet, script and icon (no login: nothing private in them).
// assetURL names a static file with a hash of its content, so a browser that cached the old one for an hour
// (Cache-Control below) loads the new one right after an update.
func assetURL(name string) string {
	data, _ := webFS.ReadFile("static/" + name)
	return fmt.Sprintf("/static/%s?v=%x", name, crc32.ChecksumIEEE(data))
}

func (s *Pages) webStatic(w http.ResponseWriter, r *http.Request) {
	name := path.Base(r.PathValue("file"))
	if r.URL.Path == "/favicon.ico" {
		name = "favicon.ico" // browsers ask the root for it
	}
	data, err := webFS.ReadFile("static/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	ct := map[string]string{".css": "text/css; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".svg": "image/svg+xml", ".png": "image/png", ".ico": "image/x-icon",
		".woff2": "font/woff2", ".txt": "text/plain; charset=utf-8"}[path.Ext(name)]
	if ct == "" {
		ct = "application/octet-stream"
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.Write(data)
}

func fmtDur(ms int64) string {
	s := ms / 1000
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

func fmtHours(ms int64) string {
	m := ms / 60000
	if m < 60 {
		return fmt.Sprintf("%d min", m)
	}
	return fmt.Sprintf("%d h %d min", m/60, m%60)
}

func fmtBytes(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.0f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d B", n)
}

// fmtDay: "today", "yesterday", "Nov 9" this year, else "Nov 9, 2024". Takes a contract timestamp or Unix ms.
func fmtDay(v any) string {
	var t time.Time
	switch x := v.(type) {
	case string:
		p, err := time.Parse("2006-01-02T15:04:05.000Z", x)
		if err != nil {
			return x
		}
		t = p
	case *string:
		if x == nil {
			return "never"
		}
		return fmtDay(*x)
	case int64:
		t = time.UnixMilli(x)
	default:
		return ""
	}
	t = t.Local()
	now := time.Now()
	y, m, d := now.Date()
	today := time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	switch {
	case !t.Before(today):
		return "today"
	case !t.Before(today.AddDate(0, 0, -1)):
		return "yesterday"
	case t.Year() == now.Year():
		return t.Format("Jan 2")
	}
	return t.Format("Jan 2, 2006")
}

func initials(name string) string {
	var out []rune
	for _, w := range strings.Fields(name) {
		for _, r := range w {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				out = append(out, unicode.ToUpper(r))
				break
			}
		}
		if len(out) == 2 {
			break
		}
	}
	if len(out) == 0 {
		return "?"
	}
	return string(out)
}

// cardMeta is an album card's small line: "2019 · CD · today".
func cardMeta(a *catalog.Album) string {
	var parts []string
	if a.Year != nil {
		parts = append(parts, fmt.Sprint(*a.Year))
	}
	if a.Media != nil {
		parts = append(parts, *a.Media)
	}
	for _, t := range a.ReleaseTypes {
		if t != "album" {
			parts = append(parts, releaseTypeLabel(t, false))
		}
	}
	parts = append(parts, fmtDay(a.CreatedAt))
	return strings.Join(parts, " · ")
}

// accentHex is the colour of an Accent JSON (§6.7), "" without one.
func accentHex(raw json.RawMessage) string {
	var a struct {
		Color string `json:"color"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &a) != nil || !strings.HasPrefix(a.Color, "#") || len(a.Color) != 7 {
		return ""
	}
	return a.Color
}

var releaseLabels = map[string][2]string{
	"album": {"Album", "Albums"}, "ep": {"EP", "EPs"}, "single": {"Single", "Singles"}, "live": {"Live", "Live"},
	"compilation": {"Compilation", "Compilations"}, "soundtrack": {"Soundtrack", "Soundtracks"}, "remix": {"Remix", "Remixes"},
	"anthology": {"Anthology", "Anthologies"}, "bootleg": {"Bootleg", "Bootlegs"}, "demo": {"Demo", "Demos"},
	"mixtape": {"Mixtape", "Mixtapes"}, "interview": {"Interview", "Interviews"},
	"concert recording": {"Concert recording", "Concert recordings"}, "dj mix": {"DJ mix", "DJ mixes"},
	"unknown": {"Other", "Other"},
}

func releaseTypeLabel(t string, plural bool) string {
	if l, ok := releaseLabels[t]; ok {
		if plural {
			return l[1]
		}
		return l[0]
	}
	if t == "" {
		return "Other"
	}
	return strings.ToUpper(t[:1]) + t[1:]
}

// kindIcons are the device icons by kind (internal/devkind); live.js has the same set.
var kindIcons = map[string]string{
	"phone":   `<rect x="7" y="2.5" width="10" height="19" rx="2"/><path d="M11 18.5h2"/>`,
	"tablet":  `<rect x="4.5" y="3" width="15" height="18" rx="2"/><path d="M11 18h2"/>`,
	"laptop":  `<rect x="4" y="5" width="16" height="11" rx="1.5"/><path d="M2 19h20"/>`,
	"desktop": `<rect x="3" y="4" width="18" height="12" rx="1.5"/><path d="M8 20h8M12 16v4"/>`,
	"car":     `<path d="M3.5 16.5v-3.2l2.1-5A2 2 0 0 1 7.4 7h9.2a2 2 0 0 1 1.8 1.3l2.1 5v3.2z"/><path d="M3.5 13.3h17"/><circle cx="7.5" cy="16.5" r="1.6"/><circle cx="16.5" cy="16.5" r="1.6"/>`,
	"web":     `<circle cx="12" cy="12" r="9"/><path d="M3 12h18M12 3a14 14 0 0 1 0 18M12 3a14 14 0 0 0 0 18"/>`,
	"other":   `<rect x="5" y="5" width="14" height="14" rx="3"/><circle cx="12" cy="12" r="1.5"/>`,
}

// deviceIcon is the small icon next to a device name: the device's kind, decided by Segno (§7.9.17).
func deviceIcon(kind string) template.HTML {
	paths, ok := kindIcons[kind]
	if !ok {
		kind, paths = "other", kindIcons["other"]
	}
	return template.HTML(`<svg class="devicon" width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" ` +
		`stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" role="img" aria-label="` + kind + `">` + paths + `</svg>`)
}
