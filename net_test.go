//go:build amd64 || arm64

package roomette

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio/virtiotest"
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

// The network's link as the guest's driver has it: frames that the guest
// sends reach the stack, and the stack's answers come back in the buffers
// that the driver has ready, across several of them where one is too small.
func TestNetworkLink(t *testing.T) {
	n, err := NewNetwork(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	d := virtiotest.New(t, n.link, 1<<20, 0)
	for _, feature := range []uint64{netCsum, netGuestCsum, netGuestTSO4, netHostTSO4, netMergeRx} {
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
	for range 9 {
		buffers = append(buffers, d.Add(netReceive, nil, 20))
	}
	d.Kick(netReceive)
	ask := func(target string) []byte {
		t.Helper()
		sent := d.Add(netTransmit, [][]byte{make([]byte, netHeaderSize), arpRequest(guest, GuestIP, target)})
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
	reply := ask(GatewayIP)
	if len(reply) != 42 || !bytes.Equal(reply[:6], guest) || !bytes.Equal(reply[6:12], gateway) ||
		binary.BigEndian.Uint16(reply[20:]) != 2 || !bytes.Equal(reply[28:32], net.ParseIP(GatewayIP).To4()) {
		t.Fatalf("the gateway's answer: % x", reply)
	}
	if reply := ask(HostIP); len(reply) != 42 || !bytes.Equal(reply[22:28], gateway) {
		t.Fatalf("the answer for the host's address: % x", reply)
	}
	// The gateway takes packets for every address, and answers for its own.
	if reply := ask("192.168.127.77"); reply != nil {
		t.Fatalf("an answer for an address that is nobody's: % x", reply)
	}
}
