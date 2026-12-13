package roomette

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"gvisor.dev/gvisor/pkg/tcpip"
)

func TestNetworkPolicy(t *testing.T) {
	if n, err := NewNetworkWithPolicy(t.Context(), 255); err == nil {
		n.Close()
		t.Fatal("accepted an unknown policy")
	}
	isolated := networkAccess{policy: NetworkIsolated}
	public := networkAccess{policy: NetworkPublicOnly, local: map[netip.Addr]bool{
		netip.MustParseAddr("93.184.216.34"):    true,
		netip.MustParseAddr("2606:2800:220::1"): true,
	}}
	for _, name := range []string{
		GuestIP, GuestIPv6, GatewayIP, GatewayIPv6, HostIP, HostIPv6,
		"0.1.2.3", "10.1.2.3", "100.64.0.1", "100.127.255.255", "127.0.0.1",
		"169.254.169.254", "172.16.0.2", "192.0.0.170", "192.0.2.1", "192.88.99.1",
		"192.168.1.1", "198.18.1.1", "198.51.100.1", "203.0.113.1", "224.0.0.1", "240.1.2.3",
		"::1", "fd00::1", "fe80::1", "ff02::1", "::ffff:10.0.0.1", "64:ff9b::a00:1",
		"2001::1", "2001:db8::1", "2002:a00:1::1", "3fff::1", "93.184.216.34", "2606:2800:220::1",
	} {
		ip := netip.MustParseAddr(name)
		if public.allows(ip) || public.reachable(tcpip.AddrFromSlice(ip.AsSlice())) {
			t.Errorf("public policy allowed %s", name)
		}
	}
	for _, name := range []string{"1.1.1.1", "::ffff:8.8.8.8", "2606:4700:4700::1111"} {
		dst := tcpip.AddrFromSlice(netip.MustParseAddr(name).AsSlice())
		if !public.reachable(dst) || isolated.reachable(dst) {
			t.Errorf("wrong policy for %s", name)
		}
	}
}

func TestNetworkPolicyDNS(t *testing.T) {
	// Any host lookup on an isolated network would call a nil resolver.
	d := newDNSServer(nil, networkAccess{policy: NetworkIsolated})
	d.add("peer.", netip.MustParseAddr("192.168.127.3"), netip.MustParseAddr("fd4f:8024:e668::3"))
	for _, udp := range []bool{false, true} {
		for _, typ := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypeTXT, dnsmessage.TypeMX, dnsmessage.TypePTR} {
			name := "outside.example."
			if typ == dnsmessage.TypePTR {
				name = "8.8.8.8.in-addr.arpa."
			}
			if m := query(t, d, name, typ, 0, udp); m.RCode != dnsmessage.RCodeNameError {
				t.Errorf("isolated lookup %v: %+v", typ, m)
			}
		}
		for _, typ := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA, dnsmessage.TypePTR} {
			name := "peer."
			if typ == dnsmessage.TypePTR {
				name = "3.127.168.192.in-addr.arpa."
			}
			if m := query(t, d, name, typ, 0, udp); len(m.Answers) != 1 {
				t.Errorf("guest lookup %v: %+v", typ, m)
			}
		}
	}
	r := &fakeResolver{ips: map[string][]netip.Addr{
		"both.": {netip.MustParseAddr("::ffff:192.168.1.1"), netip.MustParseAddr("fd00::1"),
			netip.MustParseAddr("1.1.1.1"), netip.MustParseAddr("2606:4700:4700::1111")},
	}, names: map[string][]string{"10.1.2.3": {"private"}}}
	d = newDNSServer(r, networkAccess{policy: NetworkPublicOnly})
	if m := query(t, d, "both.", dnsmessage.TypeA, 0, true); len(m.Answers) != 1 || m.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{1, 1, 1, 1} {
		t.Errorf("filtered A: %+v", m)
	}
	if m := query(t, d, "both.", dnsmessage.TypeAAAA, 0, false); len(m.Answers) != 1 || m.Answers[0].Body.(*dnsmessage.AAAAResource).AAAA != netip.MustParseAddr("2606:4700:4700::1111").As16() {
		t.Errorf("filtered AAAA: %+v", m)
	}
	if m := query(t, d, "3.2.1.10.in-addr.arpa.", dnsmessage.TypePTR, 0, true); m.RCode != dnsmessage.RCodeNameError {
		t.Errorf("private reverse lookup: %+v", m)
	}
}

func TestGuestNetworkPolicy(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	for _, tc := range []struct {
		name   string
		policy NetworkPolicy
	}{{"isolated", NetworkIsolated}, {"public", NetworkPublicOnly}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			n, err := NewNetworkWithPolicy(ctx, tc.policy)
			if err != nil {
				t.Fatal(err)
			}
			defer n.Close()
			peer, err := n.Join("peer")
			if err != nil {
				t.Fatal(err)
			}
			if err := Run(ctx, Config{Kernel: Bundle, Network: peer, Loopback: true}); err == nil || !strings.Contains(err.Error(), "Loopback") {
				t.Fatalf("shared loopback: %v", err)
			}

			// A local service of the gateway is available. A real listener
			// on the host at either alias must receive nothing.
			ln, err := n.Listen(8080)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			go func() {
				if c, err := ln.Accept(); err == nil {
					fmt.Fprintln(c, "gateway-ok")
					c.Close()
				}
			}()
			tcp, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			defer tcp.Close()
			udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer udp.Close()
			script := fmt.Sprintf(`B=/bin/busybox
$B nslookup peer | $B grep -q 'Address: %s' && echo peer-ok
$B nc -w 3 %s 8080 </dev/null
for host in %s %s; do
  $B nc -w 2 "$host" %d </dev/null && echo unexpected-tcp
done
echo hello | $B nc -u -w 2 %s %d
echo done-policy
exec $B poweroff -f
`, peer.IP(), GatewayIP, HostIP, HostIPv6, tcp.Addr().(*net.TCPAddr).Port, HostIP, udp.LocalAddr().(*net.UDPAddr).Port)
			var out bytes.Buffer
			err = Run(ctx, Config{Kernel: Bundle, Network: peer, Console: &out, InitFiles: map[string][]byte{
				"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"),
				"test":        []byte(script),
			}})
			if err != nil || !strings.Contains(out.String(), "done-policy") || !strings.Contains(out.String(), "peer-ok") ||
				!strings.Contains(out.String(), "gateway-ok") || strings.Contains(out.String(), "unexpected-tcp") {
				t.Fatalf("guest: %v\n%s", err, out.String())
			}
			tcp.SetDeadline(time.Now().Add(50 * time.Millisecond))
			if c, err := tcp.Accept(); err == nil {
				c.Close()
				t.Fatal("host received a guest connection")
			} else if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(err)
			}
			udp.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
			if _, _, err := udp.ReadFrom(make([]byte, 64)); err == nil {
				t.Fatal("host received a guest datagram")
			} else if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatal(err)
			}
		})
	}
}
