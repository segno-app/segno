package media

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"segno/internal/store"
)

// Gain computes track and album gain with rsgain, one album at a time, newest album first (REQ-RG-01/02, ADR-04).
// rsgain runs in scan-only mode (-s s): it never writes tags (REQ-FS-01). The result is stored per song for the bytes
// it was computed from (rg_for = "<contentHash>/<rsgain version>"), so a replaced file or an rsgain upgrade computes
// again and a failed album is not retried until then or until a full scan. Writing gain moves changed_seq (the feed
// carries the new values) but not the generation.
type Gain struct {
	St      *store.Store
	Rsgain  string // path of rsgain
	Version string // rsgain version
	Root    string // the library root (one, Segno's own)
	Log     *slog.Logger

	mu   sync.Mutex
	busy map[string]bool // albums a worker is computing
	wk   waker
}

// GainWorkers is how many albums are computed at once. rsgain reads whole albums from the library disk; measured on
// a hard disk (12 random albums per run, two rounds): 1 worker ~50 MB/s, 2 ~70 MB/s, 4 ~40 MB/s.
func GainWorkers() int { return min(2, max(1, runtime.NumCPU())) }

// NewGain returns a gain worker; call Run.
func NewGain(st *store.Store, rsgain, version string, root string, log *slog.Logger) *Gain {
	return &Gain{St: st, Rsgain: rsgain, Version: version, Root: root, Log: log, busy: map[string]bool{}}
}

// Wake makes the workers look for pending albums now (after a scan commit).
func (g *Gain) Wake() { g.wk.Wake() }

// Run starts n workers that compute pending albums until ctx ends.
func (g *Gain) Run(ctx context.Context, n int) {
	for range n {
		go loop(ctx, &g.wk, "gain", g.Log, workerIdle, workerBackoff, g.RunOnce)
	}
}

type gainSong struct{ id, lib, path, hash string }

// RunOnce computes the newest pending album no other worker has, if any, and reports whether it found one.
func (g *Gain) RunOnce(ctx context.Context) (bool, error) {
	suffix := "/" + g.Version
	g.mu.Lock()
	busy := make([]string, 0, len(g.busy))
	for id := range g.busy {
		busy = append(busy, id)
	}
	var album string
	// Claimed under the lock, so two workers never take the same album.
	b, _ := json.Marshal(busy)
	err := g.St.R.QueryRowContext(ctx, "SELECT a.id FROM albums a WHERE a.removed_at IS NULL "+
		"AND a.id NOT IN (SELECT value FROM json_each(?)) AND (a.rg_songs != a.song_count "+
		"OR EXISTS (SELECT 1 FROM songs s WHERE s.album_id = a.id AND s.removed_at IS NULL "+
		"AND (s.rg_for IS NULL OR s.rg_for != s.content_hash || ?))) ORDER BY a.created_at DESC, a.id LIMIT 1",
		string(b), suffix).Scan(&album)
	if err == nil {
		g.busy[album] = true
	}
	g.mu.Unlock()
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer func() {
		g.mu.Lock()
		delete(g.busy, album)
		g.mu.Unlock()
	}()
	rows, err := g.St.R.QueryContext(ctx, "SELECT id, library_id, path, content_hash FROM songs WHERE album_id = ? "+
		"AND removed_at IS NULL ORDER BY disc, track, path", album)
	if err != nil {
		return false, err
	}
	var songs []gainSong
	for rows.Next() {
		var s gainSong
		if err := rows.Scan(&s.id, &s.lib, &s.path, &s.hash); err != nil {
			rows.Close()
			return false, err
		}
		songs = append(songs, s)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	tracks, albumGain, runErr := g.compute(ctx, songs)
	if ctx.Err() != nil {
		return true, ctx.Err()
	}
	if runErr != nil && g.Log != nil {
		g.Log.Warn("gain failed", "album", album, "err", runErr)
	}
	return true, g.St.WriteSeq(ctx, func(tx *store.Tx) error {
		for i, s := range songs {
			var rg any // NULL: failed, tags stay in use (REQ-RG-02)
			if runErr == nil {
				b, _ := json.Marshal(tracks[i])
				rg = string(b)
			}
			if _, err := tx.Exec("UPDATE songs SET rg = ?, rg_for = ?, changed_seq = ? WHERE id = ? AND content_hash = ?",
				rg, s.hash+suffix, tx.NextSeq(), s.id, s.hash); err != nil {
				return err
			}
		}
		var rg any
		if runErr == nil {
			b, _ := json.Marshal(albumGain)
			rg = string(b)
		}
		_, err := tx.Exec("UPDATE albums SET rg = ?, rg_songs = ?, changed_seq = ? WHERE id = ?", rg, len(songs), tx.NextSeq(), album)
		return err
	})
}

// trackGain and albumGainJSON are the contract's replayGain members (§4.5).
type trackGain struct {
	TrackGainDb *float64 `json:"trackGainDb"`
	TrackPeak   *float64 `json:"trackPeak"`
	AlbumGainDb *float64 `json:"albumGainDb"`
	AlbumPeak   *float64 `json:"albumPeak"`
}

type albumGainJSON struct {
	AlbumGainDb *float64 `json:"albumGainDb"`
	AlbumPeak   *float64 `json:"albumPeak"`
}

// compute runs `rsgain custom -a -s s -O -q <files>` (ADR-04) and parses its tab-separated output: a header, one row per
// file in argument order, then the "Album" row. Columns: file, loudness, gain dB, peak (linear), peak dB, …
func (g *Gain) compute(ctx context.Context, songs []gainSong) ([]trackGain, albumGainJSON, error) {
	if len(songs) == 0 {
		return nil, albumGainJSON{}, errors.New("no songs")
	}
	args := []string{"-n", "10", g.Rsgain, "custom", "-a", "-s", "s", "-O", "-q"}
	for _, s := range songs {
		args = append(args, filepath.Join(g.Root, filepath.FromSlash(s.path)))
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "nice", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, albumGainJSON{}, fmt.Errorf("rsgain: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
	lines := strings.Split(strings.TrimRight(string(out), "\n"), "\n")
	if len(lines) != len(songs)+2 {
		return nil, albumGainJSON{}, fmt.Errorf("rsgain printed %d lines for %d files", len(lines), len(songs))
	}
	parse := func(line, wantName string) (gain, peak float64, err error) {
		cols := strings.Split(line, "\t")
		if len(cols) < 4 || cols[0] != wantName {
			return 0, 0, fmt.Errorf("unexpected rsgain line %q (want %s)", line, wantName)
		}
		if gain, err = strconv.ParseFloat(strings.TrimSpace(cols[2]), 64); err != nil {
			return 0, 0, err
		}
		peak, err = strconv.ParseFloat(strings.TrimSpace(cols[3]), 64)
		return gain, peak, err
	}
	ag, ap, err := parse(lines[len(lines)-1], "Album")
	if err != nil {
		return nil, albumGainJSON{}, err
	}
	tracks := make([]trackGain, len(songs))
	for i, s := range songs {
		tg, tp, err := parse(lines[i+1], path.Base(s.path))
		if err != nil {
			return nil, albumGainJSON{}, err
		}
		tracks[i] = trackGain{&tg, &tp, &ag, &ap}
	}
	return tracks, albumGainJSON{&ag, &ap}, nil
}
