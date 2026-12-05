// Share gives a guest a directory of the host, which the guest mounts,
// lists and measures. The guest gets it read-only.
//
//	go run ./examples/share
//	go run ./examples/share -dir /usr/share
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/virtiofs"
)

// The share is a file system of the type virtiofs, and "host" is the tag
// that Config.Shares gives it.
const script = `#!/bin/busybox sh
export PATH=/bin:/usr/bin
busybox mount -t proc proc /proc
busybox mkdir -p /mnt
busybox mount -t virtiofs host /mnt || exec busybox poweroff -f
echo "The guest sees $(busybox ls -A /mnt | busybox wc -l) files:"
busybox ls -lA /mnt | busybox head -n 12
busybox df -h /mnt
exec busybox poweroff -f
`

func main() {
	dir := flag.String("dir", ".", "the directory of the host to share")
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	flag.Parse()

	files, err := virtiofs.NewDir(*dir)
	if err != nil {
		log.Fatal(err)
	}
	defer files.Close()
	// The guest's root owns the files, and changes none of them.
	files.Owner = virtiofs.Owner{UID: 0, GID: 0}
	files.ReadOnly = true

	err = roomette.Run(context.Background(), roomette.Config{
		Kernel:    roomette.Bundle,
		Console:   os.Stdout,
		Shares:    []roomette.Share{{Tag: "host", FS: files}},
		InitFiles: map[string][]byte{"init": []byte(script)},
		Memory:    *memory << 20,
	})
	if err != nil {
		log.Fatal(err)
	}
}
