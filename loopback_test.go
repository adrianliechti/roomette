package roomette

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// freePorts are ports of the host's loopback, TCP's and UDP's, that nothing
// had a moment ago, below those that a system gives to sockets which ask
// for none: a UDP port from there on is not one that the guest reports.
func freePorts(t *testing.T, n int) []string {
	t.Helper()
	var ports []string
	for port := 20000 + rand.IntN(5000); len(ports) < n && port < 32768; port++ {
		p := strconv.Itoa(port)
		ln, err := net.Listen("tcp", "127.0.0.1:"+p)
		if err != nil {
			continue
		}
		c, err := net.ListenPacket("udp", "127.0.0.1:"+p)
		ln.Close()
		if err != nil {
			continue
		}
		c.Close()
		ports = append(ports, p)
	}
	if len(ports) < n {
		t.Fatal("no free ports on the host's loopback")
	}
	return ports
}

// A guest that shares the host's loopback (Config.Loopback). Its programs
// reach a server and a UDP service on the host's 127.0.0.1 as their own
// 127.0.0.1 and ::1, and are refused at once where the host has nothing.
// The host reaches what the guest listens on, at its loopback of IPv4 or
// of IPv6 alone or at all addresses, TCP and UDP, on its own 127.0.0.1, and
// the guest's programs see a peer on their loopback. A port that both
// sides have is each side's own. A port that the guest has closed is
// refused to the guest too, while the host still has it open for it. A
// network namespace of the guest's has a loopback of its own. When
// the guest is gone, so are its ports on the host.
func TestSharedLoopback(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	n, err := NewNetwork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The connected echo below pauses for 400 ms between datagrams.
	n.loopbackIdle = 200 * time.Millisecond
	defer n.Close()

	serve := func(what string) (string, *http.Server) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			host, _, _ := net.SplitHostPort(r.RemoteAddr)
			fmt.Fprintf(w, "%s from %s\n", what, host)
		})}
		t.Cleanup(func() { s.Close() })
		go s.Serve(ln)
		return strconv.Itoa(ln.Addr().(*net.TCPAddr).Port), s
	}
	hostPort, _ := serve("HOST-SERVER")
	bothPort, _ := serve("HOST-OWN")
	echo, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		buf := make([]byte, 8192)
		for {
			k, from, err := echo.ReadFrom(buf)
			if err != nil {
				return
			}
			echo.WriteTo(append([]byte("echo "), buf[:k]...), from)
		}
	}()
	udpPort := strconv.Itoa(echo.LocalAddr().(*net.UDPAddr).Port)
	free := freePorts(t, 11)
	closed, loop4, loop6, any, udp, stale, done, udpAny, udpFirst := free[0], free[1], free[2], free[3], free[4], free[5], free[6], free[7], free[8]
	udpDual, udp6 := free[9], free[10]

	// The host's programs, which reach the guest's once these listen.
	type reply struct{ what, got, how string }
	began := time.Now()
	fromHost := make(chan []reply, 1)
	go func() {
		var got []reply
		tcp := func(what, address, want string) {
			var last string
			for ctx.Err() == nil {
				if c, err := net.DialTimeout("tcp", address, time.Second); err == nil {
					c.SetDeadline(time.Now().Add(5 * time.Second))
					b, _ := io.ReadAll(c)
					c.Close()
					if last = string(b); last == want {
						break
					}
				}
				time.Sleep(100 * time.Millisecond)
			}
			got = append(got, reply{what: what, got: last})
		}
		tcp("loopback of IPv4", "127.0.0.1:"+loop4, "GUEST-LOOP4\n")
		tcp("loopback of IPv6", "127.0.0.1:"+loop6, "GUEST-LOOP6\n")
		tcp("all addresses", "127.0.0.1:"+any, "GUEST-ANY\n")
		// Over the host's ::1 too, where the host has it.
		if ln, err := net.Listen("tcp", "[::1]:0"); err == nil {
			ln.Close()
			tcp("from ::1", "[::1]:"+loop4, "GUEST-LOOP4\n")
		}
		datagram := func(what, port string) {
			// How each datagram fared, for a test that fails: when it was
			// sent, since the test began, and what came of it.
			var last, how string
			for until := time.Now().Add(30 * time.Second); ctx.Err() == nil && time.Now().Before(until) && last != "to the guest"; {
				sent := time.Since(began)
				c, err := net.Dial("udp4", "127.0.0.1:"+port)
				if err == nil {
					_, err = c.Write([]byte("to the guest"))
					c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
					buf := make([]byte, 100)
					k, e := c.Read(buf)
					c.Close()
					if last = string(buf[:k]); err == nil {
						err = e
					}
				}
				how += fmt.Sprintf("\n\tat %.2f s, after %v: %q, %v", sent.Seconds(), (time.Since(began) - sent).Round(time.Millisecond), last, err)
				time.Sleep(100 * time.Millisecond)
			}
			// Whether the host still has the port open for the guest: a
			// socket of this test's cannot have it then.
			if c, err := net.ListenPacket("udp4", "127.0.0.1:"+port); err == nil {
				c.Close()
				how += "\n\tthe port is closed on the host afterwards"
			} else {
				how += "\n\tthe port is open on the host afterwards"
			}
			got = append(got, reply{what, last, how})
		}
		datagram("UDP", udp)
		// A service at all addresses answers from a socket that is not the
		// loopback's own, as most do: its answer is the relay's all the
		// same, and not the host's address's.
		datagram("UDP at all addresses", udpAny)
		// A service that connects to its first peer, as nc -u -l does, is
		// that peer's for as long as they talk: longer than the guest
		// takes to report that the socket is bound to the port no more
		// as one that anyone may send to.
		conversation := func(what, port string, rounds int) {
			var last, how string
			for until := time.Now().Add(30 * time.Second); ctx.Err() == nil && time.Now().Before(until) && last != "all answered"; {
				c, err := net.Dial("udp4", "127.0.0.1:"+port)
				if err != nil {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				answered := 0
				for i := 0; i < rounds && answered == i; i++ {
					sent := time.Since(began)
					said := fmt.Sprintf("to the guest %d", i)
					_, err := c.Write([]byte(said))
					c.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
					buf := make([]byte, 100)
					k, e := c.Read(buf)
					if err == nil {
						err = e
					}
					if string(buf[:k]) == said {
						answered++
					}
					how += fmt.Sprintf("\n\tat %.2f s, after %v: %q, %v", sent.Seconds(), (time.Since(began) - sent).Round(time.Millisecond), buf[:k], err)
					// A service that was not up yet is asked again at once.
					if i > 0 || answered > 0 {
						time.Sleep(400 * time.Millisecond)
					}
				}
				c.Close()
				if last = fmt.Sprintf("%d of %d answered", answered, rounds); answered == rounds {
					last = "all answered"
				} else if answered > 0 {
					break // the service has its peer, and this was it
				}
				time.Sleep(100 * time.Millisecond)
			}
			got = append(got, reply{what, last, how})
		}
		conversation("UDP that connects to its peer", udpFirst, 8)
		conversation("dual-stack connected UDP", udpDual, 2)
		conversation("IPv6 connected UDP", udp6, 2)
		// The port that both have is the host's own here.
		if r, err := http.Get("http://127.0.0.1:" + bothPort + "/"); err == nil {
			b, _ := io.ReadAll(r.Body)
			r.Body.Close()
			got = append(got, reply{what: "own", got: string(b)})
		}
		// The guest ends once the host is done.
		for ctx.Err() == nil {
			if c, err := net.DialTimeout("tcp", "127.0.0.1:"+done, time.Second); err == nil {
				b, _ := io.ReadAll(c)
				c.Close()
				if string(b) == "DONE\n" {
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		fromHost <- got
	}()

	script := `trap '/bin/busybox halt -f' EXIT
B=/bin/busybox
echo "tcp v4: $($B wget -qO- http://127.0.0.1:` + hostPort + `/)"
echo "tcp v6: $($B wget -qO- http://[::1]:` + hostPort + `/)"
echo "udp v4: $(echo loop | $B nc -u -w 2 127.0.0.1 ` + udpPort + `)"
# Ports that neither side has are refused at once, TCP and UDP.
up() { $B cut -d' ' -f1 /proc/uptime; }
start=$($B date +%s)
t0=$(up)
$B nc -w 5 127.0.0.1 ` + closed + ` < /dev/null && echo "connected to a closed port"
t1=$(up)
$B nc -w 5 ::1 ` + closed + ` < /dev/null && echo "connected to a closed port"
t2=$(up)
echo x | $B nc -u -w 5 127.0.0.1 ` + closed + `
echo "refused from $t0: TCP by $t1 and $t2, UDP by $(up)"
echo "refused: $(($($B date +%s) - start < 3))"
# A network namespace of its own, as a container with its own network has,
# has a loopback of its own: the host's server is not there.
# Nothing has the port there, so the connection is refused; it is not sent
# on its way to the host, which that namespace has no route to (unreachable).
$B unshare -n $B sh -c "$B ip link set lo up; $B nc -v -w 2 127.0.0.1 ` + hostPort + ` < /dev/null 2>&1" | $B grep -q unreachable && echo "a namespace of its own was sent to the host"
echo "namespace: done"
# A port that both have is the guest's own here.
$B nc -l -p ` + bothPort + ` -e /bin/echo GUEST-OWN &
$B sleep 0.2
echo "own: $($B nc 127.0.0.1 ` + bothPort + ` < /dev/null)"
# A port that the guest had: the host still has it open for the guest, and
# the guest is refused there rather than sent around.
$B nc -l -p ` + stale + ` -e /bin/echo ONCE &
$B sleep 2.5
echo "once: $($B nc 127.0.0.1 ` + stale + ` < /dev/null)"
start=$($B date +%s)
$B nc -w 5 127.0.0.1 ` + stale + ` < /dev/null && echo "connected to a port that was"
echo "stale: $(($($B date +%s) - start < 3))"
# The guest's services for the host's programs.
(while :; do $B nc -v -l -s 127.0.0.1 -p ` + loop4 + ` -e /bin/echo GUEST-LOOP4 2>&1 | $B grep -m 1 'connect to'; done) &
(while :; do $B nc -l -s ::1 -p ` + loop6 + ` -e /bin/echo GUEST-LOOP6; done) &
(while :; do $B nc -l -p ` + any + ` -e /bin/echo GUEST-ANY; done) &
# Services of sockets that are bound and never connected, as most are, and
# one that takes its first peer for its only one, as nc does: its socket is
# connected from then on, and the port stays the host's all the same.
/udpecho ` + udp + ` 4 &
/udpecho ` + udpAny + ` &
/udpecho ` + udpFirst + ` 4 first &
/udpecho ` + udpDual + ` any first &
/udpecho ` + udp6 + ` 6 first &
echo "services from $(up)"
while ! $B nc -l -p ` + done + ` -e /bin/echo DONE; do :; done
# The guest's UDP sockets, with their peers, once the host is done.
echo "sockets at $(up):"
$B cat /proc/net/udp /proc/net/udp6
# The answer is on its way to the host while the guest still runs.
$B sleep 1
exec $B poweroff -f
`
	echoes, err := os.ReadFile("testdata/udpecho-arm64.elf")
	if err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	err = Run(ctx, Config{Kernel: Bundle, Network: n, Loopback: true, Console: &output, InitFiles: map[string][]byte{
		"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"), "test": []byte(script), "udpecho": echoes}})
	out := strings.ReplaceAll(output.String(), "\r", "")
	for _, want := range []string{"tcp v4: HOST-SERVER from 127.0.0.1\n", "tcp v6: HOST-SERVER from 127.0.0.1\n", "udp v4: echo loop\n",
		"refused: 1\n", "namespace: done\n", "own: GUEST-OWN\n", "once: ONCE\n", "stale: 1\n", "(127.0.0.1:"} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("shared loopback without %q: %v\n%s", want, err, out)
		}
	}
	if strings.Contains(out, "was sent to the host") {
		t.Fatalf("a network namespace of the guest's shares the host's loopback\n%s", out)
	}
	if strings.Contains(out, "connected to a") {
		t.Fatalf("the guest connected to a port that nothing has\n%s", out)
	}
	want := map[string]string{"loopback of IPv4": "GUEST-LOOP4\n", "loopback of IPv6": "GUEST-LOOP6\n", "all addresses": "GUEST-ANY\n",
		"from ::1": "GUEST-LOOP4\n", "UDP": "to the guest", "UDP at all addresses": "to the guest", "UDP that connects to its peer": "all answered",
		"dual-stack connected UDP": "all answered", "IPv6 connected UDP": "all answered", "own": "HOST-OWN from 127.0.0.1\n"}
	for _, r := range <-fromHost {
		if r.got != want[r.what] {
			t.Errorf("the host's program, %s: %q, want %q%s\n%s", r.what, r.got, want[r.what], r.how, out)
		}
	}
	// The guest's socket table lists each relay with the service as its
	// remote port. Only the connected services still need their idle relays.
	_, table, ok := strings.Cut(out, "sockets at ")
	if !ok {
		t.Fatal("missing guest UDP socket table")
	}
	relays := map[int]int{}
	for line := range strings.SplitSeq(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 || fields[3] != "01" {
			continue
		}
		_, port, ok := strings.Cut(fields[2], ":")
		if n, err := strconv.ParseUint(port, 16, 16); ok && err == nil {
			relays[int(n)]++
		}
	}
	for port, count := range map[string]int{udp: 0, udpAny: 0, udpFirst: 1, udpDual: 1, udp6: 1} {
		n, _ := strconv.Atoi(port)
		if relays[n] != count {
			t.Errorf("idle relays to guest UDP port %s: got %d, want %d\n%s", port, relays[n], count, table)
		}
	}
	// The guest's ports are the host's no more.
	for _, port := range []string{loop4, any, done} {
		if c, err := net.DialTimeout("tcp", "127.0.0.1:"+port, time.Second); err == nil {
			c.Close()
			t.Errorf("port %s of the guest is still open on the host", port)
		}
	}
}
