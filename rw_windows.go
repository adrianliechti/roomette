package roomette

import (
	"io"
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows has no preadv. ReadFileScatter and WriteFileGather want a handle
// without the system's cache and segments of exactly one page, so a
// request goes to the file a segment a call instead: ReadFile or WriteFile
// with the offset in an OVERLAPPED, which on a synchronous handle reads or
// writes there, and moves the handle's position to where it ended.
// os.File's ReadAt and WriteAt do more for each: they save and restore the
// position around the call, under a lock that makes requests of one file
// wait for each other. A guest's requests do without, and leave the
// position where the last ended (Disk.File).

// fileModeInformation is FileModeInformation, the class of
// NtQueryInformationFile that says how a handle does its I/O.
const fileModeInformation = 16

// synchronous says whether a handle does its I/O synchronously. One that
// does not, opened with FILE_FLAG_OVERLAPPED, os.File has handed to Go's
// own completion port, which a call of ReadFile here must not reach.
func synchronous(h windows.Handle) bool {
	var iosb windows.IO_STATUS_BLOCK
	var mode uint32
	if windows.NtQueryInformationFile(h, &iosb, (*byte)(unsafe.Pointer(&mode)), 4, fileModeInformation) != nil {
		return false
	}
	return mode&(windows.FILE_SYNCHRONOUS_IO_ALERT|windows.FILE_SYNCHRONOUS_IO_NONALERT) != 0
}

// at is an OVERLAPPED for the offset off.
func at(off int64) *windows.Overlapped {
	return &windows.Overlapped{Offset: uint32(off), OffsetHigh: uint32(off >> 32)}
}

// readv reads bufs from f at off, and zeroes what lies past the end of f.
func readv(f *os.File, bufs [][]byte, off int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var read error
	done := false
	if err := c.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		if !synchronous(h) {
			return
		}
		done = true
		for i, b := range bufs {
			for len(b) > 0 {
				var n uint32
				err := windows.ReadFile(h, b, &n, at(off))
				if err == windows.ERROR_HANDLE_EOF || err == nil && n == 0 {
					clear(b)
					for _, rest := range bufs[i+1:] {
						clear(rest)
					}
					return
				}
				if err != nil {
					read = err
					return
				}
				b, off = b[n:], off+int64(n)
			}
		}
	}); err != nil {
		return err
	}
	if !done {
		return readAll(f, bufs, off)
	}
	return read
}

// writev writes bufs to f at off.
func writev(f *os.File, bufs [][]byte, off int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var written error
	done := false
	if err := c.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		if !synchronous(h) {
			return
		}
		done = true
		for _, b := range bufs {
			for len(b) > 0 {
				var n uint32
				if err := windows.WriteFile(h, b, &n, at(off)); err != nil {
					written = err
					return
				}
				if n == 0 {
					written = io.ErrShortWrite
					return
				}
				b, off = b[n:], off+int64(n)
			}
		}
	}); err != nil {
		return err
	}
	if !done {
		for _, b := range bufs {
			if _, err := f.WriteAt(b, off); err != nil {
				return err
			}
			off += int64(len(b))
		}
	}
	return written
}
