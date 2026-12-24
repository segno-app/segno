package media

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"syscall"
	"time"
)

// errNotPublic: an address from a web source's answer leads into the home network (BP-SEC-06).
var errNotPublic = errors.New("not a public address")

// innerNets lead inside although they are formally global addresses.
var innerNets = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"), // carrier NAT, also used by VPNs
	netip.MustParsePrefix("64:ff9b::/96"),  // NAT64 and 6to4: an IPv4 address of any kind inside
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("2002::/16"),
}

// publicAddr reports whether a is an address on the internet: not this machine, a private network or a VPN. (A home device's
// global IPv6 address cannot be told apart.)
var publicAddr = func(a netip.Addr) bool {
	a = a.Unmap()
	return a.IsGlobalUnicast() && !a.IsPrivate() &&
		!slices.ContainsFunc(innerNets, func(p netip.Prefix) bool { return p.Contains(a) })
}

// publicTransport connects to public addresses only. The check is made on the address being connected to, so it holds for
// redirects and for a name that points into the home network. It uses no HTTP proxy, which would connect instead.
var publicTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	t.DialContext = (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return err
			}
			if !publicAddr(ap.Addr()) {
				return fmt.Errorf("%s: %w", ap.Addr(), errNotPublic)
			}
			return nil
		}}).DialContext
	return t
}()
