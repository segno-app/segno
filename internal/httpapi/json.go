package httpapi

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
)

// writeJSON writes v as JSON. For a 200 GET it adds a strong ETag (a hash of the body, unless the handler set one;
// contract §2.7, BP-ETAG-01) and answers 304 on If-None-Match; bodies over 1 KB are gzipped when the client
// accepts it (BP-OPS-02).
func (s *Server) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		s.Log.Error("encode response", "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	h := w.Header()
	h.Set("Content-Type", "application/json")
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "private, no-cache")
	}
	if status == http.StatusOK && (r.Method == http.MethodGet || r.Method == http.MethodHead) && h.Get("Cache-Control") != "no-store" {
		if h.Get("ETag") == "" {
			h.Set("ETag", bodyETag(b))
		}
		if etagMatch(r.Header.Get("If-None-Match"), h.Get("ETag")) {
			h.Del("Content-Type")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	if len(b) > 1024 && acceptsGzip(r) {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		zw.Write(b)
		zw.Close()
		b = buf.Bytes()
		h.Set("Content-Encoding", "gzip")
		h.Add("Vary", "Accept-Encoding")
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		w.Write(b)
	}
}

// bodyETag is the strong ETag of a JSON body: a hash of its bytes.
func bodyETag(b []byte) string {
	sum := sha256.Sum256(b)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

// etagMatch is the weak comparison of If-None-Match (RFC 9110 §13.1.2): W/ is ignored on both sides.
func etagMatch(inm, etag string) bool {
	etag = strings.TrimPrefix(etag, "W/")
	if inm == "" || etag == "" {
		return false
	}
	for _, t := range strings.Split(inm, ",") {
		t = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(t), "W/"))
		if t == etag || t == "*" {
			return true
		}
	}
	return false
}

func acceptsGzip(r *http.Request) bool {
	for _, p := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		p = strings.TrimSpace(p)
		if p == "gzip" || strings.HasPrefix(p, "gzip;") && !strings.Contains(p, "q=0") {
			return true
		}
	}
	return false
}

// readJSON decodes the request body into v; on failure it writes the problem and returns false.
func (s *Server) readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	err := json.NewDecoder(r.Body).Decode(v)
	if err == nil {
		return true
	}
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		s.problemExt(w, r, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body too large", "",
			map[string]any{"limit": BodyBytes})
		return false
	}
	s.badRequest(w, r, "body", "not valid JSON: "+err.Error())
	return false
}

func (s *Server) problem(w http.ResponseWriter, r *http.Request, status int, code, title, detail string) {
	s.problemExt(w, r, status, code, title, detail, nil)
}

// problemExt writes a problem with extension members (contract §2.3).
func (s *Server) problemExt(w http.ResponseWriter, r *http.Request, status int, code, title, detail string, ext map[string]any) {
	body := map[string]any{"type": "urn:segno:problem:" + code, "title": title, "status": status, "code": code,
		"instance": r.URL.Path}
	if detail != "" {
		body["detail"] = detail
	}
	for k, v := range ext {
		body[k] = v
	}
	b, _ := json.Marshal(body)
	w.Header().Set("Content-Type", "application/problem+json")
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Del("ETag")
	w.WriteHeader(status)
	w.Write(b)
}

func (s *Server) badRequest(w http.ResponseWriter, r *http.Request, field, reason string) {
	s.problemExt(w, r, http.StatusBadRequest, "invalid_request", "Invalid request", field+": "+reason,
		map[string]any{"errors": []map[string]string{{"field": field, "reason": reason}}})
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.problem(w, r, http.StatusNotFound, "not_found", "Not found", "")
}

func (s *Server) internal(w http.ResponseWriter, r *http.Request, err error) {
	s.Log.Error("request", "path", r.URL.Path, "err", err)
	s.problem(w, r, http.StatusInternalServerError, "internal", "Internal error", "")
}
