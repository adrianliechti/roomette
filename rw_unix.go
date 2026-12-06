//go:build linux || darwin

package roomette

import (
	"io"
	"os"

	"github.com/adrianliechti/roomette/internal/virtio"
	"golang.org/x/sys/unix"
)

// A request's segments at most go into one call (IOV_MAX).
const iovMax = 1024

// readv reads bufs from f at off, with as few calls as it can, and zeroes
// what lies past the end of f.
func readv(f *os.File, bufs [][]byte, off int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var read error
	if err := c.Control(func(fd uintptr) {
		for len(bufs) > 0 {
			n, err := unix.Preadv(int(fd), bufs[:min(len(bufs), iovMax)], off)
			switch {
			case err == unix.EINTR:
				continue
			case err != nil:
				read = err
				return
			case n == 0:
				for _, b := range bufs {
					clear(b)
				}
				return
			}
			bufs, off = virtio.Skip(bufs, n), off+int64(n)
		}
	}); err != nil {
		return err
	}
	return read
}

// writev writes bufs to f at off, with as few calls as it can.
func writev(f *os.File, bufs [][]byte, off int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var written error
	if err := c.Control(func(fd uintptr) {
		for len(bufs) > 0 {
			n, err := unix.Pwritev(int(fd), bufs[:min(len(bufs), iovMax)], off)
			switch {
			case err == unix.EINTR:
				continue
			case err != nil:
				written = err
				return
			case n == 0:
				written = io.ErrShortWrite
				return
			}
			bufs, off = virtio.Skip(bufs, n), off+int64(n)
		}
	}); err != nil {
		return err
	}
	return written
}
