package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio"
	"github.com/containers/gvisor-tap-vsock/pkg/services/dhcp"
	"github.com/containers/gvisor-tap-vsock/pkg/services/dns"
	"github.com/containers/gvisor-tap-vsock/pkg/services/forwarder"
	"github.com/containers/gvisor-tap-vsock/pkg/tap"
	"github.com/containers/gvisor-tap-vsock/pkg/types"
	"github.com/inetaf/tcpproxy"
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

// The guest's network has addresses for three: the gateway, which is this
// process, the guest, and the host. It has IPv4 and IPv6, on a unique local
// network (RFC 4193) of its own.
const (
	GatewayIP = "192.168.127.1"
	GuestIP   = "192.168.127.2"
	// HostIP is the host itself as the guest sees it: a TCP connection to
	// it reaches what listens on the host's loopback, 127.0.0.1 or ::1,
	// and UDP what does on 127.0.0.1. The guest's DNS server knows it as
	// host.containers.internal and host.docker.internal.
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
)

// A Network is a guest's way out: a gateway in this process that answers the
// guest's DHCP and DNS and makes the guest's connections its own, from the
// host. It is a TCP/IP stack (gVisor's) whose one link is the guest's
// Ethernet device, so a packet goes from the guest's memory into the stack
// and from the stack into the guest's memory, with nothing between. A
// Network is for one guest at a time.
type Network struct {
	stack   *stack.Stack
	link    *link
	ports   *forwarder.PortsForwarder
	closers []io.Closer
	close   sync.Once
	stop    func() bool
}

// address is an IPv4 or IPv6 address for the stack, and which of the two.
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
	return gonet.ListenTCP(n.stack, tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, protocol)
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
	c, err := gonet.DialUDP(n.stack, &tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, nil, protocol)
	if err != nil {
		return nil, err
	}
	return packetConn{c}, nil
}

// Dial connects to a TCP port of the guest. Unlike Publish, it opens no port
// on the host.
func (n *Network) Dial(ctx context.Context, port uint16) (net.Conn, error) {
	addr, _, _ := address(GuestIP)
	return gonet.DialContextTCP(ctx, n.stack, tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, ipv4.ProtocolNumber)
}

// DialUDP connects to a UDP port of the guest, from a port of the gateway.
// Unlike Publish, it opens no port on the host. A datagram that the guest
// refuses, as one that comes before its program listens, makes the next
// Read fail.
func (n *Network) DialUDP(port uint16) (net.Conn, error) {
	addr, _, _ := address(GuestIP)
	return gonet.DialUDP(n.stack, nil, &tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, ipv4.ProtocolNumber)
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
	if protocol != "tcp" && protocol != "udp" {
		return fmt.Errorf("unsupported protocol %q", protocol)
	}
	guest := net.JoinHostPort(GuestIP, strconv.Itoa(int(guestPort)))
	if err := n.ports.Expose(types.TransportProtocol(protocol), hostAddress, guest); err != nil {
		return fmt.Errorf("publish %s/%s: %w", hostAddress, protocol, err)
	}
	return nil
}

// NewNetwork returns a network for a guest. It ends with Close, or when
// parent does.
func NewNetwork(parent context.Context) (*Network, error) {
	gateway, _, _ := address(GatewayIP)
	host, _, _ := address(HostIP)
	gateway6, _, _ := address(GatewayIPv6)
	host6, _, _ := address(HostIPv6)
	mac, _ := net.ParseMAC(netGatewayMAC)
	guest, _ := net.ParseMAC(netGuestMAC)
	// The gateway also answers for the host's addresses, and connects what
	// the guest sends there to the host's own loopback.
	l := &link{mac: tcpip.LinkAddress(mac), answers: map[tcpip.Address]bool{gateway: true, host: true, gateway6: true, host6: true}}
	copy(l.guest[:], guest)

	// IPv6 as the guest's network has it: the gateway's address is its own
	// from the start (no duplicate address detection), and the gateway
	// neither looks for routers nor takes advertisements of them.
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol, ipv6.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol, icmp.NewProtocol4, icmp.NewProtocol6},
		Clock:              networkClock(),
	})
	n := &Network{stack: s, link: l}
	fail := func(err error) (*Network, error) {
		n.Close()
		return nil, err
	}
	// A connection that the host's side closed first lingers in TIME-WAIT,
	// and the stack answers no SYN for its ports meanwhile: a guest whose
	// next connection to the same place has the same port, one in a few
	// hundred, would wait a minute for it. The wait is for segments that
	// are late on their way, which the guest's link has none of.
	linger := tcpip.TCPTimeWaitTimeoutOption(time.Second)
	if err := s.SetTransportProtocolOption(tcp.ProtocolNumber, &linger); err != nil {
		return fail(errors.New(err.String()))
	}
	if err := s.CreateNIC(netNIC, l); err != nil {
		return fail(errors.New(err.String()))
	}
	var routes []tcpip.Route
	for _, a := range []tcpip.ProtocolAddress{
		{Protocol: ipv4.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: gateway, PrefixLen: netPrefix}},
		{Protocol: ipv6.ProtocolNumber, AddressWithPrefix: tcpip.AddressWithPrefix{Address: gateway6, PrefixLen: netPrefix6}},
	} {
		if err := s.AddProtocolAddress(netNIC, a, stack.AddressProperties{}); err != nil {
			return fail(errors.New(err.String()))
		}
		routes = append(routes, tcpip.Route{Destination: a.AddressWithPrefix.Subnet(), NIC: netNIC})
	}
	// The gateway takes what the guest sends to any address, and answers
	// as that address. The guest asks for the host's IPv6 address in that
	// address's group of its own (solicited-node multicast), which the
	// stack takes only once it is in it.
	s.SetSpoofing(netNIC, true)
	s.SetPromiscuousMode(netNIC, true)
	s.SetRouteTable(routes)
	if err := s.JoinGroup(ipv6.ProtocolNumber, netNIC, header.SolicitedNodeAddr(host6)); err != nil {
		return fail(errors.New(err.String()))
	}

	// A connection of the guest to an address is one of this process to
	// that address, and to the host's loopback for the host's addresses.
	// The stack hands its handlers what no socket of its own takes: on
	// the gateway's addresses that is a port that nothing listens on,
	// which is refused (reachable). Neither map changes, so the handlers
	// read them without the forwarders' lock.
	loopback := map[tcpip.Address][]string{host: {"127.0.0.1", "::1"}, host6: {"::1", "127.0.0.1"}}
	nat := map[tcpip.Address]tcpip.Address{host: tcpip.AddrFrom4([4]byte{127, 0, 0, 1}), host6: tcpip.AddrFrom16([16]byte{15: 1})}
	var natLock sync.Mutex
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, forwardTCP(s, loopback).HandlePacket)
	datagrams := forwarder.UDP(s, nat, &natLock, false)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, func(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
		to, ok := nat[id.LocalAddress]
		if !ok {
			// A datagram to a group (multicast or broadcast) is
			// dropped: it is not for a connected socket of the host,
			// and no error answers it. One to another address that is
			// not the guest's to reach is refused, as by a host where
			// nothing listens on the port (false: the stack answers
			// that the port is unreachable).
			if !reachable(id.LocalAddress) {
				return group(id.LocalAddress) || pkt.NetworkPacketInfo.LocalAddressBroadcast
			}
			to = id.LocalAddress
		}
		// One to where the host has no way, as over IPv6 from a host
		// without it, is refused: the forwarder would log each of them
		// and leave the guest to wait.
		probe, err := net.Dial("udp", net.JoinHostPort(to.String(), strconv.Itoa(int(id.LocalPort))))
		if err != nil {
			return false
		}
		probe.Close()
		return datagrams.HandlePacket(id, pkt)
	})
	// Pings over IPv4 to an address that is not the guest's to reach go
	// nowhere; the gateway answers those to its own address itself.
	pings := forwarder.ICMP(s, nat, &natLock)
	s.SetTransportProtocolHandler(icmp.ProtocolNumber4, func(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
		if _, ok := nat[id.LocalAddress]; !ok && !reachable(id.LocalAddress) {
			return true
		}
		return pings.HandlePacket(id, pkt)
	})
	n.ports = forwarder.NewPortsForwarder(s)

	// DNS, at the gateway's addresses: the names of the gateway and the
	// host, and for all others what the host resolves them to. The
	// guest's resolv.conf names the IPv4 address; a guest that sets its
	// own may name either.
	internal := []types.Record{{Name: "gateway", IP: net.ParseIP(GatewayIP)}, {Name: "host", IP: net.ParseIP(HostIP)}}
	zones := []types.Zone{{Name: "containers.internal.", Records: internal}, {Name: "docker.internal.", Records: internal}}
	for _, ip := range []string{GatewayIP, GatewayIPv6} {
		addr, protocol, _ := address(ip)
		at := tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: 53}
		names, e := gonet.DialUDP(s, &at, nil, protocol)
		if e != nil {
			return fail(e)
		}
		n.closers = append(n.closers, names)
		streams, e := gonet.ListenTCP(s, at, protocol)
		if e != nil {
			return fail(e)
		}
		n.closers = append(n.closers, streams)
		resolver, e := dns.New(names, streams, zones)
		if e != nil {
			return fail(e)
		}
		go resolver.Serve()
		go resolver.ServeTCP()
	}

	// DHCP: the guest's address, its gateway and its name server.
	config := &types.Configuration{Subnet: netSubnet, GatewayIP: GatewayIP, GatewayMacAddress: netGatewayMAC, MTU: netMTU,
		DHCPStaticLeases: map[string]string{GuestIP: netGuestMAC}}
	pool, e := tap.NewIPPool(netSubnet)
	if e != nil {
		return fail(e)
	}
	for ip, mac := range map[string]string{GatewayIP: netGatewayMAC, GuestIP: netGuestMAC} {
		if e := pool.Reserve(ip, mac); e != nil {
			return fail(e)
		}
	}
	leases, e := dhcp.New(config, s, pool)
	if e != nil {
		return fail(e)
	}
	go leases.Serve()

	n.stop = context.AfterFunc(parent, n.Close)
	return n, nil
}

// unreachable are the unicast addresses that are not the guest's to reach
// through this process: those of the guest's own network, IPv4's and
// IPv6's, which are the gateway's, the guest's, the host's or nobody's and
// never those of the same numbers on the host's network, and the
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
func reachable(a tcpip.Address) bool {
	ip, ok := netip.AddrFromSlice(a.AsSlice())
	if ip = ip.Unmap(); !ok || !ip.IsGlobalUnicast() {
		return false
	}
	for _, p := range unreachable {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// group is whether an address is a group's rather than one host's: a
// multicast address, or IPv4's broadcast address. The broadcast address of
// the guest's subnet is one too, which the stack marks on the packet.
func group(a tcpip.Address) bool {
	ip, ok := netip.AddrFromSlice(a.AsSlice())
	ip = ip.Unmap()
	return ok && (ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}))
}

// forwardTCP makes a connection of the guest to an address one of this
// process to that address. One to the host's addresses is to what listens
// on the host's loopback, at the first of the addresses of loopback that
// takes it, so that the guest reaches a service whether it listens on
// 127.0.0.1 or on ::1. One to an address that is not the guest's to reach
// is refused.
func forwardTCP(s *stack.Stack, loopback map[tcpip.Address][]string) *tcp.Forwarder {
	const (
		inFlight = 128 // connections that the guest has opening at once
		timeout  = 30 * time.Second
	)
	return tcp.NewForwarder(s, 0, inFlight, func(r *tcp.ForwarderRequest) {
		id := r.ID()
		to := loopback[id.LocalAddress]
		if to == nil {
			if !reachable(id.LocalAddress) {
				r.Complete(true)
				return
			}
			to = []string{id.LocalAddress.String()}
		}
		var outbound net.Conn
		var err error
		for _, ip := range to {
			if outbound, err = net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(int(id.LocalPort))), timeout); err == nil {
				break
			}
		}
		if err != nil {
			r.Complete(true) // refused, as the host's was
			return
		}
		var wq waiter.Queue
		ep, e := r.CreateEndpoint(&wq)
		r.Complete(false)
		if e != nil {
			outbound.Close()
			return
		}
		proxy := tcpproxy.DialProxy{DialContext: func(context.Context, string, string) (net.Conn, error) { return outbound, nil }}
		proxy.HandleConn(gonet.NewTCPConn(&wq, ep))
	})
}

// Close ends the network: its services, and the connections that it made
// for the guest.
func (n *Network) Close() {
	n.close.Do(func() {
		if n.stop != nil {
			n.stop()
		}
		if n.ports != nil {
			n.ports.Close()
		}
		for _, c := range n.closers {
			c.Close()
		}
		n.stack.Destroy()
	})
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

	netHeaderSize = 12
	netNeedsCsum  = 1 << 0 // the checksum at csum_start + csum_offset is the pseudo-header's
	netDataValid  = 1 << 1 // the checksum is good: nothing to verify
	netGSOTCPv4   = 1
	netGSOTCPv6   = 4

	netQueueSize = 256
	netReceive   = 0
	netTransmit  = 1
	// netPending is how many packets wait for the guest's CPUs at most:
	// what comes on top is lost, as on a link whose ring is full.
	netPending = 1024
	// netFrameMax is the largest frame: a TCP segment of 64 KiB.
	netFrameMax = header.EthernetMinimumSize + 65535
)

// A link is the guest's Ethernet device and the stack's end of it: what the
// guest sends is the stack's to route, and what the stack sends is copied
// to the guest's buffers by a CPU of the guest.
//
// Neither end computes or verifies the checksum of a packet, which never
// leaves this process's memory, and TCP's segments are as large as its
// window allows in both directions, not the MTU: the stack and the guest's
// kernel each do the work of one large packet where a wire would have them
// do that of forty small ones.
type link struct {
	mac     tcpip.LinkAddress // the gateway's
	guest   [6]byte
	answers map[tcpip.Address]bool // whom the gateway answers ARP requests for

	dispatcher atomic.Pointer[stack.NetworkDispatcher]

	// features is what the guest's driver took, and 0 while there is none.
	features atomic.Uint64
	// tx and rx let one CPU at a time move packets each way, in their
	// order.
	tx, rx  sync.Mutex
	chain   virtio.Chain // tx
	buffers virtio.Chain // rx
	room    [][]byte
	used    []virtio.Used

	mu      sync.Mutex
	queues  []*virtio.Queue
	wake    func()
	pending []*stack.PacketBuffer

	// sent is the guest's frames on their way into the stack, which a
	// goroutine of the link's routes while the guest goes on: the stack's
	// work for a packet is not the sending CPU's to wait for. spin has the
	// goroutine look for the next frame for a while before it sleeps.
	sent    chan *stack.PacketBuffer
	done    chan struct{}
	routing sync.WaitGroup
	spin    bool
}

func (l *link) ID() uint32 { return virtio.IDNet }

func (l *link) Features() uint64 {
	return netCsum | netGuestCsum | netHasMTU | netHasMAC | netGuestTSO4 | netGuestTSO6 | netHostTSO4 | netHostTSO6 |
		netMergeRx | netHasStatus
}

// Config is struct virtio_net_config: the address, that the link is up,
// one pair of queues, and the MTU.
func (l *link) Config() []byte {
	c := make([]byte, 12)
	copy(c, l.guest[:])
	c[6], c[8] = 1, 1
	binary.LittleEndian.PutUint16(c[10:], netMTU)
	return c
}

func (l *link) Queues() []uint16 { return []uint16{netQueueSize, netQueueSize} }

func (l *link) Start(features uint64, queues []*virtio.Queue, wake func()) {
	sent, done := make(chan *stack.PacketBuffer, netQueueSize), make(chan struct{})
	l.mu.Lock()
	l.queues, l.wake, l.sent, l.done = queues, wake, sent, done
	l.mu.Unlock()
	l.features.Store(features)
	l.routing.Add(1)
	go l.route(sent, done)
}

func (l *link) Stop() {
	l.features.Store(0)
	l.mu.Lock()
	pending, done := l.pending, l.done
	l.queues, l.wake, l.pending, l.sent, l.done = nil, nil, nil, nil, nil
	l.mu.Unlock()
	if done != nil {
		close(done)
		l.routing.Wait()
	}
	for _, pkt := range pending {
		pkt.DecRef()
	}
}

// route gives the stack the guest's frames, in their order.
func (l *link) route(sent chan *stack.PacketBuffer, done chan struct{}) {
	defer l.routing.Done()
	for {
		var pkt *stack.PacketBuffer
		for start := time.Now(); l.spin && pkt == nil && time.Since(start) < spin; {
			select {
			case pkt = <-sent:
			default:
			}
		}
		if pkt == nil {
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
		}
		if d := l.dispatcher.Load(); d != nil {
			h, _ := pkt.LinkHeader().Consume(header.EthernetMinimumSize)
			(*d).DeliverNetworkPacket(header.Ethernet(h).Type(), pkt)
		}
		pkt.DecRef()
	}
}

// Kick: the driver has packets to send, or new buffers for packets to it.
func (l *link) Kick(i int) {
	if i == netTransmit {
		l.send()
	} else {
		l.fill()
	}
}

// Serve is for the packets that the stack sent since a CPU last looked.
func (l *link) Serve() { l.fill() }

// send gives the stack the frames that the guest sent.
func (l *link) send() {
	l.tx.Lock()
	defer l.tx.Unlock()
	if len(l.queues) <= netTransmit {
		return
	}
	q := l.queues[netTransmit]
	sent := false
	for q.Pop(&l.chain) {
		if pkt := l.packet(l.chain.Out); pkt != nil {
			select {
			case l.sent <- pkt:
			case <-l.done:
				pkt.DecRef()
			}
		}
		q.Push(l.chain.Head, 0)
		sent = true
	}
	if sent {
		q.Interrupt()
		// What the stack answered meanwhile, such as TCP's
		// acknowledgements, is for the CPU that sends: it need not wait
		// for another to be woken for it.
		l.fill()
	}
}

// packet is one frame of the guest, after its virtio header, as a packet
// for the stack, or nil if it is not for the gateway or for everyone. The
// stack keeps the packet, so it is copied out of the guest's memory, which
// the guest uses again.
func (l *link) packet(out [][]byte) *stack.PacketBuffer {
	size := virtio.Size(out) - netHeaderSize
	if size < header.EthernetMinimumSize || size > netFrameMax {
		return nil
	}
	view := buffer.NewViewSize(size)
	frame := view.AsSlice()
	virtio.Read(frame, virtio.Skip(out, netHeaderSize))
	if to := header.Ethernet(frame).DestinationAddress(); to != l.mac && !header.IsMulticastEthernetAddress(to) {
		view.Release()
		return nil
	}
	return stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithView(view)})
}

// fill copies the packets that wait for the guest to the buffers that its
// driver has ready, as far as these go.
func (l *link) fill() {
	l.rx.Lock()
	defer l.rx.Unlock()
	l.mu.Lock()
	pending := l.pending
	l.pending = nil
	queues := l.queues
	l.mu.Unlock()
	if len(queues) == 0 {
		return
	}
	q, features := queues[netReceive], l.features.Load()
	done := 0
	for ; done < len(pending); done++ {
		if !l.receive(q, pending[done], features) {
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

// receive copies a packet to the guest's buffers, and says false if these
// do not hold it yet. A packet that no buffers of the guest will ever hold
// is lost.
func (l *link) receive(q *virtio.Queue, pkt *stack.PacketBuffer, features uint64) bool {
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
	if gso := pkt.GSOOptions; gso.Type != stack.GSONone && gso.NeedsCsum {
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

	room := l.room
	write := func(p []byte) { room = virtio.Skip(room, virtio.Write(room, p)) }
	write(h[:])
	for _, b := range pkt.AsSlices() {
		write(b)
	}
	q.PushAll(l.used)
	return true
}

// The stack's end.

func (l *link) Attach(d stack.NetworkDispatcher) {
	if d == nil {
		l.dispatcher.Store(nil)
		return
	}
	l.dispatcher.Store(&d)
}

func (l *link) IsAttached() bool                        { return l.dispatcher.Load() != nil }
func (l *link) MTU() uint32                             { return netMTU }
func (l *link) SetMTU(uint32)                           {}
func (l *link) MaxHeaderLength() uint16                 { return header.EthernetMinimumSize }
func (l *link) LinkAddress() tcpip.LinkAddress          { return l.mac }
func (l *link) SetLinkAddress(tcpip.LinkAddress)        {}
func (l *link) ARPHardwareType() header.ARPHardwareType { return header.ARPHardwareEther }
func (l *link) AddHeader(*stack.PacketBuffer)           {}
func (l *link) ParseHeader(*stack.PacketBuffer) bool    { return true }
func (l *link) Wait()                                   {}
func (l *link) Close()                                  {}
func (l *link) SetOnCloseAction(func())                 {}

// Capabilities: the stack finds the guest's Ethernet address by ARP, and
// does not verify the checksums of what the guest sent. It computes those
// of what it sends, but for TCP's large segments (SupportedGSO): a
// datagram of UDP over IPv6 with none is no datagram to the guest's
// kernel, whatever the device says of the checksum, and may come in
// fragments, which only the stack sees whole.
func (l *link) Capabilities() stack.LinkEndpointCapabilities {
	return stack.CapabilityResolutionRequired | stack.CapabilityRXChecksumOffload
}

// GSOMaxSize is the longest packet that TCP makes of what it has to send.
func (l *link) GSOMaxSize() uint32 { return 65535 }

// SupportedGSO: with a guest that takes them, TCP sends segments of more
// than the MTU, which the guest's kernel takes for as many small ones that
// were put together on their way.
func (l *link) SupportedGSO() stack.SupportedGSO {
	const needed = netGuestCsum | netGuestTSO4 | netGuestTSO6 | netMergeRx
	if l.features.Load()&needed == needed {
		return stack.HostGSOSupported
	}
	return stack.GSONotSupported
}

// WritePackets takes the stack's packets for the guest. They wait for a CPU
// of the guest, which copies them to the guest's memory (fill).
func (l *link) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	l.mu.Lock()
	was := len(l.pending)
	for _, pkt := range pkts.AsSlice() {
		if l.wake == nil || len(l.pending) >= netPending || !l.frame(pkt) {
			continue
		}
		l.pending = append(l.pending, pkt.IncRef())
	}
	wake := l.wake
	queued := was == 0 && len(l.pending) > 0
	l.mu.Unlock()
	if queued && wake != nil {
		wake()
	}
	return pkts.Len(), nil
}

// frame makes an Ethernet frame of a packet, and says false for one that is
// not to be sent: the gateway answers for its own addresses and not, as a
// stack that takes every address for its own would, for all. It answers
// ARP requests and IPv6's neighbor solicitations for them only, so that the
// guest finds its own address free, and pings over IPv6, which it does not
// pass on, only to them.
func (l *link) frame(pkt *stack.PacketBuffer) bool {
	switch pkt.NetworkProtocolNumber {
	case arp.ProtocolNumber:
		if h := header.ARP(pkt.NetworkHeader().Slice()); h.IsValid() && h.Op() == header.ARPReply &&
			!l.answers[tcpip.AddrFromSlice(h.ProtocolAddressSender())] {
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
				!l.answers[body.TargetAddress()] {
				return false
			}
		case header.ICMPv6EchoReply:
			if !l.answers[header.IPv6(pkt.NetworkHeader().Slice()).SourceAddress()] {
				return false
			}
		}
	}
	from := l.mac
	if a := pkt.EgressRoute.LocalLinkAddress; a != "" {
		from = a
	}
	eth := header.Ethernet(pkt.LinkHeader().Push(header.EthernetMinimumSize))
	eth.Encode(&header.EthernetFields{Type: pkt.NetworkProtocolNumber, SrcAddr: from, DstAddr: pkt.EgressRoute.RemoteLinkAddress})
	return true
}
