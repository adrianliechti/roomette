//go:build arm64 || amd64

package host

import "golang.org/x/sys/unix"

// EmptyTable gives the memory of a table from MapTable back to the system:
// it reads as zero again, and takes memory again where it is written.
func EmptyTable(b []byte) {
	b = b[:cap(b)]
	if unix.Madvise(b, unix.MADV_DONTNEED) != nil {
		clear(b)
	}
}
