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

// badName says whether the host has no file of a name.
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
	a.Atime = time.Unix(st.Atimespec.Unix())
	a.Ctime = time.Unix(st.Ctimespec.Unix())
	if t := a.Mode & ModeType; t == ModeChar || t == ModeBlock {
		// The host's major number is the top eight bits; Linux has the
		// minor number around the major.
		major, minor := uint32(st.Rdev)>>24, uint32(st.Rdev)&0xffffff
		a.Rdev = minor&0xff | major<<8 | minor&^0xff<<12
	}
}

func hostStatFS(path string) (StatFS, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return StatFS{}, err
	}
	return StatFS{
		BlockSize:       st.Bsize,
		Blocks:          st.Blocks,
		BlocksFree:      st.Bfree,
		BlocksAvailable: st.Bavail,
		Files:           st.Files,
		FilesFree:       st.Ffree,
	}, nil
}
