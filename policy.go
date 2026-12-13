package roomette

import (
	"fmt"
	"net"
	"net/netip"
)

// NetworkPolicy controls outbound access for every guest of a network.
// Guests can always reach each other and services explicitly provided by
// the embedder, including Network.Listen and Network.ListenPacket.
type NetworkPolicy uint8

const (
	// NetworkDefault uses the host's network and resolver, as NewNetwork does.
	NetworkDefault NetworkPolicy = iota
	// NetworkIsolated keeps DHCP and guest DNS, with no host lookups or
	// forwarding to the host's loopback or network.
	NetworkIsolated
	// NetworkPublicOnly forwards to public IP addresses only. The gateway
	// uses the host's resolver and filters its address answers. It excludes
	// addresses assigned to the host when the network was created. Public
	// IPs routed to internal services, such as by a VPN, remain reachable.
	NetworkPublicOnly
)

// The gateway and its DNS server use the same immutable rules.
type networkAccess struct {
	policy NetworkPolicy
	local  map[netip.Addr]bool
}

func newNetworkAccess(policy NetworkPolicy) (networkAccess, error) {
	a := networkAccess{policy: policy}
	switch policy {
	case NetworkDefault, NetworkIsolated:
	case NetworkPublicOnly:
		addrs, err := net.InterfaceAddrs()
		if err != nil {
			return a, fmt.Errorf("roomette: host interface addresses: %w", err)
		}
		a.local = make(map[netip.Addr]bool)
		for _, addr := range addrs {
			if n, ok := addr.(*net.IPNet); ok {
				if ip, ok := netip.AddrFromSlice(n.IP); ok {
					a.local[ip.Unmap()] = true
				}
			}
		}
	default:
		return a, fmt.Errorf("roomette: unknown network policy %d", policy)
	}
	return a, nil
}

// Check both the gateway's DNS answers and the actual destination of
// each host socket, even when the guest uses a resolver of its own.
func (a networkAccess) allows(ip netip.Addr) bool {
	switch a.policy {
	case NetworkDefault:
		return true
	case NetworkPublicOnly:
		ip = ip.Unmap()
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || a.local[ip] {
			return false
		}
		if ip.Is6() && !globalIPv6.Contains(ip) {
			return false
		}
		for _, p := range specialUse {
			if p.Contains(ip) {
				return false
			}
		}
		return true
	}
	return false
}

// Exclude special-purpose ranges conservatively, including the small
// anycast allocations inside them. IPv6 is limited to global unicast,
// which also excludes the well-known NAT64 translation prefixes.
// https://www.iana.org/assignments/iana-ipv4-special-registry/
// https://www.iana.org/assignments/iana-ipv6-special-registry/
var globalIPv6 = netip.MustParsePrefix("2000::/3")
var specialUse = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}
