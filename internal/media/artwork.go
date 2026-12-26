package media

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// Artwork is external to the scan (REQ-ART-01): the scan reads only music, and every album cover and artist image
// comes from the configured providers (built in, builtins.go and tracker.go; artist images are never read from the
// music folders). Segno decides when to ask, stores and serves the answer, and keeps admin uploads, which win
// (REQ-ART-04). Requests carry everything Segno knows (REQ-ART-02): names, year, the sidecar ids both ways and the
// folders (read-only, REQ-FS-01).
//
// When: an album once, when it is new (a changed album keeps its artwork; the admin page replaces it); an album artist
// once (not Various Artists). "none" and errors are final until a re-fetch on the admin page. One request at a time, with
// a pause after each. Without a configured provider the item is "skipped" and asked once one is configured.

// Provider is one configured built-in provider. Every main provider is asked and the best image
// wins (ArtQuality.Score); fallbacks are asked only when no main delivered a usable image. Pause, when set, replaces
// the worker's Pause after its requests (0 for a provider that only reads local files).
type Provider struct {
	Name     string
	Source   ArtSource
	Fallback bool
	Pause    *time.Duration
}

// ArtSource is a provider (local, deezer, itunes, tracker; built in only): it returns the image bytes,
// nil when it has none.
type ArtSource interface {
	Fetch(ctx context.Context, req ArtRequest) ([]byte, error)
	Problem() string // "" when it can work
}

// ArtRequest is what a provider gets: everything Segno knows about the album or the artist. The JSON names only show in
// test logs.
type ArtRequest struct {
	Kind string `json:"kind"` // "album" or "artist"
	// Albums.
	Artist    string   `json:"artist,omitempty"`    // the display album artist
	Album     string   `json:"album,omitempty"`     // the album name
	Year      int      `json:"year,omitempty"`      // 0 = unknown
	AlbumID   string   `json:"albumId,omitempty"`   // the id from the sidecar (album.id)
	Live      bool     `json:"live,omitempty"`      // the album's release types include live (web sources then also take live editions)
	ArtistIDs []string `json:"artistIds,omitempty"` // the sidecar ids of the album artists (credits.artists[].id)
	Path      string   `json:"path,omitempty"`      // the album folder, read-only (REQ-FS-01)
	// Artists.
	Name       string   `json:"name,omitempty"`       // the display name
	Aliases    []string `json:"aliases,omitempty"`    // other spellings its albums use
	MBArtistID string   `json:"mbArtistId,omitempty"` // MusicBrainz artist id
	ArtistID   string   `json:"artistId,omitempty"`   // the id from a sidecar (credits.artists[].id)
	Albums     []string `json:"albums,omitempty"`     // its albums (as album artist)
	AlbumIDs   []string `json:"albumIds,omitempty"`   // the sidecar album ids, in the order of Albums ("" where none)
}

// key identifies the provider for ProvidersChanged.
func (p Provider) key() string { return "builtin:" + p.Name }

// Providers are the configured providers per kind; none = nothing configured for that kind.
type Providers struct {
	Album, Artist []Provider
}

func (p Providers) of(kind string) []Provider {
	if kind == "artist" {
		return p.Artist
	}
	return p.Album
}

// Artwork timings (constants, REQ-OPS-01).
const (
	ProviderTimeout = 30 * time.Second
	providerPause   = 2 * time.Second
)

// Artwork runs the requests.
type Artwork struct {
	St        *store.Store
	DataDir   string
	Root      string // the library root (one, Segno's own)
	Providers Providers
	Log       *slog.Logger
	Now       func() time.Time
	Pause     time.Duration // after each provider run; providerPause unless set (tests)
	Magick    string        // ImageMagick for scoring candidates; "" = the first image found wins
	OnChange  func()        // after a decision (the accent worker)

	mu       sync.Mutex
	wk       waker
	searches map[string]context.CancelFunc // running "Find artwork" searches by directory
	failing  map[string]string             // "kind provider" -> its last error, until it answers again (admin page)
}

// NewArtwork returns the worker; call Run.
func NewArtwork(st *store.Store, dataDir string, root string, p Providers, log *slog.Logger) *Artwork {
	return &Artwork{St: st, DataDir: dataDir, Root: root, Providers: p, Log: log, Now: time.Now,
		Pause: providerPause}
}

// Wake makes the worker look now (a scan commit, a re-fetch).
func (w *Artwork) Wake() { w.wk.Wake() }

// Run looks for work until ctx ends: one album or artist at a time; with nothing to ask, it scores one stored image
// that has no score yet (the "Low quality" view).
func (w *Artwork) Run(ctx context.Context) {
	go loop(ctx, &w.wk, "artwork", w.Log, workerIdle, workerBackoff, func(ctx context.Context) (bool, error) {
		did, err := w.Once(ctx)
		if err != nil {
			return false, err
		}
		if did {
			if w.OnChange != nil {
				w.OnChange()
			}
			return true, nil
		}
		return w.ScoreOnce(ctx)
	})
}

// SetUpload stores the admin's replacement image for an album or artist (it wins over everything); data nil removes it.
func (w *Artwork) SetUpload(ctx context.Context, kind, id string, data []byte) error {
	var c library.Cover
	var err error
	if data != nil {
		if c, err = library.StoreCover(w.DataDir, data); err != nil {
			return err
		}
	}
	table := "albums"
	if kind == "artist" {
		table = "artists"
	}
	return w.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var old sql.NullString
		if err := tx.QueryRow("SELECT upload_cover_id FROM "+table+" WHERE id = ? AND removed_at IS NULL", id).Scan(&old); err != nil {
			return err
		}
		var up any
		var nextID string
		if data != nil {
			if err := insertCover(tx, c, w.Now()); err != nil {
				return err
			}
			up = c.ID
			nextID = c.ID
		}
		res, err := tx.Exec("UPDATE "+table+" SET upload_cover_id = ? WHERE id = ? AND removed_at IS NULL", up, id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
		if old.String != "" && old.String != nextID {
			w.touchOld(tx, old.String)
		}
		if kind == "artist" {
			_, err := tx.Exec("UPDATE artists SET changed_seq = ? WHERE id = ?", tx.NextSeq(), id)
			return err
		}
		return bumpAlbum(tx, id)
	})
}

// Refetch is the admin page's re-fetch of one album or artist ("none", errors, anything).
func (w *Artwork) Refetch(ctx context.Context, kind, id string) error {
	q := "UPDATE albums SET art_state = NULL WHERE id = ?"
	if kind == "artist" {
		q = "UPDATE artists SET art_state = NULL WHERE id = ?"
	}
	res, err := w.St.W.ExecContext(ctx, q, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	w.Wake()
	return nil
}

// Problems reports what keeps the providers from working, for the start log and the admin page: a kind without a
// configured provider, or a source that cannot work (the tracker without its key).
func (p Providers) Problems() []string {
	var out []string
	for _, kind := range []string{"album", "artist"} {
		list := p.of(kind)
		if len(list) == 0 {
			out = append(out, "no "+kind+" artwork provider configured ([[artwork."+kind+".provider]])")
		}
		for _, pr := range list {
			if pr.Source == nil {
				out = append(out, kind+" artwork provider "+pr.Name+": no source")
			} else if e := pr.Source.Problem(); e != "" {
				out = append(out, kind+" artwork provider "+pr.Name+": "+e)
			}
		}
	}
	return out
}

// noteProvider records a provider's last error (nil: it answered, the error is cleared). Both the worker and "Find
// artwork" report here, so any later answer clears a stale error (a search success included).
func (w *Artwork) noteProvider(kind, name string, err error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	key := kind + " artwork provider " + name
	if err == nil {
		delete(w.failing, key)
		return
	}
	if w.failing == nil {
		w.failing = map[string]string{}
	}
	msg := err.Error()
	if len(msg) > 300 { // a web answer quoted in an error can be long
		msg = strings.ToValidUTF8(msg[:300], "") + "…"
	}
	w.failing[key] = msg
}

// ProviderError is one provider's last error since the start ("" when its last run answered or it has not run).
func (w *Artwork) ProviderError(kind, name string) string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.failing[kind+" artwork provider "+name]
}

// ProviderErrors are the providers whose last run failed, with the error (e.g. "tracker artist 1: HTTP 503
// from …"), for "Degraded" on the admin page. Since the start; cleared when the provider answers again.
func (w *Artwork) ProviderErrors() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make([]string, 0, len(w.failing))
	for k, e := range w.failing {
		out = append(out, k+" failed: "+e)
	}
	sort.Strings(out)
	return out
}

// Once decides one album or one artist, if any is pending, and reports whether it found one.
func (w *Artwork) Once(ctx context.Context) (bool, error) {
	if did, err := w.album(ctx); did || err != nil {
		return did, err
	}
	return w.artist(ctx)
}

// candidate is a provider's image, checked but not stored yet.
type candidate struct {
	cover  library.Cover
	data   []byte
	source string     // the provider's name
	q      ArtQuality // zero without ImageMagick
	score  float64
	scored bool // q was measured (stored with the image)
}

// ProvidersChanged runs at start: when the configured providers of a kind differ from the last run, the "skipped"
// albums or artists of that kind are asked once. "none" and errors stay final.
func (w *Artwork) ProvidersChanged(ctx context.Context) error {
	for _, k := range []struct {
		kind string
		list []Provider
		q    string
	}{
		{"album", w.Providers.Album, "UPDATE albums SET art_state = NULL WHERE art_state = 'skipped'"},
		{"artist", w.Providers.Artist, "UPDATE artists SET art_state = NULL WHERE art_state = 'skipped'"},
	} {
		var parts []string
		for _, pr := range k.list {
			parts = append(parts, pr.key())
		}
		now := strings.Join(parts, "\x01")
		was, err := w.St.Meta(ctx, "art_provider_"+k.kind)
		if err != nil {
			return err
		}
		if was == now {
			continue
		}
		if now != "" {
			if _, err := w.St.W.ExecContext(ctx, k.q); err != nil {
				return err
			}
		}
		if err := w.St.SetMeta(ctx, "art_provider_"+k.kind, now); err != nil {
			return err
		}
	}
	return nil
}

// touchOld starts the grace period of a cover the album or artist stops showing (BP-COV-05), as the scanner does.
func (w *Artwork) touchOld(tx *store.Tx, id string) {
	var ext string
	if id == "" || tx.QueryRow("SELECT ext FROM covers WHERE id = ?", id).Scan(&ext) != nil {
		return
	}
	now := time.Now()
	os.Chtimes(library.CoverPath(w.DataDir, id, ext), now, now)
}

// ask runs the kind's providers for one request (ADR-08): every main provider, then, when no main delivered a usable
// image, the fallbacks. Each image is scored; placeholders count as nothing; the best one is returned with the state to
// record: "found", "none" (every provider answered none), "error" (no image and at least one provider failed) or
// "skipped" (no provider configured).
func (w *Artwork) ask(ctx context.Context, kind, id string, req ArtRequest) (*candidate, string, error) {
	list := w.Providers.of(kind)
	if len(list) == 0 {
		return nil, "skipped", nil
	}
	var best *candidate
	failed := false
	for _, fallback := range []bool{false, true} {
		for _, pr := range list {
			if pr.Fallback != fallback {
				continue
			}
			c, err := w.try(ctx, pr, kind, id, req)
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			if err != nil {
				failed = true
				continue
			}
			if c != nil && (best == nil || c.score > best.score ||
				c.score == best.score && min(c.cover.Width, c.cover.Height) > min(best.cover.Width, best.cover.Height)) {
				best = c
			}
		}
		if best != nil {
			break
		}
	}
	switch {
	case best != nil:
	case failed:
		return nil, "error", nil
	default:
		return nil, "none", nil
	}
	if _, err := library.StoreCover(w.DataDir, best.data); err != nil {
		return nil, "", err
	}
	return best, "found", nil
}

// sourceOf is the provider name to record: the winner's; "" when nothing was found; nil (keep) on an error or skip.
func sourceOf(c *candidate, state string) any {
	switch state {
	case "found":
		return c.source
	case "none":
		return ""
	}
	return nil
}

// try asks one provider and scores its image; nil without a usable image (none, or a placeholder).
func (w *Artwork) try(ctx context.Context, pr Provider, kind, id string, req ArtRequest) (*candidate, error) {
	pause := w.Pause
	if pr.Pause != nil {
		pause = *pr.Pause
	}
	if w.Log != nil {
		w.Log.Debug("artwork ask", "provider", pr.Name, "kind", kind, "id", id) // SEGNO_LOG_LEVEL=debug: every lookup
	}
	c, err := w.run(ctx, pr, req, pause)
	if ctx.Err() == nil {
		w.noteProvider(kind, pr.Name, err)
	}
	if err != nil {
		if w.Log != nil && ctx.Err() == nil {
			w.Log.Warn("artwork provider", "provider", pr.Name, "kind", kind, "id", id, "err", err)
		}
		return nil, err
	}
	if c == nil {
		return nil, nil
	}
	c.source, c.score = pr.Name, ArtQuality{W: c.cover.Width, H: c.cover.Height}.Score()
	// Very long strips and huge images are not measured (a 32000x1000 PNG costs 515 MB); the aspect term
	// ranks a strip last anyway.
	big := c.cover.Width*c.cover.Height > 40_000_000 || max(c.cover.Width, c.cover.Height) > 3*min(c.cover.Width, c.cover.Height)
	if w.Magick != "" && !big {
		q, err := w.assess(ctx, c.data)
		if err != nil {
			if w.Log != nil {
				w.Log.Warn("artwork score", "provider", pr.Name, "id", id, "err", err)
			}
		} else {
			if kind != "artist" {
				q.Placeholder = false // the placeholder test is calibrated for artist images only
			} else {
				q.Border = "" // the border test is calibrated for album covers only (BP-COV-06)
			}
			c.q, c.score, c.scored = q, q.Score(), true
			if q.Placeholder {
				if w.Log != nil {
					w.Log.Info("artwork placeholder dropped", "provider", pr.Name, "kind", kind, "id", id)
				}
				return nil, nil
			}
		}
	}
	return c, nil
}

// assess scores image bytes (written to a temporary file for ImageMagick).
func (w *Artwork) assess(ctx context.Context, data []byte) (ArtQuality, error) {
	dir := filepath.Join(w.DataDir, "artwork", "incoming")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return ArtQuality{}, err
	}
	f, err := os.CreateTemp(dir, "score-*")
	if err != nil {
		return ArtQuality{}, err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return ArtQuality{}, err
	}
	f.Close()
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return AssessArt(ctx, w.Magick, f.Name())
}

func (w *Artwork) album(ctx context.Context) (bool, error) {
	ids, err := w.strings(ctx, "SELECT a.id FROM albums a WHERE a.removed_at IS NULL AND a.art_state IS NULL "+
		"ORDER BY a.created_at DESC, a.id")
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		req, ok, err := w.albumRequest(ctx, id)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		c, state, err := w.ask(ctx, "album", id, req)
		if err != nil {
			return true, err
		}
		return true, w.recordAlbum(ctx, id, c, state)
	}
	return false, nil
}

// albumRequest is what the album providers get; ok = false while the album's folder is missing (moved since the scan:
// nothing is asked, so the answer is not a final error).
func (w *Artwork) albumRequest(ctx context.Context, id string) (ArtRequest, bool, error) {
	var name, artist, dir, extID string
	var year, live sql.NullInt64
	if err := w.St.R.QueryRowContext(ctx, "SELECT a.name, json_extract(a.doc, '$.artistName'), a.dir, a.year, a.ext_id, "+
		"EXISTS (SELECT 1 FROM json_each(a.doc, '$.releaseTypes') WHERE value = 'live') "+
		"FROM albums a WHERE a.id = ?", id).Scan(&name, &artist, &dir, &year, &extID, &live); err != nil {
		return ArtRequest{}, false, err
	}
	req := ArtRequest{Kind: "album", Artist: artist, Album: name, Year: int(year.Int64), AlbumID: extID,
		Live: live.Int64 == 1}
	p := filepath.Join(w.Root, filepath.FromSlash(dir)) // read-only (REQ-FS-01)
	if _, err := os.Stat(p); err != nil {
		return ArtRequest{}, false, nil // the folder is missing: nothing is asked (no final error)
	}
	req.Path = p
	if ids, err := w.strings(ctx, "SELECT ar.ext_id FROM album_artists aa JOIN artists ar ON ar.id = aa.artist_id "+
		"WHERE aa.album_id = ? AND aa.role = 1 AND ar.ext_id != '' ORDER BY aa.pos", id); err == nil && len(ids) > 0 {
		req.ArtistIDs = ids
	}
	return req, true, nil
}

func (w *Artwork) recordAlbum(ctx context.Context, id string, c *candidate, state string) error {
	return w.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var old sql.NullString
		tx.QueryRow("SELECT art_cover_id FROM albums WHERE id = ?", id).Scan(&old)
		art := old.String // an error or "skipped" keeps what the album had
		switch state {
		case "found":
			if err := insertCover(tx, c.cover, w.Now()); err != nil {
				return err
			}
			if c.scored { // else the background pass scores it
				if err := storeQuality(tx, c.cover.ID, c.q, true, w.scoreFor()); err != nil {
					return err
				}
			}
			art = c.cover.ID
		case "none":
			art = ""
		}
		// art_state IS NULL: the import (server stopped) or an upload-less state set meanwhile is not overwritten; a
		// re-fetch made during the request is answered by it.
		res, err := tx.Exec("UPDATE albums SET art_cover_id = nullif(?, ''), art_state = ?, art_source = coalesce(?, art_source) "+
			"WHERE id = ? AND art_state IS NULL", art, state, sourceOf(c, state), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return nil
		}
		if old.String != art {
			w.touchOld(tx, old.String)
			return bumpAlbum(tx, id) // its songs and playlists show the album cover too
		}
		return nil
	})
}

// bumpAlbum puts an album whose served cover changed into the feed with its songs and the playlists that show it.
func bumpAlbum(tx *store.Tx, id string) error {
	if _, err := tx.Exec("UPDATE albums SET changed_seq = ? WHERE id = ?", tx.NextSeq(), id); err != nil {
		return err
	}
	for _, q := range []struct{ table, query string }{
		{"songs", "SELECT id FROM songs WHERE album_id = ? AND removed_at IS NULL"},
		{"playlists", "SELECT DISTINCT p.id FROM playlists p JOIN playlist_songs ps ON ps.playlist_id = p.id " +
			"JOIN songs s ON s.id = ps.song_id WHERE s.album_id = ? AND p.cover_id IS NULL AND p.removed_at IS NULL"},
	} {
		rows, err := tx.Query(q.query, id)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, s)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range ids {
			if _, err := tx.Exec("UPDATE "+q.table+" SET changed_seq = ? WHERE id = ?", tx.NextSeq(), x); err != nil {
				return err
			}
		}
	}
	return nil
}

func insertCover(tx *store.Tx, c library.Cover, now time.Time) error {
	_, err := tx.Exec("INSERT INTO covers(id, ext, mime, width, height, created_at) VALUES(?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING",
		c.ID, c.Ext, c.MIME, c.Width, c.Height, now.UnixMilli())
	return err
}

func (w *Artwork) strings(ctx context.Context, q string, args ...any) ([]string, error) {
	rows, err := w.St.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// ArtistArtWanted is the SQL condition (alias ar) of the artists whose image is ever looked up: not Various Artists
// (REQ-ART-03). The worker and the Artwork page share it, so the page never shows one as pending forever.
const ArtistArtWanted = "ar.key != 'various artists'"

// PendingArtists is the SQL condition (alias ar) of the artists the worker asks for: album artists, ArtistArtWanted,
// not asked yet.
const PendingArtists = "ar.removed_at IS NULL AND ar.art_state IS NULL AND " + ArtistArtWanted + " AND EXISTS " +
	"(SELECT 1 FROM album_artists aa JOIN albums a ON a.id = aa.album_id WHERE aa.artist_id = ar.id AND aa.role = 1 " +
	"AND a.removed_at IS NULL)"

func (w *Artwork) artist(ctx context.Context) (bool, error) {
	var id string
	err := w.St.R.QueryRowContext(ctx, "SELECT ar.id FROM artists ar WHERE "+PendingArtists+
		" ORDER BY (SELECT max(a.created_at) FROM album_artists aa JOIN albums a ON a.id = aa.album_id WHERE aa.artist_id = ar.id) DESC, "+
		"ar.id LIMIT 1").Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	req, err := w.artistRequest(ctx, id)
	if err != nil {
		return false, err
	}
	c, state, err := w.ask(ctx, "artist", id, req)
	if err != nil {
		return true, err
	}
	return true, w.recordArtist(ctx, id, c, state)
}

// artistRequest is what the artist providers get.
func (w *Artwork) artistRequest(ctx context.Context, id string) (ArtRequest, error) {
	var name, mbid, extID string
	if err := w.St.R.QueryRowContext(ctx, "SELECT name, mbid, ext_id FROM artists WHERE id = ?", id).Scan(&name, &mbid, &extID); err != nil {
		return ArtRequest{}, err
	}
	// The artist's albums (as album artist): names and the sidecar album ids, in one order. Artist images never come
	// from the music folders (REQ-ART-03), so no paths.
	rows, err := w.St.R.QueryContext(ctx, "SELECT a.name, a.ext_id FROM album_artists aa "+
		"JOIN albums a ON a.id = aa.album_id WHERE aa.artist_id = ? AND aa.role = 1 AND a.removed_at IS NULL "+
		"ORDER BY a.library_id, a.dir", id)
	if err != nil {
		return ArtRequest{}, err
	}
	albums, albumIDs := []string{}, []string{}
	hasID := false
	for rows.Next() {
		var an, ext string
		if err := rows.Scan(&an, &ext); err != nil {
			rows.Close()
			return ArtRequest{}, err
		}
		albums, albumIDs = append(albums, an), append(albumIDs, ext)
		hasID = hasID || ext != ""
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return ArtRequest{}, err
	}
	req := ArtRequest{Kind: "artist", Name: name, Albums: albums, MBArtistID: mbid, ArtistID: extID}
	if hasID {
		req.AlbumIDs = albumIDs
	}
	// Other spellings its albums use (one id, several names: "ATARASHII GAKKO!", "Atarashii Gakkou no Leaders"), so a
	// provider searching by name can try them all.
	if aliases, err := w.strings(ctx, "SELECT DISTINCT aa.name FROM album_artists aa JOIN albums a ON a.id = aa.album_id "+
		"WHERE aa.artist_id = ? AND aa.role = 1 AND a.removed_at IS NULL AND aa.name != ? ORDER BY aa.name", id, name); err == nil && len(aliases) > 0 {
		req.Aliases = aliases
	}
	return req, nil
}

func (w *Artwork) recordArtist(ctx context.Context, id string, c *candidate, state string) error {
	return w.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var old sql.NullString
		tx.QueryRow("SELECT art_cover_id FROM artists WHERE id = ?", id).Scan(&old)
		art := old.String // an error or "skipped" keeps the image it had
		switch state {
		case "found":
			if err := insertCover(tx, c.cover, w.Now()); err != nil {
				return err
			}
			if c.scored { // else the background pass scores it
				if err := storeQuality(tx, c.cover.ID, c.q, true, w.scoreFor()); err != nil {
					return err
				}
			}
			art = c.cover.ID
		case "none":
			art = ""
		}
		// art_state IS NULL: the import (server stopped) or an upload-less state set meanwhile is not overwritten; a
		// re-fetch made during the request is answered by it.
		res, err := tx.Exec("UPDATE artists SET art_cover_id = nullif(?, ''), art_state = ?, art_source = coalesce(?, art_source) "+
			"WHERE id = ? AND art_state IS NULL", art, state, sourceOf(c, state), id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 1 && old.String != art {
			w.touchOld(tx, old.String)
			_, err = tx.Exec("UPDATE artists SET changed_seq = ? WHERE id = ?", tx.NextSeq(), id)
		}
		return err
	})
}

// maxProviderImage caps a provider's image (BP-SEC-02 image limit).
const maxProviderImage = 50 << 20

// run asks one provider (ProviderTimeout) and returns its checked image, nil when it has none, or an error (the
// provider's, or an image that is too large or unreadable). A pause follows every run.
func (w *Artwork) run(ctx context.Context, pr Provider, req ArtRequest, pause time.Duration) (*candidate, error) {
	defer func() { // one lookup at a time, a pause between provider runs
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, ProviderTimeout)
	defer cancel()
	data, err := pr.Source.Fetch(ctx, req)
	if err != nil || data == nil {
		return nil, err
	}
	if len(data) > maxProviderImage {
		return nil, fmt.Errorf("found, but larger than %d MiB", maxProviderImage>>20)
	}
	c, err := library.CheckCover(data)
	if err != nil {
		return nil, fmt.Errorf("found, but %v", err)
	}
	return &candidate{cover: c, data: data}, nil
}

// Reconcile runs at start (REQ-OPS-02, ADR-03): an artwork result whose image file is gone from artwork/ is reset to
// "not fetched" (an upload is dropped, with the album or artist logged), so the worker decides it again. Leftovers in
// artwork/incoming are removed.
func (w *Artwork) Reconcile(ctx context.Context) error {
	w.PruneSearches()
	os.RemoveAll(filepath.Join(w.DataDir, "artwork", "incoming"))
	rows, err := w.St.R.QueryContext(ctx, "SELECT id, ext FROM covers c WHERE EXISTS (SELECT 1 FROM albums a WHERE c.id IN "+
		"(a.art_cover_id, a.upload_cover_id)) OR EXISTS (SELECT 1 FROM artists ar WHERE c.id IN (ar.art_cover_id, ar.upload_cover_id))")
	if err != nil {
		return err
	}
	var missing []string
	for rows.Next() {
		var id, ext string
		if err := rows.Scan(&id, &ext); err != nil {
			rows.Close()
			return err
		}
		if _, err := os.Stat(library.CoverPath(w.DataDir, id, ext)); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(missing) == 0 {
		return err
	}
	if _, err := os.Stat(filepath.Join(w.DataDir, "artwork", "albums")); err != nil {
		// The whole artwork/ directory is gone or not mounted (a restore of segno.db without it): resetting would drop
		// every upload and ask every provider again. Fail the start instead (ADR-03).
		return fmt.Errorf("artwork directory missing (%v) but %d images are referenced: restore artwork/ with segno.db", err, len(missing))
	}
	b, _ := json.Marshal(missing)
	return w.St.WriteSeq(ctx, func(tx *store.Tx) error {
		touched := map[string][]string{}
		for _, q := range []struct{ table, query string }{
			{"albums", "UPDATE albums SET art_cover_id = NULL, art_state = NULL WHERE art_cover_id IN (SELECT value FROM json_each(?)) RETURNING id"},
			{"albums", "UPDATE albums SET upload_cover_id = NULL WHERE upload_cover_id IN (SELECT value FROM json_each(?)) RETURNING id"},
			{"artists", "UPDATE artists SET art_cover_id = NULL, art_state = NULL WHERE art_cover_id IN (SELECT value FROM json_each(?)) RETURNING id"},
			{"artists", "UPDATE artists SET upload_cover_id = NULL WHERE upload_cover_id IN (SELECT value FROM json_each(?)) RETURNING id"},
		} {
			rows, err := tx.Query(q.query, string(b))
			if err != nil {
				return err
			}
			for rows.Next() {
				var id string
				rows.Scan(&id)
				touched[q.table] = append(touched[q.table], id)
			}
			rows.Close()
		}
		if w.Log != nil {
			w.Log.Warn("artwork files missing: deciding again", "covers", len(missing), "albums", touched["albums"],
				"artists", touched["artists"])
		}
		for _, id := range touched["albums"] {
			if err := bumpAlbum(tx, id); err != nil {
				return err
			}
		}
		for _, id := range touched["artists"] {
			if _, err := tx.Exec("UPDATE artists SET changed_seq = ? WHERE id = ?", tx.NextSeq(), id); err != nil {
				return err
			}
		}
		return nil
	})
}
