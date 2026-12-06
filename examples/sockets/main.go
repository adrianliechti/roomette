// Sockets connects a guest's programs and the host without a network: the
// guest calls a service of the host, and the host calls one of the guest.
//
//	go run ./examples/sockets
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/vsock"
)

const (
	hostService  = 1024 // the host listens, the guest connects
	ready        = 1025 // the guest connects once its service listens
	guestService = 5000 // the guest listens, the host connects
)

// kwbox is in every guest's initramfs. It opens the sockets for programs
// that know nothing of them: "vsock open" connects file descriptors to
// ports of the host and runs a program, and "vsock listen" runs a program
// for each stream that the host opens.
var script = fmt.Sprintf(`#!/bin/busybox sh
export PATH=/bin:/usr/bin
kwbox vsock open 3=%d -- busybox sh -c 'echo "what runs me?" >&3; echo "guest: $(busybox head -n1 <&3)"'
kwbox vsock listen -d %d -- busybox sh -c 'read name; echo "hello $name, from $(busybox uname -sm)"'
kwbox vsock open 0=%d -- busybox cat
exec busybox poweroff -f
`, hostService, guestService, ready)

func main() {
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	flag.Parse()
	ctx := context.Background()

	sockets := vsock.New()
	defer sockets.Close()

	// Guest to host: a port that is open before the guest boots.
	service, err := sockets.Listen(hostService)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		for {
			conn, err := service.Accept()
			if err != nil {
				return
			}
			question, _ := bufio.NewReader(conn).ReadString('\n')
			fmt.Fprintf(conn, "a Go program, which you asked %q\n", strings.TrimSpace(question))
			conn.Close()
		}
	}()

	// Host to guest: the guest says when its service listens, and stays
	// until the host has called it.
	waiting, err := sockets.Listen(ready)
	if err != nil {
		log.Fatal(err)
	}
	go func() {
		guest, err := waiting.Accept()
		if err != nil {
			return
		}
		defer guest.Close()
		conn, err := sockets.Dial(ctx, guestService)
		if err != nil {
			log.Print(err)
			return
		}
		defer conn.Close()
		fmt.Fprintln(conn, "host")
		answer, _ := io.ReadAll(conn)
		fmt.Printf("host:  %s", answer)
	}()

	err = roomette.Run(ctx, roomette.Config{
		Kernel:    roomette.Bundle,
		Console:   os.Stdout,
		Sockets:   sockets,
		InitFiles: map[string][]byte{"init": []byte(script)},
		Memory:    *memory << 20,
	})
	if err != nil {
		log.Fatal(err)
	}
}
