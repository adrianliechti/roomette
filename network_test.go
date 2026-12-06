package roomette

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// Use a listener on the virtual gateway, so this exercises DHCP, the
// Ethernet device and TCP even on hosts with no Internet access. The guest
// also reaches a server on the host's loopback, by address and by name, and
// two services on one port at addresses of their own, and the gateway and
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
/bin/busybox nslookup host.containers.internal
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
		"GUEST-NETWORK-OK", "HOST-LOOPBACK-OK", "Address: " + HostIP, "lease " + GuestIP + " via " + GatewayIP + " dns " + GatewayIP,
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
