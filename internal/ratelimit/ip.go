package ratelimit

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ParseTrustedProxies parses a list of IP addresses or CIDR prefixes into
// normalized, masked netip.Prefix values. Bare IP addresses are treated as
// single-host prefixes (/32 for IPv4, /128 for IPv6), and IPv4-mapped IPv6
// addresses/prefixes are unmapped to IPv4 so dual-stack listeners match them.
//
// Empty or whitespace-only entries are ignored. Any malformed entry returns an
// error so invalid proxy configuration fails startup loudly.
func ParseTrustedProxies(raw []string) ([]netip.Prefix, error) {
	prefixes := make([]netip.Prefix, 0, len(raw))
	for _, entry := range raw {
		s := strings.TrimSpace(entry)
		if s == "" {
			continue
		}

		var p netip.Prefix
		if strings.Contains(s, "/") {
			parsed, err := netip.ParsePrefix(s)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy CIDR %q: %w", s, err)
			}
			addr := parsed.Addr()
			bits := parsed.Bits()
			// Convert IPv4-mapped IPv6 CIDRs like ::ffff:10.0.0.0/104 to IPv4
			// so they match unmapped peer and X-Forwarded-For addresses.
			if addr.Is4In6() && bits >= 96 {
				p = netip.PrefixFrom(addr.Unmap(), bits-96).Masked()
			} else {
				p = parsed.Masked()
			}
		} else {
			addr, err := netip.ParseAddr(s)
			if err != nil {
				return nil, fmt.Errorf("invalid trusted proxy IP %q: %w", s, err)
			}
			if addr.Zone() != "" {
				return nil, fmt.Errorf("invalid trusted proxy IP %q: zone IDs are not supported", s)
			}
			addr = addr.Unmap()
			p = netip.PrefixFrom(addr, addr.BitLen())
		}

		prefixes = append(prefixes, p)
	}
	return prefixes, nil
}

// ExtractClientIP determines the client's IP address for rate limiting.
//
// Forwarding headers are completely ignored unless the direct TCP peer
// (r.RemoteAddr) falls within trusted (fail-closed by default). When the peer
// is trusted, all X-Forwarded-For header lines are walked from right to left
// and the first valid address outside trusted is returned.
//
// If any encountered hop is malformed, carries a zone ID, or if every hop is
// inside trusted, extraction stops immediately and falls back to the normalized
// direct peer address.
func ExtractClientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer := parsePeerAddr(r.RemoteAddr)
	if !peer.IsValid() || len(trusted) == 0 || !isTrusted(peer, trusted) {
		return peer
	}

	headers := r.Header.Values("X-Forwarded-For")
	if len(headers) == 0 {
		return peer
	}

	for i := len(headers) - 1; i >= 0; i-- {
		parts := strings.Split(headers[i], ",")
		for j := len(parts) - 1; j >= 0; j-- {
			token := strings.TrimSpace(parts[j])
			addr, err := netip.ParseAddr(token)
			if err != nil || addr.Zone() != "" {
				// Never skip past a malformed hop to read attacker-controlled
				// entries further to the left.
				return peer
			}
			addr = addr.Unmap()
			if !isTrusted(addr, trusted) {
				return addr
			}
		}
	}

	// All hops were trusted proxies; fall back to the direct peer.
	return peer
}

// ExtractClientIPWithFallback uses CIDR-based extraction whenever trusted is
// non-empty. If trusted is empty and legacyHops > 0, it falls back to reading
// the legacyHops-th X-Forwarded-For entry from the right so existing hop-count
// deployments keep working during migration. Otherwise it ignores forwarding
// headers and returns the normalized direct peer address.
func ExtractClientIPWithFallback(r *http.Request, trusted []netip.Prefix, legacyHops int) netip.Addr {
	if len(trusted) > 0 || legacyHops <= 0 {
		return ExtractClientIP(r, trusted)
	}

	peer := parsePeerAddr(r.RemoteAddr)
	if !peer.IsValid() {
		return peer
	}

	headers := r.Header.Values("X-Forwarded-For")
	if len(headers) == 0 {
		return peer
	}

	var hops []string
	for _, h := range headers {
		for _, part := range strings.Split(h, ",") {
			hops = append(hops, strings.TrimSpace(part))
		}
	}
	if len(hops) < legacyHops {
		return peer
	}

	addr, err := netip.ParseAddr(hops[len(hops)-legacyHops])
	if err != nil || addr.Zone() != "" {
		return peer
	}
	return addr.Unmap()
}

// ClientKey returns the normalized bucket key for r's client address.
// True IPv6 addresses (after unmapping IPv4-mapped IPv6) are grouped by their
// masked /64 prefix so rotating host bits cannot bypass rate limits.
func ClientKey(r *http.Request, trusted []netip.Prefix) string {
	return formatClientKey(ExtractClientIP(r, trusted), r.RemoteAddr)
}

// ClientKeyWithFallback returns the normalized bucket key using CIDR matching
// when trusted is non-empty, or legacy hop-count extraction when trusted is
// empty and legacyHops > 0.
func ClientKeyWithFallback(r *http.Request, trusted []netip.Prefix, legacyHops int) string {
	return formatClientKey(ExtractClientIPWithFallback(r, trusted, legacyHops), r.RemoteAddr)
}

func formatClientKey(addr netip.Addr, rawRemoteAddr string) string {
	if !addr.IsValid() {
		if rawRemoteAddr != "" {
			return rawRemoteAddr
		}
		return "unknown"
	}
	if addr.Is6() {
		return netip.PrefixFrom(addr, 64).Masked().String()
	}
	return addr.String()
}

func parsePeerAddr(remoteAddr string) netip.Addr {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	addr, err := netip.ParseAddr(strings.TrimSpace(host))
	if err != nil {
		return netip.Addr{}
	}
	return addr.Unmap().WithZone("")
}

func isTrusted(addr netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}
