package roomette

import (
	"errors"
	"os"
	"unsafe"

	"golang.org/x/sys/unix"
)

const canPunch = true

// fpunchhole is fpunchhole_t of <sys/fcntl.h>, the argument of F_PUNCHHOLE.
type fpunchhole struct {
	flags, reserved uint32
	offset, length  int64
}

func fileBlockSize(fd uintptr) int64 {
	var st unix.Statfs_t
	if unix.Fstatfs(int(fd), &st) == nil && st.Bsize > 0 && st.Bsize&(st.Bsize-1) == 0 {
		return int64(st.Bsize)
	}
	return 4096
}

func punchBlocks(fd uintptr, off, n int64) error {
	hole := fpunchhole{offset: off, length: n}
	return unix.FcntlFlock(fd, unix.F_PUNCHHOLE, (*unix.Flock_t)(unsafe.Pointer(&hole)))
}

// growSparse extends an empty file. On APFS, a distant write can allocate
// the entire gap when it is flushed. Punching the last complete block
// establishes the preceding hole before any data is written.
func growSparse(f *os.File, size int64) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	return c.Control(func(fd uintptr) {
		block := fileBlockSize(fd)
		if end := size &^ (block - 1); end > block {
			// Sparse storage is optional on filesystems without hole punching.
			_ = punchBlocks(fd, end-block, block)
		}
	})
}

// punchHole frees the blocks of f from off to off+n, which read as zeros
// after. F_PUNCHHOLE frees whole blocks of the file system; the parts of
// blocks at either end are written with zeros.
func punchHole(f *os.File, off, n int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	block := int64(4096)
	if err := c.Control(func(fd uintptr) { block = fileBlockSize(fd) }); err != nil {
		return err
	}
	end := off + n
	a, b := (off+block-1)&^(block-1), end&^(block-1)
	if b <= a {
		return writeZeros(f, off, n)
	}
	if err := writeZeros(f, off, a-off); err != nil {
		return err
	}
	if err := writeZeros(f, b, end-b); err != nil {
		return err
	}
	var punched error
	if err := c.Control(func(fd uintptr) {
		punched = punchBlocks(fd, a, b-a)
	}); err != nil {
		return err
	}
	if errors.Is(punched, unix.ENOTSUP) || errors.Is(punched, unix.EOPNOTSUPP) || errors.Is(punched, unix.EINVAL) {
		return errNoPunch
	}
	return punched
}
