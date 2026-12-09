package roomette

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

func growSparse(f *os.File, size int64) error {
	markSparse(f)
	return f.Truncate(size)
}

// markSparse marks f a sparse file, where the file system has them, so
// that what is not written takes no space and a discard frees space
// (punchHole). FAT and exFAT have no sparse files, and f stays as it is.
func markSparse(f *os.File) {
	c, err := f.SyscallConn()
	if err != nil {
		return
	}
	c.Control(func(fd uintptr) {
		var returned uint32
		set := byte(1) // FILE_SET_SPARSE_BUFFER
		windows.DeviceIoControl(windows.Handle(fd), windows.FSCTL_SET_SPARSE, (*byte)(unsafe.Pointer(&set)), 1, nil, 0, &returned, nil)
	})
}
