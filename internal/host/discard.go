//go:build arm64 || amd64

package host

import (
	"os"
	"unsafe"
)

// pages is the whole pages of the host that b has.
func pages(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	size := uintptr(os.Getpagesize())
	at := uintptr(unsafe.Pointer(&b[0]))
	skip := (size - at%size) % size
	if skip >= uintptr(len(b)) {
		return nil
	}
	b = b[skip:]
	return b[:uintptr(len(b))&^(size-1)]
}
