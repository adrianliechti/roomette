//go:build arm64 || amd64

package host

import (
	"unsafe"

	"golang.org/x/sys/unix"
)

// Reclaim releases the backing pages of an unused range in a guest mapping
// made by Reserve and Commit. Keep its virtual addresses and restore demand
// zero pages when the guest uses them again.
func Reclaim(b []byte) {
	b = pages(b)
	if len(b) == 0 {
		return
	}
	if _, err := unix.MmapPtr(-1, 0, unsafe.Pointer(&b[0]), uintptr(len(b)),
		unix.PROT_READ|unix.PROT_WRITE, unix.MAP_FIXED|unix.MAP_PRIVATE|unix.MAP_ANON); err != nil {
		Discard(b)
	}
}
