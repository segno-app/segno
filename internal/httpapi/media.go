package httpapi

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"segno/internal/app"
	"strconv"
	"strings"
	"time"

	"segno/internal/catalog"
	"segno/internal/library"
	"segno/internal/media"
)

// media serves a song as the original file or as Ogg Opus (contract §6.1–6.4). Without a transcoder format=opus is
// 404 not_found because the feature is not listed (§2.6).
func (s *Server) media(download bool) handlerFunc {
	return func(w http.ResponseWriter, r *http.Request, p *principal) {
		q := r.URL.Query()
		format := q.Get("format")
		if format != "" && format != "original" && (format != "opus" || s.Trans == nil) {
			s.problem(w, r, http.StatusNotFound, "not_found", "Not found", "format "+format+" is not offered")
			return
		}
		bitrate, offset := 0, int64(0)
		if format == "opus" {
			var err error
			if bitrate, err = media.PickBitrate(q.Get("maxBitrate")); err != nil {
				s.badRequest(w, r, "maxBitrate", err.Error())
				return
			}
			if v := q.Get("offsetMs"); v != "" && !download {
				if offset, err = strconv.ParseInt(v, 10, 64); err != nil || offset < 0 {
					s.badRequest(w, r, "offsetMs", "a number >= 0")
					return
				}
			}
		}
		so, err := s.Cat.Song(r.Context(), p.User.ID, r.PathValue("id"))
		if err != nil {
			s.catalogError(w, r, err)
			return
		}
		abs, ok := app.Confined(s.RootPath(so.LibraryID), so.Path)
		if !ok {
			s.notFound(w, r)
			return
		}
		fi, err := os.Stat(abs)
		if err != nil || fi.Size() != so.File.SizeBytes || fi.ModTime().UnixNano() != so.MTime {
			// The file changed since the last scan: rescan its directory and let the client retry.
			if s.Scans != nil {
				s.Scans.Request(context.WithoutCancel(r.Context()), library.Request{LibraryID: so.LibraryID,
					Scopes: []string{library.Scope(path.Dir(so.Path))}}, library.TriggerChange)
			}
			w.Header().Set("Retry-After", "10")
			s.problem(w, r, http.StatusServiceUnavailable, "unavailable", "File changed", "The file changed; it is being rescanned.")
			return
		}
		// BP-TX-02: an Opus original at or below the requested bitrate is sent as it is.
		if format == "opus" && !(so.File.Codec == "opus" && so.File.BitRate > 0 && so.File.BitRate <= int64(bitrate) && offset == 0) {
			s.transcode(w, r, p, so, abs, bitrate, offset, download)
			return
		}
		f, err := os.Open(abs)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		defer f.Close()
		h := w.Header()
		h.Set("Content-Type", so.File.ContentType)
		h.Set("Segno-Audio-Codec", so.File.Codec)
		h.Set("Segno-Audio-Bitrate", strconv.FormatInt(so.File.BitRate, 10))
		h.Set("Segno-Audio-Sample-Rate", strconv.Itoa(so.File.SampleRate))
		h.Set("Segno-Audio-Channels", strconv.Itoa(so.File.Channels))
		h.Set("Segno-Duration-Ms", strconv.FormatInt(so.DurationMs, 10))
		h.Set("Segno-Total-Length", strconv.FormatInt(fi.Size(), 10))
		h.Set("Segno-Transcode-State", "original")
		h.Set("ETag", `"`+so.File.ContentHash+`"`)
		h.Set("Cache-Control", "private, no-cache")
		if download {
			setDisposition(h, so, so.File.Suffix)
		}
		s.serveContent(w, r, fi.ModTime(), f)
	}
}

func setDisposition(h http.Header, so *catalog.Song, suffix string) {
	name := so.Title + "." + suffix // from the song, not the file path (BP-SEC-01)
	if so.Track != nil {
		name = strconv.Itoa(*so.Track) + " " + name
	}
	h.Set("Content-Disposition", "attachment; filename*=UTF-8''"+url.PathEscape(name))
}

// transcode serves format=opus (contract §6.1–6.4, BP-TX-02..08): a complete transcode like a static file; an uncached
// one streamed while it is produced (stream) or prepared in the background with 202 (download); offsetMs streamed
// from ffmpeg and never cached.
func (s *Server) transcode(w http.ResponseWriter, r *http.Request, p *principal, so *catalog.Song, abs string, bitrate int, offset int64,
	download bool) {
	t := s.Trans
	key := t.Key(so.File.ContentHash, bitrate, offset, so.Title, so.ArtistName, so.AlbumName)
	job := media.OpusJob{Input: abs, SampleRate: so.File.SampleRate, Channels: so.File.Channels, Bitrate: bitrate,
		OffsetMs: offset, Title: so.Title, Artist: so.ArtistName, Album: so.AlbumName}
	if so.SampleCount != nil {
		job.Samples = *so.SampleCount
	} else if so.File.ContentType == "audio/mp4" {
		job.Samples, _ = media.MP4Samples(abs, so.File.SampleRate) // AAC end padding (gapless, ADR-07); 0 = unknown
	}
	dur := max(so.DurationMs-offset, 0)
	src := media.Source{Key: key, Job: job, DurationMs: dur}
	h := w.Header()
	h.Set("Content-Type", "audio/ogg; codecs=opus")
	h.Set("Segno-Audio-Codec", "opus")
	h.Set("Segno-Audio-Sample-Rate", "48000")
	h.Set("Segno-Audio-Channels", strconv.Itoa(min(max(so.File.Channels, 1), 2)))
	h.Set("Segno-Duration-Ms", strconv.FormatInt(dur, 10))
	h.Set("Segno-Transcode-Key", key)
	h.Set("ETag", `"`+key+`"`)
	h.Set("Cache-Control", "private, no-cache")

	if offset > 0 {
		h.Set("Cache-Control", "no-store")
		h.Set("Segno-Transcode-State", "partial")
		h.Set("Segno-Audio-Bitrate", strconv.Itoa(bitrate))
		if r.Method == http.MethodHead {
			return
		}
		out, err := t.OffsetStream(r.Context(), job)
		if err != nil {
			s.busy(w, r, err, 5)
			return
		}
		defer out.Close()
		w.WriteHeader(http.StatusOK)
		// A stalled client must not hold a stream slot for long (BP-TX-04).
		rc := http.NewResponseController(w)
		dw := writerFunc(func(b []byte) (int, error) {
			rc.SetWriteDeadline(time.Now().Add(60 * time.Second))
			return flushWriter{w}.Write(b)
		})
		if _, err := io.Copy(dw, out); err != nil && r.Context().Err() == nil {
			s.Log.Warn("offset transcode", "song", so.ID, "err", err)
			panic(http.ErrAbortHandler) // never end a short stream cleanly
		}
		return
	}

	// Complete: served like an original, Range and If-Range included.
	serveComplete := func() bool {
		f, release, ok := t.OpenComplete(key)
		if !ok {
			return false
		}
		defer release()
		fi, err := f.Stat()
		if err != nil {
			return false
		}
		h.Set("Segno-Transcode-State", "complete")
		h.Set("Segno-Total-Length", strconv.FormatInt(fi.Size(), 10))
		if dur > 0 {
			h.Set("Segno-Audio-Bitrate", strconv.FormatInt(fi.Size()*8000/dur, 10))
		}
		if download {
			setDisposition(h, so, "opus")
		}
		s.serveContent(w, r, fi.ModTime(), f)
		return true
	}
	if serveComplete() {
		return
	}

	if download {
		// BP-TX-07: prepare in the background; HEAD never starts a transcode.
		progress, eta := 0.0, 10
		if r.Method == http.MethodHead {
			if running, p, e := t.Running(key); running {
				progress, eta = p, e
			}
		} else {
			progress, eta = t.Prepare(src)
		}
		h.Set("Retry-After", strconv.Itoa(max(eta, 1)))
		for _, k := range []string{"ETag", "Segno-Transcode-Key", "Content-Type"} {
			h.Del(k)
		}
		h.Set("Cache-Control", "no-store")
		s.awaitReady(key, so.ID, p)
		s.writeJSON(w, r, http.StatusAccepted, map[string]any{"state": "preparing", "progress": progress})
		return
	}

	h.Set("Segno-Transcode-State", "partial")
	h.Set("Segno-Audio-Bitrate", strconv.Itoa(bitrate))
	if r.Method == http.MethodHead {
		return // HEAD never starts a transcode (§6.3)
	}
	if rg := r.Header.Get("Range"); rg != "" && strings.TrimSpace(rg) != "bytes=0-" {
		// No Range on a partial transcode (BP-TX-04). "bytes=0-" is the whole resource and is served as a stream.
		t.StartStream(src)
		_, _, eta := t.Running(key)
		s.unavailable(w, r, max(eta, 1), "The transcode is being produced.")
		return
	}
	tail, err := t.Stream(r.Context(), src)
	if err != nil {
		s.busy(w, r, err, 5)
		return
	}
	if tail == nil { // completed meanwhile
		if !serveComplete() {
			s.unavailable(w, r, 1, "The transcode was just removed.")
		}
		return
	}
	defer tail.Close()
	w.WriteHeader(http.StatusOK)
	fw := flushWriter{w}
	fw.flush() // the headers go out now, not with the first audio bytes
	if err := tail.Copy(r.Context(), fw, func() {}); err != nil && r.Context().Err() == nil {
		panic(http.ErrAbortHandler) // ffmpeg failed: the client must see an incomplete response, not a short file
	}
}

func (s *Server) busy(w http.ResponseWriter, r *http.Request, err error, retry int) {
	if errors.Is(err, media.ErrBusy) || errors.Is(err, context.Canceled) {
		s.unavailable(w, r, retry, "All transcode slots are busy.")
		return
	}
	s.internal(w, r, err)
}

func (s *Server) unavailable(w http.ResponseWriter, r *http.Request, retry int, detail string) {
	h := w.Header()
	for _, k := range []string{"ETag", "Segno-Transcode-Key", "Segno-Transcode-State", "Segno-Duration-Ms", "Segno-Audio-Codec",
		"Segno-Audio-Bitrate", "Segno-Audio-Sample-Rate", "Segno-Audio-Channels"} {
		h.Del(k)
	}
	h.Set("Retry-After", strconv.Itoa(retry))
	s.problem(w, r, http.StatusServiceUnavailable, "unavailable", "Transcode not ready", detail)
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(b []byte) (int, error) {
	n, err := f.w.Write(b)
	f.flush()
	return n, err
}
func (f flushWriter) flush() {
	if fl, ok := f.w.(http.Flusher); ok {
		fl.Flush()
	}
}

// cover serves a cover (contract §6.5): the source bytes for size=original (or no size), else a WebP rendition of the
// smallest offered size at least as large as the one asked for (the largest above 1440, BP-COV-04). Library covers
// live in artwork/albums/<id>.<ext>, uploaded playlist covers in the database.
func (s *Server) cover(w http.ResponseWriter, r *http.Request, p *principal) {
	size := 0
	if v := r.URL.Query().Get("size"); v != "" && v != "original" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 || s.Covers == nil {
			s.badRequest(w, r, "size", "a positive number of pixels (served as the next size in covers.sizes), or original")
			return
		}
		size = media.SnapCoverSize(n)
	}
	id := r.PathValue("id")
	var ext, mime string
	var src func() ([]byte, error)
	err := s.Cat.St.R.QueryRowContext(r.Context(), "SELECT ext, mime FROM covers WHERE id = ?", id).Scan(&ext, &mime)
	if err == nil {
		path := library.CoverPath(s.Config.DataDir, id, ext)
		src = func() ([]byte, error) { return os.ReadFile(path) }
	} else if errors.Is(err, sql.ErrNoRows) {
		var data []byte
		err = s.Cat.St.R.QueryRowContext(r.Context(), "SELECT mime, data FROM uploaded_covers WHERE id = ?", id).Scan(&mime, &data)
		src = func() ([]byte, error) { return data, nil }
	}
	if errors.Is(err, sql.ErrNoRows) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	h := w.Header()
	h.Set("Cache-Control", "private, max-age=31536000, immutable")
	if size == 0 {
		data, err := src()
		if err != nil {
			s.notFound(w, r)
			return
		}
		h.Set("Content-Type", mime)
		h.Set("ETag", catalog.CoverETag(id))
		s.serveContent(w, r, time.Time{}, bytes.NewReader(data))
		return
	}
	// A rendition changes when the renderer does: its ETag holds the renderer version, and only a URL with that version (v=, GET /server
	// covers.version) is cached for good; without it a client revalidates daily.
	if r.URL.Query().Get("v") != s.Covers.Version {
		h.Set("Cache-Control", "private, max-age=86400")
	}
	etag := s.Covers.ETag(id, size)
	if etagMatch(r.Header.Get("If-None-Match"), etag) {
		h.Set("ETag", etag)
		w.WriteHeader(http.StatusNotModified)
		return
	}
	path, err := s.Covers.Render(r.Context(), id, mime, src, size)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer f.Close()
	h.Set("Content-Type", "image/webp")
	h.Set("ETag", etag)
	s.serveContent(w, r, time.Time{}, f)
}

// awaitReady remembers that p's device got 202 for key, so media.ready reaches it when the transcode completes (§11.2).
func (s *Server) awaitReady(key, song string, p *principal) {
	if s.Push == nil {
		return
	}
	s.awaitMedia(key, song, p)
	if _, done := s.Trans.Size(key); done { // completed since the 202 decision: the client's next poll gets it
		s.readyMu.Lock()
		delete(s.ready, key)
		s.readyMu.Unlock()
	}
}

// awaitMedia registers p's device for media.ready about key (a transcode key, or "wf:<songId>").
func (s *Server) awaitMedia(key, song string, p *principal) {
	if s.Push == nil {
		return
	}
	s.readyMu.Lock()
	defer s.readyMu.Unlock()
	if s.ready == nil {
		s.ready = map[string]map[readyWaiter]bool{}
	}
	if s.ready[key] == nil {
		s.ready[key] = map[readyWaiter]bool{}
	}
	s.ready[key][readyWaiter{p.User.ID, p.Device, song}] = true
}

// mediaDone sends media.ready {kind, ids} to every device that waits for key (only when ok) and forgets them.
func (s *Server) mediaDone(key, kind string, ok bool) {
	s.readyMu.Lock()
	waiting := s.ready[key]
	delete(s.ready, key)
	s.readyMu.Unlock()
	if !ok || s.Push == nil {
		return
	}
	for w := range waiting {
		s.Push.Publish(w.user, w.device, "media.ready", map[string]any{"kind": kind, "ids": []string{w.song}})
	}
}

// TranscodeDone is the transcoder's OnDone: media.ready {kind: download}; on a failure the waiters are dropped (their
// next poll starts it again).
func (s *Server) TranscodeDone(key string, err error) { s.mediaDone(key, "download", err == nil) }

// DerivedReady is the derived workers' OnReady: media.ready {kind: waveform} for a requested waveform.
func (s *Server) DerivedReady(kind string, ids []string, ok bool) {
	for _, id := range ids {
		s.mediaDone("wf:"+id, kind, ok)
	}
}

// serveContent is http.ServeContent with an unsatisfiable Range answered as a problem (contract §2.3), Content-Range kept.
func (s *Server) serveContent(w http.ResponseWriter, r *http.Request, modTime time.Time, content io.ReadSeeker) {
	http.ServeContent(&rangeWriter{ResponseWriter: w, s: s, r: r}, r, "", modTime, content)
}

type rangeWriter struct {
	http.ResponseWriter
	s       *Server
	r       *http.Request
	refused bool // the problem is written; ServeContent's own text is dropped
}

func (w *rangeWriter) WriteHeader(status int) {
	if status != http.StatusRequestedRangeNotSatisfiable {
		w.ResponseWriter.WriteHeader(status)
		return
	}
	w.refused = true
	for k := range w.Header() { // the media's own headers do not describe the problem
		if k == "Content-Disposition" || k == "Last-Modified" || strings.HasPrefix(k, "Segno-") && k != "Segno-Server-Time" {
			w.Header().Del(k)
		}
	}
	w.s.problem(w.ResponseWriter, w.r, status, "range_not_satisfiable", "Range not satisfiable", "")
}

func (w *rangeWriter) Write(b []byte) (int, error) {
	if w.refused {
		return len(b), nil
	}
	return w.ResponseWriter.Write(b)
}

// ReadFrom keeps the file copy in the kernel (sendfile) where the inner writer can.
func (w *rangeWriter) ReadFrom(src io.Reader) (int64, error) { return io.Copy(w.ResponseWriter, src) }

func (w *rangeWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
