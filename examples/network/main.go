// Network connects a guest and the host in both directions: the guest calls
// an HTTP server that only exists on its private network, and the host
// reaches a guest port through a published address.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"

	"github.com/adrianliechti/roomette"
)

const (
	hostService = 8000             // on the gateway, visible to the guest only
	published   = "127.0.0.1:8080" // on the host, forwarded to guestPort
	guestPort   = 80
)

// With no distro disk attached, the kernel's own /init sets up /dev, /proc
// and /sys and then starts busybox init. This inittab runs the base's own
// start, which gives eth0 the address, route and name server that the host
// put on the kernel's command line, and then this script.
var script = fmt.Sprintf(`echo "guest received: $(wget -qO- http://%s:%d/)"
echo "guest is serving on port %d"
while true; do
	printf 'HTTP/1.0 200 OK\r\n\r\nhello from the guest\n' | nc -l -p %d >/dev/null
done
`, roomette.GatewayIP, hostService, guestPort, guestPort)

func main() {
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	network, err := roomette.NewNetwork(ctx)
	if err != nil {
		log.Fatal(err)
	}
	defer network.Close()

	// Guest to host: a listener on the virtual gateway.
	ln, err := network.Listen(hostService)
	if err != nil {
		log.Fatal(err)
	}
	go http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintln(w, "hello from the host")
	}))

	// Host to guest: forward a host address to a port inside the guest.
	if err := network.Publish("tcp", published, guestPort); err != nil {
		log.Fatal(err)
	}
	fmt.Printf("Try: curl http://%s (Ctrl-C to stop)\n", published)

	err = roomette.Run(ctx, roomette.Config{
		Kernel:  roomette.Bundle,
		Console: os.Stdout,
		Network: network,
		Memory:  *memory << 20,
		InitFiles: map[string][]byte{
			"etc/inittab": []byte("::sysinit:/kw/lib/sysinit\n::sysinit:/bin/sh /serve\n"),
			"serve":       []byte(script),
		},
	})
	if err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}
