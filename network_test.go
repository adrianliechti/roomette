package roomette

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

// Use a listener on the virtual gateway, so this exercises DHCP, the
// Ethernet device and TCP even on hosts with no Internet access. The guest
// also reaches a server on the host's loopback, and finds another guest of
// the network by name, and two services on one port at addresses of their own, and the gateway and
// the host over IPv6, whether or not the host has IPv6 itself. The host
// reaches a port of the guest. A guest with several CPUs has the network device on
// its first, and the programs that use it anywhere.
func TestGuestNetwork(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	t.Run("1 CPU", func(t *testing.T) { guestNetwork(t, 1) })
	t.Run("4 CPUs", func(t *testing.T) { guestNetwork(t, 4) })
}

func guestNetwork(t *testing.T, cpus int) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	n, err := NewNetwork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	// A second guest of the network, which never runs: the first finds
	// its name and address with the gateway's DNS.
	peer, err := n.Join("peer")
	if err != nil {
		t.Fatal(err)
	}
	ln, err := n.Listen(8080)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "GUEST-NETWORK-OK") })}
	defer server.Close()
	go server.Serve(ln)
	local, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	onHost := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "HOST-LOOPBACK-OK") })}
	defer onHost.Close()
	go onHost.Serve(local)
	_, port, _ := net.SplitHostPort(local.Addr().String())
	for _, ip := range []string{"192.0.2.1", "192.0.2.2"} {
		at, err := n.ListenAt(ip, 8080)
		if err != nil {
			t.Fatal(err)
		}
		service := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "SERVICE-AT-"+ip) })}
		defer service.Close()
		go service.Serve(at)
	}
	at6, err := n.ListenAt(GatewayIPv6, 8080)
	if err != nil {
		t.Fatal(err)
	}
	gateway6 := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintln(w, "GATEWAY-V6-OK") })}
	defer gateway6.Close()
	go gateway6.Serve(at6)
	fromGuest := make(chan string, 1)
	go func() {
		// The guest listens once it has called the services. Until then it
		// boots while the host is already trying to reach it.
		for ctx.Err() == nil {
			if conn, err := n.Dial(ctx, 7000); err == nil {
				reply, _ := io.ReadAll(conn)
				conn.Close()
				fromGuest <- string(reply)
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		fromGuest <- ctx.Err().Error()
	}()
	var output bytes.Buffer
	// The base's own start (sysinit, which runs rc) gives eth0 what the
	// host put on the kernel's command line: the address, the route and
	// the name server.
	script := `set -e
trap '/bin/busybox halt -f' EXIT
/bin/busybox ip -o -4 addr show dev eth0
/bin/busybox ip route
echo "hostname $(/bin/busybox hostname)"
/bin/busybox wget -qO- http://192.168.127.1:8080/test
/bin/busybox wget -qO- http://` + HostIP + ":" + port + `/
/bin/busybox nslookup peer
# A guest that asks for a lease gets the same address.
/bin/busybox udhcpc -f -q -n -t 3 -T 1 -i eth0 -s /configure
/bin/busybox wget -qO- http://192.0.2.1:8080/
/bin/busybox wget -qO- http://192.0.2.2:8080/
/bin/busybox ip -o -6 addr show dev eth0 scope global
/bin/busybox ip -6 route show default
/bin/busybox wget -qO- http://[` + GatewayIPv6 + `]:8080/
/bin/busybox wget -qO- http://[` + HostIPv6 + "]:" + port + `/
/bin/busybox ping -c 1 -W 5 ` + GatewayIPv6 + ` > /dev/null && echo PING6-GATEWAY-OK
# The gateway does not pass pings on over IPv6, nor answers them itself.
/bin/busybox ping -c 1 -W 1 2001:db8::1 > /dev/null 2>&1 || echo PING6-NOT-PASSED-ON
echo GUEST-PORT-OK | /bin/busybox nc -l -p 7000
exec /bin/busybox poweroff -f
`
	configure := `#!/bin/busybox sh
case "$1" in
  bound|renew)
    echo "lease $ip via $router dns $dns"
    ;;
esac
`
	err = Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Network: n, Console: &output, InitFiles: map[string][]byte{
		"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"),
		"test":        []byte(script), "configure": []byte(configure)}})
	for _, want := range []string{"inet " + GuestIP + "/24", "default via " + GatewayIP + " dev eth0", "hostname roomette",
		"GUEST-NETWORK-OK", "HOST-LOOPBACK-OK", "Address: " + peer.IP(), "lease " + GuestIP + " via " + GatewayIP + " dns " + GatewayIP,
		"SERVICE-AT-192.0.2.1", "SERVICE-AT-192.0.2.2", "inet6 " + GuestIPv6 + "/64", "default via " + GatewayIPv6 + " dev eth0",
		"GATEWAY-V6-OK", "PING6-GATEWAY-OK", "PING6-NOT-PASSED-ON"} {
		if err != nil || !strings.Contains(output.String(), want) {
			t.Fatalf("guest network without %s: %v\n%s", want, err, output.String())
		}
	}
	if n := strings.Count(output.String(), "HOST-LOOPBACK-OK"); n != 2 {
		t.Fatalf("the guest reached the host's loopback %d times of 2\n%s", n, output.String())
	}
	if reply := <-fromGuest; reply != "GUEST-PORT-OK\n" {
		t.Fatalf("dialing the guest: %q", reply)
	}
}

// Datagrams between the guest's programs and this process, the host's
// loopback and the host's network, over IPv4 and IPv6. The guest reaches
// UDP services of the gateway and at an address of their own, small
// datagrams and ones in fragments: over IPv6 the guest's kernel takes none
// without a checksum. It reaches a UDP service on the host's loopback, and
// one over IPv6 where the host has it; where it does not, the datagram is
// refused at once, as one to a port of the gateway that nothing listens on
// is, TCP's connections too, rather than passed to the host's network. The
// gateway answers DNS over IPv6. This process reaches the guest's UDP
// services from the gateway, over IPv4 and IPv6, and the host through a
// published port. And the guest's connections to one port of the host,
// which the host's side closes first, do not wait for one another's ports.
func TestGuestDatagramsAndPorts(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	n, err := NewNetwork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	// A second guest of the network, which never runs: the first finds
	// its name and address with the gateway's DNS.
	peer, err := n.Join("peer")
	if err != nil {
		t.Fatal(err)
	}
	echo := func(c net.PacketConn) {
		t.Cleanup(func() { c.Close() })
		go func() {
			buf := make([]byte, 8192)
			for {
				k, from, err := c.ReadFrom(buf)
				if err != nil {
					return
				}
				c.WriteTo(append([]byte("echo "), buf[:k]...), from)
			}
		}()
	}
	for _, ip := range []string{GatewayIP, GatewayIPv6, "192.0.2.1"} {
		c, err := n.ListenPacketAt(ip, 9999)
		if err != nil {
			t.Fatal(err)
		}
		echo(c)
	}
	// The host's loopback, and its IPv6 loopback where it has one.
	loop4, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	echo(loop4)
	port4 := strconv.Itoa(loop4.LocalAddr().(*net.UDPAddr).Port)
	// A port that nothing listens on.
	closed, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	unused := strconv.Itoa(closed.LocalAddr().(*net.UDPAddr).Port)
	closed.Close()
	port6, ipv6 := unused, false
	if loop6, err := net.ListenPacket("udp6", "[::1]:0"); err == nil {
		echo(loop6)
		port6, ipv6 = strconv.Itoa(loop6.LocalAddr().(*net.UDPAddr).Port), true
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	// A port of the host that is published to the guest's port 7002.
	free, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	published := free.LocalAddr().String()
	free.Close()
	if err := n.Publish("udp", published, 7002); err != nil {
		t.Fatal(err)
	}

	// This process's datagrams to the guest's echo servers, which listen
	// once the guest has started: until then a datagram is refused, or
	// lost while the guest has no network, and the next one goes from the
	// same port, to which the guest's server answers once it has one.
	fromHost := make(chan []string, 1)
	go func() {
		var got []string
		ask := func(name string, send func() error, receive func([]byte) (int, net.Addr, error), deadline func(time.Time) error) {
			buf := make([]byte, 100)
			for ctx.Err() == nil {
				if send() != nil {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				deadline(time.Now().Add(200 * time.Millisecond))
				if k, from, err := receive(buf); err == nil {
					got = append(got, fmt.Sprintf("%s: %q from %v", name, buf[:k], from))
					return
				}
			}
			got = append(got, name+": "+ctx.Err().Error())
		}
		dial, err := n.DialUDP(7001)
		if err != nil {
			fromHost <- []string{err.Error()}
			return
		}
		defer dial.Close()
		ask("dial", func() error { _, err := dial.Write([]byte("dial")); return err },
			func(b []byte) (int, net.Addr, error) { k, err := dial.Read(b); return k, dial.RemoteAddr(), err }, dial.SetReadDeadline)
		client, err := net.Dial("udp4", published)
		if err != nil {
			fromHost <- []string{err.Error()}
			return
		}
		defer client.Close()
		ask("published", func() error { _, err := client.Write([]byte("published")); return err },
			func(b []byte) (int, net.Addr, error) { k, err := client.Read(b); return k, client.RemoteAddr(), err }, client.SetReadDeadline)
		// From the gateway's own services, to an IPv4 address as
		// net.ParseIP gives it, and to the guest's IPv6 address.
		for _, to := range []struct{ from, to string }{{GatewayIP, GuestIP + ":7003"}, {GatewayIPv6, "[" + GuestIPv6 + "]:7004"}} {
			c, err := n.ListenPacketAt(to.from, 5555)
			if err != nil {
				fromHost <- []string{err.Error()}
				return
			}
			defer c.Close()
			host, p, _ := net.SplitHostPort(to.to)
			k, _ := strconv.Atoi(p)
			addr := &net.UDPAddr{IP: net.ParseIP(host), Port: k}
			ask("gateway "+to.from, func() error { _, err := c.WriteTo([]byte("gateway"), addr); return err }, c.ReadFrom, c.SetReadDeadline)
		}
		// The guest ends once the host is done.
		for ctx.Err() == nil {
			if conn, err := n.Dial(ctx, 7000); err == nil {
				conn.Close()
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		fromHost <- got
	}()

	host6 := `echo "host v6: $(echo loop6 | $B nc -u -w 2 ` + HostIPv6 + ` ` + port6 + `)"`
	refused := GatewayIP + " " + GatewayIPv6
	if !ipv6 {
		host6, refused = "", refused+" "+HostIPv6
	}
	script := `trap '/bin/busybox halt -f' EXIT
B=/bin/busybox
# Echo servers for this process's datagrams.
$B nc -u -l -p 7001 -e /bin/cat &
$B nc -u -l -p 7002 -e /bin/cat &
$B nc -u -l -p 7003 -e /bin/cat &
$B nc -u -l -s ` + GuestIPv6 + ` -p 7004 -e /bin/cat &
echo "v4: $(echo ping4 | $B nc -u -w 2 ` + GatewayIP + ` 9999)"
echo "v6: $(echo ping6 | $B nc -u -w 2 ` + GatewayIPv6 + ` 9999)"
echo "at: $(echo pingat | $B nc -u -w 2 192.0.2.1 9999)"
i=0; while [ $i -lt 300 ]; do echo 123456789; i=$((i+1)); done > /tmp/big
echo "v4 big: $($B nc -u -w 2 ` + GatewayIP + ` 9999 < /tmp/big | $B wc -c)"
echo "v6 big: $($B nc -u -w 2 ` + GatewayIPv6 + ` 9999 < /tmp/big | $B wc -c)"
echo "host v4: $(echo loop4 | $B nc -u -w 2 ` + HostIP + ` ` + port4 + `)"
` + host6 + `
# Ports that nothing listens on are refused at once: a datagram's
# nc ends at the refusal rather than after its 5 seconds.
start=$($B date +%s)
for to in ` + refused + `; do
	echo x | $B nc -u -w 5 $to ` + unused + `
	$B nc -w 5 $to ` + unused + ` < /dev/null && echo "connected to $to"
done
echo "refused: $(($($B date +%s) - start < 3))"
$B nslookup peer ` + GatewayIPv6 + ` | $B grep -q "Address: ` + peer.IP() + `" && echo DNS6-OK
start=$($B date +%s)
i=0; while [ $i -lt 2000 ]; do $B nc ` + HostIP + ` ` + port + ` < /dev/null > /dev/null; i=$((i+1)); done
echo "connections: $(($($B date +%s) - start < 40))"
$B nc -l -p 7000 < /dev/null
exec $B poweroff -f
`
	var output bytes.Buffer
	err = Run(ctx, Config{Kernel: Bundle, Network: n, Console: &output, InitFiles: map[string][]byte{
		"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"), "test": []byte(script)}})
	out := strings.ReplaceAll(output.String(), "\r", "")
	want := []string{"v4: echo ping4\n", "v6: echo ping6\n", "at: echo pingat\n", "v4 big: 3005\n", "v6 big: 3005\n",
		"host v4: echo loop4\n", "refused: 1\n", "DNS6-OK\n", "connections: 1\n"}
	if ipv6 {
		want = append(want, "host v6: echo loop6\n")
	}
	for _, w := range want {
		if err != nil || !strings.Contains(out, w) {
			t.Errorf("no %q: %v\n%s", w, err, out)
		}
	}
	if strings.Contains(out, "connected to") {
		t.Errorf("a connection to a port that nothing listens on\n%s", out)
	}
	got := strings.Join(<-fromHost, "\n")
	for _, w := range []string{`dial: "dial" from ` + GuestIP + `:7001`, `published: "published" from ` + published,
		`gateway ` + GatewayIP + `: "gateway" from ` + GuestIP + `:7003`, `gateway ` + GatewayIPv6 + `: "gateway" from [` + GuestIPv6 + `]:7004`} {
		if !strings.Contains(got, w) {
			t.Errorf("no %s in what the host received:\n%s", w, got)
		}
	}
}
