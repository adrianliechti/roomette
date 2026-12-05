package virtiofs

import (
	"io/fs"
	"syscall"
	"time"
)

// How the host opens a file without waiting for what a FIFO or a device
// would have it wait for, and a directory only if it is one.
const (
	openNoWait    = syscall.O_NONBLOCK
	openDirectory = syscall.O_DIRECTORY | syscall.O_NONBLOCK
)

// badName says whether the host has no file of a name. Linux has one of
// every name that Linux has.
func badName(string) bool { return false }

// hostAttr adds what the host says of a file beyond what Go's FileInfo
// has.
func hostAttr(fi fs.FileInfo, a *Attr) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	a.Ino = st.Ino
	a.Nlink = uint32(st.Nlink)
	a.Blocks = uint64(st.Blocks)
	a.Atime = time.Unix(st.Atim.Unix())
	a.Ctime = time.Unix(st.Ctim.Unix())
	if t := a.Mode & ModeType; t == ModeChar || t == ModeBlock {
		// The number as stat(2) has it is as the guest's kernel has it.
		a.Rdev = uint32(st.Rdev)
	}
}

func hostStatFS(path string) (StatFS, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return StatFS{}, err
	}
	return StatFS{
		BlockSize:       uint32(st.Bsize),
		Blocks:          st.Blocks,
		BlocksFree:      st.Bfree,
		BlocksAvailable: st.Bavail,
		Files:           st.Files,
		FilesFree:       st.Ffree,
		NameLength:      uint32(st.Namelen),
	}, nil
}
