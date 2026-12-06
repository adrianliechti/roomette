package roomette

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/vsock"
)

// A guest's program and the host talk through AF_VSOCK sockets, which the
// guest opens to a port of the host and the host to a port of the guest,
// with no network device: a line each way, then megabytes each way, whose
// sum the other end checks.
func TestGuestSockets(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	t.Run("1 CPU", func(t *testing.T) { guestSockets(t, 1) })
	t.Run("4 CPUs", func(t *testing.T) { guestSockets(t, 4) })
}

func guestSockets(t *testing.T, cpus int) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	sockets := vsock.New()
	defer sockets.Close()
	listen := func(port uint32) *vsock.Listener {
		ln, err := sockets.Listen(port)
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	const size = 24 << 20
	results := make(chan string, 8)
	// The guest says hello and reads the answer.
	hello := listen(1024)
	go func() {
		c, err := hello.Accept()
		if err != nil {
			results <- err.Error()
			return
		}
		defer c.Close()
		line, _ := bufio.NewReader(c).ReadString('\n')
		fmt.Fprintf(c, "host got %s", line)
		results <- fmt.Sprintf("hello: %s from context %d", strings.TrimSpace(line), c.RemoteAddr().(*vsock.Addr).CID)
	}()
	// The guest sends zeros, and ends its direction.
	sink := listen(1025)
	go func() {
		c, err := sink.Accept()
		if err != nil {
			results <- err.Error()
			return
		}
		defer c.Close()
		n, err := io.Copy(io.Discard, c)
		results <- fmt.Sprintf("sink: %d %v", n, err)
	}()
	// The guest counts what the host sends, which ends its direction and
	// reads the count.
	source := listen(0)
	go func() {
		c, err := source.AcceptVsock()
		if err != nil {
			results <- err.Error()
			return
		}
		defer c.Close()
		chunk := bytes.Repeat([]byte{'x'}, 1<<20)
		for sent := 0; sent < size; sent += len(chunk) {
			if _, err := c.Write(chunk); err != nil {
				results <- "source: " + err.Error()
				return
			}
		}
		c.CloseWrite()
		count, err := io.ReadAll(c)
		results <- fmt.Sprintf("source: %s %v", strings.TrimSpace(string(count)), err)
	}()
	// The guest tells the host that its services listen, and the host
	// calls them: a program per stream, and a TCP port of its loopback.
	ready := listen(1026)
	// The guest goes on to turn itself off once the host has what it called
	// the services for.
	called := listen(1027)
	go func() {
		defer func() {
			if c, err := called.Accept(); err == nil {
				c.Close()
			}
		}()
		c, err := ready.Accept()
		if err != nil {
			results <- err.Error()
			return
		}
		c.Close()
		if _, err := sockets.Dial(ctx, 4999); err == nil || !strings.Contains(err.Error(), "refused") {
			results <- fmt.Sprintf("a port that nothing listens on: %v", err)
			return
		}
		g, err := sockets.Dial(ctx, 5000)
		if err != nil {
			results <- err.Error()
			return
		}
		fmt.Fprintln(g, "ping")
		reply, err := io.ReadAll(g)
		g.Close()
		results <- fmt.Sprintf("service: %s %v", strings.TrimSpace(string(reply)), err)
		f, err := sockets.Dial(ctx, 5001)
		if err != nil {
			results <- err.Error()
			return
		}
		fmt.Fprint(f, "7000\nover TCP\n")
		f.CloseWrite()
		reply, err = io.ReadAll(f)
		f.Close()
		results <- fmt.Sprintf("forward: %s %v", strings.TrimSpace(string(reply)), err)
	}()
	var output bytes.Buffer
	init := fmt.Sprintf(`#!/bin/busybox sh
trap '/bin/busybox halt -f' EXIT
set -e
export PATH=/bin:/usr/bin
busybox mount -t proc proc /proc
busybox mount -t devtmpfs dev /dev
busybox ip link set lo up
kwbox vsock open 3=1024 -- busybox sh -c 'echo hello >&3; busybox head -n1 <&3'
kwbox vsock open 1=1025 -- busybox dd if=/dev/zero bs=1M count=%d
kwbox vsock open 0,1=%d -- busybox sh -c 'busybox wc -c'
kwbox vsock listen -d 5000 -- busybox sh -c 'read line; echo "guest got $line"'
kwbox vsock forward -d 5001
busybox nc -l -p 7000 -s 127.0.0.1 -e busybox sh -c 'read line; echo "TCP got $line"' &
# Until it listens: port 7000, which is 1B58.
until busybox grep -q ':1B58 .* 0A ' /proc/net/tcp; do busybox sleep 0.02; done
kwbox vsock open 1=1026 -- busybox true
kwbox vsock open 0=9 -- busybox true 2>&1 || echo no-listener
wait
kwbox vsock open 0=1027 -- busybox cat
exec busybox poweroff -f
`, size>>20, source.Port())
	err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Sockets: sockets, Console: &output, InitFiles: map[string][]byte{"init": []byte(init)}})
	if err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	got := map[string]bool{}
	for range 5 {
		select {
		case r := <-results:
			got[r] = true
		case <-ctx.Done():
			t.Fatalf("the host's ends did not finish: %v\n%s", got, output.String())
		}
	}
	for _, want := range []string{
		"hello: hello from context 3",
		fmt.Sprintf("sink: %d <nil>", size),
		fmt.Sprintf("source: %d <nil>", size),
		"service: guest got ping <nil>",
		"forward: TCP got over TCP <nil>",
	} {
		if !got[want] {
			t.Errorf("no %q among %v", want, got)
		}
	}
	for _, want := range []string{"host got hello", "no-listener"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("the guest's console lacks %q", want)
		}
	}
	if t.Failed() {
		t.Log(output.String())
	}
}

// What a guest wrote to the host just before it ended is read after it
// ended, through an Accept that comes only then.
func TestGuestSocketsLastWords(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	sockets := vsock.New()
	defer sockets.Close()
	ln, err := sockets.Listen(1024)
	if err != nil {
		t.Fatal(err)
	}
	init := `#!/bin/busybox sh
/bin/busybox mkdir -p /usr/bin
echo result | /usr/bin/kwbox vsock open 1=1024 -- /bin/busybox cat
exec /bin/busybox poweroff -f
`
	var output bytes.Buffer
	if err := Run(ctx, Config{Kernel: Bundle, Sockets: sockets, Console: &output, InitFiles: map[string][]byte{"init": []byte(init)}}); err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	accepted := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			accepted <- err.Error()
			return
		}
		defer c.Close()
		b, err := io.ReadAll(c)
		accepted <- fmt.Sprintf("%q, %v", b, err)
	}()
	select {
	case got := <-accepted:
		if got != `"result\n", <nil>` {
			t.Fatalf("the guest's last words: %s\n%s", got, output.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("no stream to accept after the guest ended\n%s", output.String())
	}
}
