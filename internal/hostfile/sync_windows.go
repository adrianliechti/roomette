package hostfile

import (
	"os"
	"unsafe"

	"golang.org/x/sys/windows"
)

// NtFlushBuffersFileEx with FLUSH_FLAGS_FILE_DATA_SYNC_ONLY is Windows'
// fdatasync: what the guest wrote, and what it takes to find it again,
// reaches the drive, but not the file's times. Windows before 10, version
// 1709, and file systems that do not take the flag get FlushFileBuffers,
// which writes everything.
var flushBuffersFileEx = windows.NewLazySystemDLL("ntdll.dll").NewProc("NtFlushBuffersFileEx")

const flushFlagsFileDataSyncOnly = 0x4

func Sync(f *os.File) error {
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var synced error
	if err := c.Control(func(fd uintptr) {
		if flushBuffersFileEx.Find() == nil {
			var iosb windows.IO_STATUS_BLOCK
			status, _, _ := flushBuffersFileEx.Call(fd, flushFlagsFileDataSyncOnly, 0, 0, uintptr(unsafe.Pointer(&iosb)))
			if windows.NTStatus(status) == windows.STATUS_SUCCESS {
				return
			}
		}
		synced = windows.FlushFileBuffers(windows.Handle(fd))
	}); err != nil {
		return err
	}
	return synced
}
