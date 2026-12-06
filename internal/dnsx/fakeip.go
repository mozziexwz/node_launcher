// Package dnsx resolves host names around a Clash/Mihomo router's Fake-IP
// DNS: a DNS-over-HTTPS client that the router's port-53 hijack cannot reach,
// a resolver for the core's entrance that only falls back to it when the
// system answer is fake, and the local DNS server that answers the game's
// lookups with real addresses while accelerating. It depends on the standard
// library and golang.org/x/net only.
package dnsx

import (
	"net"
	"net/netip"
)

// Fake-IP pools. 198.18.0.0/15 (RFC 2544, benchmarking) holds the defaults of
// Clash/Mihomo (198.18.0.1/16) and sing-box (198.18.0.0/15). For IPv6 the
// whole ULA block fc00::/7 counts: it holds sing-box's default fc00::/18 and
// any custom IPv6 pool, and no public game server or entrance uses it.
var (
	fakeV4 = netip.MustParsePrefix("198.18.0.0/15")
	fakeV6 = netip.MustParsePrefix("fc00::/7")
	cgnat  = netip.MustParsePrefix("100.64.0.0/10")
)

func addrOf(ip net.IP) (netip.Addr, bool) {
	a, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// IsFakeIP reports whether ip lies in a known Fake-IP pool. An IPv4-mapped
// IPv6 address (::ffff:198.18.0.1) is checked as IPv4.
func IsFakeIP(ip net.IP) bool {
	a, ok := addrOf(ip)
	return ok && isFakeAddr(a)
}

func isFakeAddr(a netip.Addr) bool {
	if a.Is4() {
		return fakeV4.Contains(a)
	}
	return fakeV6.Contains(a)
}

// ContainsFakeIP reports whether any of ips is a Fake-IP.
func ContainsFakeIP(ips []net.IP) bool {
	for _, ip := range ips {
		if IsFakeIP(ip) {
			return true
		}
	}
	return false
}

// FilterFakeIP returns ips without Fake-IPs and unspecified addresses.
func FilterFakeIP(ips []net.IP) []net.IP {
	out := make([]net.IP, 0, len(ips))
	for _, ip := range ips {
		if ip == nil || ip.IsUnspecified() || IsFakeIP(ip) {
			continue
		}
		out = append(out, ip)
	}
	return out
}

// IsNonPublicEntrance reports whether ip cannot be the real address of a
// public entrance: a Fake-IP, or CGNAT space (100.64.0.0/10), which some
// custom Fake-IP setups use.
func IsNonPublicEntrance(ip net.IP) bool {
	a, ok := addrOf(ip)
	if !ok {
		return false
	}
	return isFakeAddr(a) || (a.Is4() && cgnat.Contains(a))
}
