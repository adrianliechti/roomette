package roomette

import (
	"context"
	"errors"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/checksum"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	ipv4stack "gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// What the guest sends to an address outside its network becomes this
// process's own traffic, from the host: a TCP connection is a connection of
// the host, a datagram is one of a UDP socket of the host for as long as
// the two sides exchange them, and an IPv4 ping is the host's ping. What
// the guest sends to the host's addresses goes to the host's loopback.
const (
	// forwardTimeout is how long a connection to the host's network may
	// take to open.
	forwardTimeout = 30 * time.Second
	// udpIdle is how long a UDP flow lasts with no datagram either way,
	// as a NAT keeps one.
	udpIdle = 90 * time.Second
	// pingTimeout is how long the host waits for the answer to a ping.
	pingTimeout = 5 * time.Second
	// pingsInFlight is how many pings of the guest wait for an answer at
	// once: more are lost.
	pingsInFlight = 32
	// copyBuffer is how much a relay moves at once between a connection
	// of the guest and one of the host.
	copyBuffer = 64 << 10
)

var copyBuffers = sync.Pool{New: func() any { b := make([]byte, copyBuffer); return &b }}

// forwardTCP makes a connection of the guest to an address one of this
// process to that address. One to the host's addresses is to what listens
// on the host's loopback, at the first of the addresses of loopback that
// takes it, so that the guest reaches a service whether it listens on
// 127.0.0.1 or on ::1. One to an address that is not the guest's to reach
// is refused.
func (n *Network) forwardTCP(loopback map[tcpip.Address][]string) *tcp.Forwarder {
	const inFlight = 128 // connections that the guest has opening at once
	return tcp.NewForwarder(n.stack, 0, inFlight, func(r *tcp.ForwarderRequest) {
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
			if outbound, err = net.DialTimeout("tcp", net.JoinHostPort(ip, strconv.Itoa(int(id.LocalPort))), forwardTimeout); err == nil {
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
		n.relay(gonet.NewTCPConn(&wq, ep), outbound)
	})
}

// forwardUDP makes the guest's datagrams to an address those of a UDP
// socket of the host, connected to that address, or to the host's loopback
// of the same family for the host's addresses. Each flow, a port of the
// guest and the address and port that it sends to, has a socket of its
// own, which ends after udpIdle without a datagram. A datagram to an
// address that is not the guest's to reach, or to which the host has no
// way, such as an IPv6 address on a host without IPv6, is refused; one to
// a group (multicast or broadcast) is dropped.
func (n *Network) forwardUDP(loopback map[tcpip.Address]tcpip.Address) func(stack.TransportEndpointID, *stack.PacketBuffer) bool {
	f := udp.NewForwarder(n.stack, func(r *udp.ForwarderRequest) bool {
		id := r.ID()
		to, ok := loopback[id.LocalAddress]
		if !ok {
			to = id.LocalAddress
		}
		host, err := net.DialUDP("udp", nil, &net.UDPAddr{IP: to.AsSlice(), Port: int(id.LocalPort)})
		if err != nil {
			return false // refused: the stack answers that the port is unreachable
		}
		var wq waiter.Queue
		ep, e := r.CreateEndpoint(&wq)
		if e != nil {
			host.Close()
			return true
		}
		go n.relayDatagrams(gonet.NewUDPConn(&wq, ep), host)
		return true
	})
	return func(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
		if _, ok := loopback[id.LocalAddress]; !ok && !reachable(id.LocalAddress) {
			// A datagram to a group is not for a socket of the host, and
			// no error answers it. One to another address that is not
			// the guest's to reach is refused, as by a host where nothing
			// listens on the port.
			return group(id.LocalAddress) || pkt.NetworkPacketInfo.LocalAddressBroadcast
		}
		return f.HandlePacket(id, pkt)
	}
}

// relayDatagrams moves datagrams between the guest's end of a flow and the
// host's socket until neither has sent one for udpIdle, or the host's side
// is refused.
func (n *Network) relayDatagrams(guest, host net.Conn) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	stop := context.AfterFunc(n.ctx, func() { guest.Close(); host.Close() })
	defer stop()
	defer guest.Close()
	defer host.Close()
	pass := func(dst, src net.Conn) {
		buf := make([]byte, 65535)
		for {
			src.SetReadDeadline(time.Unix(0, last.Load()).Add(udpIdle))
			k, err := src.Read(buf)
			if err != nil {
				var timeout net.Error
				if errors.As(err, &timeout) && timeout.Timeout() && time.Since(time.Unix(0, last.Load())) < udpIdle {
					continue // the other way had a datagram meanwhile
				}
				return
			}
			last.Store(time.Now().UnixNano())
			dst.Write(buf[:k])
		}
	}
	done := make(chan struct{})
	go func() {
		pass(host, guest)
		close(done)
	}()
	pass(guest, host)
	guest.Close()
	host.Close()
	<-done
}

// forwardPing answers the guest's IPv4 pings to addresses outside its
// network with the host's: the host pings the address, or its own loopback
// for the host's address, with a socket that needs no privileges, and the
// answer comes back to the guest from the address that it pinged. A host
// that has no such sockets, as Windows, or does not let this process ping
// (Linux's net.ipv4.ping_group_range), leaves the guest without an answer,
// as does a ping to an address that is not the guest's to reach. The
// gateway answers pings to its own address itself.
func (n *Network) forwardPing(loopback map[tcpip.Address]tcpip.Address) func(stack.TransportEndpointID, *stack.PacketBuffer) bool {
	slots := make(chan struct{}, pingsInFlight)
	return func(id stack.TransportEndpointID, pkt *stack.PacketBuffer) bool {
		to, ok := loopback[id.LocalAddress]
		if !ok {
			if !reachable(id.LocalAddress) {
				return true
			}
			to = id.LocalAddress
		}
		h := header.ICMPv4(pkt.TransportHeader().Slice())
		if len(h) < header.ICMPv4MinimumSize || h.Type() != header.ICMPv4Echo {
			return true
		}
		select {
		case slots <- struct{}{}:
		default:
			return true
		}
		ident, seq := h.Ident(), h.Sequence()
		data := pkt.Data().AsRange().ToSlice()
		from, guest := id.LocalAddress, id.RemoteAddress
		go func() {
			defer func() { <-slots }()
			if reply, ok := ping(n.ctx, to, seq, data); ok {
				n.echoReply(from, guest, ident, seq, reply)
			}
		}()
		return true
	}
}

// ping sends an echo request to an IPv4 address from the host, and returns
// the data of the answer.
func ping(ctx context.Context, to tcpip.Address, seq uint16, data []byte) ([]byte, bool) {
	c, err := icmp.ListenPacket("udp4", "0.0.0.0")
	if err != nil {
		return nil, false
	}
	defer c.Close()
	stop := context.AfterFunc(ctx, func() { c.Close() })
	defer stop()
	req := icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{ID: 1, Seq: int(seq), Data: data}}
	b, err := req.Marshal(nil)
	if err != nil {
		return nil, false
	}
	if _, err := c.WriteTo(b, &net.UDPAddr{IP: to.AsSlice()}); err != nil {
		return nil, false
	}
	c.SetReadDeadline(time.Now().Add(pingTimeout))
	buf := make([]byte, 65535)
	for {
		k, _, err := c.ReadFrom(buf)
		if err != nil {
			return nil, false
		}
		// The host may give the request an identifier of its own (Linux
		// does): the answer is the one with the request's sequence number.
		m, err := icmp.ParseMessage(1, buf[:k])
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		if echo, ok := m.Body.(*icmp.Echo); ok && echo.Seq == int(seq) {
			return echo.Data, true
		}
	}
}

// echoReply sends the guest the answer to its ping, from the address that
// it pinged.
func (n *Network) echoReply(from, to tcpip.Address, ident, seq uint16, data []byte) {
	r, err := n.stack.FindRoute(netNIC, from, to, ipv4stack.ProtocolNumber, false)
	if err != nil {
		return
	}
	defer r.Release()
	b := make([]byte, header.ICMPv4MinimumSize+len(data))
	h := header.ICMPv4(b)
	h.SetType(header.ICMPv4EchoReply)
	h.SetIdent(ident)
	h.SetSequence(seq)
	copy(b[header.ICMPv4MinimumSize:], data)
	h.SetChecksum(^checksum.Checksum(b, 0))
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{ReserveHeaderBytes: int(r.MaxHeaderLength()), Payload: buffer.MakeWithData(b)})
	defer pkt.DecRef()
	pkt.TransportProtocolNumber = header.ICMPv4ProtocolNumber
	r.WritePacket(stack.NetworkHeaderParams{Protocol: header.ICMPv4ProtocolNumber, TTL: 64}, pkt)
}

// relay moves a stream each way between a connection of the guest and one
// of the host until both ends are done, passing on the end of each way
// (CloseWrite) as it comes. The network's end ends both.
func (n *Network) relay(a, b net.Conn) {
	stop := context.AfterFunc(n.ctx, func() { a.Close(); b.Close() })
	defer stop()
	done := make(chan struct{})
	go func() {
		pipe(a, b)
		close(done)
	}()
	pipe(b, a)
	<-done
	a.Close()
	b.Close()
}

// pipe copies from src to dst until src ends, and then ends what dst is
// sent.
func pipe(dst, src net.Conn) {
	buf := copyBuffers.Get().(*[]byte)
	// Without its ReadFrom, which would take another buffer of its own.
	io.CopyBuffer(struct{ io.Writer }{dst}, src, *buf)
	copyBuffers.Put(buf)
	if c, ok := dst.(interface{ CloseWrite() error }); ok {
		c.CloseWrite()
	} else {
		dst.Close()
	}
}

// publishTCP serves a listener of the host: each connection to it is one to
// a port of the guest.
func (n *Network) publishTCP(ln net.Listener, port uint16) {
	addr, _, _ := address(GuestIP)
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || n.ctx.Err() != nil {
				return
			}
			continue
		}
		go func() {
			ctx, cancel := context.WithTimeout(n.ctx, forwardTimeout)
			guest, err := gonet.DialContextTCP(ctx, n.stack, tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, ipv4stack.ProtocolNumber)
			cancel()
			if err != nil {
				c.Close()
				return
			}
			n.relay(c, guest)
		}()
	}
}

// publishUDP serves a UDP socket of the host: each address that sends to it
// has a flow of its own to a port of the guest, from a port of the gateway,
// which ends after udpIdle without a datagram either way, or when the
// guest refuses one.
func (n *Network) publishUDP(c net.PacketConn, port uint16) {
	addr, _, _ := address(GuestIP)
	var mu sync.Mutex
	flows := map[string]net.Conn{}
	buf := make([]byte, 65535)
	for {
		k, from, err := c.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || n.ctx.Err() != nil {
				mu.Lock()
				for _, f := range flows {
					f.Close()
				}
				mu.Unlock()
				return
			}
			continue
		}
		key := from.String()
		mu.Lock()
		flow := flows[key]
		if flow == nil {
			guest, err := gonet.DialUDP(n.stack, nil, &tcpip.FullAddress{NIC: netNIC, Addr: addr, Port: port}, ipv4stack.ProtocolNumber)
			if err != nil {
				mu.Unlock()
				continue
			}
			flow, flows[key] = guest, guest
			go func() {
				answers := make([]byte, 65535)
				for {
					guest.SetReadDeadline(time.Now().Add(udpIdle))
					k, err := guest.Read(answers)
					if err != nil {
						break
					}
					c.WriteTo(answers[:k], from)
				}
				mu.Lock()
				if flows[key] == guest {
					delete(flows, key)
				}
				mu.Unlock()
				guest.Close()
			}()
		}
		mu.Unlock()
		flow.Write(buf[:k])
	}
}
