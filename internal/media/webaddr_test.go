package media

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

// anyAddr lets a test's web sources reach its own servers on this machine.
func anyAddr(t *testing.T) {
	t.Helper()
	old := publicAddr
	publicAddr = func(netip.Addr) bool { return true }
	t.Cleanup(func() { publicAddr = old })
}

// BP-SEC-06: the address of an image in a web source's answer never leads into the home network.
func TestPublicAddr(t *testing.T) {
	for a, want := range map[string]bool{
		"1.1.1.1": true, "2606:4700::1111": true, "::ffff:1.1.1.1": true,
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "::": false, "10.1.2.3": false, "172.17.0.1": false,
		"169.254.169.254": false, "fe80::1": false, "fd00::1": false, "100.100.1.1": false,
		"224.0.0.1": false, "255.255.255.255": false, "::ffff:10.1.2.3": false,
		"64:ff9b::a01:203": false, "2002:a01:203::1": false,
	} {
		if got := publicAddr(netip.MustParseAddr(a)); got != want {
			t.Errorf("%s: public %v", a, got)
		}
	}
}

func TestWebImagesStayOutside(t *testing.T) {
	var hits atomic.Int32
	inside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer inside.Close()
	if _, err := webGet(context.Background(), webClient, inside.URL, 1<<10); !errors.Is(err, errNotPublic) {
		t.Errorf("web source: %v", err)
	}
	tr := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"status":"success","response":{"group":{"wikiImage":"` +
			strings.Replace(inside.URL, "127.0.0.1", "localhost", 1) + `/admin"}}}`))
	}))
	defer tr.Close()
	src := NewTracker(tr.URL, "k") // the tracker itself may be anywhere: its address is the admin's own setting
	src.Gap = 0
	if data, err := src.Fetch(context.Background(), ArtRequest{Kind: "album", AlbumID: "7"}); data != nil || err != nil {
		t.Errorf("tracker image inside: %v, want none", err)
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("%d requests reached the server inside", n)
	}
}
