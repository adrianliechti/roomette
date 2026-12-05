package virtiofs

import (
	"errors"
	"syscall"

	"golang.org/x/sys/windows"
)

// hostErrno is Linux's number for an error of the host's system calls, or 0
// for an error that is none of those, or one that Go knows better.
func hostErrno(err error) Errno {
	var e syscall.Errno
	if !errors.As(err, &e) {
		return 0
	}
	switch e {
	case windows.ERROR_SHARING_VIOLATION, windows.ERROR_LOCK_VIOLATION:
		// Another program of the host has the file, and not to share.
		return EBUSY
	case windows.ERROR_DIR_NOT_EMPTY:
		return ENOTEMPTY
	case windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL:
		return ENOSPC
	case windows.ERROR_DIRECTORY:
		return ENOTDIR
	case windows.ERROR_INVALID_NAME, windows.ERROR_BAD_PATHNAME:
		return EINVAL
	case windows.ERROR_FILENAME_EXCED_RANGE:
		return ENAMETOOLONG
	case windows.ERROR_NOT_SAME_DEVICE:
		return EXDEV
	case windows.ERROR_PRIVILEGE_NOT_HELD:
		return EPERM
	case windows.ERROR_WRITE_PROTECT:
		return EROFS
	case windows.ERROR_INVALID_HANDLE:
		return EBADF
	case syscall.ENOTDIR:
		return ENOTDIR
	case syscall.EISDIR:
		return EISDIR
	case syscall.ENOTEMPTY:
		return ENOTEMPTY
	case syscall.EINVAL:
		return EINVAL
	case syscall.ENOSPC:
		return ENOSPC
	case syscall.EXDEV:
		return EXDEV
	case syscall.ELOOP:
		return ELOOP
	case syscall.ENAMETOOLONG:
		return ENAMETOOLONG
	}
	return 0
}
