package web

import (
	"archive/zip"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"segno/internal/app"
	"strconv"
	"strings"
	"time"
	"unicode"

	"segno/internal/auth"
	"segno/internal/catalog"
	"segno/internal/library"
)

// The album download: a zip with the tags from the database written into copies of the
// files, and the cover as folder.<ext>. The library itself is never written (REQ-FS-01).

func searchItems[T any](r *catalog.SearchResult) []T {
	var out []T
	if r == nil {
		return out
	}
	for _, x := range r.Items {
		if t, ok := x.(T); ok {
			out = append(out, t)
		}
	}
	return out
}

// adminAlbumDownload streams a zip of the album: each file copied by ffmpeg without re-encoding, its tags replaced by
// the database's (title, artist, album, album artist, year, track, disc, genres), pictures kept. The library files are
// only read (REQ-FS-01); the copies live in the data directory until they are in the zip.
func (s *Pages) adminAlbumDownload(w http.ResponseWriter, r *http.Request, u auth.User) {
	ctx := r.Context()
	al, songs, err := s.Cat.Album(ctx, u.ID, r.PathValue("id"), true)
	if err != nil || al == nil {
		http.NotFound(w, r)
		return
	}
	if !s.Tools.FFmpeg.OK() {
		http.Error(w, "ffmpeg is not installed", http.StatusServiceUnavailable)
		return
	}
	tmp := filepath.Join(s.Config.DataDir, "cache", "downloads")
	if err := os.MkdirAll(tmp, 0o750); err != nil {
		s.internal(w, r, err)
		return
	}
	name := safeName(al.ArtistName + " - " + al.Name)
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.zip"; filename*=UTF-8''%s.zip`,
		asciiName(name), url.PathEscape(name)))
	zw := zip.NewWriter(w)
	multiDisc := len(al.Discs) > 1
	used := map[string]bool{}
	ids := s.Cat.MusicBrainzIDs(ctx, al.ID)
	if err := s.addFolderImage(ctx, zw, al); err != nil {
		s.Log.Warn("download: folder image", "album", al.ID, "err", err) // the music matters more
	}
	for _, so := range songs {
		abs, ok := app.Confined(s.RootPath(so.LibraryID), so.Path)
		err := fmt.Errorf("file outside the library: %s", so.Path)
		if ok {
			entry := trackFileName(so, multiDisc)
			for n := 2; used[entry]; n++ { // two tracks with one name: "01 - X (2).flac"
				ext := path.Ext(entry)
				entry = strings.TrimSuffix(trackFileName(so, multiDisc), ext) + fmt.Sprintf(" (%d)", n) + ext
			}
			used[entry] = true
			err = s.addTagged(ctx, zw, tmp, abs, entry, so, al, ids)
		}
		if err != nil {
			// No central directory: the connection is cut, so the browser shows a failed download instead of a valid
			// zip with tracks missing.
			s.Log.Warn("download", "album", al.ID, "song", so.ID, "err", err)
			panic(http.ErrAbortHandler)
		}
	}
	zw.Close()
}

// addFolderImage puts the album's cover into the zip as folder.<ext>: the stored original, its own size and format.
func (s *Pages) addFolderImage(ctx context.Context, zw *zip.Writer, al *catalog.Album) error {
	if al.Cover == nil {
		return nil
	}
	ext, _, err := s.Cat.CoverFile(ctx, al.Cover.ID)
	if err != nil {
		return err
	}
	src := library.CoverPath(s.Config.DataDir, al.Cover.ID, ext)
	name := "folder." + ext
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Store, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.Copy(zf, f)
	return err
}

func (s *Pages) addTagged(ctx context.Context, zw *zip.Writer, tmp, abs, entry string, so *catalog.Song, al *catalog.Album, ids catalog.MusicBrainzIDs) error {
	var rnd [8]byte
	rand.Read(rnd[:])
	out := filepath.Join(tmp, hex.EncodeToString(rnd[:])+strings.ToLower(filepath.Ext(abs)))
	defer os.Remove(out)
	maps := "0"
	switch strings.ToLower(filepath.Ext(abs)) {
	case ".ogg", ".oga", ".opus":
		maps = "0:a" // the Ogg muxer refuses a picture stream; the cover is dropped there
	}
	// The tags are replaced by Segno's (a clean copy), including its ReplayGain values and the
	// MusicBrainz ids it read from the files; nothing else of the old tags stays.
	args := []string{"-v", "error", "-nostdin", "-y", "-i", abs, "-map", maps, "-c", "copy", "-map_metadata", "-1"}
	switch strings.ToLower(filepath.Ext(abs)) {
	case ".m4a", ".mp4", ".m4b", ".alac":
		args = append(args, "-movflags", "use_metadata_tags") // else the MP4 muxer drops the free-form tags
	}
	meta := map[string]string{"title": so.Title, "artist": so.ArtistName, "album": al.Name, "album_artist": al.ArtistName}
	if so.Year != nil {
		meta["date"] = strconv.Itoa(*so.Year)
	} else if al.Year != nil {
		meta["date"] = strconv.Itoa(*al.Year)
	}
	if so.Track != nil {
		meta["track"] = strconv.Itoa(*so.Track)
	}
	if so.Disc != nil {
		meta["disc"] = strconv.Itoa(*so.Disc)
	}
	if len(al.Genres) > 0 {
		meta["genre"] = strings.Join(al.Genres, "; ")
	}
	gain := func(key string, v *float64, peak bool) {
		if v == nil {
			return
		}
		if peak {
			meta[key] = strconv.FormatFloat(*v, 'f', 6, 64)
		} else {
			meta[key] = strconv.FormatFloat(*v, 'f', 2, 64) + " dB"
		}
	}
	rg := so.ReplayGain
	gain("REPLAYGAIN_TRACK_GAIN", rg.TrackGainDb, false)
	gain("REPLAYGAIN_TRACK_PEAK", rg.TrackPeak, true)
	gain("REPLAYGAIN_ALBUM_GAIN", rg.AlbumGainDb, false)
	gain("REPLAYGAIN_ALBUM_PEAK", rg.AlbumPeak, true)
	for k, v := range map[string]string{"MUSICBRAINZ_TRACKID": ids.Tracks[so.ID], "MUSICBRAINZ_ALBUMID": ids.Album,
		"MUSICBRAINZ_ALBUMARTISTID": ids.AlbumArtists} {
		if v != "" {
			meta[k] = v
		}
	}
	for k, v := range meta {
		args = append(args, "-metadata", k+"="+v)
	}
	args = append(args, out)
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if b, err := exec.CommandContext(cctx, s.Tools.FFmpeg.Path, args...).CombinedOutput(); err != nil {
		return fmt.Errorf("ffmpeg: %v: %s", err, strings.TrimSpace(string(b)))
	}
	f, err := os.Open(out)
	if err != nil {
		return err
	}
	defer f.Close()
	zf, err := zw.CreateHeader(&zip.FileHeader{Name: entry, Method: zip.Store, Modified: time.Now()})
	if err != nil {
		return err
	}
	_, err = io.Copy(zf, f)
	return err
}

// trackFileName is "01 - Title.flac", in "CD2/" on a multi-disc album.
func trackFileName(so *catalog.Song, multiDisc bool) string {
	n := ""
	if so.Track != nil {
		n = fmt.Sprintf("%02d - ", *so.Track)
	}
	name := safeName(n+so.Title) + strings.ToLower(path.Ext(so.Path))
	if multiDisc && so.Disc != nil {
		return fmt.Sprintf("CD%d/%s", *so.Disc, name)
	}
	return name
}

// safeName makes a file name that works on every system the zip may be unpacked on.
func safeName(s string) string {
	s = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, s)
	s = strings.TrimRight(strings.TrimSpace(s), ".")
	if s == "" {
		return "album"
	}
	if r := []rune(s); len(r) > 120 {
		s = strings.TrimRight(strings.TrimSpace(string(r[:120])), ".")
	}
	return s
}

func asciiName(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 32 || r > 126 || r == '"' || r == '\\' {
			return '_'
		}
		return r
	}, s)
}
