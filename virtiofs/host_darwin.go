package virtiofs

import (
	"io/fs"
	"os"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// How the host opens a file without waiting for what a FIFO or a device
// would have it wait for, and a directory only if it is one.
const (
	openNoWait    = syscall.O_NONBLOCK
	openDirectory = syscall.O_DIRECTORY | syscall.O_NONBLOCK
)

// hostTakesSetID: the host takes set-user-ID and set-group-ID from a file
// that a process without privileges writes or truncates (Dir.setID).
const hostTakesSetID = true

// holdDirs: the server names files by the directories that it holds
// (at.go).
const holdDirs = true

// badName says whether the host has no file of a name.
func badName(string) bool { return false }

// hostAttr adds what the host says of a file beyond what Go's FileInfo
// has.
func hostAttr(fi fs.FileInfo, a *Attr, _ keep) {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return
	}
	a.Ino = st.Ino
	a.Nlink = uint32(st.Nlink)
	a.Blocks = uint64(st.Blocks)
	a.Atime = time.Unix(st.Atimespec.Unix())
	a.Ctime = time.Unix(st.Ctimespec.Unix())
	a.Btime = time.Unix(st.Birthtimespec.Unix())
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

// fd calls f with the descriptor of an open file of the host.
func fd(file *os.File, f func(fd int) error) error {
	c, err := file.SyscallConn()
	if err != nil {
		return err
	}
	var ferr error
	if err := c.Control(func(fd uintptr) { ferr = f(int(fd)) }); err != nil {
		return err
	}
	return ferr
}

// hostAllocate allocates with F_PREALLOCATE, which takes storage after the
// end of what the file has, and then grows the file over it unless mode
// says to keep its size. macOS frees no range of a file through this:
// AllocPunchHole and AllocZeroRange are refused.
func hostAllocate(f *os.File, mode uint32, offset, length int64) error {
	if mode&^AllocKeepSize != 0 {
		return EOPNOTSUPP
	}
	var st unix.Stat_t
	if err := fd(f, func(fd int) error { return unix.Fstat(fd, &st) }); err != nil {
		return err
	}
	end := offset + length
	if more := end - st.Blocks*512; more > 0 {
		store := unix.Fstore_t{Flags: unix.F_ALLOCATEALL, Posmode: unix.F_PEOFPOSMODE, Length: more}
		if err := fd(f, func(fd int) error { return unix.FcntlFstore(uintptr(fd), unix.F_PREALLOCATE, &store) }); err != nil {
			return err
		}
	}
	if mode&AllocKeepSize == 0 && end > st.Size {
		return f.Truncate(end)
	}
	return nil
}

// hostSeekData is lseek(2) with SEEK_DATA or SEEK_HOLE, whose numbers
// macOS has the other way round.
func hostSeekData(f *os.File, offset int64, whence int) (int64, error) {
	if whence == SeekData {
		whence = unix.SEEK_DATA
	} else {
		whence = unix.SEEK_HOLE
	}
	return f.Seek(offset, whence)
}

// hostCopy has no call of macOS's own: clonefile(2) makes a whole new file,
// and fcopyfile(3) copies whole files too.
func hostCopy(dst, src *os.File, offset, srcOffset, n int64) (int64, bool, error) {
	return 0, false, nil
}

// hostSync is sync(2): macOS syncs no single file system.
func hostSync(*os.Root) error { return unix.Sync() }

// The guest's user. attributes are the host's own, which have no
// namespaces: com.apple.quarantine is user.com.apple.quarantine. Those of
// the guest's other namespaces have names of their own (xattr_unix.go).
const (
	xattrUser    = ""
	xattrCreate  = unix.XATTR_CREATE
	xattrReplace = unix.XATTR_REPLACE
	noXattr      = unix.ENOATTR
)

// fsetxattr is fsetxattr(2) with its options, that an attribute is to be
// new or to be there already: unix.Fsetxattr leaves them out on macOS.
func fsetxattr(fd int, attr string, value []byte, flags int) error {
	name, err := unix.BytePtrFromString(attr)
	if err != nil {
		return err
	}
	var data *byte
	if len(value) > 0 {
		data = &value[0]
	}
	if _, _, e := unix.Syscall6(unix.SYS_FSETXATTR, uintptr(fd), uintptr(unsafe.Pointer(name)), uintptr(unsafe.Pointer(data)), uintptr(len(value)), 0, uintptr(flags)); e != 0 {
		return e
	}
	return nil
}

// macOS says when a file was made in what stat(2) has (hostAttr).
func hostBirth(*os.File) time.Time           { return time.Time{} }
func hostBirthOf(*os.Root, string) time.Time { return time.Time{} }

// macOS has no files without a name.
func hostTempFile(*os.Root, string, OpenFlags, fs.FileMode) (*os.File, error) { return nil, ENOSYS }
func hostLink(*os.File, *os.Root, string) error                               { return ENOSYS }
