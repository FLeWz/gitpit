package config

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// ParsePrefixes parses comma-separated CIDRs or bare IPs (GITPIT_TRUSTED_PROXIES).
func ParsePrefixes(s string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f == "" {
			continue
		}
		p, err := netip.ParsePrefix(f)
		if err != nil {
			a, aerr := netip.ParseAddr(f)
			if aerr != nil {
				return nil, fmt.Errorf("%q is not a CIDR or IP", f)
			}
			p = netip.PrefixFrom(a.Unmap(), a.Unmap().BitLen())
		}
		out = append(out, p.Masked())
	}
	return out, nil
}

func isTrusted(a netip.Addr, trusted []netip.Prefix) bool {
	for _, p := range trusted {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// ClientIP is the address rate limits and audit use. Forwarding headers count only when
// the TCP peer is a trusted proxy: then the right-most untrusted X-Forwarded-For hop wins,
// then X-Real-IP, then the peer. IPv6 is truncated to its /64 so one host cannot rotate.
func ClientIP(r *http.Request, trusted []netip.Prefix) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		h = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(h)
	if err != nil {
		return h
	}
	peer = peer.Unmap()
	ip := peer
	if isTrusted(peer, trusted) {
		ip = fromHeaders(r, trusted, peer)
	}
	if ip.Is6() {
		return netip.PrefixFrom(ip, 64).Masked().Addr().String()
	}
	return ip.String()
}

func fromHeaders(r *http.Request, trusted []netip.Prefix, peer netip.Addr) netip.Addr {
	var hops []string
	if xff := strings.Join(r.Header.Values("X-Forwarded-For"), ","); xff != "" {
		hops = strings.Split(xff, ",")
	}
	for i := len(hops) - 1; i >= 0; i-- {
		a, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return peer // malformed hop: stop rather than guess
		}
		if a = a.Unmap(); !isTrusted(a, trusted) {
			return a
		}
	}
	if a, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("X-Real-IP"))); err == nil {
		return a.Unmap()
	}
	return peer
}
