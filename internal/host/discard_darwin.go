//go:build arm64 || amd64

package host

import "golang.org/x/sys/unix"

// Discard gives the memory of whole pages of a commitment back to the
// system. What is in them is lost: they read as anything, and take memory
// again when they are written.
func Discard(b []byte) {
	if b = pages(b); len(b) == 0 {
		return
	}
	// Reusable pages no longer count as the process's; without that, free
	// ones go when the system needs them.
	if unix.Madvise(b, unix.MADV_FREE_REUSABLE) != nil {
		unix.Madvise(b, unix.MADV_FREE)
	}
}
