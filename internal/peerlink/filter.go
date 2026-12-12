package peerlink

// filter.go: the address rules of connectivity v2 section 4.1.5 (SSR-P4, SI-18, SR-17). One test
// decides every address that leaves this node or that it dials:
//
//   - the direct addresses advertised in a PeerCred (Locator.Direct) and the NAT-traversal
//     candidates the endpoint advertises (fork patch F2, WithCandidateFilter);
//   - every remote address a dial goes to, from a PeerCred or learned through NAT traversal
//     (WithPathFilter);
//   - the address actually dialled for a relay host (fork patch F9, WithRelayDialContext).
//
// The rules extend those of the 0.3.x direct path (internal/p2paddr, removed with frame v3).

import (
	"net/netip"
)

// Refusal reasons, for counters and tests (never logged with an address).
const (
	whyInvalid    = "not an IP address"
	whyAlways     = "a reserved, documentation, loopback, link-local or multicast range"
	whyLAN        = "a private, shared or unique-local range (peer.lan is off)"
	whyIPv6Global = "an IPv6 address outside 2000::/3 or in a refused prefix"
	whyZone       = "an address with a zone"
	whyPort       = "port 0"
)

var (
	// IPv4 refused always (4.1.5).
	v4Always = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"), // includes 255.255.255.255
	}
	// IPv4 refused unless peer.lan: RFC 1918 and the shared address space.
	v4LAN = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("100.64.0.0/10"),
	}
	v6Global = netip.MustParsePrefix("2000::/3")
	// IPv6 prefixes refused inside 2000::/3: documentation, Teredo, 6to4, NAT64.
	v6Refused = []netip.Prefix{
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
	}
	v6ULA = netip.MustParsePrefix("fc00::/7")
)

// addrRule is the address test with its two settings.
type addrRule struct {
	lan bool // node.json peer.lan
	// loopback lets loopback addresses through. Only the package's tests set it (a relay and two
	// endpoints on one host); no configuration reaches it.
	loopback bool
}

// refusedIP says why ip is refused, "" when it may be used. An IPv4-mapped IPv6 address is
// unmapped and judged as IPv4 (an address learned from the network; a PeerCred cannot carry one,
// seal.DecodeDirect refuses it).
func (r addrRule) refusedIP(ip netip.Addr) string {
	if !ip.IsValid() {
		return whyInvalid
	}
	if ip.Zone() != "" {
		return whyZone
	}
	ip = ip.Unmap()
	if r.loopback && ip.IsLoopback() {
		return ""
	}
	if ip.Is4() {
		for _, p := range v4Always {
			if p.Contains(ip) {
				return whyAlways
			}
		}
		for _, p := range v4LAN {
			if p.Contains(ip) {
				if r.lan {
					return ""
				}
				return whyLAN
			}
		}
		return ""
	}
	// IPv6: link-local, site-local, multicast, loopback and unspecified never.
	if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || ip.IsLinkLocalUnicast() ||
		netip.MustParsePrefix("fec0::/10").Contains(ip) {
		return whyAlways
	}
	if v6ULA.Contains(ip) {
		if r.lan {
			return ""
		}
		return whyLAN
	}
	for _, p := range v6Refused {
		if p.Contains(ip) {
			return whyIPv6Global
		}
	}
	if !v6Global.Contains(ip) {
		return whyIPv6Global
	}
	return ""
}

// refusedAddr is refusedIP for an address with a port; port 0 is refused.
func (r addrRule) refusedAddr(ap netip.AddrPort) string {
	if ap.Port() == 0 {
		return whyPort
	}
	return r.refusedIP(ap.Addr())
}

// allowed reports whether ap passes the rules.
func (r addrRule) allowed(ap netip.AddrPort) bool { return r.refusedAddr(ap) == "" }

// MaxDirect bounds the direct addresses of a locator (4.2.2 key 4).
const MaxDirect = 4

// advertised filters and orders a node's own candidate addresses for a PeerCred (4.1.5): the
// addresses that pass the rules, IPv6 first, unmapped, without duplicates, at most MaxDirect.
func (r addrRule) advertised(cands []netip.AddrPort) []netip.AddrPort {
	var v6, v4 []netip.AddrPort
	seen := map[netip.AddrPort]bool{}
	for _, c := range cands {
		c = netip.AddrPortFrom(c.Addr().Unmap(), c.Port())
		if seen[c] || !r.allowed(c) {
			continue
		}
		seen[c] = true
		if c.Addr().Is6() {
			v6 = append(v6, c)
		} else {
			v4 = append(v4, c)
		}
	}
	out := append(v6, v4...)
	if len(out) > MaxDirect {
		out = out[:MaxDirect]
	}
	return out
}
