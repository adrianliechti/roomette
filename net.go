package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/icmp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// A network has addresses for the gateway, which is this process, for the
// host, and for its guests. It has IPv4 and IPv6, on a unique local network
// (RFC 4193) of its own. The first guest of a network has GuestIP and
// GuestIPv6, and each guest that joins it (Network.Join) the next
// addresses that are free.
const (
	GatewayIP = "192.168.127.1"
	GuestIP   = "192.168.127.2"
	// HostIP is the host itself as a guest sees it: a TCP connection to
	// it reaches what listens on the host's loopback, 127.0.0.1 or ::1,
	// and UDP what does on 127.0.0.1.
	HostIP = "192.168.127.254"

	GatewayIPv6 = "fd4f:8024:e668::1"
	GuestIPv6   = "fd4f:8024:e668::2"
	// HostIPv6 is the host as HostIP is, over IPv6; UDP to it reaches
	// what listens on ::1.
	HostIPv6 = "fd4f:8024:e668::fe"
)

const (
	netSubnet     = "192.168.127.0/24"
	netSubnet6    = "fd4f:8024:e668::/64"
	netMask       = "255.255.255.0"
	netPrefix     = 24
	netPrefix6    = 64
	netGatewayMAC = "5a:94:ef:e4:0c:dd"
	netGuestMAC   = "5a:94:ef:e4:0c:ee"
	netMTU        = 1500
	netNIC        = 1
	// netGuests is how many guests a network has at most: one for each
	// address from GuestIP to the last before HostIP.
	netGuests = 252
)

// A Network connects a guest to a gateway in this process. The gateway
// answers DHCP and DNS and forwards connections through the host as
// allowed by the network's policy. It runs gVisor's TCP/IP stack on one
// link with the guest's Ethernet device, so packets pass directly between
// the guest's memory and the stack.
//
// A network may have more guests than its first (Join). They reach each
// other at their addresses and by their names, as the hosts of one Ethernet
// do, and none of that is the host's to see: the host reaches a guest
// through the ports that are published for it. Every guest has a Network
// of its own, which is the network as that guest has it: its Ethernet
// device, its addresses, and what Publish, Dial and DialUDP reach. A
// Network is for one guest at a time.
type Network struct {
	lan *lan
	// link is the guest's Ethernet device.
	link *link
	// index is the guest's number in the network, 0 for the first, which
	// its addresses follow.
	index     int
	ip, ip6   netip.Addr
	at        tcpip.Address // ip, for the stack
	hostnames []string      // the names that the network's DNS knows the guest by
	// ctx ends with the guest's part in the network, and with it the
	// connections and flows from the host's ports that were published
	// for it.
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	// closers are the host's sockets that Publish opened, and for the
	// first guest the network's services.
	// +checklocks:mu
	closers []io.Closer
	// +checklocks:mu
	closed bool
	close  sync.Once
	stop   func() bool
	// loop is the guest's loopback as it is shared with the host's
	// (Config.Loopback), while a guest runs with it.
	loop         atomic.Pointer[loopback]
	loopbackIdle time.Duration
}

// A lan is what the guests of a network share: the gateway's stack and
// services, and the link that they are all on.
type lan struct {
	stack   *stack.Stack
	gateway *gateway
	names   *dnsServer
	access  networkAccess
	// ctx ends with the network, and with it the connections and flows
	// that the gateway made for its guests.
	ctx    context.Context
	cancel context.CancelFunc

	mu sync.Mutex
	// guests are the network's guests by their number.
	// +checklocks:mu
	guests [netGuests]*Network
	// +checklocks:mu
	closed bool
	// members is the guests as the link and the gateway look them up,
	// replaced whenever one joins or leaves.
	members atomic.Pointer[members]
}

// members are the guests of a network at one time.
type members struct {
	all   []*Network
	byMAC map[[6]byte]*Network
	byIP  map[tcpip.Address]*Network // by each of their two addresses
}

// guest is the guest with an address, or nil.
func (l *lan) guest(a tcpip.Address) *Network { return l.members.Load().byIP[a] }

// lease is the address of the guest with an Ethernet address, for DHCP.
func (l *lan) lease(mac [6]byte) (netip.Addr, bool) {
	if n := l.members.Load().byMAC[mac]; n != nil {
		return n.ip, true
	}
	return netip.Addr{}, false
}

// mirrored is whether a port of the host's loopback is one that this
// process opened for the guest that asks for it (Config.Loopback).
func (l *lan) mirrored(guest tcpip.Address, udp bool, port uint16) bool {
	n := l.guest(guest)
	return n != nil && n.loop.Load().mirrored(udp, port)
}

// add makes guest number i of the network, with the addresses and the
// Ethernet address of that number.
//
// +checklocks:l.mu
func (l *lan) add(i int, hostnames []string) *Network {
	ip, ip6 := netip.MustParseAddr(GuestIP).As4(), netip.MustParseAddr(GuestIPv6).As16()
	ip[3] += byte(i)
	ip6[15] += byte(i)
	n := &Network{lan: l, index: i, ip: netip.AddrFrom4(ip), ip6: netip.AddrFrom16(ip6), at: tcpip.AddrFrom4(ip), hostnames: hostnames}
	n.loopbackIdle = udpIdle
	n.link = &link{lan: l}
	mac, _ := net.ParseMAC(netGuestMAC)
	copy(n.link.mac[:], mac)
	if i > 0 {
		// The first guest's is the one that a network of one guest
		// always had; the others' are a range of their own.
		n.link.mac[4], n.link.mac[5] = 0x0d, byte(i)
	}
	n.ctx, n.cancel = context.WithCancel(l.ctx)
	l.guests[i] = n
	l.refresh()
	return n
}

// refresh makes members of the guests that the network has now.
//
// +checklocks:l.mu
func (l *lan) refresh() {
	m := &members{byMAC: map[[6]byte]*Network{}, byIP: map[tcpip.Address]*Network{}}
	for _, n := range l.guests {
		if n == nil {
			continue
		}
		m.all = append(m.all, n)
		m.byMAC[n.link.mac] = n
		m.byIP[n.at] = n
		m.byIP[tcpip.AddrFrom16(n.ip6.As16())] = n
	}
	l.members.Store(m)
}

// IP is the guest's IPv4 address: GuestIP for the first guest of a network.
func (n *Network) IP() string { return n.ip.String() }

// IPv6 is the guest's IPv6 address: GuestIPv6 for the first guest.
func (n *Network) IPv6() string { return n.ip6.String() }

// Join adds a guest to the network and returns the network as that guest
// has it, for the Config of its Run. The guest has the next addresses that
// are free (IP, IPv6), and the network's DNS answers every guest's
// questions for its names with them: a name that several guests have has
// the addresses of all of them. A name is a host's, such as "db" or
// "db.internal".
//
// Close takes the guest off the network; the Close of the network that
// NewNetwork returned ends it for all.
func (n *Network) Join(names ...string) (*Network, error) {
	hostnames := make([]string, 0, len(names))
	for _, name := range names {
		full, ok := fqdn(strings.ToLower(name))
		if !ok || name == "" || strings.ContainsAny(name, " \t\r\n") {
			return nil, fmt.Errorf("join network: %q is not a host name", name)
		}
		hostnames = append(hostnames, full.String())
	}
	l := n.lan
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, fmt.Errorf("join network: %w", net.ErrClosed)
	}
	for i := range l.guests {
		if l.guests[i] == nil {
			g := l.add(i, hostnames)
			for _, name := range hostnames {
				l.names.add(name, g.ip, g.ip6)
			}
			return g, nil
		}
	}
	return nil, fmt.Errorf("join network: no address is free for another guest (%d)", netGuests)
}

func address(ip string) (tcpip.Address, tcpip.NetworkProtocolNumber, error) {
	parsed := net.ParseIP(ip)
	if v4 := parsed.To4(); v4 != nil {
		return tcpip.AddrFrom4Slice(v4), ipv4.ProtocolNumber, nil
	}
	if parsed != nil {
		return tcpip.AddrFrom16Slice(parsed), ipv6.ProtocolNumber, nil
	}
	return tcpip.Address{}, 0, fmt.Errorf("%q is not an IP address", ip)
}

// Listen opens a TCP service reachable only from this VM's private network.
func (n *Network) Listen(port uint16) (net.Listener, error) {
	return n.ListenAt(GatewayIP, port)
}

// ListenAt opens a TCP service at an address outside the guest's subnet, which
// the guest reaches through its gateway, or at GatewayIPv6. Each address has
// ports of its own, so that several of them can serve the same port.
func (n *Network) ListenAt(ip string, port uint16) (net.Listener, error) {
	addr, protocol, err := address(ip)
	if err != nil {
		return nil, err
	}
	return gonet.ListenTCP(n.lan.stack, tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, protocol)
}

// ListenPacket opens a UDP service on the gateway, reachable only from this
// VM's private network. What it writes to GuestIP reaches the guest's
// programs.
func (n *Network) ListenPacket(port uint16) (net.PacketConn, error) {
	return n.ListenPacketAt(GatewayIP, port)
}

// ListenPacketAt opens a UDP service at an address outside the guest's
// subnet, which the guest reaches through its gateway, or at GatewayIPv6.
// Each address has ports of its own, as ListenAt's do.
func (n *Network) ListenPacketAt(ip string, port uint16) (net.PacketConn, error) {
	addr, protocol, err := address(ip)
	if err != nil {
		return nil, err
	}
	c, err := gonet.DialUDP(n.lan.stack, &tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, nil, protocol)
	if err != nil {
		return nil, err
	}
	return packetConn{c}, nil
}

// Dial connects to a TCP port of the guest. Unlike Publish, it opens no port
// on the host.
func (n *Network) Dial(ctx context.Context, port uint16) (net.Conn, error) {
	return gonet.DialContextTCP(ctx, n.lan.stack, tcpip.FullAddress{NIC: netNIC, Addr: n.at, Port: port}, ipv4.ProtocolNumber)
}

// DialUDP connects to a UDP port of the guest, from a port of the gateway.
// Unlike Publish, it opens no port on the host. A datagram that the guest
// refuses, as one that comes before its program listens, makes the next
// Read fail.
func (n *Network) DialUDP(port uint16) (net.Conn, error) {
	return gonet.DialUDP(n.lan.stack, nil, &tcpip.FullAddress{NIC: netNIC, Addr: n.at, Port: port}, ipv4.ProtocolNumber)
}

// A packetConn is a UDP socket of the stack that takes the addresses of
// package net as they come: an IPv4 address in its 16-byte form, as
// net.ParseIP gives it, would be an IPv6 address to the stack, which no
// datagram of an IPv4 socket goes to.
type packetConn struct{ *gonet.UDPConn }

func (c packetConn) WriteTo(b []byte, to net.Addr) (int, error) {
	a, ok := to.(*net.UDPAddr)
	if !ok {
		return 0, &net.OpError{Op: "write", Net: "udp", Source: c.LocalAddr(), Addr: to, Err: net.InvalidAddrError("not a UDP address")}
	}
	if v4 := a.IP.To4(); v4 != nil && len(a.IP) != net.IPv4len {
		a = &net.UDPAddr{IP: v4, Port: a.Port}
	}
	return c.UDPConn.WriteTo(b, a)
}

// Publish forwards a host TCP or UDP address to the guest until Close.
func (n *Network) Publish(protocol, hostAddress string, guestPort uint16) error {
	switch protocol {
	case "tcp":
		ln, err := net.Listen("tcp", hostAddress)
		if err != nil {
			return fmt.Errorf("publish %s/%s: %w", hostAddress, protocol, err)
		}
		if !n.keep(ln) {
			return fmt.Errorf("publish %s/%s: %w", hostAddress, protocol, net.ErrClosed)
		}
		go n.publishTCP(ln, guestPort)
	case "udp":
		c, err := net.ListenPacket("udp", hostAddress)
		if err != nil {
			return fmt.Errorf("publish %s/%s: %w", hostAddress, protocol, err)
		}
		if !n.keep(c) {
			return fmt.Errorf("publish %s/%s: %w", hostAddress, protocol, net.ErrClosed)
		}
		go n.publishUDP(c, guestPort)
	default:
		return fmt.Errorf("unsupported protocol %q", protocol)
	}
	return nil
}

// keep has Close close c, or closes c now and says false if the network is
// closed already.
func (n *Network) keep(c io.Closer) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed {
		c.Close()
		return false
	}
	n.closers = append(n.closers, c)
	return true
}

// NewNetwork returns a network for its first guest with NetworkDefault
// access. It ends with Close, or when parent does.
func NewNetwork(parent context.Context) (*Network, error) {
	return NewNetworkWithPolicy(parent, NetworkDefault)
}

// NewNetworkWithPolicy is NewNetwork with an outbound policy that also
// applies to guests added by Join. Only NetworkDefault allows Config.Loopback.
func NewNetworkWithPolicy(parent context.Context, policy NetworkPolicy) (*Network, error) {
	access, err := newNetworkAccess(policy)
	if err != nil {
		return nil, err
	}
	gateway4, _, _ := address(GatewayIP)
	host, _, _ := address(HostIP)
	gateway6, _, _ := address(GatewayIPv6)
	host6, _, _ := address(HostIPv6)
	mac, _ := net.ParseMAC(netGatewayMAC)

	// IPv6 as the guests' network has it: the gateway's address is its own
	// from the start (no duplicate address detection), and the gateway
	// neither looks for routers nor takes advertisements of them.
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4, icmp.NewProtocol6},
		Clock:              networkClock(),
	})
	l := &lan{stack: s, access: access, names: newDNSServer(net.DefaultResolver, access)}
	// The gateway also answers for the host's addresses so that restricted
	// networks can refuse connections to them without an ARP or NDP timeout.
	l.gateway = &gateway{lan: l, mac: tcpip.LinkAddress(mac), answers: map[tcpip.Address]bool{gateway4: true, host: true, gateway6: true, host6: true}}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	l.mu.Lock()
	n := l.add(0, nil)
	l.mu.Unlock()
	fail := func(err error) (*Network, error) {
		n.Close()
		return nil, err
	}
	// A connection that the host's side closed first lingers in TIME-WAIT,
	// and the stack answers no SYN for its ports meanwhile: a guest whose
	// next connection to the same place has the same port, one in a few
	// hundred, would wait a minute for it. The wait is for segments that
	// are late on their way, which the guests' link has none of.
	linger := tcpip.TCPTimeWaitTimeoutOption(time.Second)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &linger); err != nil {
		return fail(errors.New(err.String()))
	}
	if err := s.CreateNIC(netNIC, l.gateway); err != nil {
		return fail(errors.New(err.String()))
	}
	var routes []tcpip.Route
	for _, a := range []tcpip.ProtocolAddress{
		{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: gateway4, PrefixLen: netPrefix}},
		{Protocol: ipv6.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: gateway6, PrefixLen: netPrefix6}},
	} {
		if err := s.AddProtocolAddress(netNIC, a, stack.AddressProperties{}); err != nil {
			return fail(errors.New(err.String()))
		}
		routes = append(routes, tcpip.Route{Destination: a.AddressWithPrefix.Subnet(), NIC: netNIC})
	}
	// The gateway takes what a guest sends it for any address, and answers
	// as that address. A guest asks for the host's IPv6 address in that
	// address's group of its own (solicited-node multicast), which the
	// stack takes only once it is in it.
	s.SetSpoofing(netNIC, true)
	s.SetPromiscuousMode(netNIC, true)
	s.SetRouteTable(routes)
	if err := s.JoinGroup(ipv6.ProtocolNumber, netNIC, header.SolicitedNodeAddr(host6)); err != nil {
		return fail(errors.New(err.String()))
	}

	// The stack hands the forwarders what no socket of its own takes.
	// Only the default policy maps the host aliases to loopback. Without
	// this mapping, reachable rejects them like other on-link addresses.
	loopback := map[tcpip.Address][]string{host: {"127.0.0.1", "::1"}, host6: {"::1", "127.0.0.1"}}
	loopbackOf := map[tcpip.Address]tcpip.Address{host: tcpip.AddrFrom4([4]byte{127, 0, 0, 1}), host6: tcpip.AddrFrom16([16]byte{15: 1})}
	if policy != NetworkDefault {
		loopback, loopbackOf = nil, nil
	}
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, l.forwardTCP(loopback).HandlePacket)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, l.forwardUDP(loopbackOf))
	s.SetTransportProtocolHandler(icmp.ProtocolNumber4, l.forwardPing(loopbackOf))

	// DNS at both gateway addresses. A guest's resolv.conf names the
	// IPv4 address, and a guest that sets its own may name either.
	for _, ip := range []string{GatewayIP, GatewayIPv6} {
		addr, protocol, _ := address(ip)
		at := tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: 53}
		datagrams, e := gonet.DialUDP(s, &at, nil, protocol)
		if e != nil {
			return fail(e)
		}
		n.keep(datagrams)
		streams, e := gonet.ListenTCP(s, at, protocol)
		if e != nil {
			return fail(e)
		}
		n.keep(streams)
		go l.names.serveUDP(l.ctx, datagrams)
		go l.names.serveTCP(l.ctx, streams)
	}

	// DHCP: a guest's address, its gateway and its name server, for a
	// guest that asks for them rather than taking them from the kernel's
	// command line.
	leases, e := dhcpListen(s)
	if e != nil {
		return fail(e)
	}
	n.keep(leases)
	go (&dhcpServer{lease: l.lease, gateway: netip.MustParseAddr(GatewayIP), mask: netip.MustParseAddr(netMask), mtu: netMTU}).serve(l.ctx, leases)

	n.stop = context.AfterFunc(parent, n.Close)
	return n, nil
}

// addresses, apart from link-local ones, at which a cloud serves its
// instances over IPv6, their metadata and its credentials among it:
// Amazon's (fd00:ec2::254 and its neighbours) and Google's (fd20:ce::254).
var unreachable = []netip.Prefix{netip.MustParsePrefix(netSubnet), netip.MustParsePrefix(netSubnet6),
	netip.MustParsePrefix("fd00:ec2::/32"), netip.MustParsePrefix("fd20:ce::/64")}

// reachable is whether an address is the guest's to reach through this
// process, as one of the host's network: a unicast address outside the
// guest's network. The gateway's addresses are not, so that a port of the
// gateway that nothing listens on is refused, as by a host, and the host's
// go to its loopback before this is asked. Nor are link-local addresses,
// IPv4's or IPv6's, which include 169.254.169.254, the metadata service of
// most clouds, nor loopback, multicast and broadcast addresses.
func (access networkAccess) reachable(a tcpip.Address) bool {
	ip, ok := netip.AddrFromSlice(a.AsSlice())
	if ip = ip.Unmap(); !ok || !ip.IsGlobalUnicast() {
		return false
	}
	for _, p := range unreachable {
		if p.Contains(ip) {
			return false
		}
	}
	return access.allows(ip)
}

// group is whether an address is a group's rather than one host's: a
// multicast address, or IPv4's broadcast address. The broadcast address of
// the guest's subnet is one too, which the stack marks on the packet.
func group(a tcpip.Address) bool {
	ip, ok := netip.AddrFromSlice(a.AsSlice())
	ip = ip.Unmap()
	return ok && (ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}))
}

// Close ends the network: its services, and the connections that it made
// Close ends the guest's part in the network: the host's ports that were
// published for it, with their connections, and its names and addresses,
// which are free for the next guest that joins. For the network that
// NewNetwork returned it ends the network: every guest's part, the
// gateway's services, and the connections that it made for the guests.
func (n *Network) Close() {
	n.close.Do(func() {
		if n.stop != nil {
			n.stop()
		}
		l := n.lan
		first := n.index == 0
		var others []*Network
		l.mu.Lock()
		if first {
			// No guest joins from here on, and those that have leave.
			l.closed = true
			for _, g := range l.guests[1:] {
				if g != nil {
					others = append(others, g)
				}
			}
		}
		l.mu.Unlock()
		for _, g := range others {
			g.Close()
		}

		n.link.left.Store(true)
		l.mu.Lock()
		if l.guests[n.index] == n {
			l.guests[n.index] = nil
			l.refresh()
		}
		l.mu.Unlock()
		for _, name := range n.hostnames {
			l.names.remove(name, n.ip)
		}
		n.mu.Lock()
		n.closed = true
		closers := n.closers
		n.closers = nil
		n.mu.Unlock()
		n.cancel()
		for _, c := range closers {
			c.Close()
		}
		if first {
			l.cancel()
			l.stack.Destroy()
		}
	})
}

func dhcpListen(s *stack.Stack) (net.PacketConn, error) {
	var wq waiter.Queue
	ep, err := s.NewEndpoint(udp.ProtocolNumber, ipv4.ProtocolNumber, &wq)
	if err != nil {
		return nil, errors.New(err.String())
	}
	ep.SocketOptions().SetBroadcast(true)
	if err := ep.Bind(tcpip.FullAddress{NIC: netNIC, Port: dhcpServerPort}); err != nil {
		ep.Close()
		return nil, errors.New(err.String())
	}
	return packetConn{gonet.NewUDPConn(&wq, ep)}, nil
}

// The guest's Ethernet device is virtio-net (virtio 1.2, 5.1), which the
// kernel's stock driver serves as eth0. Every packet begins with a header
// that says what the sender left for the receiver to do.
const (
	netCsum      = 1 << 0  // the device takes packets whose checksum the guest did not finish
	netGuestCsum = 1 << 1  // and the guest such packets
	netHasMTU    = 1 << 3  // config.mtu is valid
	netHasMAC    = 1 << 5  // config.mac is valid
	netGuestTSO4 = 1 << 7  // the guest takes TCP segments of more than the MTU
	netGuestTSO6 = 1 << 8  // over IPv6 too
	netHostTSO4  = 1 << 11 // and the device does
	netHostTSO6  = 1 << 12
	netMergeRx   = 1 << 15 // a packet for the guest may span buffers
	netHasStatus = 1 << 16 // config.status is valid
	netCtrlVQ    = 1 << 17 // the driver has a queue for commands
	netMQ        = 1 << 22 // and a pair of queues for each of several CPUs

	netHeaderSize = 12
	netNeedsCsum  = 1 << 0 // the checksum at csum_start + csum_offset is the pseudo-header's
	netDataValid  = 1 << 1 // the checksum is good: nothing to verify
	netGSOTCPv4   = 1
	netGSOTCPv6   = 4
	netGSOECN     = 0x80 // with the other two: TCP has ECN

	// The command that sets how many pairs of queues the driver uses
	// (VIRTIO_NET_CTRL_MQ, VIRTIO_NET_CTRL_MQ_VQ_PAIRS_SET), and the two
	// answers to a command.
	netCtrlMQ       = 4
	netCtrlPairsSet = 0
	netCtrlOK       = 0
	netCtrlErr      = 1

	netQueueSize = 256
	netReceive   = 0
	netTransmit  = 1
	// netPending is how many packets wait for the guest's CPUs at most:
	// what comes on top is lost, as on a link whose ring is full.
	netPending = 1024
	// netFrameMax is the largest frame: a TCP segment of 64 KiB.
	netFrameMax = header.EthernetMinimumSize + 65535
)

// A link is a guest's Ethernet device, its end of the network's link: what
// the guest sends to the gateway is the stack's to route, what it sends to
// another guest of the network is that guest's, and what either sends to
// it is copied to the guest's buffers by a CPU of the guest.
//
// Neither end computes or verifies the checksum of a packet, which never
// leaves this process's memory, and TCP's segments are as large as its
// window allows in every direction, not the MTU: the stack and the guests'
// kernels each do the work of one large packet where a wire would have
// them do that of forty small ones.
//
// A guest of several CPUs has a pair of queues for each (multiqueue), and
// its kernel sends from each CPU on that CPU's transmit queue: the CPUs
// send at once, and a goroutine for each pair routes what it sent. The
// packets for the guest all come on the first receive queue, as with one
// CPU. Spread over the pairs by their flows, as the driver allows, four
// downloads at once were a third slower: each queue's packets interrupt,
// are copied and are taken by the driver apart, in smaller batches.
type link struct {
	lan *lan
	mac [6]byte // the guest's
	// left is that the guest is off the network (Network.Close): what its
	// device still sends is lost.
	left atomic.Bool
	// cpus is how many pairs of queues the device has, one for each CPU of
	// the guest. Run sets it before the guest boots.
	cpus int

	// features is what the guest's driver took, and 0 while there is none.
	features atomic.Uint64
	// rx lets one CPU at a time move packets to the guest, in their order.
	rx sync.Mutex
	// +checklocks:rx
	buffers virtio.Chain
	// +checklocks:rx
	room [][]byte
	// +checklocks:rx
	used []virtio.Used

	mu sync.Mutex
	// pairs is the driver's pairs of queues, while it has the device, and
	// ctrl its queue for commands.
	// +checklocks:mu
	pairs []*pair
	// +checklocks:mu
	ctrl *virtio.Queue
	// +checklocks:mu
	wake func()
	// +checklocks:mu
	pending []packet

	// done ends the goroutines that route what the guest sends.
	done    chan struct{}
	routing sync.WaitGroup
	// ctl is for one command of the driver at a time.
	ctl     sync.Mutex
	command virtio.Chain
}

// A pair is a receive queue and a transmit queue of the guest's driver. tx
// lets one CPU at a time send on it, in order. What the guest sends on the
// pair is on its way into the stack in sent, which a goroutine of the
// pair's routes while the guest goes on: the stack's work for a packet is
// not the sending CPU's to wait for.
type pair struct {
	first    bool // the pair of the receive queue that takes all
	rxq, txq *virtio.Queue
	tx       sync.Mutex
	// +checklocks:tx
	chain virtio.Chain
	sent  chan *stack.PacketBuffer
}

// A packet is one on its way to a guest: the stack's, or a frame that
// another guest of the network sent, which comes with what the sender's
// driver said of it (its virtio header) for the receiver's.
type packet struct {
	*stack.PacketBuffer
	header   [netHeaderSize]byte
	switched bool
}

func (l *link) ID() uint32 { return virtio.IDNet }

func (l *link) Features() uint64 {
	f := uint64(netCsum | netGuestCsum | netHasMTU | netHasMAC | netGuestTSO4 | netGuestTSO6 | netHostTSO4 | netHostTSO6 |
		netMergeRx | netHasStatus)
	if l.cpus > 1 {
		f |= netCtrlVQ | netMQ
	}
	return f
}

// Config is struct virtio_net_config: the address, that the link is up,
// how many pairs of queues there are, and the MTU.
func (l *link) Config() []byte {
	c := make([]byte, 12)
	copy(c, l.mac[:])
	c[6] = 1
	binary.LittleEndian.PutUint16(c[8:], uint16(max(l.cpus, 1)))
	binary.LittleEndian.PutUint16(c[10:], netMTU)
	return c
}

// Queues is a receive and a transmit queue for each CPU, and the queue for
// commands, which is the last.
func (l *link) Queues() []uint16 {
	if l.cpus <= 1 {
		return []uint16{netQueueSize, netQueueSize}
	}
	q := make([]uint16, 2*l.cpus+1)
	for i := range q {
		q[i] = netQueueSize
	}
	return q
}

func (l *link) Start(features uint64, queues []*virtio.Queue, wake func()) {
	n := 1
	if features&netMQ != 0 {
		n = l.cpus
	}
	done := make(chan struct{})
	pairs := make([]*pair, n)
	for i := range pairs {
		pairs[i] = &pair{first: i == 0, rxq: queues[2*i], txq: queues[2*i+1], sent: make(chan *stack.PacketBuffer, netQueueSize)}
	}
	l.mu.Lock()
	l.pairs, l.wake, l.done = pairs, wake, done
	// The queue for commands follows the pairs that the driver has.
	l.ctrl = nil
	if features&netCtrlVQ != 0 && 2*n < len(queues) {
		l.ctrl = queues[2*n]
	}
	l.mu.Unlock()
	l.features.Store(features)
	for _, p := range pairs {
		l.routing.Add(1)
		go l.route(p.sent, done)
	}
}

func (l *link) Stop() {
	l.features.Store(0)
	l.mu.Lock()
	pending, done := l.pending, l.done
	l.pairs, l.ctrl, l.wake, l.pending, l.done = nil, nil, nil, nil, nil
	l.mu.Unlock()
	if done != nil {
		close(done)
		l.routing.Wait()
	}
	for _, p := range pending {
		p.DecRef()
	}
}

// route gives the stack the frames that the guest sent on a pair, in
// their order. It sleeps as soon as there is none: one that looked for the
// next for a while, as a disk's worker does, took the host's processors
// from the goroutines that the guest's CPUs and the stack wake, and with it
// four downloads at once on four CPUs were 7 % slower, and an upload to the
// host a fifth slower.
func (l *link) route(sent chan *stack.PacketBuffer, done chan struct{}) {
	defer l.routing.Done()
	for {
		var pkt *stack.PacketBuffer
		select {
		case pkt = <-sent:
		case <-done:
			for {
				select {
				case pkt := <-sent:
					pkt.DecRef()
				default:
					return
				}
			}
		}
		if d := l.lan.gateway.dispatcher.Load(); d != nil {
			h, _ := pkt.LinkHeader().Consume(header.EthernetMinimumSize)
			(*d).DeliverNetworkPacket(header.Ethernet(h).Type(), pkt)
		}
		pkt.DecRef()
	}
}

// pair is the driver's pair of queues of that number, or nil.
func (l *link) pair(i int) *pair {
	l.mu.Lock()
	defer l.mu.Unlock()
	if i < len(l.pairs) {
		return l.pairs[i]
	}
	return nil
}

// Kick: the driver has packets to send, or new buffers for packets to it,
// or a command.
func (l *link) Kick(i int) {
	p := l.pair(i / 2)
	switch {
	case p == nil:
		l.control()
	case i%2 == netTransmit:
		l.send(p)
	case i == netReceive:
		l.fill()
	}
}

// Serve is for the packets that came for the guest since a CPU last looked.
func (l *link) Serve() { l.fill() }

// control answers the driver's commands, of which it waits for each before
// it goes on: the one that sets how many pairs it uses, and no other.
func (l *link) control() {
	l.ctl.Lock()
	defer l.ctl.Unlock()
	l.mu.Lock()
	q, pairs := l.ctrl, len(l.pairs)
	l.mu.Unlock()
	if q == nil {
		return
	}
	for q.Pop(&l.command) {
		var cmd [4]byte
		status := byte(netCtrlErr)
		if virtio.Read(cmd[:], l.command.Out) == len(cmd) && cmd[0] == netCtrlMQ && cmd[1] == netCtrlPairsSet {
			if n := int(binary.LittleEndian.Uint16(cmd[2:])); n >= 1 && n <= pairs {
				status = netCtrlOK
			}
		}
		virtio.Write(l.command.In, []byte{status})
		q.Push(l.command.Head, 1)
	}
	q.Interrupt()
}

// send has the frames that the guest sent on a pair go their ways.
func (l *link) send(p *pair) {
	p.tx.Lock()
	defer p.tx.Unlock()
	q := p.txq
	sent := false
	for q.Pop(&p.chain) {
		l.forward(p, p.chain.Out)
		q.Push(p.chain.Head, 0)
		sent = true
	}
	if sent {
		q.Interrupt()
		// What the stack answered meanwhile, such as TCP's
		// acknowledgements, is for the CPU that sends on the first pair,
		// whose receive queue takes it: it need not wait for another to be
		// woken for it. The other CPUs leave it to the one that is woken:
		// four that took turns at the one queue sent a tenth less.
		if p.first {
			l.fill()
		}
	}
}

// forward sends one frame of the guest, a virtio header and the frame, the
// way of its Ethernet address: to the stack if that is the gateway's, to
// the other guests of the network if it is theirs, and to both if it is a
// group's (broadcast, multicast). The frame is copied out of the guest's
// memory, which the guest uses again.
//
// +checklocks:p.tx
func (l *link) forward(p *pair, out [][]byte) {
	size := virtio.Size(out) - netHeaderSize
	if size < header.EthernetMinimumSize || size > netFrameMax || l.left.Load() {
		return
	}
	var h [netHeaderSize]byte
	virtio.Read(h[:], out)
	view := buffer.NewViewSize(size)
	frame := view.AsSlice()
	virtio.Read(frame, virtio.Skip(out, netHeaderSize))
	to := header.Ethernet(frame).DestinationAddress()
	gateway, group := to == l.lan.gateway.mac, header.IsMulticastEthernetAddress(to)
	var others *stack.PacketBuffer
	if m := l.lan.members.Load(); !gateway && len(m.all) > 1 {
		// The stack changes the packets that it takes, so the guests
		// have a copy of what is for both.
		if group {
			others = stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
		} else {
			others = stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithView(view)})
			view = nil
		}
		m.deliver(l, to, packet{PacketBuffer: others, header: h, switched: true})
		others.DecRef()
	}
	if view == nil {
		return
	}
	if !gateway && !group {
		view.Release()
		return
	}
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithView(view)})
	select {
	case p.sent <- pkt:
	case <-l.done:
		pkt.DecRef()
	}
}

// deliver has the guests that a frame is for take it: the one with its
// Ethernet address, or every guest but its sender for a group's address,
// and for an address that no guest of the network was given, as a switch
// does with one that it has not seen.
func (m *members) deliver(from *link, to tcpip.LinkAddress, p packet) {
	if len(to) == 6 && !header.IsMulticastEthernetAddress(to) {
		if n := m.byMAC[[6]byte([]byte(to))]; n != nil {
			if n.link != from {
				n.link.queue(p)
			}
			return
		}
	}
	for _, n := range m.all {
		if n.link != from {
			n.link.queue(p)
		}
	}
}

// queue has a packet wait for a CPU of the guest, which copies it to the
// guest's memory (fill). A packet for a guest without a driver, or one
// with netPending of them waiting, is lost.
func (l *link) queue(p packet) {
	l.mu.Lock()
	if l.wake == nil || len(l.pending) >= netPending {
		l.mu.Unlock()
		return
	}
	p.IncRef()
	l.pending = append(l.pending, p)
	wake, first := l.wake, len(l.pending) == 1
	l.mu.Unlock()
	if first {
		wake()
	}
}

// fill copies the packets that wait for the guest to the buffers that its
// driver has ready, as far as these go.
func (l *link) fill() {
	l.rx.Lock()
	defer l.rx.Unlock()
	l.mu.Lock()
	pending := l.pending
	l.pending = nil
	pairs := l.pairs
	l.mu.Unlock()
	if len(pairs) == 0 {
		return
	}
	q, features := pairs[0].rxq, l.features.Load()
	done := 0
	for ; done < len(pending); done++ {
		if takes(features, pending[done]) && !l.receive(q, pending[done], features) {
			break
		}
		pending[done].DecRef()
	}
	if done > 0 {
		q.Interrupt()
	}
	if done < len(pending) {
		// No buffers left: these go first when the driver has more.
		l.mu.Lock()
		l.pending = append(pending[done:], l.pending...)
		l.mu.Unlock()
	}
}

// takes is whether a guest's driver takes a packet as its sender left it:
// with a checksum to finish, or longer than the MTU. One that it does not
// is lost; the drivers of Linux take them all.
func takes(features uint64, p packet) bool {
	if !p.switched {
		const needed = netGuestCsum | netGuestTSO4 | netGuestTSO6 | netMergeRx
		gso := p.GSOOptions
		return gso.Type == stack.GSONone || !gso.NeedsCsum || features&needed == needed
	}
	if p.header[0]&netNeedsCsum != 0 && features&netGuestCsum == 0 {
		return false
	}
	switch p.header[1] &^ netGSOECN {
	case 0:
		return true
	case netGSOTCPv4:
		return features&netGuestTSO4 != 0
	case netGSOTCPv6:
		return features&netGuestTSO6 != 0
	}
	return false
}

// receive copies a packet to the guest's buffers, and says false if these
// do not hold it yet. A packet that no buffers of the guest will ever hold
// is lost.
//
// +checklocks:l.rx
func (l *link) receive(q *virtio.Queue, pkt packet, features uint64) bool {
	total := netHeaderSize + pkt.Size()
	l.used, l.room = l.used[:0], l.room[:0]
	for have := 0; have < total; {
		if !q.Pop(&l.buffers) {
			q.Rewind(len(l.used))
			return false
		}
		n := virtio.Size(l.buffers.In)
		l.room = append(l.room, l.buffers.In...)
		l.used = append(l.used, virtio.Used{Head: l.buffers.Head, Len: uint32(min(n, total-have))})
		have += n
		if (features&netMergeRx == 0 || n == 0) && have < total {
			// One buffer a packet, and this one is too small.
			q.Rewind(len(l.used))
			return true
		}
	}

	var h [netHeaderSize]byte
	if pkt.switched {
		// As the other guest's driver sent it: with the checksum and the
		// segments left to do, or neither, and then with a checksum
		// that the guest need not verify.
		h = pkt.header
		if h[0]&netNeedsCsum == 0 && features&netGuestCsum != 0 {
			h[0] |= netDataValid
		}
	} else if gso := pkt.GSOOptions; gso.Type != stack.GSONone && gso.NeedsCsum {
		// TCP left the checksum to the receiver, and the segment as long
		// as its window allowed.
		h[0] = netNeedsCsum
		binary.LittleEndian.PutUint16(h[6:], header.EthernetMinimumSize+gso.L3HdrLen)
		binary.LittleEndian.PutUint16(h[8:], gso.CsumOffset)
		if pkt.Data().Size() > int(gso.MSS) {
			h[1] = netGSOTCPv4
			if gso.Type == stack.GSOTCPv6 {
				h[1] = netGSOTCPv6
			}
			binary.LittleEndian.PutUint16(h[2:], uint16(pkt.HeaderSize()))
			binary.LittleEndian.PutUint16(h[4:], gso.MSS)
		}
	} else if features&netGuestCsum != 0 {
		h[0] = netDataValid
	}
	binary.LittleEndian.PutUint16(h[10:], uint16(len(l.used)))

	room := virtio.Skip(l.room, virtio.Write(l.room, h[:]))
	for _, b := range pkt.AsSlices() {
		room = virtio.Skip(room, virtio.Write(room, b))
	}
	q.PushAll(l.used)
	return true
}

// A gateway is the stack's end of the network's link: the Ethernet device
// of the gateway, which every guest's frames for it come in by, and whose
// packets go to the guest that they are for.
type gateway struct {
	lan     *lan
	mac     tcpip.LinkAddress
	answers map[tcpip.Address]bool // whom the gateway answers ARP requests for

	dispatcher atomic.Pointer[stack.NetworkDispatcher]
}

func (g *gateway) Attach(d stack.NetworkDispatcher) {
	if d == nil {
		g.dispatcher.Store(nil)
		return
	}
	g.dispatcher.Store(&d)
}

func (g *gateway) IsAttached() bool                        { return g.dispatcher.Load() != nil }
func (g *gateway) MTU() uint32                             { return netMTU }
func (g *gateway) SetMTU(uint32)                           {}
func (g *gateway) MaxHeaderLength() uint16                 { return header.EthernetMinimumSize }
func (g *gateway) LinkAddress() tcpip.LinkAddress          { return g.mac }
func (g *gateway) SetLinkAddress(tcpip.LinkAddress)        {}
func (g *gateway) ARPHardwareType() header.ARPHardwareType { return header.ARPHardwareEther }
func (g *gateway) AddHeader(*stack.PacketBuffer)           {}
func (g *gateway) ParseHeader(*stack.PacketBuffer) bool    { return true }
func (g *gateway) Wait()                                   {}
func (g *gateway) Close()                                  {}
func (g *gateway) SetOnCloseAction(func())                 {}

// Capabilities: the stack finds a guest's Ethernet address by ARP, and
// does not verify the checksums of what a guest sent. It computes those
// of what it sends, but for TCP's large segments (SupportedGSO): a
// datagram of UDP over IPv6 with none is no datagram to the guest's
// kernel, whatever the device says of the checksum, and may come in
// fragments, which only the stack sees whole.
func (g *gateway) Capabilities() stack.LinkEndpointCapabilities {
	return stack.CapabilityResolutionRequired | stack.CapabilityRXChecksumOffload
}

// GSOMaxSize is the longest packet that TCP makes of what it has to send.
func (g *gateway) GSOMaxSize() uint32 { return 65535 }

// SupportedGSO: with guests that take them, TCP sends segments of more
// than the MTU, which a guest's kernel takes for as many small ones that
// were put together on their way. Every guest of the network that has a
// driver must take them, as those of Linux do.
func (g *gateway) SupportedGSO() stack.SupportedGSO {
	const needed = netGuestCsum | netGuestTSO4 | netGuestTSO6 | netMergeRx
	supported := stack.GSONotSupported
	for _, n := range g.lan.members.Load().all {
		switch features := n.link.features.Load(); {
		case features == 0:
		case features&needed != needed:
			return stack.GSONotSupported
		default:
			supported = stack.HostGSOSupported
		}
	}
	return supported
}

// WritePackets takes the stack's packets for the guests. Each waits for a
// CPU of the guest that it is for.
func (g *gateway) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	m := g.lan.members.Load()
	for _, pkt := range pkts.AsSlice() {
		if g.frame(pkt) {
			m.deliver(nil, pkt.EgressRoute.RemoteLinkAddress, packet{PacketBuffer: pkt})
		}
	}
	return pkts.Len(), nil
}

// frame makes an Ethernet frame of a packet, and says false for one that is
// not to be sent: the gateway answers for its own addresses and not, as a
// stack that takes every address for its own would, for all. It answers
// ARP requests and IPv6's neighbor solicitations for them only, so that a
// guest finds its own address free and the other guests at theirs, and
// pings over IPv6, which it does not pass on, only to them.
func (g *gateway) frame(pkt *stack.PacketBuffer) bool {
	switch pkt.NetworkProtocolNumber {
	case arp.ProtocolNumber:
		if h := header.ARP(pkt.NetworkHeader().Slice()); h.IsValid() && h.Op() == header.ARPReply &&
			!g.answers[tcpip.AddrFromSlice(h.ProtocolAddressSender())] {
			return false
		}
	case ipv6.ProtocolNumber:
		if pkt.TransportProtocolNumber != header.ICMPv6ProtocolNumber {
			break
		}
		icmp := header.ICMPv6(pkt.TransportHeader().Slice())
		if len(icmp) < header.ICMPv6MinimumSize {
			break
		}
		switch icmp.Type() {
		case header.ICMPv6NeighborAdvert:
			if body := header.NDPNeighborAdvert(icmp.MessageBody()); len(body) >= header.NDPNAMinimumSize &&
				!g.answers[body.TargetAddress()] {
				return false
			}
		case header.ICMPv6EchoReply:
			if !g.answers[header.IPv6(pkt.NetworkHeader().Slice()).SourceAddress()] {
				return false
			}
		}
	}
	from := g.mac
	if a := pkt.EgressRoute.LocalLinkAddress; a != "" {
		from = a
	}
	eth := header.Ethernet(pkt.LinkHeader().Push(header.EthernetMinimumSize))
	eth.Encode(&header.EthernetFields{Type: pkt.NetworkProtocolNumber, SrcAddr: from, DstAddr: pkt.EgressRoute.RemoteLinkAddress})
	return true
}
