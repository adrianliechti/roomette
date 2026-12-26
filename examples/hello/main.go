// Hello boots the embedded kernel, runs one script as PID 1 and powers off.
//
//	go run ./examples/hello
//	go run ./examples/hello -memory 512
//	go run ./examples/hello -name Ada
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/adrianliechti/roomette"
)

// A file named "init" replaces the kernel's own /init, so this script is the
// whole guest. The initramfs provides a static busybox and nothing else.
// The file /greeting holds the words to start with.
const script = `#!/bin/busybox sh
B=/bin/busybox
echo "$($B cat /greeting) from $($B uname -srm)"
exec $B poweroff -f
`

func main() {
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	name := flag.String("name", "", "who to greet, if anyone")
	flag.Parse()
	greeting := "hello"
	if *name != "" {
		greeting += " " + *name
	}
	err := roomette.Run(context.Background(), roomette.Config{
		Kernel:  roomette.Bundle,
		Console: os.Stdout,
		Memory:  *memory << 20,
		InitFiles: map[string][]byte{
			"init":     []byte(script),
			"greeting": []byte(greeting),
		},
	})
	if err != nil {
		log.Fatal(err)
	}
}
