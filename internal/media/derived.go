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

// Derived work (ADR-02, BP-WAV-01, REQ-ACC-01): one waveform worker and one accent worker, like the gain
// workers. Waveforms: songs a client asked for first, each committed alone; then every album, newest first, one
// commit per album (the managed library has no "first import" to start after).
// Accents: every cover without an accent for this algorithm and renderer version, newest album first. Results move
// changed_seq (the feed carries them) but not the generation.
type Derived struct {
	St      *store.Store
	FFmpeg  string
	FFprobe string
	Covers  *Renderer // nil: no accents (no ImageMagick)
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
		go loop(ctx, &d.wk, "accent", d.Log, workerIdle, workerBackoff, d.AccentOnce)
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

// AccentOnce computes the accent of one cover (album covers newest album first, then uploaded playlist covers).
func (d *Derived) AccentOnce(ctx context.Context) (bool, error) {
	ver := d.AccentFor()
	var id, mime, ext string
	uploaded := false
	err := d.St.R.QueryRowContext(ctx, "SELECT id, mime, ext FROM (SELECT c.id, c.mime, c.ext, a.created_at AS t FROM covers c "+
		"JOIN albums a ON "+library.AlbumCover+" = c.id WHERE a.removed_at IS NULL AND (c.accent_for IS NULL OR c.accent_for != ?1) "+
		"UNION ALL SELECT c.id, c.mime, c.ext, 0 FROM covers c JOIN artists ar ON "+library.ArtistCover+" = c.id "+
		"WHERE ar.removed_at IS NULL AND (c.accent_for IS NULL OR c.accent_for != ?1)) ORDER BY t DESC, id LIMIT 1", // newest album first
		ver).Scan(&id, &mime, &ext)
	if errors.Is(err, sql.ErrNoRows) {
		uploaded = true
		err = d.St.R.QueryRowContext(ctx, "SELECT id, mime FROM uploaded_covers WHERE accent_for IS NULL OR accent_for != ? "+
			"ORDER BY created_at DESC, id LIMIT 1", ver).Scan(&id, &mime)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = d.ComputeCoverAccent(ctx, id, mime, ext, uploaded)
	return true, err // a cover that cannot be decoded is stored as failed and is not an error here
}

// ComputeCoverAccent computes and stores one cover's accent and returns its JSON ("" when the image cannot be
// decoded; that failure is stored and logged, not returned). The error is a database or context error.
func (d *Derived) ComputeCoverAccent(ctx context.Context, id, mime, ext string, uploaded bool) (string, error) {
	table := "covers"
	if uploaded {
		table = "uploaded_covers"
	}
	var data []byte
	var err error
	if uploaded { // a database error is returned, never stored as an undecodable image
		if err := d.St.R.QueryRowContext(ctx, "SELECT data FROM uploaded_covers WHERE id = ?", id).Scan(&data); err != nil {
			return "", err
		}
	} else {
		data, err = os.ReadFile(library.CoverPath(d.Covers.DataDir, id, ext))
	}
	var js any // NULL: failed, not retried until the renderer changes
	result := ""
	if err == nil {
		var a Accent
		if a, err = d.Covers.ComputeAccent(ctx, mime, data); err == nil {
			result = AccentJSON(id, a)
			js = result
		}
	}
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil && d.Log != nil {
		d.Log.Warn("accent failed", "cover", id, "err", err)
	}
	var old sql.NullString
	werr := d.St.WriteSeq(ctx, func(tx *store.Tx) error {
		if err := tx.QueryRow("SELECT accent FROM "+table+" WHERE id = ?", id).Scan(&old); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE "+table+" SET accent = ?, accent_for = ? WHERE id = ?", js, d.AccentFor(), id); err != nil {
			return err
		}
		if old.Valid == (js != nil) && old.String == result {
			return nil // unchanged (a renderer upgrade that gives the same colour): nothing for the feed
		}
		return bumpAccentShowers(tx, id)
	})
	if werr != nil {
		return "", werr
	}
	return result, nil
}

// accentShowers are the queries (?1 = a cover id) of the objects whose accent is that cover's:
// albums and artists by their served cover; playlists by their upload, else Segno's picture or their one album's
// cover (gen_cover_id, BP-CONN-08).
var accentShowers = []struct{ table, query string }{
	{"albums", "SELECT a.id FROM albums a WHERE " + library.AlbumCover + " = ?1 AND a.removed_at IS NULL"},
	{"artists", "SELECT ar.id FROM artists ar WHERE " + library.ArtistCover + " = ?1 AND ar.removed_at IS NULL"},
	{"playlists", "SELECT p.id FROM playlists p WHERE coalesce(p.cover_id, p.gen_cover_id) = ?1 " +
		"AND p.removed_at IS NULL"},
}

// bumpAccentShowers puts the objects that show this cover's accent into the change feed (no generation change).
func bumpAccentShowers(tx *store.Tx, cover string) error {
	for _, sh := range accentShowers {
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
