package roomette

import (
	"bytes"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Two guests on one network, which joined it with names. Each has
// addresses of its own, of IPv4 and IPv6, and reaches the other at them and
// by its name: over TCP, with a transfer of segments as large as the
// sender's kernel makes them, over UDP, and with pings, none of which is
// the gateway's to pass on. The host reaches a guest through a port that
// is published for that guest, and with Dial, and the other guest is not
// there. A guest that left has neither name nor address in the network,
// and the next that joins has them.
func TestNetworkOfGuests(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	network, err := NewNetwork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer network.Close()
	db, err := network.Join("db", "Store.Internal")
	if err != nil {
		t.Fatal(err)
	}
	web, err := network.Join("web")
	if err != nil {
		t.Fatal(err)
	}
	if network.IP() != GuestIP || network.IPv6() != GuestIPv6 || db.IP() != "192.168.127.3" || db.IPv6() != "fd4f:8024:e668::3" ||
		web.IP() != "192.168.127.4" || web.IPv6() != "fd4f:8024:e668::4" {
		t.Fatalf("addresses: %s %s, %s %s, %s %s", network.IP(), network.IPv6(), db.IP(), db.IPv6(), web.IP(), web.IPv6())
	}
	if _, err := network.Join("not a name"); err == nil {
		t.Fatal("a guest joined with a name that is none")
	}
	published := freePorts(t, 1)[0]
	if err := web.Publish("tcp", "127.0.0.1:"+published, 8080); err != nil {
		t.Fatal(err)
	}

	const megabytes = 32
	dbScript := `trap '/bin/busybox halt -f' EXIT
B=/bin/busybox
$B ip -o -4 addr show dev eth0
$B ip -o -6 addr show dev eth0 scope global
(while :; do $B nc -l -p 5432 -e /bin/echo DB-OK; done) &
(while :; do $B nc -l -s ` + db.IPv6() + ` -p 5436 -e /bin/echo DB6-OK; done) &
$B nc -u -l -p 5353 -e /bin/cat &
$B nc -u -l -s ` + db.IPv6() + ` -p 5354 -e /bin/cat &
# With no input of its own, nc ends when the sender does.
echo "received: $($B nc -l -p 5433 < /dev/null | $B wc -c)"
while ! $B nc -l -p 7001 -e /bin/echo DONE; do :; done
$B sleep 1
exec $B poweroff -f
`
	webScript := `trap '/bin/busybox halt -f' EXIT
B=/bin/busybox
$B ip -o -4 addr show dev eth0
$B nslookup db
$B nslookup store.internal | $B grep -q "Address: ` + db.IP() + `" && echo SECOND-NAME-OK
$B nslookup web | $B grep -q "Address: ` + web.IP() + `" && echo OWN-NAME-OK
# The other guest boots meanwhile. Its answer is not asked for a second
# time: the program that gave it is started anew for the next, and is not
# there for a moment.
i=0; until tcp=$($B nc db 5432 < /dev/null 2> /dev/null); [ "$tcp" = DB-OK ] || [ $i -ge 300 ]; do i=$((i+1)); $B sleep 0.1; done
echo "tcp: $tcp"
echo "tcp v6: $($B nc ` + db.IPv6() + ` 5436 < /dev/null)"
echo "udp: $(echo datagram | $B nc -u -w 2 db 5353)"
echo "udp v6: $(echo datagram6 | $B nc -u -w 2 ` + db.IPv6() + ` 5354)"
$B ping -c 1 -W 5 db > /dev/null && echo PING-OK
$B ping -c 1 -W 5 ` + db.IPv6() + ` > /dev/null && echo PING6-OK
$B dd if=/dev/zero bs=1M count=` + strconv.Itoa(megabytes) + ` 2> /dev/null | $B nc db 5433
echo sent
# A port of the first guest's address, which has no guest, is no one's.
$B nc -w 2 ` + GuestIP + ` 5432 < /dev/null && echo "connected to a guest that is not there"
while ! $B nc -l -p 8080 -e /bin/echo WEB-PUBLISHED; do :; done
while ! $B nc -l -p 8081 -e /bin/echo WEB-DIALED; do :; done
$B sleep 1
exec $B poweroff -f
`
	type result struct {
		out string
		err error
	}
	run := func(n *Network, script string) chan result {
		done := make(chan result, 1)
		go func() {
			var output bytes.Buffer
			err := Run(ctx, Config{Kernel: Bundle, Network: n, Console: &output, InitFiles: map[string][]byte{
				"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"), "test": []byte(script)}})
			done <- result{strings.ReplaceAll(output.String(), "\r", ""), err}
		}()
		return done
	}
	dbDone, webDone := run(db, dbScript), run(web, webScript)

	// The host's side: until a guest's program answers, it is not there
	// yet.
	ask := func(what string, dial func() (net.Conn, error)) string {
		for ctx.Err() == nil {
			if c, err := dial(); err == nil {
				c.SetDeadline(time.Now().Add(5 * time.Second))
				b, _ := io.ReadAll(c)
				c.Close()
				if len(b) > 0 {
					return string(b)
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		return what + ": " + ctx.Err().Error()
	}
	if got := ask("published", func() (net.Conn, error) { return net.DialTimeout("tcp", "127.0.0.1:"+published, time.Second) }); got != "WEB-PUBLISHED\n" {
		t.Errorf("the port published for a guest: %q", got)
	}
	if got := ask("dial", func() (net.Conn, error) { return web.Dial(ctx, 8081) }); got != "WEB-DIALED\n" {
		t.Errorf("Dial of a guest: %q", got)
	}
	// The same port of the other guest is that guest's.
	if got := ask("dial", func() (net.Conn, error) { return db.Dial(ctx, 5432) }); got != "DB-OK\n" {
		t.Errorf("Dial of the other guest: %q", got)
	}
	webResult := <-webDone
	if got := ask("done", func() (net.Conn, error) { return db.Dial(ctx, 7001) }); got != "DONE\n" {
		t.Errorf("the end of the other guest: %q", got)
	}
	dbResult := <-dbDone

	for _, want := range []string{"inet " + web.IP() + "/24", "Address: " + db.IP(), "Address: " + db.IPv6(), "SECOND-NAME-OK", "OWN-NAME-OK",
		"tcp: DB-OK\n", "tcp v6: DB6-OK\n", "udp: datagram\n", "udp v6: datagram6\n", "PING-OK", "PING6-OK", "sent\n"} {
		if webResult.err != nil || !strings.Contains(webResult.out, want) {
			t.Fatalf("a guest of two without %q: %v\n%s\nthe other:\n%s", want, webResult.err, webResult.out, dbResult.out)
		}
	}
	if strings.Contains(webResult.out, "connected to a guest") {
		t.Errorf("a guest reached one that is not there\n%s", webResult.out)
	}
	for _, want := range []string{"inet " + db.IP() + "/24", "inet6 " + db.IPv6() + "/64", "received: " + strconv.Itoa(megabytes<<20) + "\n"} {
		if dbResult.err != nil || !strings.Contains(dbResult.out, want) {
			t.Fatalf("the other guest without %q: %v\n%s", want, dbResult.err, dbResult.out)
		}
	}

	// A guest that left: its published port is closed, and the next
	// guest has its address and may have its name.
	web.Close()
	if c, err := net.DialTimeout("tcp", "127.0.0.1:"+published, time.Second); err == nil {
		c.Close()
		t.Error("the port of a guest that left is still open on the host")
	}
	if _, ok := network.lan.names.guest("web."); ok {
		t.Error("the name of a guest that left is still known")
	}
	next, err := network.Join("web")
	if err != nil || next.IP() != "192.168.127.4" {
		t.Fatalf("the guest after one that left: %v %v", next, err)
	}
	network.Close()
	if _, err := network.Join("late"); err == nil {
		t.Error("a guest joined a network that ended")
	}
	if err := next.Publish("tcp", "127.0.0.1:"+published, 1); err == nil {
		t.Error("a port was published for a guest of a network that ended")
	}
}

// A guest's place in a network is its own for as long as it has it: a
// second guest that runs there, after the first has ended, has its address
// and its names, as a service that starts again does.
func TestNetworkGuestAgain(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	network, err := NewNetwork(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer network.Close()
	server, err := network.Join("server")
	if err != nil {
		t.Fatal(err)
	}
	client, err := network.Join("client")
	if err != nil {
		t.Fatal(err)
	}
	serverCtx, stop := context.WithCancel(ctx)
	defer stop()
	served := make(chan error, 1)
	var serverOut liveConsole
	go func() {
		served <- Run(serverCtx, Config{Kernel: Bundle, Network: server, Console: &serverOut, InitFiles: map[string][]byte{
			"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"),
			"test": []byte(`B=/bin/busybox
(while :; do $B nc -l -p 5432 -e /bin/echo SERVER-OK; done) &
# The client's own service, which is there with each of its runs.
while :; do
	[ "$($B nc -w 1 client 8080 < /dev/null 2> /dev/null)" = CLIENT-OK ] && echo "the client served"
	$B sleep 0.2
done
`)}})
	}()
	for run := 1; run <= 2; run++ {
		var out bytes.Buffer
		err := Run(ctx, Config{Kernel: Bundle, Network: client, Console: &out, InitFiles: map[string][]byte{
			"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /test\n"),
			"test": []byte(`trap '/bin/busybox halt -f' EXIT
B=/bin/busybox
$B ip -o -4 addr show dev eth0
# The answer is not asked for a second time: the server's program is started
# anew for the next, and is not there for a moment.
i=0; until got=$($B nc server 5432 < /dev/null 2> /dev/null); [ "$got" = SERVER-OK ] || [ $i -ge 300 ]; do i=$((i+1)); $B sleep 0.1; done
echo "server: $got"
# The server reaches this guest by its name, once.
$B nc -l -p 8080 -e /bin/echo CLIENT-OK
exec $B poweroff -f
`)}})
		got := strings.ReplaceAll(out.String(), "\r", "")
		if err != nil || !strings.Contains(got, "inet "+client.IP()+"/") || !strings.Contains(got, "server: SERVER-OK\n") {
			t.Fatalf("run %d of the client: %v\n%s", run, err, got)
		}
	}
	// The client is gone as soon as it has answered, and the server says
	// so a moment later: it runs until then.
	reached := func() int { return strings.Count(serverOut.String(), "the client served") }
	for until := time.Now().Add(30 * time.Second); reached() < 2 && time.Now().Before(until); {
		time.Sleep(10 * time.Millisecond)
	}
	stop()
	<-served
	if n := reached(); n != 2 {
		t.Fatalf("the server reached the client %d times, not with each of its runs\n%s", n, serverOut.String())
	}
}

// A liveConsole is the output of a guest that the test reads while the guest
// runs.
type liveConsole struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (c *liveConsole) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.Write(p)
}

func (c *liveConsole) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.b.String()
}
