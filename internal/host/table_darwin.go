//go:build arm64 || amd64

package host

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// EmptyTable gives the memory of a table from MapTable back to the system:
// it reads as zero again, and takes memory again where it is written. A
// mapping of new pages in its place does that on macOS, as Reclaim does.
func EmptyTable(b []byte) {
	b = b[:cap(b)]
	if _, err := unix.MmapPtr(-1, 0, unsafe.Pointer(&b[0]), uintptr(len(b)),
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_FIXED|unix.MAP_PRIVATE|unix.MAP_ANON); err != nil {
		clear(b)
	}
}
