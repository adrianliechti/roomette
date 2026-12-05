// Share gives a guest a directory of the host, which the guest mounts,
// lists and measures, and the files that this program has embedded. The
// guest gets both read-only.
//
//	go run ./examples/share
//	go run ./examples/share -dir /usr/share
package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/virtiofs"
)

// What the program carries in itself: any fs.FS is a share.
//
//go:embed main.go
var embedded embed.FS

// A share is a file system of the type virtiofs, and "host" and "embedded"
// are the tags that Config.Shares gives them.
const script = `#!/bin/busybox sh
export PATH=/bin:/usr/bin
busybox mount -t proc proc /proc
busybox mkdir -p /mnt
busybox mount -t virtiofs host /mnt || exec busybox poweroff -f
echo "The guest sees $(busybox ls -A /mnt | busybox wc -l) files:"
busybox ls -lA /mnt | busybox head -n 12
busybox df -h /mnt
busybox mkdir -p /embedded
busybox mount -t virtiofs embedded /embedded
echo "And of the program's own files, main.go begins:"
busybox head -n 3 /embedded/main.go
exec busybox poweroff -f
`

func main() {
	dir := flag.String("dir", ".", "the directory of the host to share")
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	flag.Parse()

	// The guest has what the root gives, and nothing outside it.
	root, err := os.OpenRoot(*dir)
	if err != nil {
		log.Fatal(err)
	}
	defer root.Close()
	files := virtiofs.NewDir(root)
	defer files.Close()
	// The guest's root owns the files, and changes none of them.
	files.Owner = virtiofs.Owner{UID: 0, GID: 0}
	files.ReadOnly = true

	err = roomette.Run(context.Background(), roomette.Config{
		Kernel:  roomette.Bundle,
		Console: os.Stdout,
		Shares: []roomette.Share{
			{Tag: "host", FS: files},
			// These files never change, so the guest need not ask again.
			{Tag: "embedded", FS: virtiofs.FromFS(embedded), Timeout: time.Hour},
		},
		InitFiles: map[string][]byte{"init": []byte(script)},
		Memory:    *memory << 20,
	})
	if err != nil {
		log.Fatal(err)
	}
}
