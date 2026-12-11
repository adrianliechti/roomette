package roomette

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"syscall"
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
kwbox vsock open 1=1026 -- busybox true
kwbox vsock open 0=9 -- busybox true 2>&1 || echo no-listener
kwbox vsock open 0=1027 -- busybox cat
exec busybox poweroff -f
`, size>>20, source.Port())
	err := Run(ctx, Config{Kernel: Bundle, CPUs: cpus, Sockets: sockets, Console: &output, InitFiles: map[string][]byte{"init": []byte(init)}})
	if err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	got := map[string]bool{}
	for range 4 {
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

// Sockets of the type SOCK_SEQPACKET keep the bounds of messages both
// ways: each write is one message, and each read takes one, in the guest
// and in the host, where a short buffer drops the rest of a message. A
// message larger than the guest has room for fails, and so does a stream
// to a port of the other type.
func TestGuestSeqpacket(t *testing.T) {
	if testing.Short() {
		t.Skip("guest boot")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	sockets := vsock.New()
	defer sockets.Close()
	ln, err := sockets.ListenSeqpacket(1024)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sockets.Listen(1024); err == nil {
		t.Fatal("a port of both types")
	}
	done, err := sockets.Listen(1025)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan string, 4)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			results <- err.Error()
			return
		}
		defer c.Close()
		// The guest's messages, the second through a buffer too short.
		var got []string
		for _, n := range []int{64, 2, 64} {
			b := make([]byte, n)
			m, err := c.Read(b)
			if err != nil {
				results <- "read: " + err.Error()
				return
			}
			got = append(got, string(b[:m]))
		}
		results <- fmt.Sprintf("guest sent %q", got)
		if _, err := c.Write(make([]byte, 300<<10)); !errors.Is(err, syscall.EMSGSIZE) {
			results <- fmt.Sprintf("a message larger than the guest has room for: %v", err)
			return
		}
		for _, m := range []string{"abc", "defgh"} {
			if _, err := c.Write([]byte(m)); err != nil {
				results <- "write: " + err.Error()
				return
			}
		}
	}()
	go func() {
		defer func() {
			if c, err := done.Accept(); err == nil {
				c.Close()
			}
		}()
		c, err := done.Accept()
		if err != nil {
			results <- err.Error()
			return
		}
		c.Close()
		if _, err := sockets.Dial(ctx, 5001); err == nil {
			results <- "a stream to a sequenced port"
			return
		}
		g, err := sockets.DialSeqpacket(ctx, 5001)
		if err != nil {
			results <- err.Error()
			return
		}
		defer g.Close()
		g.Write([]byte("ping"))
		b := make([]byte, 64)
		n, err := g.Read(b)
		results <- fmt.Sprintf("service: %q %v", b[:n], err)
	}()
	// dd counts a read that fills less than its block as a partial
	// record: one for each message.
	init := `#!/bin/busybox sh
trap '/bin/busybox halt -f' EXIT
export PATH=/bin:/usr/bin
busybox mount -t proc proc /proc
kwbox vsock open -s 3=1024 -- busybox sh -c '
	busybox printf one >&3; busybox printf two >&3; busybox printf three >&3
	busybox dd bs=64k count=2 <&3 2>&1 | busybox tr "\n" " "; echo'
kwbox vsock open 0=1024 -- busybox true 2>&1 || echo stream-refused
kwbox vsock listen -d -s 5001 -- busybox sh -c 'm=$(busybox dd bs=64k count=1 2>/dev/null); busybox printf "seq $m"'
kwbox vsock open 0=1025 -- busybox true
kwbox vsock open 0=1025 -- busybox cat
exec busybox poweroff -f
`
	var output bytes.Buffer
	if err := Run(ctx, Config{Kernel: Bundle, CPUs: 2, Sockets: sockets, Console: &output, InitFiles: map[string][]byte{"init": []byte(init)}}); err != nil {
		t.Fatalf("%v\n%s", err, output.String())
	}
	got := map[string]bool{}
	for range 2 {
		select {
		case r := <-results:
			got[r] = true
		case <-ctx.Done():
			t.Fatalf("the host's ends did not finish: %v\n%s", got, output.String())
		}
	}
	for _, want := range []string{`guest sent ["one" "tw" "three"]`, `service: "seq ping" <nil>`} {
		if !got[want] {
			t.Errorf("no %q among %v", want, got)
		}
	}
	for _, want := range []string{"abcdefgh0+2 records in", "stream-refused"} {
		if !strings.Contains(output.String(), want) {
			t.Errorf("the guest's console lacks %q", want)
		}
	}
	if t.Failed() {
		t.Log(output.String())
	}
}
