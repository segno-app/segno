package httpapi

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"segno/internal/catalog"
	"segno/internal/media"
)

// Opus over HTTP (contract §6.1–6.4: first play partial, second play complete with Range).
func TestAPITranscode(t *testing.T) {
	e := newAPI(t)
	ids := e.songIDs("First")
	var so catalog.Song
	e.song(ids[0], &so)
	path := "/api/v1/songs/" + ids[0]

	// HEAD never starts a transcode.
	w := e.do("HEAD", path+"/stream?format=opus", "", 200, nil)
	key := w.Header().Get("Segno-Transcode-Key")
	if w.Header().Get("Segno-Transcode-State") != "partial" || key == "" {
		t.Fatalf("HEAD: %v", w.Header())
	}
	if running, _, _ := e.trans.Running(key); running {
		t.Error("HEAD started a transcode")
	}

	// First play: partial, streamed while produced, gapless length.
	w = e.do("GET", path+"/stream?format=opus&maxBitrate=130000", "", 200, nil)
	h := w.Header()
	if h.Get("Segno-Transcode-State") != "partial" || h.Get("Content-Length") != "" || h.Get("Accept-Ranges") != "" ||
		h.Get("Segno-Transcode-Key") != key || h.Get("Segno-Duration-Ms") != "500" || h.Get("Content-Type") != "audio/ogg; codecs=opus" {
		t.Errorf("partial headers: %v", h)
	}
	first := w.Body.Bytes()
	if n, err := media.OggOpusLength(bytes.NewReader(first)); err != nil || n != media.OpusSamples(*so.SampleCount, so.File.SampleRate) {
		t.Errorf("Opus length %d (%v)", n, err)
	}
	// Second play: complete, Range works, same bytes.
	w = e.do("GET", path+"/stream?format=opus", "", 200, nil)
	if w.Header().Get("Segno-Transcode-State") != "complete" || !bytes.Equal(w.Body.Bytes(), first) ||
		w.Header().Get("Segno-Total-Length") == "" || w.Header().Get("ETag") != `"`+key+`"` {
		t.Errorf("complete: %v", w.Header())
	}
	w = e.do("GET", path+"/stream?format=opus", "", 206, nil, "Range", "bytes=0-3")
	if w.Body.String() != "OggS" {
		t.Errorf("range: %q", w.Body.String())
	}

	// offsetMs: its own key, not cached.
	w = e.do("GET", path+"/stream?format=opus&offsetMs=250", "", 200, nil)
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Segno-Transcode-Key") == key ||
		!bytes.HasPrefix(w.Body.Bytes(), []byte("OggS")) || w.Header().Get("Segno-Duration-Ms") != "250" {
		t.Errorf("offset: %v", w.Header())
	}
	if n, _ := media.OggOpusLength(bytes.NewReader(w.Body.Bytes())); n != 24000-250*48 {
		t.Errorf("offset length %d, want %d", n, 24000-250*48)
	}

	// Downloads: 202 while preparing, then complete with Content-Disposition.
	dl := path + "/download?format=opus&maxBitrate=64000"
	w = e.do("GET", dl, "", 202, nil)
	var prep struct {
		State    string
		Progress float64
	}
	json.Unmarshal(w.Body.Bytes(), &prep)
	if prep.State != "preparing" || w.Header().Get("Retry-After") == "" {
		t.Errorf("202: %s %v", w.Body.String(), w.Header())
	}
	for i := 0; ; i++ {
		if w = e.req("GET", dl, ""); w.Code == 200 {
			break
		}
		if i > 200 {
			t.Fatalf("download never ready: %d", w.Code)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.HasPrefix(w.Header().Get("Content-Disposition"), "attachment") || w.Header().Get("Segno-Transcode-State") != "complete" {
		t.Errorf("download: %v", w.Header())
	}

	e.do("GET", path+"/stream?format=mp3", "", 404, nil)
	e.do("GET", path+"/stream?format=opus&maxBitrate=x", "", 400, nil)
}
