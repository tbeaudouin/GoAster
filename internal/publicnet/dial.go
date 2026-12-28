// Package publicnet restricts outbound HTTP connections to public addresses.
package publicnet

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"time"
)

var (
	// These special-purpose ranges are not suitable fetch destinations, even
	// when Go considers them global unicast. IPv4-mapped IPv6 is unmapped first.
	blockedPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"), // Includes Teredo and other special-purpose addresses.
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"), // 6to4 can encode an IPv4 destination.
		netip.MustParsePrefix("3ffe::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
	ipv6GlobalPrefix = netip.MustParsePrefix("2000::/3")
)

func IsPublic(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.Zone() != "" || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return false
	}
	// IPv4-embedded and other non-global IPv6 ranges must not tunnel around
	// the IPv4 checks. Only ordinary IPv6 global unicast is permitted.
	if ip.Is6() && !ipv6GlobalPrefix.Contains(ip) {
		return false
	}
	for _, prefix := range blockedPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}

type lookupIP func(context.Context, string, string) ([]netip.Addr, error)
type dialIP func(context.Context, string, string) (net.Conn, error)

// Resolve and validate all addresses, then dial the validated IP directly.
// This avoids a second DNS lookup between the check and the connection.
func DialContext(timeout time.Duration, lookup lookupIP, dial dialIP) dialIP {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		// The HTTP transport may detach connection setup from a canceled request.
		// Bound DNS and dialing independently as well as the overall request.
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid public HTTP address: %w", err)
		}
		var addresses []netip.Addr
		if ip, err := netip.ParseAddr(host); err == nil {
			addresses = []netip.Addr{ip}
		} else {
			addresses, err = lookup(ctx, "ip", host)
			if err != nil {
				return nil, fmt.Errorf("resolve public HTTP host: %w", err)
			}
		}
		if len(addresses) == 0 {
			return nil, fmt.Errorf("public HTTP host has no addresses")
		}
		for _, ip := range addresses {
			if !IsPublic(ip) {
				return nil, fmt.Errorf("public HTTP host resolves to a prohibited IP address")
			}
		}
		var lastErr error
		for _, ip := range addresses {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, fmt.Errorf("connect to public HTTP host: %w", lastErr)
	}
}
