package roomette

import (
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
)

// dhcpMessage is a client's request of a kind, with options.
func dhcpMessage(mac net.HardwareAddr, kind byte, opts ...byte) []byte {
	m := make([]byte, dhcpFixed)
	m[0], m[1], m[2] = dhcpBootRequest, 1, 6
	binary.BigEndian.PutUint32(m[4:], 0x12345678)
	copy(m[28:], mac)
	m = binary.BigEndian.AppendUint32(m, dhcpCookie)
	m = append(m, dhcpOptMessageType, 1, kind)
	m = append(m, opts...)
	return append(m, dhcpOptEnd)
}

func TestDHCP(t *testing.T) {
	guest, _ := net.ParseMAC(netGuestMAC)
	// Two guests, each with the lease of its own Ethernet address.
	second := net.HardwareAddr{0x5a, 0x94, 0xef, 0xe4, 0x0d, 1}
	leases := map[[6]byte]netip.Addr{[6]byte(guest): netip.MustParseAddr(GuestIP), [6]byte(second): netip.MustParseAddr("192.168.127.3")}
	d := &dhcpServer{lease: func(mac [6]byte) (netip.Addr, bool) { ip, ok := leases[mac]; return ip, ok },
		gateway: netip.MustParseAddr(GatewayIP), mask: netip.MustParseAddr(netMask), mtu: netMTU}
	answer := func(req []byte) (byte, netip.Addr, map[byte][]byte) {
		t.Helper()
		r := d.answer(req)
		if r == nil {
			return 0, netip.Addr{}, nil
		}
		if r[0] != dhcpBootReply || binary.BigEndian.Uint32(r[4:]) != 0x12345678 || len(r) < 300 {
			t.Fatalf("not a reply: % x", r[:8])
		}
		opts := dhcpOptions(r[dhcpFixed+4:])
		return opts[dhcpOptMessageType][0], netip.AddrFrom4([4]byte(r[16:20])), opts
	}
	gw := netip.MustParseAddr(GatewayIP).As4()

	kind, ip, opts := answer(dhcpMessage(guest, dhcpDiscover))
	if kind != dhcpOffer || ip != leases[[6]byte(guest)] {
		t.Fatalf("discover: %d %v", kind, ip)
	}
	if string(opts[dhcpOptRouter]) != string(gw[:]) || string(opts[dhcpOptDNS]) != string(gw[:]) ||
		string(opts[dhcpOptMask]) != string([]byte{255, 255, 255, 0}) || binary.BigEndian.Uint16(opts[dhcpOptMTU]) != netMTU ||
		binary.BigEndian.Uint32(opts[dhcpOptLeaseTime]) != dhcpLease {
		t.Errorf("offer's options: %v", opts)
	}
	ask := netip.MustParseAddr(GuestIP).As4()
	if kind, ip, _ := answer(dhcpMessage(guest, dhcpRequest, append([]byte{dhcpOptRequestedIP, 4}, ask[:]...)...)); kind != dhcpAck || ip != leases[[6]byte(guest)] {
		t.Errorf("request: %d %v", kind, ip)
	}
	other := netip.MustParseAddr("192.168.127.9").As4()
	if kind, _, _ := answer(dhcpMessage(guest, dhcpRequest, append([]byte{dhcpOptRequestedIP, 4}, other[:]...)...)); kind != dhcpNak {
		t.Errorf("a request for another address: %d", kind)
	}
	if kind, ip, _ := answer(dhcpMessage(second, dhcpDiscover)); kind != dhcpOffer || ip != leases[[6]byte(second)] {
		t.Errorf("the second guest's discover: %d %v", kind, ip)
	}
	if kind, _, _ := answer(dhcpMessage(second, dhcpRequest, append([]byte{dhcpOptRequestedIP, 4}, ask[:]...)...)); kind != dhcpNak {
		t.Errorf("the second guest's request for the first's address: %d", kind)
	}
	if kind, _, _ := answer(dhcpMessage(net.HardwareAddr{2, 0, 0, 0, 0, 1}, dhcpDiscover)); kind != 0 {
		t.Errorf("another Ethernet address was answered: %d", kind)
	}
	if kind, _, _ := answer(dhcpMessage(guest, 7)); kind != 0 {
		t.Errorf("a release was answered: %d", kind)
	}
}
