// Package virtiofs gives a guest file systems of the host: directory trees
// that the guest mounts and uses as it uses a disk's, while the host's
// programs go on using the same files.
//
//	home, err := virtiofs.NewDir("/home/me")
//	roomette.Run(ctx, roomette.Config{
//		Shares: []roomette.Share{{Tag: "home", FS: home}},
//		...
//	})
//
// and in the guest
//
//	mount -t virtiofs home /mnt
//
// The device is the standard one, virtio-fs, which Linux has a driver for
// (CONFIG_VIRTIO_FS): the guest's FUSE requests arrive in a virtqueue, and
// this package answers them. It serves a request on the CPU of the guest
// that made it and while that CPU waits, so a request costs no switch to
// another thread and no copy on the way: a read fills the guest's own pages
// from the host's file.
//
// What a share serves is an FS, which names files by their paths. Dir is
// the FS of a directory of the host, and FromFS that of any fs.FS, for a
// guest that only reads: files that the program embeds, an
// archive, a map of files in memory. A program with files of another kind,
// or that wants a share to be more or less than a directory is, implements
// FS, or wraps a Dir and changes what it answers.
//
// Unlike a disk, a share is not the guest's alone, and the guest's kernel
// knows it: it asks the host about a file whenever a program does, unless
// the share has a Timeout for which the answers stay good.
package virtiofs

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strconv"
	"strings"
	"time"

	"github.com/adrianliechti/roomette/internal/virtio"
)

// An FS is a tree of files for a guest. A file's name is its path from the
// root of the tree, with slashes and no leading one, as in io/fs, and the
// root is ".". The server passes only names that are clean and local.
//
// The guest's CPUs call an FS several at a time, and each waits for its
// answer: a method that blocks holds a CPU of the guest.
//
// An error is one that says what happened (fs.ErrNotExist, fs.ErrExist,
// fs.ErrPermission, a syscall.Errno of the host) or an Errno, which is
// Linux's number for it; anything else reaches the guest as EIO.
//
// An FS may have more: extended attributes (XattrFS); Sync() error, which
// has what was written to any of its files reach their storage when a
// guest's program syncs the whole file system (sync(1), syncfs(2)); and
// TempFile(dir string, flags OpenFlags, mode uint32, as Owner) (File, error),
// which makes a regular file without a name in a directory, as O_TMPFILE
// does, and opens it: a File that the guest may give a name later (Link).
// Without TempFile, or where it returns ENOSYS, a guest's program that asks
// for such a file finds that the share has none (EOPNOTSUPP), and makes one
// with a name.
type FS interface {
	// Stat is a file's attributes: the link's, if it is a symbolic link.
	Stat(name string) (Attr, error)
	// ReadDir is the files of a directory, without "." and "..".
	ReadDir(name string) ([]Entry, error)
	// Readlink is the target of a symbolic link.
	Readlink(name string) (string, error)
	// Open opens a regular file that exists. It is for the regular files
	// only: the guest's kernel has the FIFOs, sockets and devices itself.
	Open(name string, flags OpenFlags) (File, error)
	// Create makes a regular file that did not exist, with the permission
	// bits of mode, and opens it.
	Create(name string, flags OpenFlags, mode uint32, as Owner) (File, error)
	// Mkdir makes a directory.
	Mkdir(name string, mode uint32, as Owner) error
	// Mknod makes a file of the type in mode that is not a directory or a
	// symbolic link: a regular file, a FIFO, a socket, or a device with
	// the number rdev.
	Mknod(name string, mode, rdev uint32, as Owner) error
	// Symlink makes a symbolic link to target.
	Symlink(target, name string, as Owner) error
	// Link makes another name for a file that is not a directory.
	Link(name, to string) error
	// Unlink removes a file that is not a directory.
	Unlink(name string) error
	// Rmdir removes a directory that is empty.
	Rmdir(name string) error
	// Rename gives a file another name, in place of whatever has it. With
	// RenameNoReplace it fails if something has it; with RenameExchange
	// the two swap names.
	Rename(name, to string, flags uint32) error
	// SetAttr changes what set names of a file's attributes. file is an
	// open file of it, if the change is through one, and name is empty
	// for a file that was removed while it is open.
	SetAttr(name string, file File, set SetAttr) error
	// StatFS is the file system's size and what is free of it.
	StatFS() (StatFS, error)
}

// A File is an open regular file. ReadAt and WriteAt are called at several
// offsets at once.
//
// The server uses these methods of a File that has them:
//
//   - Stat() (Attr, error) says what the file is like now whatever became
//     of its name: a file that was removed while it is open has attributes
//     still.
//   - Append(p []byte) (int, error) writes where a guest's program opened
//     the file to append: at the end that the file has when it is
//     written, which is not for the guest alone to know. Without it such a
//     write goes where the guest's kernel saw the file end.
//   - Allocate(mode uint32, offset, length int64) error is fallocate(2):
//     storage for a range of the file, which grows to hold it unless mode
//     has AllocKeepSize, or with AllocPunchHole the range's storage freed,
//     or with AllocZeroRange the range zeroed. Without it the guest's C
//     library writes zeros where a program asks for storage.
//   - SeekData(offset int64, whence int) (int64, error) is where data
//     (SeekData) or a hole (SeekHole) begins at offset or after it, as
//     lseek(2) has it for a sparse file. Without it the file is data from
//     start to end.
//   - CopyFrom(src File, srcOffset, offset, n int64) (int64, error)
//     copies up to n bytes of another open file of the FS into this one,
//     as copy_file_range(2) does: the host's own copy, or a clone where the
//     host's file system shares blocks. Without it the server copies with
//     ReadAt and WriteAt, which is still the host's copy: the data does
//     not pass through the guest.
//   - Link(name string) error gives a file of TempFile a name in the FS,
//     as linkat(2) does for one of O_TMPFILE.
//
// A method that the FS cannot do on this host returns ENOSYS: the guest's
// kernel then does without it and does not ask again.
type File interface {
	io.ReaderAt
	io.WriterAt
	io.Closer
	// Sync has the file's data reach its storage.
	Sync() error
}

// OpenFlags is how a guest's program opens a file: Linux's flags, of which
// the access mode and O_TRUNC are what an FS acts on, and O_EXCL for
// TempFile.
type OpenFlags uint32

// The access modes, the flags that an FS acts on, and the one that has the
// server write at the end of the file. Exclusive is O_EXCL, which for
// TempFile is that the file is never to have a name.
const (
	ReadOnly  OpenFlags = 0
	WriteOnly OpenFlags = 1
	ReadWrite OpenFlags = 2
	Exclusive OpenFlags = 0o200
	Truncate  OpenFlags = 0o1000
	Append    OpenFlags = 0o2000
)

// Access is the access mode alone.
func (f OpenFlags) Access() OpenFlags { return f & 3 }

// An XattrFS is an FS whose files have extended attributes: what
// getfattr(1) and setfattr(1) show, and what setcap(8), cp -a, rsync -X and
// tar --xattrs keep. A name is the guest's, with its namespace, as
// user.mime_type or security.capability is, and the guest's kernel checked
// that the program may read or change the attribute. An XattrFS that has
// none on this host returns ENOSYS: the guest's programs then find that
// the share has none (EOPNOTSUPP).
type XattrFS interface {
	FS
	// Xattr is the value of a file's attribute: ENODATA if it has none
	// of the name.
	Xattr(name, attr string) ([]byte, error)
	// Xattrs is the names of a file's attributes.
	Xattrs(name string) ([]string, error)
	// SetXattr gives a file an attribute, or another value of one. With
	// XattrCreate it fails with EEXIST where the file has the attribute
	// already, and with XattrReplace with ENODATA where it does not.
	SetXattr(name, attr string, value []byte, flags int) error
	// RemoveXattr takes an attribute from a file: ENODATA if it has none
	// of the name.
	RemoveXattr(name, attr string) error
}

// The flags of SetXattr, as setxattr(2) has them.
const (
	XattrCreate  = 1
	XattrReplace = 2
)

// The modes of a File's Allocate, as fallocate(2) has them.
const (
	AllocKeepSize  = 0x01
	AllocPunchHole = 0x02
	AllocZeroRange = 0x10
)

// What a File's SeekData looks for, as lseek(2) has it.
const (
	SeekData = 3
	SeekHole = 4
)

// The flags of Rename, as renameat2(2) has them.
const (
	RenameNoReplace = 1 << 0
	RenameExchange  = 1 << 1
)

// The type of a file in a mode, which is Linux's st_mode: the type and
// below it the permission bits, set-user-ID, set-group-ID and sticky.
const (
	ModeType    = 0o170000
	ModeSocket  = 0o140000
	ModeSymlink = 0o120000
	ModeRegular = 0o100000
	ModeBlock   = 0o060000
	ModeDir     = 0o040000
	ModeChar    = 0o020000
	ModeFIFO    = 0o010000
)

// Mode is a Go file mode as Linux's: FileMode's type and its permission,
// setuid, setgid and sticky bits.
func Mode(m fs.FileMode) uint32 {
	mode := uint32(m.Perm())
	switch {
	case m&fs.ModeDir != 0:
		mode |= ModeDir
	case m&fs.ModeSymlink != 0:
		mode |= ModeSymlink
	case m&fs.ModeNamedPipe != 0:
		mode |= ModeFIFO
	case m&fs.ModeSocket != 0:
		mode |= ModeSocket
	case m&fs.ModeDevice != 0 && m&fs.ModeCharDevice != 0:
		mode |= ModeChar
	case m&fs.ModeDevice != 0:
		mode |= ModeBlock
	default:
		mode |= ModeRegular
	}
	if m&fs.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if m&fs.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if m&fs.ModeSticky != 0 {
		mode |= 0o1000
	}
	return mode
}

// An Owner is the user and group of a guest's program: whom a file that it
// makes belongs to.
type Owner struct {
	UID, GID uint32
}

// Attr is what stat(2) says of a file.
type Attr struct {
	// Ino is the file's number, by which programs tell two names of one
	// file from two files. 0 has the server give the name a number.
	Ino uint64
	// Mode is the file's type and permission bits (ModeType).
	Mode uint32
	// Nlink is how many names the file has. 0 is taken for 1.
	Nlink    uint32
	UID, GID uint32
	// Rdev is the device number of a device.
	Rdev uint32
	Size uint64
	// Blocks is the file's storage in units of 512 bytes. 0 is taken for
	// what Size needs.
	Blocks              uint64
	Atime, Mtime, Ctime time.Time
	// Btime is when the file was made, what statx(2) has as its birth,
	// if the FS knows; zero if not.
	Btime time.Time
}

// An Entry is a file in a directory: its name, and its type as the type
// bits of a mode. Ino is as Attr's.
type Entry struct {
	Name string
	Ino  uint64
	Mode uint32
}

// SetAttr is the attributes to change: those that are not nil.
type SetAttr struct {
	// Mode is the permission bits, with set-user-ID, set-group-ID and
	// sticky.
	Mode     *uint32
	UID, GID *uint32
	// Size truncates or extends a regular file.
	Size         *uint64
	Atime, Mtime *time.Time
}

// StatFS is what statfs(2) says of the file system. A zero BlockSize is
// taken for 4096 and a zero NameLength for 255.
type StatFS struct {
	BlockSize        uint32
	Blocks           uint64 // the size, in blocks
	BlocksFree       uint64
	BlocksAvailable  uint64 // free for a user who is not root
	Files, FilesFree uint64
	NameLength       uint32
}

// An Errno is one of Linux's error numbers, which is what a guest's
// program gets.
type Errno uint32

// The errors that a file system has most use for.
const (
	EPERM        Errno = 1
	ENOENT       Errno = 2
	EINTR        Errno = 4
	EIO          Errno = 5
	ENXIO        Errno = 6
	E2BIG        Errno = 7
	EBADF        Errno = 9
	EAGAIN       Errno = 11
	ENOMEM       Errno = 12
	EACCES       Errno = 13
	EBUSY        Errno = 16
	EEXIST       Errno = 17
	EXDEV        Errno = 18
	ENOTDIR      Errno = 20
	EISDIR       Errno = 21
	EINVAL       Errno = 22
	ENFILE       Errno = 23
	EMFILE       Errno = 24
	EFBIG        Errno = 27
	ENOSPC       Errno = 28
	EROFS        Errno = 30
	EMLINK       Errno = 31
	ERANGE       Errno = 34
	ENAMETOOLONG Errno = 36
	ENOSYS       Errno = 38
	ENOTEMPTY    Errno = 39
	ELOOP        Errno = 40
	ENODATA      Errno = 61
	EOPNOTSUPP   Errno = 95
	ESTALE       Errno = 116
	EDQUOT       Errno = 122
)

func (e Errno) Error() string { return "errno " + strconv.Itoa(int(e)) }

// Is has an Errno be what errors.Is looks for in the errors of io/fs.
func (e Errno) Is(target error) bool {
	switch target {
	case fs.ErrNotExist:
		return e == ENOENT
	case fs.ErrExist:
		return e == EEXIST || e == ENOTEMPTY
	case fs.ErrPermission:
		return e == EACCES || e == EPERM
	}
	return false
}

// errno is the number that the guest gets for an error of an FS.
func errno(err error) Errno {
	var e Errno
	switch {
	case err == nil:
		return 0
	case errors.As(err, &e):
		return e
	}
	if e := hostErrno(err); e != 0 {
		return e
	}
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return ENOENT
	case errors.Is(err, fs.ErrExist):
		return EEXIST
	case errors.Is(err, fs.ErrPermission):
		return EACCES
	case errors.Is(err, fs.ErrInvalid):
		return EINVAL
	}
	return EIO
}

// Options are how a share behaves.
type Options struct {
	// Timeout is for how long the guest's kernel takes what the host said
	// of a file (that it is there, its attributes) to hold.
	//
	// With 0 it asks whenever a program names the file, and keeps nothing
	// of a file that no program has open. What the host's programs do to
	// the files shows in the guest at once, and each open of a file reads
	// it from the host again.
	//
	// With more, it asks that often at most, and keeps what it read of a
	// file until the file's time or size say that it changed, and what it
	// read of a directory until the directory's time does. Work on many
	// files is several times faster, and a change by the host's programs
	// shows that much later. A second is what the shares of other virtual
	// machines commonly have.
	//
	// What the guest's own programs change, the guest knows either way.
	Timeout time.Duration
}

// A Device is a share as a virtio-fs device.
type Device struct {
	dev device
}

// New returns the device for a share: fs under the tag that the guest
// mounts it by, which is at most 36 bytes.
func New(tag string, fs FS, o Options) (*Device, error) {
	if tag == "" || len(tag) > 36 {
		return nil, fmt.Errorf("virtiofs: the tag %q: it has 1 to 36 bytes", tag)
	}
	if strings.IndexByte(tag, 0) >= 0 {
		return nil, fmt.Errorf("virtiofs: the tag %q has a zero byte", tag)
	}
	if fs == nil {
		return nil, fmt.Errorf("virtiofs: the share %q has no file system", tag)
	}
	d := &Device{}
	d.dev.init(tag, fs, o)
	return d, nil
}

// Virtio is the device as the guest's virtio bus takes it. It is for
// Roomette itself.
func (d *Device) Virtio() virtio.Device { return &d.dev }
