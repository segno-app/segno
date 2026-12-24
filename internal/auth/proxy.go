package auth

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

type httpsKey struct{}

// BehindProxy makes a request that a trusted reverse proxy passed on look like the client's own (BP-AUTH-13): its
// RemoteAddr is the last X-Forwarded-For address that is not a trusted proxy, and HTTPS goes by X-Forwarded-Proto. From
// any other address the headers mean nothing, since every client can send them.
func BehindProxy(trusted []netip.Prefix, next http.Handler) http.Handler {
	if len(trusted) == 0 {
		return next
	}
	isProxy := func(a netip.Addr) bool {
		for _, p := range trusted {
			if p.Contains(a) {
				return true
			}
		}
		return false
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := netip.ParseAddrPort(r.RemoteAddr)
		if err != nil || !isProxy(conn.Addr().Unmap()) {
			next.ServeHTTP(w, r)
			return
		}
		if last(r.Header.Values("X-Forwarded-Proto")) == "https" {
			r = r.WithContext(context.WithValue(r.Context(), httpsKey{}, true))
		}
		hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		for i := len(hops) - 1; i >= 0; i-- { // each proxy appends the address it saw: only what a trusted one wrote counts
			a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
			if err != nil {
				break
			}
			if a = a.Unmap().WithZone(""); !isProxy(a) {
				r2 := *r
				r2.RemoteAddr = net.JoinHostPort(a.String(), "0")
				r = &r2
				break
			}
		}
		next.ServeHTTP(w, r)
		if r.MultipartForm != nil { // net/http removes an upload's temporary files only from its own copy of the request
			r.MultipartForm.RemoveAll()
		}
	})
}

// last is the last element of a comma-separated header that may come in several lines.
func last(values []string) string {
	all := strings.Split(strings.Join(values, ","), ",")
	return strings.ToLower(strings.TrimSpace(all[len(all)-1]))
}

// HTTPS reports whether the client's connection is encrypted: to Segno itself, or to the trusted proxy (BP-AUTH-13).
func HTTPS(r *http.Request) bool {
	return r.TLS != nil || r.Context().Value(httpsKey{}) != nil
}

// signInBody is how long a sign-in's body may take to arrive (a variable for its test).
var signInBody = 10 * time.Second

// ReadSignIn reads the body of a sign-in request, which comes from anyone, within signInBody, so that a body sent byte by
// byte holds neither the connection nor its place in the Limiter (BP-AUTH-03). The handler then reads r.Body as usual and
// gets the error, if there was one.
func ReadSignIn(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(signInBody))
	data, err := io.ReadAll(r.Body)
	if err != nil { // the deadline stays: the rest of the body is not waited for either
		r.Body = io.NopCloser(io.MultiReader(bytes.NewReader(data), failingReader{err}))
		return
	}
	rc.SetReadDeadline(time.Time{})
	r.Body = io.NopCloser(bytes.NewReader(data))
}

type failingReader struct{ err error }

func (f failingReader) Read([]byte) (int, error) { return 0, f.err }
