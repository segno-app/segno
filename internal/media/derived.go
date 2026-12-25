package media

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// Derived work (ADR-02, BP-WAV-01, REQ-ACC-01): one waveform worker and one cover colour worker, like the gain
// workers. Waveforms: songs a client asked for first, each committed alone; then every album, newest first, one
// commit per album (the managed library has no "first import" to start after).
// Cover colours (accent and window colours): every cover that lacks one of them for its algorithm and renderer version,
// newest album first. Results move
// changed_seq (the feed carries them) but not the generation.
type Derived struct {
	St      *store.Store
	FFmpeg  string
	FFprobe string
	Covers  *Renderer // nil: no cover colours (no ImageMagick)
	Root    string    // the library root (one, Segno's own)
	Log     *slog.Logger
	OnReady func(kind string, ids []string, ok bool) // after a requested waveform was attempted (media.ready)

	wk waker
}

// NewDerived returns the workers; call Run.
func NewDerived(st *store.Store, ffmpeg, ffprobe string, covers *Renderer, root string, log *slog.Logger) *Derived {
	return &Derived{St: st, FFmpeg: ffmpeg, FFprobe: ffprobe, Covers: covers, Root: root, Log: log}
}

// Wake makes the workers look for work now (a scan commit, a request).
func (d *Derived) Wake() { d.wk.Wake() }

// Run starts the workers until ctx ends.
func (d *Derived) Run(ctx context.Context) {
	go loop(ctx, &d.wk, "waveform", d.Log, workerIdle, workerBackoff, d.WaveformOnce)
	if d.Covers != nil {
		go loop(ctx, &d.wk, "cover colours", d.Log, workerIdle, workerBackoff, d.CoverColorsOnce)
	}
}

// WaveformFor is wf_for for a content hash.
func WaveformFor(contentHash string) string { return contentHash + "/" + strconv.Itoa(WaveformVersion) }

// WantWaveforms marks songs as requested (they are computed first) and wakes the worker.
func (d *Derived) WantWaveforms(ctx context.Context, ids []string) error {
	b, _ := json.Marshal(ids)
	_, err := d.St.W.ExecContext(ctx, "UPDATE songs SET wf_want = ? WHERE removed_at IS NULL AND "+
		"id IN (SELECT value FROM json_each(?))", time.Now().UnixMilli(), string(b))
	d.Wake()
	return err
}

var wfPending = "s.removed_at IS NULL AND (s.wf_for IS NULL OR s.wf_for != s.content_hash || '/" +
	strconv.Itoa(WaveformVersion) + "')"

type wfSong struct {
	id, album, lib, path, hash string
	doc                        library.SongDoc
	durationMs                 int64
}

func (d *Derived) loadWF(ctx context.Context, query string, args ...any) ([]wfSong, error) {
	rows, err := d.St.R.QueryContext(ctx, "SELECT s.id, s.album_id, s.library_id, s.path, s.content_hash, s.doc, s.duration_ms "+
		"FROM songs s "+query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []wfSong
	for rows.Next() {
		var s wfSong
		var doc string
		if err := rows.Scan(&s.id, &s.album, &s.lib, &s.path, &s.hash, &doc, &s.durationMs); err != nil {
			return nil, err
		}
		json.Unmarshal([]byte(doc), &s.doc)
		out = append(out, s)
	}
	return out, rows.Err()
}

// WaveformOnce computes one requested song, or else the newest album with songs still without a waveform. It reports whether it
// found work.
func (d *Derived) WaveformOnce(ctx context.Context) (bool, error) {
	// Requested songs, the latest request first (the song playing now; BP-WAV-01).
	songs, err := d.loadWF(ctx, "WHERE s.wf_want > 0 AND "+wfPending+" ORDER BY s.wf_want DESC, s.id LIMIT 1")
	if err != nil {
		return false, err
	}
	requested := len(songs) > 0
	if !requested {
		var album string
		err := d.St.R.QueryRowContext(ctx, "SELECT s.album_id FROM songs s "+
			"WHERE "+wfPending+" "+
			"ORDER BY s.created_at DESC, s.album_id LIMIT 1").Scan(&album)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if songs, err = d.loadWF(ctx, "WHERE s.album_id = ? AND "+wfPending+" ORDER BY s.disc, s.track, s.path", album); err != nil {
			return false, err
		}
	}
	type result struct {
		blob []byte
		err  error
	}
	results := make([]result, len(songs))
	for i, s := range songs {
		root := d.Root
		if !requested && i > 0 && d.requestWaiting(ctx) {
			songs, results = songs[:i], results[:i] // a request moves to the front; the rest of the album comes later
			break
		}
		blob, err := ComputeWaveform(ctx, d.FFmpeg, d.FFprobe, filepath.Join(root, filepath.FromSlash(s.path)),
			s.doc.SampleCount, s.doc.File.SampleRate, s.durationMs)
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		if err != nil && d.Log != nil {
			d.Log.Warn("waveform failed", "song", s.id, "err", err)
		}
		results[i] = result{blob, err}
	}
	stored := make([]bool, len(songs))
	err = d.St.WriteSeq(ctx, func(tx *store.Tx) error {
		albums := map[string]bool{}
		for i, s := range songs {
			var blob any
			if results[i].err == nil {
				blob = results[i].blob
			}
			// Only for the bytes it was computed from: a file replaced meanwhile is computed again.
			res, err := tx.Exec("UPDATE songs SET wf = ?, wf_for = ?, wf_want = 0, changed_seq = ? WHERE id = ? AND content_hash = ? "+
				"AND removed_at IS NULL", blob, WaveformFor(s.hash), tx.NextSeq(), s.id, s.hash)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 1 {
				stored[i] = true
				albums[s.album] = true
			}
		}
		for a := range albums { // waveformsReady
			if _, err := tx.Exec("UPDATE albums SET changed_seq = ? WHERE id = ?", tx.NextSeq(), a); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && d.OnReady != nil {
		for i, s := range songs { // every song of the commit: a request may have arrived during an album pass
			d.OnReady("waveform", []string{s.id}, stored[i] && results[i].err == nil)
		}
	}
	return true, err
}

// AccentFor is accent_for for this algorithm, renderer and decode arguments (a changed decode recomputes).
func (d *Derived) AccentFor() string {
	return strconv.Itoa(AccentVersion) + "/" + d.Covers.Version + "/" + decodeArgsVersion
}

// WindowColorsFor is window_colors_for for this algorithm, renderer and decode arguments.
func (d *Derived) WindowColorsFor() string {
	return strconv.Itoa(WindowColorsVersion) + "/" + d.Covers.Version + "/" + windowDecodeArgsVersion
}

// requestWaiting reports whether a client asked for a waveform that is not computed yet.
func (d *Derived) requestWaiting(ctx context.Context) bool {
	var one int
	return d.St.R.QueryRowContext(ctx, "SELECT 1 FROM songs s WHERE s.wf_want > 0 AND "+wfPending+" LIMIT 1").Scan(&one) == nil
}

// AccentObject is the contract's Accent object (§6.7): v1's fields and, since v2, the palette (BP-ACC-02).
type AccentObject struct {
	Algorithm string    `json:"algorithm"`
	Version   int       `json:"version"`
	CoverID   string    `json:"coverId,omitempty"` // absent only on the brand fallback of GET /server
	Kind      string    `json:"kind"`
	Color     string    `json:"color"`
	RGB       []float64 `json:"rgb"`
	Palette
}

// NewAccentObject is a's Accent object for the cover ("" for none).
func NewAccentObject(coverID string, a Accent) AccentObject {
	p, _ := PaletteOf(a.Hex(), a.Kind) // a.Hex() is always valid
	return AccentObject{"segno-artwork-accent", AccentVersion, coverID, a.Kind, a.Hex(), []float64{a.R, a.G, a.B}, p}
}

// AccentJSON is the contract's Accent object (§6.7) as JSON.
func AccentJSON(coverID string, a Accent) string {
	b, _ := json.Marshal(NewAccentObject(coverID, a))
	return string(b)
}

// FallbackAccent is the brand colour's Accent object (no cover id), for clients to paint objects without a cover
// (GET /server accents.fallback, BP-ACC-02).
func FallbackAccent() AccentObject { return NewAccentObject("", brandFallback) }

// CoverColorsOnce computes the missing or outdated colours of one cover (album covers newest album first, then uploaded
// playlist covers).
func (d *Derived) CoverColorsOnce(ctx context.Context) (bool, error) {
	const pending = "(c.accent_for IS NOT ?1 OR c.window_colors_for IS NOT ?2)"
	accentFor, windowFor := d.AccentFor(), d.WindowColorsFor()
	var id string
	table := "covers"
	err := d.St.R.QueryRowContext(ctx, "SELECT id FROM (SELECT c.id, a.created_at AS t FROM covers c "+
		"JOIN albums a ON "+library.AlbumCover+" = c.id WHERE a.removed_at IS NULL AND "+pending+
		" UNION ALL SELECT c.id, 0 FROM covers c JOIN artists ar ON "+library.ArtistCover+" = c.id "+
		"WHERE ar.removed_at IS NULL AND "+pending+") ORDER BY t DESC, id LIMIT 1", // newest album first
		accentFor, windowFor).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		table = "uploaded_covers"
		err = d.St.R.QueryRowContext(ctx, "SELECT c.id FROM uploaded_covers c WHERE "+pending+
			" ORDER BY c.created_at DESC, c.id LIMIT 1", accentFor, windowFor).Scan(&id)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = d.computeColors(ctx, table, id)
	return true, err // a cover that cannot be decoded is stored as failed and is not an error here
}

// CoverColors is what Segno computes from one cover, as JSON objects of the contract; "" when the image cannot be decoded.
type CoverColors struct {
	Accent string // §6.7
	Window string // §6.9
}

// CoverColorsOf returns the colours of a cover, computing and storing first what is missing or outdated; sql.ErrNoRows for
// an unknown cover. An image can be in both tables under one id (ids are content hashes); either row gives its colours.
func (d *Derived) CoverColorsOf(ctx context.Context, id string) (CoverColors, error) {
	c, err := d.computeColors(ctx, "covers", id)
	if errors.Is(err, sql.ErrNoRows) {
		return d.computeColors(ctx, "uploaded_covers", id)
	}
	return c, err
}

// computeColors is CoverColorsOf for the row in table (covers or uploaded_covers). An image that cannot be decoded is
// stored as failed and logged, not returned as an error. The error is a database or context error.
func (d *Derived) computeColors(ctx context.Context, table, id string) (CoverColors, error) {
	// A colour object is stored in the column col, what it was computed for in col_for.
	type color struct {
		col, version string
		compute      func(ctx context.Context, id, mime string, data []byte) (string, error)
		result       *string
	}
	var out CoverColors
	ext := "''"
	if table == "covers" {
		ext = "ext"
	}
	var mime, accentFor, windowFor string
	if err := d.St.R.QueryRowContext(ctx, "SELECT mime, "+ext+", coalesce(accent, ''), coalesce(accent_for, ''), "+
		"coalesce(window_colors, ''), coalesce(window_colors_for, '') FROM "+table+" WHERE id = ?", id).
		Scan(&mime, &ext, &out.Accent, &accentFor, &out.Window, &windowFor); err != nil {
		return out, err
	}
	var todo []color
	if v := d.AccentFor(); accentFor != v {
		todo = append(todo, color{"accent", v, d.accentJSON, &out.Accent})
	}
	if v := d.WindowColorsFor(); windowFor != v {
		todo = append(todo, color{"window_colors", v, d.Covers.ComputeWindowColors, &out.Window})
	}
	if len(todo) == 0 {
		return out, nil
	}

	var data []byte
	var readErr error
	if table == "uploaded_covers" { // a database error is returned, never stored as an undecodable image
		if err := d.St.R.QueryRowContext(ctx, "SELECT data FROM uploaded_covers WHERE id = ?", id).Scan(&data); err != nil {
			return out, err
		}
	} else {
		data, readErr = os.ReadFile(library.CoverPath(d.Covers.DataDir, id, ext))
	}
	for _, c := range todo {
		js, err := "", readErr
		if err == nil {
			js, err = c.compute(ctx, id, mime, data)
		}
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		if err != nil {
			js = ""
			if d.Log != nil {
				d.Log.Warn("cover colours failed", "kind", c.col, "cover", id, "err", err)
			}
		}
		*c.result = js
	}
	// One write for all of them, so the objects that show the cover come once in the feed.
	err := d.St.WriteSeq(ctx, func(tx *store.Tx) error {
		changed := false
		for _, c := range todo {
			var old sql.NullString
			if err := tx.QueryRow("SELECT "+c.col+" FROM "+table+" WHERE id = ?", id).Scan(&old); err != nil {
				return err
			}
			// NULL: failed, not retried until the version changes
			if _, err := tx.Exec("UPDATE "+table+" SET "+c.col+" = nullif(?, ''), "+c.col+"_for = ? WHERE id = ?",
				*c.result, c.version, id); err != nil {
				return err
			}
			changed = changed || old.String != *c.result
		}
		if !changed {
			return nil // a renderer upgrade that gives the same colours: nothing for the feed
		}
		return bumpColorShowers(tx, id)
	})
	return out, err
}

func (d *Derived) accentJSON(ctx context.Context, id, mime string, data []byte) (string, error) {
	a, err := d.Covers.ComputeAccent(ctx, mime, data)
	if err != nil {
		return "", err
	}
	return AccentJSON(id, a), nil
}

// colorShowers are the queries (?1 = a cover id) of the objects whose colours are that cover's:
// albums and artists by their served cover; playlists by their upload, else Segno's picture or their one album's
// cover (gen_cover_id, BP-CONN-08).
var colorShowers = []struct{ table, query string }{
	{"albums", "SELECT a.id FROM albums a WHERE " + library.AlbumCover + " = ?1 AND a.removed_at IS NULL"},
	{"artists", "SELECT ar.id FROM artists ar WHERE " + library.ArtistCover + " = ?1 AND ar.removed_at IS NULL"},
	{"playlists", "SELECT p.id FROM playlists p WHERE coalesce(p.cover_id, p.gen_cover_id) = ?1 " +
		"AND p.removed_at IS NULL"},
}

// bumpColorShowers puts the objects that show this cover's colours into the change feed (no generation change).
func bumpColorShowers(tx *store.Tx, cover string) error {
	for _, sh := range colorShowers {
		rows, err := tx.Query(sh.query, cover)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var x string
			if err := rows.Scan(&x); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, x)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, x := range ids {
			if _, err := tx.Exec("UPDATE "+sh.table+" SET changed_seq = ? WHERE id = ?", tx.NextSeq(), x); err != nil {
				return err
			}
		}
	}
	return nil
}
