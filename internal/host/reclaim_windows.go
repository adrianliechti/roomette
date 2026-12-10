//go:build arm64 || amd64

package host

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

// Reclaim gives back whole pages of the guest's private, committed mapping.
// The first free-page reports cover most of guest RAM. DiscardVirtualMemory
// can take tens of milliseconds per 4 MiB report even for untouched memory.
// MEM_RESET lets Windows forget the contents without paging them out.
// VirtualUnlock trims resident pages from the working set. For a range
// that was never locked, Windows performs the trim and returns ERROR_NOT_LOCKED.
func Reclaim(b []byte) {
	b = pages(b)
	if len(b) == 0 {
		return
	}
	at, size := uintptr(unsafe.Pointer(&b[0])), uintptr(len(b))
	if _, err := windows.VirtualAlloc(at, size, windows.MEM_RESET, windows.PAGE_READWRITE); err == nil {
		if err := windows.VirtualUnlock(at, size); err == nil || err == windows.ERROR_NOT_LOCKED {
			return
		}
	}
	Discard(b)
}
