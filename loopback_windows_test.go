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
