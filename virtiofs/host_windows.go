package virtiofs

import (
	"io/fs"
	"os"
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

// hostTakesSetID: the modes are the Dir's own to keep here, and a write
// takes nothing of them (Dir.setID).
const hostTakesSetID = false

// holdDirs: the server names files by the directories that it holds
// (at.go). Not on Windows, which renames no directory that has something
// open below it: the host's renames, and the guest's, would fail.
const holdDirs = false

// badName says whether the host has no file of a name: Windows takes these
// characters for something else than part of a name, a backslash for one
// that parts two names.
func badName(name string) bool { return strings.ContainsAny(name, "\\:*?\"<>|") }

// hostAttr adds what the host says of a file beyond what Go's FileInfo
// has, and its mode. Windows keeps of a file's mode whether it may be
// written; the rest is the guest's mode that the host keeps (k), or for a
// file without one 644 and for a directory 755, as a umask of 022 leaves
// them. A file that may not be written has no write bits, whatever the
// guest said, and a directory has them, which Windows lets be written into
// read-only or not. A link has every bit, as on Linux.
func hostAttr(fi fs.FileInfo, a *Attr, k keep) {
	switch t := a.Mode & ModeType; {
	case t == ModeSymlink:
		a.Mode = t | 0o777
	case k.has&keepMode != 0 && (k.mode&ModeType == ModeDir) == (t == ModeDir):
		a.Mode = t | k.mode&0o7777
	case t == ModeDir:
		a.Mode = t | 0o755
	default:
		a.Mode = t | 0o644
	}
	if t := a.Mode & ModeType; t != ModeDir && t != ModeSymlink && fi.Mode()&0o200 == 0 {
		a.Mode &^= 0o222
	}
	if st, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok {
		// Windows has no time of the last change to a file's attributes
		// here: the change of its data stands for it (Attr).
		a.Atime = time.Unix(0, st.LastAccessTime.Nanoseconds())
		a.Btime = time.Unix(0, st.CreationTime.Nanoseconds())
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

// On Windows the guest does without these. Windows has them in forms of its
// own (FileAllocationInfo, FSCTL_QUERY_ALLOCATED_RANGES, block cloning on
// ReFS), which a share does not use, and syncs a volume only for an
// administrator.
func hostAllocate(*os.File, uint32, int64, int64) error          { return ENOSYS }
func hostSeekData(*os.File, int64, int) (int64, error)           { return 0, ENOSYS }
func hostCopy(_, _ *os.File, _, _, _ int64) (int64, bool, error) { return 0, false, nil }
func hostSync(*os.Root) error                                    { return ENOSYS }

// Windows says when a file was made in what Lstat has (hostAttr).
func hostBirth(*os.File) time.Time           { return time.Time{} }
func hostBirthOf(*os.Root, string) time.Time { return time.Time{} }

// Windows has no files without a name that a program can name later.
func hostTempFile(*os.Root, string, OpenFlags, fs.FileMode) (*os.File, error) { return nil, ENOSYS }
func hostLink(*os.File, *os.Root, string) error                               { return ENOSYS }
