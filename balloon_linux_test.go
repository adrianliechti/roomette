//go:build amd64 || arm64

package roomette

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/adrianliechti/roomette/internal/host"
	"github.com/adrianliechti/roomette/vsock"
)

// resident is how much memory the process has in use, in MiB.
func resident(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		t.Fatal(err)
	}
	pages, err := strconv.Atoi(strings.Fields(string(data))[1])
	if err != nil {
		t.Fatal(err)
	}
	return pages * os.Getpagesize() >> 20
}

// The memory that a guest used and freed goes back to the host: the guest's
// kernel reports it free, and the host's system has it again.
func TestGuestMemoryReturns(t *testing.T) {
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
	// The guest says where it is, and goes on when the host has looked.
	marks := map[string]int{}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(c).ReadString('\n')
			marks[strings.TrimSpace(line)] = resident(t)
			fmt.Fprintln(c, "seen")
			c.Close()
		}
	}()
	const init = `#!/bin/busybox sh
export PATH=/bin:/usr/bin
busybox mount -t proc proc /proc
busybox mount -t sysfs sys /sys
busybox mount -t devtmpfs dev /dev
busybox mount -t tmpfs -o size=90% tmp /tmp
mark() { kwbox vsock open 3=1024 -- busybox sh -c "echo $1 >&3; busybox head -n1 <&3" > /dev/null; }
echo "balloon: $(busybox ls /sys/bus/virtio/drivers/virtio_balloon | busybox grep -c virtio)"
mark booted
busybox dd if=/dev/zero of=/tmp/filled bs=1M count=600 2>/dev/null
mark filled
busybox rm /tmp/filled
# The kernel reports two seconds after memory became free, and of much
# memory 128 MiB every two seconds.
busybox sleep 13
mark freed
exec busybox poweroff -f
`
	var console bytes.Buffer
	err = Run(ctx, Config{Kernel: Bundle, Memory: 1 << 30, Sockets: sockets, Console: &console, InitFiles: map[string][]byte{"init": []byte(init)}})
	if err != nil || !strings.Contains(console.String(), "balloon: 1") {
		t.Fatalf("%v\n%s", err, console.String())
	}
	booted, filled, freed := marks["booted"], marks["filled"], marks["freed"]
	t.Logf("resident: %d MiB after boot, %d MiB with 600 MiB in use, %d MiB after they were freed", booted, filled, freed)
	if filled-booted < 500 {
		t.Fatalf("the guest's 600 MiB took %d MiB of the host's", filled-booted)
	}
	if filled-freed < 400 {
		t.Errorf("of the %d MiB that the guest took, %d MiB came back", filled-booted, filled-freed)
	}
}

// patternImage is a disk whose every eight bytes say where they are, so
// that a page of zeros in place of one of its pages shows.
type patternImage struct{}

func (patternImage) ReadAt(p []byte, off int64) (int, error) {
	for i := 0; i < len(p); {
		at := off + int64(i)
		var word [8]byte
		binary.LittleEndian.PutUint64(word[:], uint64(at&^7)*0x9e3779b97f4a7c15+0x1234567)
		i += copy(p[i:], word[at&7:])
	}
	return len(p), nil
}

// Memory that the guest still uses, its page cache, comes back when the
// host's memory runs short.
func TestBalloonReclaimsPageCache(t *testing.T) {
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
	// The host's memory runs short once the guest has its page cache, and
	// has enough again when the guest gave what it could.
	var short atomic.Bool
	given := make(chan int64, 1)
	memoryShort = short.Load
	reclaimed = func(n int64) { short.Store(false); given <- n }
	t.Cleanup(func() { memoryShort, reclaimed = host.MemoryShort, func(int64) {} })
	var cached, after int
	var gave int64
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		bufio.NewReader(c).ReadString('\n')
		cached = resident(t)
		short.Store(true)
		select {
		case gave = <-given:
		case <-ctx.Done():
			return
		}
		after = resident(t)
		fmt.Fprintln(c, "seen")
	}()
	// The disk stays open: the kernel drops the pages of a disk that no
	// program has open. What the guest reads of it afterwards is what it
	// read before, whether from the pages that it kept or from the disk.
	const init = `#!/bin/busybox sh
busybox mount -t proc proc /proc
busybox mount -t devtmpfs dev /dev
exec 9< /dev/vda
sum=$(busybox sha256sum < /dev/vda)
echo "held: $(($(busybox awk '/^Buffers:/ { print $2 }' /proc/meminfo) > 300000))"
kwbox vsock open 3=1024 -- busybox sh -c "echo cached >&3; busybox head -n1 <&3" > /dev/null
echo "left: $(($(busybox awk '/^Buffers:/ { print $2 }' /proc/meminfo) < 100000))"
[ "$(busybox sha256sum < /dev/vda)" = "$sum" ] && echo "read: the same"
exec busybox poweroff -f
`
	var console bytes.Buffer
	err = Run(ctx, Config{Kernel: Bundle, Memory: 1 << 30, Sockets: sockets, Console: &console,
		Disks:     []Disk{{Image: patternImage{}, Size: 400 << 20}},
		InitFiles: map[string][]byte{"init": []byte(init)}})
	for _, want := range []string{"held: 1", "left: 1", "read: the same"} {
		if err != nil || !strings.Contains(console.String(), want) {
			t.Fatalf("no %q: %v\n%s", want, err, console.String())
		}
	}
	t.Logf("resident: %d MiB with 400 MiB of page cache, %d MiB after the guest gave %d MiB", cached, after, gave>>20)
	// The guest's kernel gives the last of its page cache slowly, at times,
	// and reclaim does not wait for it.
	if cached-after < 200 {
		t.Errorf("of 400 MiB of page cache, %d MiB came back", cached-after)
	}
}
