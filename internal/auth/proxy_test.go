package auth

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

// BP-AUTH-13: forwarded headers count only from a trusted proxy, and only what the proxies themselves wrote.
func TestBehindProxy(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32"), netip.MustParsePrefix("172.16.0.0/12")}
	for _, c := range []struct {
		remote, xff, proto, addr string
		https                    bool
	}{
		{"127.0.0.1:5000", "203.0.113.9", "https", "203.0.113.9", true},
		{"[::ffff:127.0.0.1]:5000", "203.0.113.9", "http", "203.0.113.9", false},
		{"127.0.0.1:5000", "1.1.1.1, 203.0.113.9", "https", "203.0.113.9", true},         // the client sent 1.1.1.1 itself
		{"127.0.0.1:5000", "1.1.1.1, 203.0.113.9, 172.18.0.2", "", "203.0.113.9", false}, // two proxies
		{"127.0.0.1:5000", "2001:db8:1:2:3:4:5:6", "https", "2001:db8:1:2::/64", true},   // IPv6 by its /64
		{"127.0.0.1:5000", "203.0.113.9, nonsense", "", "127.0.0.1", false},              // unreadable: the proxy's own
		{"127.0.0.1:5000", "", "", "127.0.0.1", false},                                   // the proxy says nothing
		{"10.0.0.20:5000", "203.0.113.9", "https", "10.0.0.20", false},                   // anyone else is not believed
		{"[2001:db8:9:9::1]:5000", "203.0.113.9", "https", "2001:db8:9:9::/64", false},
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		r.Header.Set("X-Forwarded-Proto", c.proto)
		BehindProxy(trusted, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if a, s := ClientAddr(r), HTTPS(r); a != c.addr || s != c.https {
				t.Errorf("%+v: address %s, https %v", c, a, s)
			}
		})).ServeHTTP(httptest.NewRecorder(), r)
	}
	r := httptest.NewRequest("GET", "/", nil)
	r.TLS = &tls.ConnectionState{}
	if !HTTPS(r) {
		t.Error("a TLS connection is not HTTPS")
	}
}

// BP-AUTH-03: a sign-in body that never ends is given up after signInBody; the next request on a normal connection works.
func TestReadSignInDeadline(t *testing.T) {
	defer func(d time.Duration) { signInBody = d }(signInBody)
	signInBody = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ReadSignIn(w, r)
		b, err := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s %v", b, err != nil)
	}))
	defer srv.Close()
	c, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprint(c, "POST / HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\nabc")
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("no answer to a body that stops: %v", err)
	}
	if b, _ := io.ReadAll(res.Body); string(b) != "abc true" {
		t.Errorf("got %q", b)
	}
	for range 2 { // the deadline does not outlive the request on a kept connection
		res, err := srv.Client().Post(srv.URL, "text/plain", strings.NewReader("whole"))
		if err != nil {
			t.Fatal(err)
		}
		if b, _ := io.ReadAll(res.Body); string(b) != "whole false" {
			t.Errorf("got %q", b)
		}
		res.Body.Close()
		time.Sleep(2 * signInBody)
	}
}

// An upload that came through the proxy leaves no temporary file behind (BP-AUTH-13).
func TestBehindProxyRemovesUploads(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	kept := 0
	srv := httptest.NewServer(BehindProxy([]netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")},
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if err := r.ParseMultipartForm(1 << 10); err != nil {
				t.Error(err)
			}
			files, _ := os.ReadDir(tmp)
			kept = len(files)
		})))
	defer srv.Close()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", "a.jpg")
	part.Write(make([]byte, 1<<20))
	mw.Close()
	req, _ := http.NewRequest("POST", srv.URL, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("X-Forwarded-For", "203.0.113.9")
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	srv.Close() // waits for the handler
	if files, _ := os.ReadDir(tmp); kept != 1 || len(files) != 0 {
		t.Errorf("%d temporary files during the upload, %d after it", kept, len(files))
	}
}
