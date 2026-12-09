package virtiofs

import (
	"io/fs"
	"os"
	"path"
	"strconv"
	"syscall"
	"time"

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

// badName says whether the host has no file of a name. Linux has one of
// every name that Linux has.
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

// hostAllocate is fallocate(2), whose modes are the guest's.
func hostAllocate(f *os.File, mode uint32, offset, length int64) error {
	return fd(f, func(fd int) error {
		for {
			if err := unix.Fallocate(fd, mode, offset, length); err != unix.EINTR {
				return err
			}
		}
	})
}

// hostSeekData is lseek(2) with SEEK_DATA or SEEK_HOLE, the guest's
// numbers. The host's offset of the open file is nobody's: reads and writes
// say where they go.
func hostSeekData(f *os.File, offset int64, whence int) (int64, error) {
	return f.Seek(offset, whence)
}

// hostCopy copies with copy_file_range(2), which a file system that shares
// blocks makes a clone of, and says false where the host cannot copy
// between the two files so.
func hostCopy(dst, src *os.File, offset, srcOffset, n int64) (int64, bool, error) {
	var done int64
	err := fd(src, func(in int) error {
		return fd(dst, func(out int) error {
			for done < n {
				roff, woff := srcOffset+done, offset+done
				m, err := unix.CopyFileRange(in, &roff, out, &woff, int(n-done), 0)
				switch {
				case err == unix.EINTR:
					continue
				case err != nil:
					return err
				case m == 0:
					return nil
				}
				done += int64(m)
			}
			return nil
		})
	})
	switch {
	case done == 0 && (err == unix.EXDEV || err == unix.EINVAL || err == unix.EOPNOTSUPP || err == unix.ENOSYS):
		return 0, false, nil
	case done > 0:
		err = nil
	}
	return done, true, err
}

// hostSync is syncfs(2) of the file system that has the directory.
func hostSync(root *os.Root) error {
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return fd(dir, unix.Syncfs)
}

// hostBirth is when an open file was made, which Linux has with statx(2)
// alone: zero where the file system does not keep it.
func hostBirth(f *os.File) time.Time {
	var t time.Time
	fd(f, func(fd int) error {
		var st unix.Statx_t
		err := unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BTIME, &st)
		if err == nil && st.Mask&unix.STATX_BTIME != 0 {
			t = time.Unix(st.Btime.Sec, int64(st.Btime.Nsec))
		}
		return err
	})
	return t
}

// hostBirthOf is when the file of a name was made, by an open file that is
// good for nothing else (O_PATH): of a link, the link's own.
func hostBirthOf(root *os.Root, name string) time.Time {
	f, err := root.OpenFile(name, unix.O_PATH, 0)
	if err != nil {
		return time.Time{}
	}
	defer f.Close()
	return hostBirth(f)
}

// hostTempFile opens a file without a name in a directory (O_TMPFILE), which
// the host's file system may not have: EOPNOTSUPP.
func hostTempFile(root *os.Root, dir string, flags OpenFlags, perm fs.FileMode) (*os.File, error) {
	host := unix.O_TMPFILE | hostFlags(flags&^Truncate)
	if flags&Exclusive != 0 {
		host |= unix.O_EXCL
	}
	f, err := root.OpenFile(dir, host, perm)
	if err != nil {
		if e := errno(err); e == EISDIR || e == EOPNOTSUPP {
			// Linux before 3.11 says EISDIR: the flag is not one it knows.
			return nil, EOPNOTSUPP
		}
		return nil, err
	}
	return f, nil
}

// hostLink gives an open file of hostTempFile a name: by itself where the
// process may (CAP_DAC_READ_SEARCH), else by its name in /proc.
func hostLink(f *os.File, root *os.Root, name string) error {
	dir, base := path.Split(name)
	if dir == "" {
		dir = "."
	}
	parent, err := root.OpenFile(dir, os.O_RDONLY|openDirectory, 0)
	if err != nil {
		return err
	}
	defer parent.Close()
	return fd(parent, func(at int) error {
		return fd(f, func(file int) error {
			err := unix.Linkat(file, "", at, base, unix.AT_EMPTY_PATH)
			if err == unix.ENOENT || err == unix.EPERM {
				err = unix.Linkat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(file), at, base, unix.AT_SYMLINK_FOLLOW)
			}
			return err
		})
	})
}

// The guest's user. attributes are the host's, whose namespace any program
// may write in, and so are those of the guest's other namespaces, under
// names of their own there (xattr_unix.go).
const (
	xattrUser    = "user."
	xattrCreate  = unix.XATTR_CREATE
	xattrReplace = unix.XATTR_REPLACE
	noXattr      = unix.ENODATA
)

func fsetxattr(fd int, attr string, value []byte, flags int) error {
	return unix.Fsetxattr(fd, attr, value, flags)
}
