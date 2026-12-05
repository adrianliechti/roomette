package virtiofs

import (
	"io/fs"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// Windows has no file that opening waits for, and tells a directory from a
// file when it is read.
const (
	openNoWait    = 0
	openDirectory = 0
)

// badName says whether the host has no file of a name: Windows takes these
// characters for something else than part of a name, a backslash for one
// that parts two names.
func badName(name string) bool { return strings.ContainsAny(name, "\\:*?\"<>|") }

// hostAttr adds what the host says of a file beyond what Go's FileInfo
// has. Windows keeps of a file's mode whether it may be written, so a file
// that may be read may be run: the guest's programs are files too.
func hostAttr(fi fs.FileInfo, a *Attr) {
	if a.Mode&ModeType != ModeSymlink {
		a.Mode |= a.Mode & 0o444 >> 2
	}
	if st, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		a.Atime = time.Unix(0, st.LastAccessTime.Nanoseconds())
		a.Ctime = time.Unix(0, st.CreationTime.Nanoseconds())
	}
}

func hostStatFS(path string) (StatFS, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return StatFS{}, err
	}
	var available, total, free uint64
	if err := windows.GetDiskFreeSpaceEx(name, &available, &total, &free); err != nil {
		return StatFS{}, err
	}
	const block = 4096
	return StatFS{
		BlockSize:       block,
		Blocks:          total / block,
		BlocksFree:      free / block,
		BlocksAvailable: available / block,
	}, nil
}
