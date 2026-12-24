package auth

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// Limiter counts failed sign-ins per client address (BP-AUTH-03): after LimitFailures failures within LimitWindow, the
// address is refused until its oldest failure is older than the window. Checks still running count too, so parallel
// attempts get no more. The web login, the first-run form and POST /auth/login share one Limiter.
type Limiter struct {
	Now func() time.Time

	mu    sync.Mutex
	addrs map[string]*limitEntry
}

type limitEntry struct {
	fail    []time.Time // within the window, oldest first, at most LimitFailures
	running int         // checks begun and not ended
}

const (
	LimitFailures = 10
	LimitWindow   = 15 * time.Minute
	limitKeys     = 10000 // addresses kept at most
)

// NewLimiter returns an empty limiter on the given clock.
func NewLimiter(now func() time.Time) *Limiter {
	return &Limiter{Now: now, addrs: map[string]*limitEntry{}}
}

// ClientAddr is the address a request's limit is counted for: the connection's IP without the port (behind a
// trusted proxy the client's, BehindProxy), an IPv6 address cut to its /64.
func ClientAddr(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if ip := net.ParseIP(host); ip != nil && ip.To4() == nil {
		return ip.Mask(net.CIDRMask(64, 128)).String() + "/64"
	}
	return host
}

// Begin reports whether addr may try now and, when it may, counts the check as running until End. When not, retry is
// how long until it may.
func (l *Limiter) Begin(addr string) (ok bool, retry time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.Now()
	e := l.entry(addr, now)
	if len(e.fail)+e.running < LimitFailures {
		e.running++
		return true, 0
	}
	if len(e.fail) < LimitFailures { // only running checks fill it
		return false, time.Second
	}
	return false, e.fail[len(e.fail)-LimitFailures].Add(LimitWindow).Sub(now)
}

// End ends a check Begin allowed; failed records it as a failure.
func (l *Limiter) End(addr string, failed bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.addrs[addr] == nil && !failed {
		return // dropped by the cap meanwhile: nothing to end
	}
	now := l.Now()
	e := l.entry(addr, now)
	if e.running > 0 {
		e.running--
	}
	if failed {
		e.fail = append(e.fail, now)
		if len(e.fail) > LimitFailures {
			e.fail = e.fail[len(e.fail)-LimitFailures:] // more are never needed
		}
	}
	if len(e.fail) == 0 && e.running == 0 {
		delete(l.addrs, addr)
	}
}

// entry returns addr's entry with its old failures dropped, making one when needed (mu held). Past limitKeys,
// addresses with nothing left are dropped, then any other.
func (l *Limiter) entry(addr string, now time.Time) *limitEntry {
	e := l.addrs[addr]
	if e == nil {
		if len(l.addrs) >= limitKeys {
			l.sweep(now)
		}
		e = &limitEntry{}
		l.addrs[addr] = e
	}
	l.trim(e, now)
	return e
}

func (l *Limiter) trim(e *limitEntry, now time.Time) {
	i := 0
	for i < len(e.fail) && now.Sub(e.fail[i]) >= LimitWindow {
		i++
	}
	e.fail = e.fail[i:]
}

func (l *Limiter) sweep(now time.Time) {
	for k, e := range l.addrs {
		if l.trim(e, now); len(e.fail) == 0 && e.running == 0 {
			delete(l.addrs, k)
		}
	}
	// Still full: a flood of addresses. Drop a tenth, idle ones first, so the next new addresses need no sweep.
	keep := limitKeys - limitKeys/10
	for _, idle := range []bool{true, false} {
		for k, e := range l.addrs {
			if len(l.addrs) <= keep {
				return
			}
			if !idle || e.running == 0 {
				delete(l.addrs, k)
			}
		}
	}
}

// RetryAfter is d as a Retry-After value: whole seconds, rounded up, at least 1.
func RetryAfter(d time.Duration) string {
	return strconv.Itoa(max(1, int((d+time.Second-1)/time.Second)))
}
