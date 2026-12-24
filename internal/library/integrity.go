package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"

	"segno/internal/store"
)

// The managed library's integrity (BP-SCAN-05). Segno owns the managed root: albums arrive only through the inbox
// and leave only through Delete, a replacement or a restore, and each of those records the folder it changed as an
// expected change first. An album folder or song file that is gone anywhere else is data corruption (or a bug), never
// a removal to apply: the scan stops before writing anything and the library is halted until a scan finds everything
// in place again, either because the files are back or because the admin accepted the loss on the admin page.

// walkedScope is one scope of a scan, listed before anything is written.
type walkedScope struct {
	scope    string
	dirs     map[string]*Dir
	unlisted []string
	stored   map[string]string // unit dir -> fingerprint
	units    []Unit
}

// ExpectChange records that Segno is about to change the album folder dir of the managed root itself, so the next scan
// applies what it finds there. Call it before the move.
func ExpectChange(ctx context.Context, st *store.Store, lib, dir string, now int64) error {
	_, err := st.W.ExecContext(ctx, "INSERT OR REPLACE INTO expected_changes(library_id, dir, at) VALUES(?, ?, ?)", lib, dir, now)
	return err
}

// ErrHalted is returned by the inbox actions while the managed library is halted.
var ErrHalted = errors.New("the library is halted because files are missing; see the overview page")

// Halted returns the problems that halted library lib, or nil when it is consistent.
func Halted(ctx context.Context, st *store.Store, lib string) []Issue {
	var doc sql.NullString
	st.R.QueryRowContext(ctx, "SELECT halted FROM libraries WHERE id = ?", lib).Scan(&doc)
	if !doc.Valid {
		return nil
	}
	list := []Issue{}
	json.Unmarshal([]byte(doc.String), &list)
	return list
}

// AcceptMissing records every folder the halt names as an expected change, so the next scan removes what is gone there
// (the admin's explicit "remove them from the library", never automatic). It returns how many folders it accepted.
func AcceptMissing(ctx context.Context, st *store.Store, lib string, now int64) (int, error) {
	list := Halted(ctx, st, lib)
	for _, p := range list {
		if err := ExpectChange(ctx, st, lib, p.Path, now); err != nil {
			return 0, err
		}
	}
	return len(list), nil
}

// Reasons of the halt problems (shown on the admin pages).
const (
	MissingFolder = "album folder is gone, but Segno did not move it"
	missingFiles  = "%d of its song files are gone, but Segno did not remove them (first: %s)"
)

// checkManaged lists what is gone from the managed root without an expected change: stored album folders that were
// not found, and stored song files missing from folders that were. Folders that could not be read are not judged.
func (s *Scanner) checkManaged(ctx context.Context, root Root, listed []walkedScope) ([]Issue, error) {
	expected, err := queryStringsR(ctx, s.St.R, "SELECT dir FROM expected_changes WHERE library_id = ?", root.ID)
	if err != nil {
		return nil, err
	}
	isExpected := func(dir string) bool {
		for _, d := range expected {
			if dir == d || strings.HasPrefix(dir, d+"/") {
				return true
			}
		}
		return false
	}
	var out []Issue
	for _, w := range listed {
		found := map[string]bool{}
		for _, u := range w.units {
			found[u.Dir] = true
		}
		gone := map[string]bool{}
		for dir := range w.stored {
			if !found[dir] && !below(dir, w.unlisted) && !isExpected(dir) {
				gone[dir] = true
				out = append(out, Issue{Path: dir, Reason: MissingFolder})
			}
		}
		seen := map[string]bool{}
		for _, d := range w.dirs {
			for _, e := range d.Audio {
				seen[path.Join(d.Rel, e.Name)] = true
			}
		}
		q := "SELECT path FROM songs WHERE " + FilePresent + " AND library_id = ?"
		args := []any{root.ID}
		if w.scope != "" {
			q += " AND " + sqlUnder("path")
			args = append(args, w.scope, w.scope, w.scope)
		}
		paths, err := queryStringsR(ctx, s.St.R, q, args...)
		if err != nil {
			return nil, err
		}
		type miss struct {
			n     int
			first string
		}
		files := map[string]*miss{}
		for _, p := range paths {
			if seen[p] || below(path.Dir(p), w.unlisted) {
				continue
			}
			unit := path.Dir(p) // the stored album folder holding p (units do not overlap), else its own directory
			for d := range w.stored {
				if underDir(p, d) {
					unit = d
					break
				}
			}
			if gone[unit] || isExpected(unit) {
				continue
			}
			m := files[unit]
			if m == nil {
				m = &miss{first: p}
				files[unit] = m
			}
			m.n++
			if p < m.first {
				m.first = p
			}
		}
		for unit, m := range files {
			out = append(out, Issue{Path: unit, Reason: fmt.Sprintf(missingFiles, m.n, path.Base(m.first))})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func queryStringsR(ctx context.Context, db *sql.DB, q string, args ...any) ([]string, error) {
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
