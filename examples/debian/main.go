// Debian boots the Debian image that matches the embedded kernel and runs a
// shell command in it as root.
//
//	go run ./examples/debian
//	go run ./examples/debian 'apt-get update && apt-get install -y jq'
//	go run ./examples/debian 'jq --version && uname -a'
//	go run ./examples/debian -memory 1024 'free -m'
//
// The first run downloads the Debian image of mola
// (github.com/adrianliechti/mola, about 40 MB) to the user cache directory,
// which also keeps the compiled kernel. The image stays compressed there:
// package zdisk gives the guest the parts that it reads. Changes to the root
// file system persist on a data disk in the same directory.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"

	"github.com/adrianliechti/roomette"
	"github.com/adrianliechti/roomette/zdisk"
)

// The kernel's own /init mounts the disk labelled kwroot as a read-only root,
// overlays the disk labelled kwdata for changes, and then runs kw-init as
// PID 1. The initramfs, with the files added below, stays at /run/kw-lower.
// rc sets up what Debian's programs expect, the network among it.
const initScript = `#!/bin/sh
/usr/lib/kw/rc
status=0
sh /run/kw-lower/command || status=$?
/usr/lib/kw/shutdown
[ "$status" = 0 ] || exec /run/kw-lower/bin/busybox halt -f
exec /run/kw-lower/bin/busybox poweroff -f
`

// If Debian cannot be mounted, /init falls back to an interactive shell that
// would wait for input forever. Report why and stop instead.
const rescueScript = `cat /run/kw-base /run/kw-overlay.msg 2>/dev/null
exec /bin/busybox halt -f
`

func main() {
	memory := flag.Int64("memory", 0, fmt.Sprintf("guest memory in MiB, from %d to %d (0: %d)", roomette.MinMemory>>20, roomette.MaxMemory>>20, roomette.DefaultMemory>>20))
	flag.Parse()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, flag.Args(), *memory<<20); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context, args []string, memory int64) error {
	command := "cat /etc/os-release"
	if len(args) > 0 {
		command = strings.Join(args, " ")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return err
	}
	dir := filepath.Join(cache, "roomette")

	path, err := debianImage(ctx, dir)
	if err != nil {
		return err
	}
	compressed, err := os.Open(path)
	if err != nil {
		return err
	}
	defer compressed.Close()
	info, err := compressed.Stat()
	if err != nil {
		return err
	}
	image, err := zdisk.Open(compressed, info.Size())
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	root := roomette.Disk{Image: image, Size: image.Size()}

	if path, err = dataDisk(dir); err != nil {
		return err
	}
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if info, err = file.Stat(); err != nil {
		return err
	}
	data := roomette.Disk{File: file, Size: info.Size()}

	network, err := roomette.NewNetwork(ctx)
	if err != nil {
		return err
	}
	defer network.Close()

	// The command downloads through the host's proxy servers, and Debian
	// trusts what the host trusts, such as a company's proxy.
	var script strings.Builder
	for _, kv := range roomette.Proxies(os.Environ()) {
		name, value, _ := strings.Cut(kv, "=")
		fmt.Fprintf(&script, "export %s='%s'\n", name, strings.ReplaceAll(value, "'", `'\''`))
	}
	script.WriteString(command + "\n")
	certs, err := roomette.HostCertificates()
	if err != nil {
		log.Print(err)
	}

	return roomette.Run(ctx, roomette.Config{
		Kernel:       roomette.Bundle,
		Console:      os.Stdout,
		Network:      network,
		Certificates: certs,
		Disks:        []roomette.Disk{root, data},
		Memory:       memory,
		InitFiles: map[string][]byte{
			// Files below kw/layer/ are overlaid on the Debian root.
			"kw/layer/usr/local/sbin/":        nil,
			"kw/layer/usr/local/sbin/kw-init": []byte(initScript),
			"command":                         []byte(script.String()),
			"etc/inittab":                     []byte("::sysinit:/bin/sh /rescue\n"),
			"rescue":                          []byte(rescueScript),
		},
	})
}

// debianImage returns the compressed debian.erofs that mola builds for
// Roomette, which the first run downloads from mola's main branch. Delete
// the file to fetch the current one.
func debianImage(ctx context.Context, dir string) (string, error) {
	path := filepath.Join(dir, "debian.erofs.zst")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	fmt.Fprintln(os.Stderr, "Downloading Debian from mola")
	const url = "https://raw.githubusercontent.com/adrianliechti/mola/main/shell/assets/debian.erofs.zst"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download %s: %s", url, resp.Status)
	}
	return path, createFile(path, func(f *os.File) error {
		_, err := io.Copy(f, resp.Body)
		return err
	})
}

// dataDisk returns a 4 GiB sparse ext4 disk seeded from the template that the
// kernel carries. Only one guest may use it at a time.
func dataDisk(dir string) (string, error) {
	path := filepath.Join(dir, "data.ext4")
	if _, err := os.Stat(path); err == nil {
		return path, nil
	}
	template, err := roomette.DataDiskTemplate(roomette.Bundle)
	if err != nil {
		return "", err
	}
	return path, createFile(path, func(f *os.File) error {
		// Seed makes the file the template's 4 GiB disk, a sparse file
		// on Windows too.
		return roomette.Seed(f, template)
	})
}

// createFile fills a temporary file and renames it into place, so that an
// interrupted run leaves no partial image or disk behind.
func createFile(path string, fill func(*os.File) error) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = fill(f)
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
