package hostfile

import (
	"os"

	"golang.org/x/sys/unix"
)

// Sync has what was written to f reach the drive. os.File.Sync is
// F_FULLFSYNC on macOS.
func Sync(f *os.File) error { return f.Sync() }

// Order has what was written to f reach the drive before later writes do.
// F_BARRIERFSYNC writes the file out without waiting for the drive to empty
// its cache.
func Order(f *os.File) error {
	conn, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var barrier error
	err = conn.Control(func(fd uintptr) {
		_, barrier = unix.FcntlInt(fd, unix.F_BARRIERFSYNC, 0)
	})
	if err == nil && barrier == nil {
		return nil
	}
	// Not every file system has barriers.
	return f.Sync()
}
