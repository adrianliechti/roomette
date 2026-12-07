//go:build unix

package virtiofs

import (
	"errors"
	"syscall"
)

// hostErrno is Linux's number for an error of the host's system calls, or 0
// for an error that is none of those. The numbers are the host's own.
func hostErrno(err error) Errno {
	var e syscall.Errno
	if !errors.As(err, &e) {
		return 0
	}
	if e == syscall.ENOTSUP {
		return EOPNOTSUPP
	}
	for _, pair := range hostErrnos {
		if pair.host == e {
			return pair.linux
		}
	}
	return 0
}

var hostErrnos = [...]struct {
	host  syscall.Errno
	linux Errno
}{
	{syscall.ENOENT, ENOENT},
	{syscall.EEXIST, EEXIST},
	{syscall.EACCES, EACCES},
	{syscall.EPERM, EPERM},
	{syscall.ENOTDIR, ENOTDIR},
	{syscall.EISDIR, EISDIR},
	{syscall.ENOTEMPTY, ENOTEMPTY},
	{syscall.EINVAL, EINVAL},
	{syscall.ENOSPC, ENOSPC},
	{syscall.EROFS, EROFS},
	{syscall.EXDEV, EXDEV},
	{syscall.ELOOP, ELOOP},
	{syscall.ENAMETOOLONG, ENAMETOOLONG},
	{syscall.EBUSY, EBUSY},
	{syscall.EINTR, EINTR},
	{syscall.EIO, EIO},
	{syscall.ENXIO, ENXIO},
	{syscall.E2BIG, E2BIG},
	{syscall.ERANGE, ERANGE},
	{syscall.EBADF, EBADF},
	{syscall.EAGAIN, EAGAIN},
	{syscall.ENOMEM, ENOMEM},
	{syscall.ENFILE, ENFILE},
	{syscall.EMFILE, EMFILE},
	{syscall.EFBIG, EFBIG},
	{syscall.EMLINK, EMLINK},
	{syscall.ENOSYS, ENOSYS},
	{syscall.EOPNOTSUPP, EOPNOTSUPP},
	{syscall.ESTALE, ESTALE},
	{syscall.EDQUOT, EDQUOT},
}
