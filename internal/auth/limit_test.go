package auth

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

// BP-AUTH-03: a rolling window per address; running checks count; addresses are separate; the cap holds.
func TestLimiter(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	l := NewLimiter(func() time.Time { return now })
	fail := func(addr string) {
		t.Helper()
		if ok, _ := l.Begin(addr); !ok {
			t.Fatalf("%s refused early", addr)
		}
		l.End(addr, true)
	}
	for i := range LimitFailures {
		fail("a")
		if i == 0 {
			now = now.Add(5 * time.Minute) // the first failure is 5 minutes older than the rest
		}
	}
	if ok, retry := l.Begin("a"); ok || retry != 10*time.Minute {
		t.Fatalf("past the limit: %v %v", ok, retry)
	}
	if ok, _ := l.Begin("b"); !ok {
		t.Fatal("another address refused")
	}
	l.End("b", false)
	now = now.Add(10 * time.Minute) // the oldest failure leaves the window: one more try
	fail("a")
	if ok, _ := l.Begin("a"); ok {
		t.Fatal("the freed try was not counted")
	}
	// Running checks count: a burst gets no more than the limit.
	allowed := 0
	for range 3 * LimitFailures {
		if ok, _ := l.Begin("c"); ok {
			allowed++
		}
	}
	if allowed != LimitFailures {
		t.Fatalf("burst: %d allowed", allowed)
	}
	for range allowed {
		l.End("c", false)
	}
	if ok, _ := l.Begin("c"); !ok {
		t.Fatal("refused after the burst ended without failures")
	}
	l.End("c", false)
	// The cap holds under a flood of addresses.
	for i := range limitKeys + 50 {
		fail("10.0." + strconv.Itoa(i/256) + "." + strconv.Itoa(i%256))
	}
	if n := len(l.addrs); n > limitKeys {
		t.Fatalf("%d addresses kept", n)
	}
	if RetryAfter(1500*time.Millisecond) != "2" || RetryAfter(0) != "1" {
		t.Error("RetryAfter rounding")
	}
}

// The address is the connection's; forwarded headers are ignored; IPv6 counts by its /64.
func TestClientAddr(t *testing.T) {
	r, _ := http.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-For", "1.2.3.4")
	for remote, want := range map[string]string{
		"192.0.2.7:51234":            "192.0.2.7",
		"[2001:db8:1:2:3:4:5:6]:443": "2001:db8:1:2::/64",
		"[2001:db8:1:2:ffff::1]:443": "2001:db8:1:2::/64",
		"[::ffff:192.0.2.7]:80":      "::ffff:192.0.2.7",
	} {
		r.RemoteAddr = remote
		if got := ClientAddr(r); got != want {
			t.Errorf("%s: %s, want %s", remote, got, want)
		}
	}
}
