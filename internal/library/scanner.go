package library

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"go.senan.xyz/taglib"

	"segno/internal/store"
)

// Root is the library root from the config file: Segno's own folder, filled from the inbox (REQ-SCAN-02). Starting
// empty is normal.
type Root struct {
	ID, Path string
}

// Issue is one scan error or warning (contract §3.5). Path is relative to the root.
type Issue struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// Report collects the counts and issues of one scan.
type Report struct {
	FilesSeen, Added, Updated, Removed, Revived int
	Errors, Warnings                            []Issue
	Failed                                      bool // a root was missing or empty (BP-SCAN-05)
	// Progress, when set, is called after each album unit with the counts so far (same goroutine as the scan).
	Progress func(*Report)
}

func (r *Report) err(p, reason string)  { r.Errors = append(r.Errors, Issue{p, reason}) }
func (r *Report) warn(p, reason string) { r.Warnings = append(r.Warnings, Issue{p, reason}) }

// Request says what to scan: LibraryID "" = every root; Scopes nil = the whole root, else top-level directory names
// ("." = the root's own files, see Scope). Full re-reads every file (BP-SCAN-02).
type Request struct {
	LibraryID string
	Scopes    []string
	Full      bool
}

// Scanner reads the library root (one, Segno's own) and commits one album directory at a time (ADR-04). Scans must not run
// concurrently; the caller serialises them.
type Scanner struct {
	St      *store.Store
	Root    Root
	DataDir string
	Now     func() time.Time
	Log     *slog.Logger
}

// Scan runs one scan and fills rep.
func (s *Scanner) Scan(ctx context.Context, req Request, rep *Report) error {
	if req.Full {
		// A full scan retries failed derived work (ADR-02): gain that failed is computed again.
		if _, err := s.St.W.ExecContext(ctx, "UPDATE songs SET rg_for = NULL WHERE rg IS NULL AND rg_for IS NOT NULL"); err != nil {
			return err
		}
		// Failed waveforms and cover colours too (a transient ffmpeg or ImageMagick failure is not permanent).
		for _, q := range []string{"UPDATE songs SET wf_for = NULL WHERE wf IS NULL AND wf_for IS NOT NULL",
			"UPDATE covers SET accent_for = NULL WHERE accent IS NULL AND accent_for IS NOT NULL",
			"UPDATE uploaded_covers SET accent_for = NULL WHERE accent IS NULL AND accent_for IS NOT NULL",
			"UPDATE covers SET window_colors_for = NULL WHERE window_colors IS NULL AND window_colors_for IS NOT NULL",
			"UPDATE uploaded_covers SET window_colors_for = NULL WHERE window_colors IS NULL AND window_colors_for IS NOT NULL"} {
			if _, err := s.St.W.ExecContext(ctx, q); err != nil {
				return err
			}
		}
	}
	if req.LibraryID != "" && req.LibraryID != s.Root.ID {
		return nil // no such library
	}
	if err := s.scanRoot(ctx, s.Root, req, rep); err != nil {
		return err
	}
	if req.Full && req.LibraryID == "" && req.Scopes == nil && !rep.Failed {
		return s.collectCovers(ctx)
	}
	return nil
}

// collectCovers removes covers no album (live or tombstone) refers to any more and whose directory was not touched for
// CoverGrace (BP-COV-05, ADR-07): run by a full scan of everything.
func (s *Scanner) collectCovers(ctx context.Context) error {
	rows, err := s.St.R.QueryContext(ctx, "SELECT id, ext FROM covers c WHERE NOT EXISTS (SELECT 1 FROM albums a WHERE c.id IN "+
		"(a.art_cover_id, a.upload_cover_id)) AND NOT EXISTS (SELECT 1 FROM artists ar WHERE c.id IN "+
		"(ar.art_cover_id, ar.upload_cover_id))")
	if err != nil {
		return err
	}
	type cv struct{ id, ext string }
	var list []cv
	for rows.Next() {
		var c cv
		if err := rows.Scan(&c.id, &c.ext); err != nil {
			rows.Close()
			return err
		}
		list = append(list, c)
	}
	rows.Close()
	cut := s.Now().Add(-CoverGrace)
	for _, c := range list {
		p := CoverPath(s.DataDir, c.id, c.ext)
		if fi, err := os.Stat(p); err == nil && fi.ModTime().After(cut) {
			continue
		}
		res, err := s.St.W.ExecContext(ctx, "DELETE FROM covers WHERE id = ?1 AND NOT EXISTS (SELECT 1 FROM albums WHERE ?1 IN (art_cover_id, "+
			"upload_cover_id)) AND NOT EXISTS (SELECT 1 FROM artists WHERE ?1 IN (art_cover_id, upload_cover_id))", c.id)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			continue // used again meanwhile (the artwork worker, an upload): keep the file
		}
		os.Remove(p)
		os.RemoveAll(filepath.Join(CacheDir(s.DataDir), "covers", c.id))
	}
	return rows.Err()
}

// CoverGrace is how long an unused cover stays servable (BP-COV-05), counted from the original's mtime.
const CoverGrace = 30 * 24 * time.Hour

func (s *Scanner) scanRoot(ctx context.Context, root Root, req Request, rep *Report) error {
	// A root given as a symbolic link is walked at its target (WalkDir does not follow a link at its start).
	if real, err := filepath.EvalSymlinks(root.Path); err == nil {
		root.Path = real
	}
	// A missing or empty root aborts without deleting anything (BP-SCAN-05).
	entries, err := os.ReadDir(root.Path)
	if err == nil && len(entries) == 0 {
		var live int
		s.St.R.QueryRowContext(ctx, "SELECT count(*) FROM albums WHERE library_id = ? AND removed_at IS NULL", root.ID).Scan(&live)
		if live == 0 {
			return nil // a new managed library before its first import
		}
	}
	if err != nil || len(entries) == 0 {
		reason := "library root is empty; nothing removed"
		if err != nil {
			reason = "library root not readable; nothing removed: " + err.Error()
		}
		rep.err(root.ID, reason)
		rep.Failed = true
		return nil
	}
	if _, err := s.St.W.ExecContext(ctx, "INSERT INTO libraries(id) VALUES(?) ON CONFLICT DO NOTHING", root.ID); err != nil {
		return err
	}
	scopes := req.Scopes
	if scopes == nil {
		scopes = []string{""}
	}
	var halted sql.NullString
	if err := s.St.R.QueryRowContext(ctx, "SELECT halted FROM libraries WHERE id = ?", root.ID).Scan(&halted); err != nil {
		return err
	}
	if halted.Valid {
		scopes = []string{""} // a halted library is checked whole again, whatever was asked
	}
	// The expected changes recorded before the walk are the ones this scan applies (and then drops); one recorded while
	// it runs stays for the next scan.
	var expectedMark int64
	if err := s.St.R.QueryRowContext(ctx, "SELECT coalesce(max(rowid), 0) FROM expected_changes WHERE library_id = ?",
		root.ID).Scan(&expectedMark); err != nil {
		return err
	}
	// Everything is listed first, so a managed library is checked before anything is written.
	var listed []walkedScope
	for _, scope := range scopes {
		dirs, unlisted, err := Walk(root.Path, scope, rep.warn)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) || scope == "" {
				rep.err(scope, "cannot read: "+err.Error())
				continue
			}
			dirs = map[string]*Dir{} // the scope directory was removed: its units go
		}
		if scope == "" && len(dirs) == 0 {
			rep.err(".", "library root lists entries but nothing could be walked; nothing removed")
			rep.Failed = true
			return nil
		}
		stored, err := s.storedUnits(ctx, root.ID, scope)
		if err != nil {
			return err
		}
		units := Units(dirs, func(children []*Dir) bool { return discSiblings(root.Path, children) })
		listed = append(listed, walkedScope{scope: scope, dirs: dirs, unlisted: unlisted, stored: stored, units: units})
	}
	// Segno owns this folder: what is gone without Segno having moved it is corruption, not a removal (BP-SCAN-05).
	// Every scan stops here, writes nothing, and the admin pages show the problems until a scan finds none.
	problems, err := s.checkManaged(ctx, root, listed)
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		for _, p := range problems {
			rep.err(p.Path, p.Reason)
		}
		rep.Failed = true
		doc, _ := json.Marshal(problems)
		if s.Log != nil && !halted.Valid {
			s.Log.Error("library halted: files are gone that Segno did not move; nothing is scanned or imported until "+
				"they are back or accepted on the admin page", "library", root.ID, "problems", len(problems))
		}
		_, err := s.St.W.ExecContext(ctx, "UPDATE libraries SET halted = ? WHERE id = ?", string(doc), root.ID)
		return err
	}
	if halted.Valid {
		if _, err := s.St.W.ExecContext(ctx, "UPDATE libraries SET halted = NULL WHERE id = ?", root.ID); err != nil {
			return err
		}
		if s.Log != nil {
			s.Log.Info("library consistent again: scans and imports resume", "library", root.ID)
		}
	}
	for _, w := range listed {
		found := map[string]bool{}
		for _, u := range w.units {
			if err := ctx.Err(); err != nil {
				return err
			}
			found[u.Dir] = true
			for _, d := range u.Dirs {
				rep.FilesSeen += len(d.Audio)
			}
			if rep.Progress != nil {
				rep.Progress(rep)
			}
			fp := u.Fingerprint()
			if fp0, ok := w.stored[u.Dir]; ok && fp0 == fp && !req.Full {
				continue
			}
			if err := s.scanUnit(ctx, root, u, fp, rep); err != nil {
				return fmt.Errorf("%s: %w", u.Dir, err)
			}
		}
		// Removals last, so a rename scanned in one pass moves its songs before the old directory goes. Nothing below an
		// unreadable directory is removed, and songs that now belong to another unit (a unit split or merged) stay. In a
		// managed library the check above let only the folders Segno changed itself get here.
		inFound := func(p string) bool {
			for d := range found {
				if underDir(p, d) {
					return true
				}
			}
			return false
		}
		for dir := range w.stored {
			if !found[dir] && !below(dir, w.unlisted) {
				if err := s.removeUnit(ctx, root, dir, inFound, rep); err != nil {
					return err
				}
			}
		}
		q := "DELETE FROM expected_changes WHERE library_id = ? AND rowid <= ?"
		args := []any{root.ID, expectedMark}
		if w.scope != "" {
			q += " AND (dir = ? OR substr(dir, 1, length(?) + 1) = ? || '/')"
			args = append(args, w.scope, w.scope, w.scope)
		}
		if _, err := s.St.W.ExecContext(ctx, q, args...); err != nil {
			return err
		}
	}
	now := s.Now().UnixMilli()
	_, err = s.St.W.ExecContext(ctx, "UPDATE libraries SET last_scan_at = ? WHERE id = ?", now, root.ID)
	return err
}

func (s *Scanner) storedUnits(ctx context.Context, lib, scope string) (map[string]string, error) {
	q := "SELECT dir, fingerprint FROM units WHERE library_id = ?"
	args := []any{lib}
	switch scope {
	case "":
	case ".":
		q += " AND dir = '.'"
	default:
		q += " AND (dir = ? OR substr(dir, 1, length(?) + 1) = ? || '/')"
		args = append(args, scope, scope, scope)
	}
	rows, err := s.St.R.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var d, f string
		if err := rows.Scan(&d, &f); err != nil {
			return nil, err
		}
		out[d] = f
	}
	return out, rows.Err()
}

// discSiblings reports whether sibling directories without disc markers are the discs of one album (requirements
// §1.2): the first audio file of each has the same ALBUM tag (disc marker removed) and a DISCNUMBER, and the disc
// numbers differ. It reads one file per directory, read-only.
func discSiblings(rootPath string, children []*Dir) bool {
	album := ""
	discs := map[int]bool{}
	for i, c := range children {
		rel := path.Join(c.Rel, c.Audio[0].Name)
		tags, err := taglib.ReadTags(filepath.Join(rootPath, filepath.FromSlash(rel)))
		if err != nil {
			return false
		}
		get := func(k string) string {
			for key, v := range tags {
				if strings.EqualFold(key, k) && len(v) > 0 {
					return v[0]
				}
			}
			return ""
		}
		a := Normalize(StripDiscMarker(get("ALBUM")))
		d := discTagNumber(get("DISCNUMBER"))
		if a == "" || d < 1 || discs[d] || (i > 0 && a != album) {
			return false
		}
		album = a
		discs[d] = true
	}
	return true
}

// below reports whether dir is one of the directories or lies below one of them.
func below(dir string, dirs []string) bool {
	for _, d := range dirs {
		if dir == d || strings.HasPrefix(dir, d+"/") || d == "." {
			return true
		}
	}
	return false
}

// underDir reports whether the root-relative file path p lies in the unit directory dir ("." holds only the root's own
// files).
func underDir(p, dir string) bool {
	if dir == "." {
		return path.Dir(p) == "."
	}
	return len(p) > len(dir) && p[:len(dir)+1] == dir+"/"
}

// sqlUnder is the SQL form of underDir for column col; it takes the directory twice.
func sqlUnder(col string) string {
	return "(CASE WHEN ? = '.' THEN instr(" + col + ", '/') = 0 ELSE substr(" + col + ", 1, length(?) + 1) = ? || '/' END)"
}

func (s *Scanner) scanUnit(ctx context.Context, root Root, u Unit, fp string, rep *Report) error {
	// Everything that touches files happens here, before the write transaction (ADR-04).
	prev := map[string]*FileData{}
	rows, err := s.St.R.QueryContext(ctx, "SELECT path, size_bytes, mtime, content_hash FROM songs WHERE library_id = ? AND "+
		sqlUnder("path"), root.ID, u.Dir, u.Dir, u.Dir)
	if err != nil {
		return err
	}
	for rows.Next() {
		f := &FileData{}
		if err := rows.Scan(&f.Rel, &f.Size, &f.MTime, &f.Hash); err != nil {
			rows.Close()
			return err
		}
		prev[f.Rel] = f
	}
	rows.Close()

	in := UnitInput{Unit: u, Sidecars: map[string]*Sidecar{}}
	unreadable := map[string]bool{} // their songs stay as they are; the unit is read again by the next scan
	for _, d := range u.Dirs {
		if ov := readSidecar(root.Path, d, rep); ov != nil {
			in.Sidecars[d.Rel] = ov
		}
		for _, e := range d.Audio {
			rel := path.Join(d.Rel, e.Name)
			abs := filepath.Join(root.Path, filepath.FromSlash(rel))
			fi, err := os.Lstat(abs)
			if err != nil {
				rep.err(rel, "cannot stat: "+err.Error())
				unreadable[rel] = true
				continue
			}
			fd, err := ReadFile(abs, rel, fi, prev[rel])
			if err != nil {
				rep.err(rel, "cannot read tags: "+err.Error())
				unreadable[rel] = true
				continue
			}
			in.Files = append(in.Files, fd)
		}
	}
	var album AlbumModel
	var songs []SongModel
	if len(in.Files) > 0 {
		var warnings []string
		album, songs, warnings = Analyze(in)
		for _, w := range warnings {
			rep.warn(u.Dir, w)
		}
	}
	// No artwork here: it comes from the album provider (REQ-ART-01), the scan reads only music.
	p, err := s.plan(ctx, root, u, &album, songs, unreadable, rep)
	if err != nil {
		return err
	}
	if len(unreadable) > 0 {
		fp = "" // not stored: a chmod does not change size or mtime, so the next quick scan must read the unit again
	}
	return s.apply(ctx, root, u, fp, &album, songs, p, rep)
}

// readSidecar reads the sidecar (segno.json) of one directory (REQ-TAG-04). An invalid file
// is a scan error and is ignored as a whole (REQ-TAG-03).
func readSidecar(rootPath string, d *Dir, rep *Report) *Sidecar {
	name := ""
	for _, e := range d.Sidecars {
		if e.Name == SidecarFile {
			name = e.Name
		}
	}
	if name == "" {
		return nil
	}
	rel := path.Join(d.Rel, name)
	ov, warnings, parseErr, ioErr := readSidecarFile(filepath.Join(rootPath, filepath.FromSlash(rel)))
	if ioErr != nil {
		rep.err(rel, ioErr.Error())
		return nil
	}
	if parseErr != nil {
		rep.err(rel, "sidecar ignored: "+parseErr.Error())
		return nil
	}
	for _, w := range warnings {
		rep.warn(rel, w)
	}
	return ov
}

// NewID returns a random id with the given prefix (ids are assigned once and stored, requirements §1.2).
func NewID(prefix string) string {
	var b [9]byte
	rand.Read(b[:])
	return prefix + base64.RawURLEncoding.EncodeToString(b[:])
}

// removeUnit tombstones the songs of an album directory that is gone (requirements §1.2).
func (s *Scanner) removeUnit(ctx context.Context, root Root, dir string, keep func(string) bool, rep *Report) error {
	return s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		now := s.Now().UnixMilli()
		rows, err := tx.Query("SELECT id, path FROM songs WHERE "+FilePresent+" AND library_id = ? AND "+sqlUnder("path"),
			root.ID, dir, dir, dir)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id, p string
			if err := rows.Scan(&id, &p); err != nil {
				rows.Close()
				return err
			}
			if !keep(p) {
				ids = append(ids, id)
			}
		}
		rows.Close()
		ch := newChanges()
		for _, id := range ids {
			if err := ch.noteSong(tx, id); err != nil {
				return err
			}
			if err := tombstoneSong(tx, id, now, ch); err != nil {
				return err
			}
			rep.Removed++
		}
		if _, err := tx.Exec("DELETE FROM units WHERE library_id = ? AND dir = ?", root.ID, dir); err != nil {
			return err
		}
		return ch.refresh(tx, now)
	})
}

// tombstoneSong marks a song whose file is gone; a hidden song becomes an ordinary tombstone (the apps saw it
// deleted already).
func tombstoneSong(tx *store.Tx, id string, now int64, ch *changes) error {
	res, err := tx.Exec("UPDATE songs SET hidden_at = NULL, removed_at = ? WHERE id = ? AND hidden_at IS NOT NULL", now, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	res, err = tx.Exec("UPDATE songs SET removed_at = ?, changed_seq = ? WHERE id = ? AND removed_at IS NULL", now, tx.NextSeq(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		tx.MarkContent()
		return ch.notePlaylists(tx, id)
	}
	return nil
}

// RemoveUnconfigured refuses to start when the database has songs of a library that is not the configured one: a
// library id that vanished from the config is a config mistake, and tombstoning would quietly empty
// the apps. Segno removes nothing by itself.
func (s *Scanner) RemoveUnconfigured(ctx context.Context) error {
	var lib string
	err := s.St.R.QueryRowContext(ctx, "SELECT library_id FROM songs WHERE "+FilePresent+" AND library_id != ? LIMIT 1",
		s.Root.ID).Scan(&lib)
	if err == nil {
		return fmt.Errorf("the database has songs of library %q, which is not in the config (the managed library is %q); "+
			"Segno removes nothing by itself: put the old id back in the config, or start over with a fresh data directory",
			lib, s.Root.ID)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return nil
}

// Tombstones older than this are pruned (BP-FEED-02).
const TombstoneTTL = 30 * 24 * time.Hour

// Prune deletes tombstones older than TombstoneTTL and records pruned_through_seq (BP-FEED-02).
func (s *Scanner) Prune(ctx context.Context) error {
	cut := s.Now().Add(-TombstoneTTL).UnixMilli()
	return s.St.WriteSeq(ctx, func(tx *store.Tx) error {
		var maxSeq int64
		for _, t := range []string{"songs", "albums", "artists", "playlists"} {
			var m sql.NullInt64
			cond := " WHERE removed_at < ?"
			if t == "songs" {
				cond += " AND hidden_at IS NULL" // hidden songs are never forgotten
			}
			if err := tx.QueryRow("SELECT max(changed_seq) FROM "+t+cond, cut).Scan(&m); err != nil {
				return err
			}
			maxSeq = max(maxSeq, m.Int64)
		}
		if maxSeq == 0 {
			return nil
		}
		for _, q := range []string{
			"DELETE FROM song_artists WHERE song_id IN (SELECT id FROM songs WHERE removed_at < ? AND hidden_at IS NULL)",
			// The hidden playlist entries of a pruned song go with it (BP-PL-01); nothing visible changes.
			"DELETE FROM playlist_songs WHERE song_id IN (SELECT id FROM songs WHERE removed_at < ? AND hidden_at IS NULL)",
			"DELETE FROM playlist_songs WHERE playlist_id IN (SELECT id FROM playlists WHERE removed_at < ?)",
			"DELETE FROM playlists WHERE removed_at < ?",
			// Every user's user data of a pruned item goes with it, as its columns did (BP-AUTH-06).
			"DELETE FROM user_songs WHERE song_id IN (SELECT id FROM songs WHERE removed_at < ? AND hidden_at IS NULL)",
			"DELETE FROM user_albums WHERE album_id IN (SELECT id FROM albums WHERE removed_at < ?)",
			"DELETE FROM user_artists WHERE artist_id IN (SELECT id FROM artists WHERE removed_at < ?)",
			"DELETE FROM songs WHERE removed_at < ? AND hidden_at IS NULL",
			"DELETE FROM album_artists WHERE album_id IN (SELECT id FROM albums WHERE removed_at < ?)",
			"DELETE FROM albums WHERE removed_at < ?",
			"DELETE FROM artists WHERE removed_at < ?",
		} {
			if _, err := tx.Exec(q, cut); err != nil {
				return err
			}
		}
		return store.SetPrunedThrough(tx.Tx, maxSeq)
	})
}

type stringQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func queryStringsCtx(ctx context.Context, db stringQuerier, q string, args ...any) ([]string, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func queryStrings(tx *store.Tx, q string, args ...any) ([]string, error) {
	return queryStringsCtx(context.Background(), tx, q, args...)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
