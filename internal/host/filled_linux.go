//go:build linux && (arm64 || amd64)

package host

import (
	"encoding/binary"
	"sync"

	"golang.org/x/sys/unix"
)

// mmapAt is mmap(2) at an address that Go does not manage.
func mmapAt(addr, size uintptr, prot, flags, fd int, off int64) error {
	r, _, e := unix.Syscall6(unix.SYS_MMAP, addr, size, uintptr(prot), uintptr(flags), uintptr(fd), uintptr(off))
	if e != 0 {
		return e
	}
	if r != addr {
		return unix.EINVAL
	}
	return nil
}

var (
	filledMu sync.Mutex
	filled   = map[[2]uint64]int{}
)

// MapFilled maps size bytes at dst, of a reservation, that read as word
// repeated until written: each page of its own once written, and back to
// the words when given back (MADV_DONTNEED).
func MapFilled(dst uintptr, size int, word uint64) error {
	filledMu.Lock()
	defer filledMu.Unlock()
	fd, ok := filled[[2]uint64{uint64(size), word}]
	if !ok {
		var err error
		if fd, err = unix.MemfdCreate("roomette-filled", unix.MFD_CLOEXEC); err != nil {
			return err
		}
		b := make([]byte, size)
		for i := 0; i+8 <= size; i += 8 {
			binary.LittleEndian.PutUint64(b[i:], word)
		}
		if _, err := unix.Pwrite(fd, b, 0); err != nil {
			unix.Close(fd)
			return err
		}
		filled[[2]uint64{uint64(size), word}] = fd
	}
	return mmapAt(dst, uintptr(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_FIXED, fd, 0)
}
