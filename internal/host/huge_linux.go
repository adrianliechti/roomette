//go:build arm64 || amd64

package host

import "golang.org/x/sys/unix"

// PreferHuge asks the system to back b with huge pages where it can: 2 MiB
// pages on most hosts, which take one fault and one entry of the
// processor's translation cache where small ones take 512 of each. Where
// the system makes huge pages only for memory that asks for them
// (transparent_hugepage "madvise", Ubuntu's default and others'), this is
// what does it. A guest that first touches its memory, as its kernel and
// tmpfs do when they fill it, takes a fifth to a quarter less time.
// Returning memory (Discard) still works by the 4 KiB page: the system
// splits a huge page for it.
func PreferHuge(b []byte) {
	if b = pages(b); len(b) > 0 {
		unix.Madvise(b, unix.MADV_HUGEPAGE)
	}
}

// avoidHuge has the system back b with small pages only.
func avoidHuge(b []byte) {
	if b = pages(b); len(b) > 0 {
		unix.Madvise(b, unix.MADV_NOHUGEPAGE)
	}
}
