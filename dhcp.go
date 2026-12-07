package roomette

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
)

// The gateway answers DHCPv4 (RFC 2131) for a guest whose init asks for its
// address rather than taking it from the kernel's command line. Each guest
// of the network has one lease, its address for its Ethernet address, and
// the answer has what the command line has: the mask, the gateway as
// router and name server, and the MTU.
const (
	dhcpServerPort = 67
	dhcpClientPort = 68
	dhcpLease      = 3600 // seconds

	// The fixed part of a message (BOOTP) and the magic cookie that
	// begins its options.
	dhcpFixed  = 236
	dhcpCookie = 0x63825363

	dhcpBootRequest = 1
	dhcpBootReply   = 2
	dhcpBroadcast   = 0x8000 // flags: the client wants the answer broadcast

	// Options.
	dhcpOptPad          = 0
	dhcpOptMask         = 1
	dhcpOptRouter       = 3
	dhcpOptDNS          = 6
	dhcpOptMTU          = 26
	dhcpOptRequestedIP  = 50
	dhcpOptLeaseTime    = 51
	dhcpOptMessageType  = 53
	dhcpOptServerID     = 54
	dhcpOptRenewalTime  = 58
	dhcpOptRebindTime   = 59
	dhcpOptEnd          = 255
	dhcpDiscover        = 1
	dhcpOffer           = 2
	dhcpRequest         = 3
	dhcpAck             = 5
	dhcpNak             = 6
	dhcpInform          = 8
	dhcpMaxMessageBytes = 576
)

// A dhcpServer is the gateway's DHCP service.
type dhcpServer struct {
	// lease is the address of the guest with an Ethernet address, if the
	// network has one.
	lease   func(mac [6]byte) (netip.Addr, bool)
	gateway netip.Addr // the gateway's, its router, name server and the server's identifier
	mask    netip.Addr
	mtu     uint16
}

// serve answers the requests that come to c until c is closed.
func (d *dhcpServer) serve(ctx context.Context, c net.PacketConn) {
	buf := make([]byte, 1500)
	broadcast := &net.UDPAddr{IP: net.IPv4bcast.To4(), Port: dhcpClientPort}
	for ctx.Err() == nil {
		n, _, err := c.ReadFrom(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if reply := d.answer(buf[:n]); reply != nil {
			// The guest has no address while it asks: the answer goes to
			// everyone on the link, as the client may ask for anyway,
			// and the guest that asked knows it for its own.
			c.WriteTo(reply, broadcast)
		}
	}
}

// answer is the reply to a request, or nil for one that the gateway does
// not answer: not a request, from an Ethernet address that is no guest's,
// or one that needs no answer, such as the release of the lease.
func (d *dhcpServer) answer(req []byte) []byte {
	if len(req) < dhcpFixed+4 || req[0] != dhcpBootRequest || req[1] != 1 || req[2] != 6 ||
		binary.BigEndian.Uint32(req[dhcpFixed:]) != dhcpCookie {
		return nil
	}
	ip, ok := d.lease([6]byte(req[28:34]))
	if !ok {
		return nil
	}
	opts := dhcpOptions(req[dhcpFixed+4:])
	kind, ok := opts[dhcpOptMessageType]
	if !ok || len(kind) != 1 {
		return nil
	}
	reply, your := dhcpOffer, ip
	switch kind[0] {
	case dhcpDiscover:
	case dhcpRequest:
		reply = dhcpAck
		// A client that asks for another address, as one that comes from
		// another network may, is told no and starts again.
		requested := netip.AddrFrom4([4]byte(req[12:16])) // ciaddr, while renewing
		if r := opts[dhcpOptRequestedIP]; len(r) == 4 {
			requested = netip.AddrFrom4([4]byte(r))
		}
		if requested != ip {
			reply, your = dhcpNak, netip.IPv4Unspecified()
		}
	case dhcpInform:
		// A client that has its address asks for the rest.
		reply, your = dhcpAck, netip.IPv4Unspecified()
	default:
		return nil
	}

	m := make([]byte, dhcpFixed, dhcpMaxMessageBytes)
	m[0], m[1], m[2] = dhcpBootReply, 1, 6
	copy(m[4:8], req[4:8])     // xid
	copy(m[10:12], req[10:12]) // flags
	if kind[0] == dhcpInform {
		copy(m[12:16], req[12:16]) // ciaddr
	}
	yi := your.As4()
	copy(m[16:20], yi[:])
	copy(m[24:28], req[24:28]) // giaddr
	copy(m[28:44], req[28:44]) // chaddr
	m = binary.BigEndian.AppendUint32(m, dhcpCookie)
	gw, mask := d.gateway.As4(), d.mask.As4()
	m = append(m, dhcpOptMessageType, 1, byte(reply))
	m = append(m, dhcpOptServerID, 4)
	m = append(m, gw[:]...)
	if reply != dhcpNak {
		if kind[0] != dhcpInform {
			m = append(m, dhcpOptLeaseTime, 4)
			m = binary.BigEndian.AppendUint32(m, dhcpLease)
			m = append(m, dhcpOptRenewalTime, 4)
			m = binary.BigEndian.AppendUint32(m, dhcpLease/2)
			m = append(m, dhcpOptRebindTime, 4)
			m = binary.BigEndian.AppendUint32(m, dhcpLease*7/8)
		}
		m = append(m, dhcpOptMask, 4)
		m = append(m, mask[:]...)
		m = append(m, dhcpOptRouter, 4)
		m = append(m, gw[:]...)
		m = append(m, dhcpOptDNS, 4)
		m = append(m, gw[:]...)
		m = append(m, dhcpOptMTU, 2)
		m = binary.BigEndian.AppendUint16(m, d.mtu)
	}
	m = append(m, dhcpOptEnd)
	// The smallest message that every client takes is 300 bytes (BOOTP).
	for len(m) < 300 {
		m = append(m, dhcpOptPad)
	}
	return m
}

// dhcpOptions is a message's options by their code. A malformed option
// ends them.
func dhcpOptions(b []byte) map[byte][]byte {
	opts := map[byte][]byte{}
	for len(b) > 0 {
		code := b[0]
		if code == dhcpOptEnd {
			break
		}
		if code == dhcpOptPad {
			b = b[1:]
			continue
		}
		if len(b) < 2 || len(b) < 2+int(b[1]) {
			break
		}
		opts[code] = b[2 : 2+int(b[1])]
		b = b[2+int(b[1]):]
	}
	return opts
}
