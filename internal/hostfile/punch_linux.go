package hostfile

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

const CanPunch = true

// Punch frees the blocks of f from off to off+n, which read as Zeros
// after.
func Punch(f *os.File, off, n int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var punched error
	if err := c.Control(func(fd uintptr) {
		for {
			punched = unix.Fallocate(int(fd), unix.FALLOC_FL_PUNCH_HOLE|unix.FALLOC_FL_KEEP_SIZE, off, n)
			if punched != unix.EINTR {
				return
			}
		}
	}); err != nil {
		return err
	}
	if errors.Is(punched, unix.EOPNOTSUPP) || errors.Is(punched, unix.ENOSYS) {
		return ErrNoPunch
	}
	return punched
}
