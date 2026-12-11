package safeclient

import (
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
)

// DefaultBlockedCIDRs is the denylist of internal/reserved IP space, declared explicitly so
// the SSRF policy is auditable in one place. Only Config.BlocklistExceptions exempts from it.
//
// NOTE: this list intentionally contains ONLY well-known reserved/private/documentation
// ranges. Real infrastructure CIDRs (VPC, EKS pod/service ranges, internal load
// balancers, etc.) must never be hardcoded here — they are supplied at runtime via
// Config.InfraBlockedCIDRs. The cloud metadata endpoint (169.254.169.254) is already
// covered by the link-local 169.254.0.0/16 range below.
var DefaultBlockedCIDRs = []string{
	"0.0.0.0/8",          // "this network"
	"10.0.0.0/8",         // RFC 1918
	"100.64.0.0/10",      // CGNAT (RFC 6598)
	"127.0.0.0/8",        // loopback
	"169.254.0.0/16",     // link-local incl. cloud metadata (169.254.169.254)
	"172.16.0.0/12",      // RFC 1918
	"192.0.0.0/24",       // IETF protocol assignments
	"192.0.2.0/24",       // TEST-NET-1
	"192.88.99.0/24",     // 6to4 relay anycast
	"192.168.0.0/16",     // RFC 1918
	"198.18.0.0/15",      // benchmarking
	"198.51.100.0/24",    // TEST-NET-2
	"203.0.113.0/24",     // TEST-NET-3
	"224.0.0.0/4",        // multicast
	"240.0.0.0/4",        // reserved
	"255.255.255.255/32", // broadcast
	"::/128",             // unspecified
	"::1/128",            // loopback
	"64:ff9b::/96",       // NAT64
	"64:ff9b:1::/48",     // local-use NAT64 (RFC 8215)
	"100::/64",           // discard-only (RFC 6666)
	"100:0:0:1::/64",     // dummy IPv6 prefix (RFC 9780)
	"2001::/23",          // IETF protocol assignments (incl. Teredo 2001::/32, benchmarking, ORCHID)
	"2002::/16",          // 6to4
	"3fff::/20",          // documentation (RFC 9637)
	"5f00::/16",          // SRv6 SIDs (RFC 9602)
	"fc00::/7",           // unique local
	"fe80::/10",          // link-local
	"ff00::/8",           // multicast

	// NOTE: 2001:db8::/32 (RFC 3849 documentation) is omitted so unit tests can use it as
	// a synthetic InfraBlockedCIDRs range without embedding real infrastructure CIDRs.
	//
	// NOTE: IPv4-mapped IPv6 (::ffff:0:0/96) is deliberately NOT listed as a CIDR. Go's
	// net.IPNet.Contains normalizes that prefix to 0.0.0.0/0, which would block ALL IPv4
	// traffic (every IPv4 maps to ::ffff:x.y.z.w). Mapped addresses such as
	// ::ffff:127.0.0.1 are still blocked, because net.ParseIP normalizes them to their
	// IPv4 form and they then match the IPv4 ranges above.
}

// blocklist is the destination policy: an address is blocked when it falls in a denied range
// and in no exception range. Every check runs against an IP: the literal host before any I/O,
// and each resolved address at dial time.
type blocklist struct {
	nets       []*net.IPNet
	exceptions []*net.IPNet
}

// newBlocklist parses DefaultBlockedCIDRs plus the caller-supplied extra CIDRs, and the
// exception CIDRs that are exempt from both. It returns an error if any CIDR fails to parse
// or an exception CIDR is ambiguous.
func newBlocklist(extra, exceptions []string) (*blocklist, error) {
	nets, err := parseCIDRs(slices.Concat(DefaultBlockedCIDRs, extra), false)

	if err != nil {
		return nil, err
	}

	exceptionNets, err := parseCIDRs(exceptions, true)

	if err != nil {
		return nil, err
	}

	return &blocklist{nets: nets, exceptions: exceptionNets}, nil
}

// parseCIDRs parses each CIDR. When strict is true (used for exceptions), two ambiguous forms
// are refused:
//   - IPv4-mapped IPv6 ranges (e.g. ::ffff:0:0/96): net.IPNet.Contains matches IPv4 addresses
//     against them using only the last 32 mask bits, so ::ffff:0:0/96 would exempt all of IPv4.
//   - Ranges with host bits set past the prefix (e.g. 10.20.0.5/24): net.ParseCIDR masks them
//     to 10.20.0.0/24, silently opening 255 addresses the writer did not name.
//
// Blocked ranges keep strict=false so existing InfraBlockedCIDRs configs (such as
// ::ffff:10.0.0.0/104 or host-bit CIDRs) continue to parse.
func parseCIDRs(cidrs []string, strict bool) ([]*net.IPNet, error) {
	nets := make([]*net.IPNet, 0, len(cidrs))

	for _, cidr := range cidrs {
		ip, n, err := net.ParseCIDR(cidr)

		if err != nil {
			return nil, err
		}

		if strict {
			if strings.Contains(cidr, ":") && n.IP.To4() != nil {
				return nil, fmt.Errorf("CIDR %s is IPv4-mapped IPv6: write it as an IPv4 range", cidr)
			}

			if !ip.Equal(n.IP) {
				return nil, fmt.Errorf("CIDR %s has address bits set past its prefix: it would cover all of %s", cidr, n)
			}
		}

		nets = append(nets, n)
	}

	return nets, nil
}

// isBlockedIP reports whether ip is in a blocked range and in no exception range. A nil or
// invalid IP is blocked (fail-closed).
func (b *blocklist) isBlockedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}

	if containsIP(b.exceptions, ip) {
		return false
	}

	return containsIP(b.nets, ip)
}

func containsIP(nets []*net.IPNet, ip net.IP) bool {
	for _, n := range nets {
		if n.Contains(ip) {
			return true
		}
	}

	return false
}

// parseHostLiteralIP attempts to interpret a URL host as an IP literal, including the
// obfuscated forms that are a classic SSRF bypass: decimal (2130706433), hex (0x7f000001),
// and octal (017700000001) encodings of an IPv4 address. It returns (ip, true) if host is
// any kind of IP literal, or (nil, false) if host should be treated as a DNS name (and
// thus left to the dial-time resolution and check).
func parseHostLiteralIP(host string) (net.IP, bool) {
	host = strings.TrimSpace(host)

	if host == "" {
		return nil, false
	}

	// Standard dotted/colon form (IPv4, IPv6). Bracketed IPv6 hosts arrive here already
	// unbracketed via url.Hostname().
	if ip := net.ParseIP(host); ip != nil {
		return ip, true
	}

	// A dotted host with a non-numeric label is a DNS name, not an obfuscated literal.
	// Only attempt integer interpretation for bare single-token hosts.
	if strings.Contains(host, ".") || strings.Contains(host, ":") {
		return nil, false
	}

	// Try decimal/hex/octal integer forms of a 32-bit IPv4 address. strconv.ParseUint with
	// base 0 honors the 0x (hex) and leading-0 (octal) prefixes.
	if v, err := strconv.ParseUint(host, 0, 64); err == nil && v <= 0xffffffff {
		return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)), true // #nosec G115 -- v <= 0xffffffff is checked above
	}

	return nil, false
}
