package media

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"segno/internal/library"
	"segno/internal/store"
)

// Playlist pictures (contract §7.9.15, BP-CONN-08): a playlist without an uploaded cover
// gets a picture made by Segno, a Shelf for an album list and a Fan for a track list, on a transparent canvas (PNG with
// alpha: a colour backdrop would clash with the apps' own artwork-tinted backgrounds, so every surface puts the
// picture on its own neutral tile). The picture is stored like an uploaded cover (bytes in the database, ADR-03), marked
// generated, and rebuilt in the background only when what it is made from changes.

// GeneratedCoverPrefix starts the cover id of a generated playlist picture (renditions keep its alpha).
const GeneratedCoverPrefix = "pg_"

const (
	artSize      = 600
	artVersion   = "v4-fill" // part of the key: a new rendering style regenerates every picture (v4: fill the square)
	albumListPct = 80        // an album list: at least this share of the songs sit in runs that hold their whole album
)

// PlaylistArt renders and stores playlist pictures. Bin is the ImageMagick 7 magick command.
type PlaylistArt struct {
	St      *store.Store
	DataDir string
	Bin     string
	Log     *slog.Logger
	Now     func() time.Time

	mu      sync.Mutex
	pending map[string]bool
	wake    chan struct{}
}

// NewPlaylistArt returns the playlist-picture worker when ImageMagick 7 is available; nil without it (playlists
// without an upload then keep cover null and send their mosaic).
func NewPlaylistArt(st *store.Store, dataDir string, tools Tools, log *slog.Logger) *PlaylistArt {
	if !tools.Magick.OK() {
		return nil
	}
	return &PlaylistArt{St: st, DataDir: dataDir, Bin: tools.Magick.Path, Log: log, Now: time.Now, pending: map[string]bool{},
		wake: make(chan struct{}, 1)}
}

// Poke asks for playlist id's picture to be checked (after a playlist write); it never blocks.
func (a *PlaylistArt) Poke(id string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.pending[id] = true
	a.mu.Unlock()
	select {
	case a.wake <- struct{}{}:
	default:
	}
}

// Run checks every playlist once, then the poked ones, until ctx ends.
func (a *PlaylistArt) Run(ctx context.Context) {
	rows, err := a.St.R.QueryContext(ctx, "SELECT id FROM playlists WHERE removed_at IS NULL")
	if err == nil {
		for rows.Next() {
			var id string
			if rows.Scan(&id) == nil {
				a.Poke(id)
			}
		}
		rows.Close()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.wake:
		}
		a.mu.Lock()
		ids := make([]string, 0, len(a.pending))
		for id := range a.pending {
			ids = append(ids, id)
		}
		a.pending = map[string]bool{}
		a.mu.Unlock()
		for _, id := range ids {
			if err := a.Refresh(ctx, id); err != nil && ctx.Err() == nil && a.Log != nil {
				a.Log.Error("playlist picture", "playlist", id, "err", err)
			}
		}
	}
}

// artAlbum is one album a picture is made from.
type artAlbum struct {
	id, cover, ext, accent string
}

// plan is what the playlist's picture is made from: the style and the albums (with covers).
type plan struct {
	style  string // shelf | fan
	albums []artAlbum
}

func (p plan) key() string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|%s|", artVersion, p.style)
	for _, a := range p.albums {
		fmt.Fprintf(h, "%s,", a.cover)
	}
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// planFor reads the playlist's songs and decides the style and the albums (contract §7.9.15).
func (a *PlaylistArt) planFor(ctx context.Context, id string) (plan, error) {
	rows, err := a.St.R.QueryContext(ctx, "SELECT s.id, s.album_id FROM playlist_songs ps JOIN songs s ON s.id = ps.song_id "+
		"AND s.removed_at IS NULL WHERE ps.playlist_id = ? ORDER BY ps.pos", id)
	if err != nil {
		return plan{}, err
	}
	var songs, albums []string
	for rows.Next() {
		var so, al string
		if rows.Scan(&so, &al) == nil {
			songs, albums = append(songs, so), append(albums, strings.TrimSpace(al))
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return plan{}, err
	}
	var order []string
	seen := map[string]bool{}
	for _, al := range albums {
		if al != "" && !seen[al] {
			seen[al] = true
			order = append(order, al)
		}
	}
	counts := map[string]int{}
	for _, al := range order {
		var n int
		a.St.R.QueryRowContext(ctx, "SELECT count(*) FROM songs WHERE album_id = ? AND removed_at IS NULL", al).Scan(&n)
		counts[al] = n
	}
	p := plan{style: "fan"}
	if isAlbumList(songs, albums, counts) {
		p.style = "shelf"
	}
	want := 4
	if p.style == "shelf" {
		want = 3
	}
	for _, al := range order {
		var cover, ext, accent sql.NullString
		a.St.R.QueryRowContext(ctx, "SELECT c.id, c.ext, c.accent FROM albums a JOIN covers c ON c.id = "+library.AlbumCover+
			" WHERE a.id = ?", al).Scan(&cover, &ext, &accent)
		if cover.Valid && len(p.albums) < want {
			p.albums = append(p.albums, artAlbum{id: al, cover: cover.String, ext: ext.String, accent: accent.String})
		}
	}
	return p, nil
}

// isAlbumList: at least albumListPct % of the songs sit in runs (consecutive songs of one album) that hold every
// live track of their album.
func isAlbumList(songs, albums []string, counts map[string]int) bool {
	if len(songs) == 0 {
		return false
	}
	whole := 0
	for i := 0; i < len(songs); {
		j := i
		for j+1 < len(songs) && albums[j+1] != "" && albums[j+1] == albums[i] {
			j++
		}
		if albums[i] != "" {
			distinct := map[string]bool{}
			for k := i; k <= j; k++ {
				distinct[songs[k]] = true
			}
			if n := counts[albums[i]]; n > 0 && len(distinct) >= n {
				whole += j - i + 1
			}
		}
		i = j + 1
	}
	return whole*100 >= albumListPct*len(songs)
}

// args is the ImageMagick command line for p (output: PNG with alpha on stdout).
func (a *PlaylistArt) args(p plan) []string {
	args := []string{"-size", fmt.Sprintf("%dx%d", artSize, artSize), "xc:none"}
	path := func(al artAlbum) string { return library.CoverPath(a.DataDir, al.cover, al.ext) }
	switch p.style {
	case "shelf":
		// 330 px covers overlapping at x = 0 / 135 / 270, album 1 in the middle and on top,
		// album 2 left, album 3 right; two albums: album 2 left at 67, album 1 on top at 202 (centred).
		pos := map[int]int{0: 135, 1: 0, 2: 270}
		order := []int{1, 2, 0} // drawn back to front: the sides first, album 1 last
		if len(p.albums) == 2 {
			pos, order = map[int]int{0: 202, 1: 67}, []int{1, 0}
		}
		for _, i := range order {
			if i >= len(p.albums) {
				continue
			}
			args = append(args, "(", path(p.albums[i]), "-resize", "330x330^", "-gravity", "center", "-extent", "330x330", "+gravity",
				"(", "+clone", "-background", "black", "-shadow", "75x16+0+12", ")", "+swap", "-background", "none",
				"-layers", "merge", "+repage", ")",
				// the merged layer has the shadow's margin (2σ = 32) left of and around the cover: left edge at x
				"-gravity", "west", "-geometry", fmt.Sprintf("%+d+12", pos[i]-32), "-composite", "+gravity")
		}
	default:
		rot := []string{"4", "-5", "12", "-14"}
		x := []int{24, -28, 80, -80} // 340 px covers, nothing cut
		for i := len(p.albums) - 1; i >= 0; i-- {
			args = append(args, "(", path(p.albums[i]), "-resize", "340x340^", "-gravity", "center", "-extent", "340x340", "+gravity",
				"-background", "none", "-rotate", rot[i],
				"(", "+clone", "-background", "black", "-shadow", "70x14+0+10", ")", "+swap", "-background", "none",
				"-layers", "merge", "+repage", ")",
				"-gravity", "center", "-geometry", fmt.Sprintf("%+d+11", x[i]), "-composite", "+gravity")
		}
	}
	return append(args, "-strip", "png:-")
}

// Refresh rebuilds playlist id's picture when its key changed; the old picture stays until the new one is stored.
func (a *PlaylistArt) Refresh(ctx context.Context, id string) error {
	var oldKey sql.NullString
	if err := a.St.R.QueryRowContext(ctx, "SELECT gen_key FROM playlists WHERE id = ? AND removed_at IS NULL", id).Scan(&oldKey); err != nil {
		return nil // gone
	}
	p, err := a.planFor(ctx, id)
	if err != nil {
		return err
	}
	if len(p.albums) == 0 {
		if oldKey.Valid {
			return a.set(ctx, id, "", "")
		}
		return nil
	}
	key := p.key()
	if oldKey.String == key {
		return nil
	}
	if len(p.albums) == 1 { // one album: its cover as is, no backdrop
		return a.set(ctx, id, p.albums[0].cover, key)
	}
	cctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	cmd := exec.CommandContext(cctx, a.Bin, append(slices.Clone(magickLimits), a.args(p)...)...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %v: %s", a.Bin, err, strings.TrimSpace(errb.String()))
	}
	cover := GeneratedCoverPrefix + key
	if err := a.St.WriteSeq(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("INSERT INTO uploaded_covers(id, mime, width, height, data, created_at, generated) VALUES(?, 'image/png', ?, ?, ?, ?, 1) "+
			"ON CONFLICT DO NOTHING", cover, artSize, artSize, out.Bytes(), a.Now().UnixMilli())
		return err
	}); err != nil {
		return err
	}
	if a.Log != nil {
		a.Log.Info("playlist picture", "playlist", id, "style", p.style, "albums", len(p.albums), "cover", cover)
	}
	return a.set(ctx, id, cover, key)
}

// ClearGeneratedPlaylistArt clears previously generated playlist pictures (keeping explicit cover_id uploads) when
// ImageMagick 7 is unavailable so playlists fall back to their live mosaic rather than serving stale generated covers.
func ClearGeneratedPlaylistArt(ctx context.Context, st *store.Store) error {
	return st.WriteSeq(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT id FROM playlists WHERE removed_at IS NULL AND (gen_cover_id IS NOT NULL OR gen_key IS NOT NULL)")
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, id := range ids {
			if _, err := tx.Exec("UPDATE playlists SET gen_cover_id = NULL, gen_key = NULL, changed_seq = ? WHERE id = ?", tx.NextSeq(), id); err != nil {
				return err
			}
			tx.MarkContent()
		}
		_, err = tx.Exec("DELETE FROM uploaded_covers WHERE generated = 1")
		return err
	})
}

// set points the playlist at its picture (no version step: the change reaches the apps through the feed) and drops
// generated pictures nothing uses any more.
func (a *PlaylistArt) set(ctx context.Context, id, cover, key string) error {
	return a.St.WriteSeq(ctx, func(tx *store.Tx) error {
		if _, err := tx.Exec("UPDATE playlists SET gen_cover_id = nullif(?, ''), gen_key = nullif(?, ''), changed_seq = ? WHERE id = ?",
			cover, key, tx.NextSeq(), id); err != nil {
			return err
		}
		tx.MarkContent()
		_, err := tx.Exec("DELETE FROM uploaded_covers WHERE generated = 1 AND id NOT IN " +
			"(SELECT gen_cover_id FROM playlists WHERE gen_cover_id IS NOT NULL)")
		return err
	})
}
