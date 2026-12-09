package roomette

import (
	"net"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

// A port of the host's loopback that nothing has refuses a connection of
// the guest's at once, and not after the two seconds that Windows takes to
// send a refused SYN again twice.
func TestLoopbackRefusesAtOnce(t *testing.T) {
	for _, address := range []string{"127.0.0.1:0", "[::1]:0"} {
		ln, err := net.Listen("tcp", address)
		if err != nil {
			t.Logf("%s: %v", address, err)
			continue
		}
		closed := ln.Addr().String()
		ln.Close()

		// What the system says of the setting itself.
		var set error
		probe := net.Dialer{Timeout: forwardTimeout, Control: func(_, _ string, c syscall.RawConn) error {
			return c.Control(func(fd uintptr) { set = synOnce(windows.Handle(fd)) })
		}}
		if c, err := probe.Dial("tcp", closed); err == nil {
			c.Close()
			t.Fatalf("%s: connected to a port that nothing has", closed)
		}
		if set != nil {
			t.Errorf("%s: no SYN but the first: %v", closed, set)
		}

		start := time.Now()
		c, err := toLoopback.Dial("tcp", closed)
		took := time.Since(start)
		if err == nil {
			c.Close()
			t.Fatalf("%s: connected to a port that nothing has", closed)
		}
		start = time.Now()
		_, plain := forwardDial.Dial("tcp", closed)
		t.Logf("%s: refused after %v (%v), and as the system has it after %v (%v)", closed, took, err, time.Since(start), plain)
		if took > 500*time.Millisecond {
			t.Errorf("%s: refused after %v", closed, took)
		}
	}
}

// A UDP socket that the guest's datagrams leave by hears that the port has
// no socket, which Go's sockets on Windows do not by themselves.
func TestDatagramRefusalHeard(t *testing.T) {
	at, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := at.LocalAddr().(*net.UDPAddr)
	at.Close()
	c, err := net.DialUDP("udp", nil, closed)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := hearRefusals(c); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	c.SetReadDeadline(time.Now().Add(2 * time.Second))
	start := time.Now()
	if _, err = c.Read(make([]byte, 16)); !datagramRefused(err) {
		t.Fatalf("a datagram to a port that nothing has: %v after %v, want a refusal", err, time.Since(start))
	}
}
