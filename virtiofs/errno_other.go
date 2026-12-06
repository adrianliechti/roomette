//go:build !unix && !windows

package virtiofs

// hostErrno is Linux's number for an error of the host's system calls: none
// that this package knows of this host.
func hostErrno(error) Errno { return 0 }
