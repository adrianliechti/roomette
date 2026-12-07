//go:build amd64 || arm64

package roomette

import (
	"bytes"
	"encoding/binary"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
	"gvisor.dev/gvisor/pkg/tcpip"
)

// arpRequest is the frame with which the guest asks who has an address.
func arpRequest(from net.HardwareAddr, sender, target string) []byte {
	f := make([]byte, 42)
	copy(f, bytes.Repeat([]byte{0xff}, 6))
	copy(f[6:], from)
	binary.BigEndian.PutUint16(f[12:], 0x0806)
	copy(f[14:], []byte{0, 1, 8, 0, 6, 4, 0, 1})
	copy(f[22:], from)
	copy(f[28:], net.ParseIP(sender).To4())
	copy(f[38:], net.ParseIP(target).To4())
	return f
}

// neighborSolicitation is the frame with which the guest asks who has an
// IPv6 address: from its own address, or from none where it probes
// whether the address is free (sender "").
func neighborSolicitation(from net.HardwareAddr, sender, target string) []byte {
	to := net.ParseIP(target)
	group := net.IP{0xff, 2, 10: 0, 11: 1, 12: 0xff, 13: to[13], 14: to[14], 15: to[15]}
	src := net.IPv6zero
	body := make([]byte, 24)
	body[0] = 135
	copy(body[8:], to)
	if sender != "" {
		src = net.ParseIP(sender)
		body = append(append(body, 1, 1), from...)
	}
	var sum uint32
	add := func(b []byte) {
		for i := 0; i < len(b); i += 2 {
			sum += uint32(b[i])<<8 | uint32(b[i+1])
		}
	}
	var pseudo [8]byte
	binary.BigEndian.PutUint32(pseudo[:], uint32(len(body)))
	pseudo[7] = 58
	add(src)
	add(group)
	add(pseudo[:])
	add(body)
	for sum>>16 != 0 {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(body[2:], ^uint16(sum))
	f := make([]byte, 54)
	copy(f, []byte{0x33, 0x33, 0xff, to[13], to[14], to[15]})
	copy(f[6:], from)
	binary.BigEndian.PutUint16(f[12:], 0x86dd)
	f[14] = 0x60
	binary.BigEndian.PutUint16(f[18:], uint16(len(body)))
	f[20], f[21] = 58, 255
	copy(f[22:], src)
	copy(f[38:], group)
	return append(f, body...)
}

// The network's link as the guest's driver has it: frames that the guest
// sends reach the stack, and the stack's answers come back in the buffers
// that the driver has ready, across several of them where one is too small.
func TestNetworkLink(t *testing.T) {
	n, err := NewNetwork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	d := virtiotest.New(t, n.link, 1<<20)
	for _, feature := range []uint64{netCsum, netGuestCsum, netGuestTSO4, netGuestTSO6, netHostTSO4, netHostTSO6, netMergeRx} {
		if d.Features&feature == 0 {
			t.Fatalf("the device does not offer feature %#x", feature)
		}
	}
	config := d.Config(0, 12)
	guest, _ := net.ParseMAC(netGuestMAC)
	gateway, _ := net.ParseMAC(netGatewayMAC)
	if !bytes.Equal(config[:6], guest) || config[6] != 1 || binary.LittleEndian.Uint16(config[10:]) != netMTU {
		t.Fatalf("configuration % x", config)
	}

	// Buffers of 20 bytes: an answer of 54, with its header, takes three.
	var buffers []*virtiotest.Request
	for range 32 {
		buffers = append(buffers, d.Add(netReceive, nil, 20))
	}
	d.Kick(netReceive)
	ask := func(frame []byte) []byte {
		t.Helper()
		sent := d.Add(netTransmit, [][]byte{make([]byte, netHeaderSize), frame})
		d.Kick(netTransmit)
		if used := d.Used(netTransmit); len(used) != 1 || used[0].Head != sent.Head {
			t.Fatalf("the sent frame came back as %v", used)
		}
		// The stack answers on a goroutine of its own, and a CPU of the
		// guest takes the answer.
		for deadline := time.Now().Add(500 * time.Millisecond); time.Now().Before(deadline); {
			select {
			case <-d.Woken:
			case <-time.After(20 * time.Millisecond):
			}
			d.Poll()
			used := d.Used(netReceive)
			if len(used) == 0 {
				continue
			}
			var packet []byte
			for _, u := range used {
				for _, b := range buffers {
					if b.Head == u.Head {
						packet = append(packet, b.In[0][:u.Len]...)
					}
				}
			}
			if n := binary.LittleEndian.Uint16(packet[10:]); int(n) != len(used) {
				t.Fatalf("a packet in %d buffers says that it has %d", len(used), n)
			}
			if packet[0] != netDataValid {
				t.Errorf("the packet's flags are %#x", packet[0])
			}
			return packet[netHeaderSize:]
		}
		return nil
	}
	reply := ask(arpRequest(guest, GuestIP, GatewayIP))
	if len(reply) != 42 || !bytes.Equal(reply[:6], guest) || !bytes.Equal(reply[6:12], gateway) ||
		binary.BigEndian.Uint16(reply[20:]) != 2 || !bytes.Equal(reply[28:32], net.ParseIP(GatewayIP).To4()) {
		t.Fatalf("the gateway's answer: % x", reply)
	}
	if reply := ask(arpRequest(guest, GuestIP, HostIP)); len(reply) != 42 || !bytes.Equal(reply[22:28], gateway) {
		t.Fatalf("the answer for the host's address: % x", reply)
	}
	// The gateway takes packets for every address, and answers for its own.
	if reply := ask(arpRequest(guest, GuestIP, "192.168.127.77")); reply != nil {
		t.Fatalf("an answer for an address that is nobody's: % x", reply)
	}

	// IPv6's neighbor discovery likewise. The third address is in the same
	// group as the gateway's, which the stack takes, and is nobody's; the
	// guest's own address is free to it.
	for _, target := range []string{GatewayIPv6, HostIPv6} {
		reply := ask(neighborSolicitation(guest, GuestIPv6, target))
		if len(reply) < 78 || binary.BigEndian.Uint16(reply[12:]) != 0x86dd || reply[54] != 136 ||
			!bytes.Equal(reply[62:78], net.ParseIP(target)) || !bytes.Equal(reply[:6], guest) {
			t.Fatalf("the answer for %s: % x", target, reply)
		}
	}
	for _, probe := range [][2]string{{GuestIPv6, "fd4f:8024:e668:0:1::1"}, {"", "fd4f:8024:e668:0:1::1"}, {"", GuestIPv6}} {
		if reply := ask(neighborSolicitation(guest, probe[0], probe[1])); reply != nil {
			t.Fatalf("an answer for %s from %q: % x", probe[1], probe[0], reply)
		}
	}
}

// The guest reaches public and private addresses through the host, but
// not link-local ones nor a cloud's services for the host, in any spelling,
// nor loopback, multicast or broadcast addresses. Nor does it reach those
// of its own network that way: the gateway's, whose ports that nothing
// listens on are refused, the host's, which go to the host's loopback
// before this is asked, and those of nobody, which are not passed to the
// same numbers on the host's network.
func TestReachable(t *testing.T) {
	for ip, want := range map[string]bool{
		"93.184.216.34": true, "10.0.0.5": true, "192.168.1.1": true, "2606:2800:220:1::1": true, "fd12:3456::1": true,
		"169.254.169.254": false, "fe80::1": false, "ff02::1": false, "224.0.0.251": false,
		"fd00:ec2::254": false, "fd00:ec2::253": false, "fd20:ce::254": false,
		GatewayIP: false, GatewayIPv6: false, HostIP: false, HostIPv6: false, GuestIP: false, GuestIPv6: false,
		"192.168.127.77": false, "192.168.127.255": false, "fd4f:8024:e668::77": false,
		"127.0.0.1": false, "::1": false, "0.0.0.0": false, "::": false,
		"255.255.255.255": false, "239.255.255.250": false, "ff05::2": false,
	} {
		a, _, err := address(ip)
		if err != nil {
			t.Fatal(err)
		}
		if got := reachable(a); got != want {
			t.Errorf("reachable(%s) = %v, want %v", ip, got, want)
		}
	}
	// An IPv4 address in an IPv6 packet.
	for _, ip := range []string{"::ffff:169.254.169.254", "::ffff:" + GatewayIP} {
		if reachable(tcpip.AddrFrom16(netip.MustParseAddr(ip).As16())) {
			t.Errorf("reachable(%s)", ip)
		}
	}
	// Of those, a datagram to a group's is dropped, and one to another's
	// refused.
	for ip, want := range map[string]bool{
		"224.0.0.251": true, "239.255.255.250": true, "255.255.255.255": true, "ff02::fb": true, "ff05::2": true,
		GatewayIP: false, GatewayIPv6: false, "169.254.169.254": false, "93.184.216.34": false,
	} {
		a, _, _ := address(ip)
		if got := group(a); got != want {
			t.Errorf("group(%s) = %v, want %v", ip, got, want)
		}
	}
}
