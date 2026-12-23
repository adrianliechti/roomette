package hostfile

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

const CanPunch = true

// Punch frees the clusters of f from off to off+n, which read as Zeros
// after. Only a sparse file gives them back: FSCTL_SET_ZERO_DATA writes
// Zeros into one that is not, which a discard need not cost.
func Punch(f *os.File, off, n int64) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var punched error
	if err := c.Control(func(fd uintptr) {
		h := windows.Handle(fd)
		var info windows.ByHandleFileInformation
		if punched = windows.GetFileInformationByHandle(h, &info); punched != nil {
			return
		}
		if info.FileAttributes&windows.FILE_ATTRIBUTE_SPARSE_FILE == 0 {
			punched = ErrNoPunch
			return
		}
		// FILE_ZERO_DATA_INFORMATION
		zero := struct{ offset, beyond int64 }{off, off + n}
		var returned uint32
		punched = windows.DeviceIoControl(h, windows.FSCTL_SET_ZERO_DATA, (*byte)(unsafe.Pointer(&zero)), uint32(unsafe.Sizeof(zero)), nil, 0, &returned, nil)
	}); err != nil {
		return err
	}
	return punched
}
