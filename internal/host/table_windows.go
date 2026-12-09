//go:build arm64 || amd64

package host

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// EmptyTable gives the memory of a table from MapTable back to the system:
// it reads as zero again, and takes memory again where it is written. Pages
// that are committed again after they were decommitted are zero.
func EmptyTable(b []byte) {
	b = b[:cap(b)]
	at, n := uintptr(unsafe.Pointer(&b[0])), uintptr(len(b))
	if windows.VirtualFree(at, n, windows.MEM_DECOMMIT) != nil {
		clear(b)
		return
	}
	if _, err := windows.VirtualAlloc(at, n, windows.MEM_COMMIT, windows.PAGE_READWRITE); err != nil {
		panic("host: memory of a table that was given back cannot be had again: " + err.Error())
	}
}
