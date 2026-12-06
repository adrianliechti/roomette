//go:build arm64 || amd64

package host

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var discardVirtualMemory = windows.NewLazySystemDLL("kernel32.dll").NewProc("DiscardVirtualMemory")

// Discard gives the memory of whole pages of a commitment back to the
// system. What is in them is lost: they read as anything, and take memory
// again when they are written.
func Discard(b []byte) {
	if b = pages(b); len(b) == 0 {
		return
	}
	at, n := uintptr(unsafe.Pointer(&b[0])), uintptr(len(b))
	if discardVirtualMemory.Find() == nil {
		if r, _, _ := discardVirtualMemory.Call(at, n); r == 0 {
			return
		}
	}
	// Before Windows 8.1: the pages stay until the system needs them.
	windows.VirtualAlloc(at, n, windows.MEM_RESET, windows.PAGE_READWRITE)
}
