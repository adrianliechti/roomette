package virtiofs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// A Dir is a directory of the host as an FS: the guest has the files below
// it, with the rights of the program that runs the guest and with no way
// out of the directory, whatever links there are in it.
//
// The files are the host's and what the host's file system can hold of them
// is in it: their data, names, times and, where the host has them, their
// permission bits and links. What it cannot hold, a Dir keeps for as long
// as it is in use, by the file's name:
//
//   - A file's owner. The files belong to Owner, except those that a
//     program of the guest made as another user, or gave to another with
//     chown.
//   - FIFOs, sockets and devices that programs of the guest make. The host
//     has an empty file for each until Close, and the guest's kernel does
//     the rest, as it does for those of a disk.
//
// A FIFO, socket or device that the host has in the directory is one for
// the guest too, and the guest's: nothing connects a program of the guest
// to one of the host through it.
//
// The extended attributes of regular files and directories are the host's
// on Linux and macOS (XattrFS). A guest's user.mime_type is the host's
// user.mime_type on Linux and its mime_type on macOS, which has no
// namespaces: what macOS keeps of a file, such as com.apple.quarantine, the
// guest sees as user.com.apple.quarantine. The guest's security. and
// trusted. attributes, such as the capabilities that setcap gives a
// program, are the host's user.roomette.security.capability (on macOS
// roomette.security.capability): the host keeps them for the guest
// without privileges, and a program of the guest cannot set them as user.
// attributes. POSIX ACLs are not kept, and Windows has no attributes for
// the guest.
//
// A file's birth, when it was made, is the host's where the host's file
// system keeps it. A file without a name (TempFile) a Dir makes where the
// host can: on Linux, which has O_TMPFILE.
//
// One Dir can be the FS of several shares, of one guest or of several at
// once, which then agree on what it keeps. For a guest that is not to change
// the files, see ReadOnlyFS.
//
// Owner is for before the guest runs.
type Dir struct {
	// Owner is the user and group of the guest that the files belong to.
	Owner Owner

	root *os.Root
	// marks is what the guest gave files that the host's cannot hold.
	mu    sync.RWMutex
	marks map[string]mark
}

// A mark is the owner of a file that is not the Dir's Owner's, and the type
// and device number of a file that the host has an empty file for.
type mark struct {
	owned bool
	owner Owner
	typ   uint32
	rdev  uint32
}

// NewDir returns the FS of a directory of the host. Close it after the
// guest.
func NewDir(path string) (*Dir, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return nil, err
	}
	return &Dir{root: root}, nil
}

// Close lets go of the directory, and takes from it the empty files that
// stood for the guest's FIFOs, sockets and devices: without the guest they
// are nothing, and a guest that comes after would find plain files.
func (d *Dir) Close() error {
	d.mu.Lock()
	for name, m := range d.marks {
		if m.typ == 0 {
			continue
		}
		// Not what the host put under the name since.
		if fi, err := d.root.Lstat(name); err == nil && fi.Mode().IsRegular() && fi.Size() == 0 {
			d.root.Remove(name)
		}
	}
	d.marks = nil
	d.mu.Unlock()
	return d.root.Close()
}

// fileMode is the permission bits of a Linux mode as Go's.
func fileMode(mode uint32) fs.FileMode {
	m := fs.FileMode(mode & 0o777)
	if mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// attr is a file's attributes: the host's, and the file's mark.
func (d *Dir) attr(name string, fi fs.FileInfo) Attr {
	a := Attr{
		Mode:  Mode(fi.Mode()),
		Size:  uint64(fi.Size()),
		Mtime: fi.ModTime(),
		UID:   d.Owner.UID,
		GID:   d.Owner.GID,
	}
	hostAttr(fi, &a)
	if a.Atime.IsZero() {
		a.Atime = a.Mtime
	}
	if a.Ctime.IsZero() {
		a.Ctime = a.Mtime
	}
	if m, ok := d.mark(name); ok {
		if m.owned {
			a.UID, a.GID = m.owner.UID, m.owner.GID
		}
		if m.typ != 0 && a.Mode&ModeType == ModeRegular {
			a.Mode = m.typ | a.Mode&^ModeType
			a.Rdev, a.Size, a.Blocks = m.rdev, 0, 0
		}
	}
	return a
}

func (d *Dir) mark(name string) (mark, bool) {
	d.mu.RLock()
	m, ok := d.marks[name]
	d.mu.RUnlock()
	return m, ok
}

// setMark changes a file's mark, which is there only while it says
// something.
func (d *Dir) setMark(name string, change func(m *mark)) {
	d.mu.Lock()
	defer d.mu.Unlock()
	m := d.marks[name]
	change(&m)
	if !m.owned || m.owner == d.Owner {
		m.owned, m.owner = false, Owner{}
	}
	if m == (mark{}) {
		delete(d.marks, name)
		return
	}
	if d.marks == nil {
		d.marks = map[string]mark{}
	}
	d.marks[name] = m
}

// Owners returns the owners of the files that are not Owner's, by the
// files' names: what programs of the guest made as another user or gave
// away. A program that wants them to outlast the Dir keeps them, and gives
// them to the next one with SetOwner.
func (d *Dir) Owners() map[string]Owner {
	d.mu.RLock()
	defer d.mu.RUnlock()
	owners := map[string]Owner{}
	for name, m := range d.marks {
		if m.owned {
			owners[name] = m.owner
		}
	}
	return owners
}

// SetOwner gives a file an owner, as chown in the guest does. The host's
// file stays whose it is.
func (d *Dir) SetOwner(name string, owner Owner) {
	d.setMark(name, func(m *mark) { m.owned, m.owner = true, owner })
}

// made is for a file that a program of the guest made: it is that user's.
// typ and rdev are those of a FIFO, socket or device. The file's mode is
// the guest's, which its kernel has masked already: whoever makes the file
// sets it once more, because the host made the file with less, by this
// process's own mask and without the bits above the permissions.
func (d *Dir) made(name string, as Owner, typ, rdev uint32) {
	d.setMark(name, func(m *mark) { *m = mark{owned: true, owner: as, typ: typ, rdev: rdev} })
}

// moveMarks has the marks follow a rename: the file's, and those of the
// files below it if it is a directory.
func (d *Dir) moveMarks(name, to string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.marks) == 0 {
		return
	}
	moved := map[string]mark{}
	for k, m := range d.marks {
		switch {
		case k == name:
			moved[to] = m
		case strings.HasPrefix(k, name+"/"):
			moved[to+k[len(name):]] = m
		case k == to || strings.HasPrefix(k, to+"/"):
			// What the rename replaced.
		default:
			continue
		}
		delete(d.marks, k)
	}
	for k, m := range moved {
		d.marks[k] = m
	}
}

func (d *Dir) Stat(name string) (Attr, error) {
	if badName(name) {
		return Attr{}, ENOENT
	}
	fi, err := d.root.Lstat(name)
	if err != nil {
		return Attr{}, err
	}
	return d.attr(name, fi), nil
}

func (d *Dir) ReadDir(name string) ([]Entry, error) {
	if badName(name) {
		return nil, ENOENT
	}
	f, err := d.root.OpenFile(name, os.O_RDONLY|openDirectory, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	list, err := f.ReadDir(-1)
	if err != nil && len(list) == 0 {
		return nil, err
	}
	d.mu.RLock()
	marked := len(d.marks) != 0
	d.mu.RUnlock()
	entries := make([]Entry, 0, len(list))
	for _, e := range list {
		entry := Entry{Name: e.Name(), Mode: Mode(e.Type()) & ModeType}
		if e.Type()&fs.ModeIrregular != 0 {
			// Neither a file nor a directory nor a link: on Windows a
			// junction, of which a user's profile has some that nobody
			// may look at. What the host says nothing of is not listed.
			if _, err := d.root.Lstat(join(name, entry.Name)); err != nil {
				continue
			}
		}
		if marked && entry.Mode == ModeRegular {
			if m, ok := d.mark(join(name, entry.Name)); ok && m.typ != 0 {
				entry.Mode = m.typ
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (d *Dir) Readlink(name string) (string, error) {
	if badName(name) {
		return "", ENOENT
	}
	target, err := d.root.Readlink(name)
	return filepath.ToSlash(target), err
}

// hostFlags is how the host opens a file that the guest opens with flags.
func hostFlags(flags OpenFlags) int {
	host := os.O_RDONLY
	switch flags.Access() {
	case WriteOnly:
		host = os.O_WRONLY
	case ReadWrite:
		host = os.O_RDWR
	}
	if flags&Truncate != 0 {
		host |= os.O_TRUNC
	}
	// Whatever the host has under the name, opening it does not wait.
	return host | openNoWait
}

func (d *Dir) Open(name string, flags OpenFlags) (File, error) {
	if badName(name) {
		return nil, ENOENT
	}
	f, err := d.root.OpenFile(name, hostFlags(flags), 0)
	if err != nil {
		return nil, err
	}
	// The guest's kernel opens only what it takes for a regular file. If
	// the host has something else there now, the kernel has to look again.
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, ESTALE
	}
	return d.opened(name, f, flags), nil
}

// opened is the open file f of a name, as the guest opened it. For a
// program that appends, the file is opened once more, to append: the host
// then puts each write at the file's end as it is at that moment, also when
// its own programs append to the file.
func (d *Dir) opened(name string, f *os.File, flags OpenFlags) *dirFile {
	file := &dirFile{f: f, d: d, flags: flags}
	if flags&Append == 0 || flags.Access() == ReadOnly {
		return file
	}
	end, err := d.root.OpenFile(name, os.O_WRONLY|os.O_APPEND|openNoWait, 0)
	if err != nil {
		return file
	}
	// The name may be another file's by now.
	a, err1 := f.Stat()
	b, err2 := end.Stat()
	if err1 != nil || err2 != nil || !os.SameFile(a, b) {
		end.Close()
		return file
	}
	file.end = end
	return file
}

// goodNames refuses a name that no file of the host can have.
func goodNames(names ...string) error {
	for _, name := range names {
		if badName(name) {
			return EINVAL
		}
	}
	return nil
}

func (d *Dir) Create(name string, flags OpenFlags, mode uint32, as Owner) (File, error) {
	if err := goodNames(name); err != nil {
		return nil, err
	}
	f, err := d.root.OpenFile(name, hostFlags(flags)|os.O_CREATE|os.O_EXCL, fileMode(mode).Perm())
	if err != nil {
		return nil, err
	}
	f.Chmod(fileMode(mode))
	d.made(name, as, 0, 0)
	return d.opened(name, f, flags), nil
}

// TempFile makes a regular file without a name in a directory, as O_TMPFILE
// does, which the guest may give a name later (the File's Link). It returns
// ENOSYS on hosts other than Linux, and EOPNOTSUPP for a directory whose
// file system has no such files.
func (d *Dir) TempFile(dir string, flags OpenFlags, mode uint32, as Owner) (File, error) {
	if badName(dir) {
		return nil, ENOENT
	}
	f, err := hostTempFile(d.root, dir, flags, fileMode(mode).Perm())
	if err != nil {
		return nil, err
	}
	f.Chmod(fileMode(mode))
	file := &dirFile{f: f, d: d, flags: flags}
	file.owner.Store(&as)
	return file, nil
}

// birth is when the file of a name was made, where the host keeps it and
// Stat did not say.
func (d *Dir) birth(name string) time.Time {
	if badName(name) {
		return time.Time{}
	}
	return hostBirthOf(d.root, name)
}

func (d *Dir) Mkdir(name string, mode uint32, as Owner) error {
	if err := goodNames(name); err != nil {
		return err
	}
	if err := d.root.Mkdir(name, fileMode(mode).Perm()); err != nil {
		return err
	}
	d.root.Chmod(name, fileMode(mode))
	d.made(name, as, 0, 0)
	return nil
}

func (d *Dir) Mknod(name string, mode, rdev uint32, as Owner) error {
	if err := goodNames(name); err != nil {
		return err
	}
	f, err := d.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode(mode).Perm())
	if err != nil {
		return err
	}
	f.Chmod(fileMode(mode))
	f.Close()
	typ := mode & ModeType
	if typ == ModeRegular {
		typ, rdev = 0, 0
	}
	d.made(name, as, typ, rdev)
	return nil
}

func (d *Dir) Symlink(target, name string, as Owner) error {
	if err := goodNames(name); err != nil {
		return err
	}
	if err := d.root.Symlink(filepath.FromSlash(target), name); err != nil {
		return err
	}
	d.made(name, as, 0, 0)
	return nil
}

func (d *Dir) Link(name, to string) error {
	if err := goodNames(name, to); err != nil {
		return err
	}
	if err := d.root.Link(name, to); err != nil {
		return err
	}
	m, _ := d.mark(name)
	d.setMark(to, func(n *mark) { *n = m })
	return nil
}

func (d *Dir) Unlink(name string) error {
	if err := goodNames(name); err != nil {
		return err
	}
	if err := d.root.Remove(name); err != nil {
		return err
	}
	d.setMark(name, func(m *mark) { *m = mark{} })
	return nil
}

func (d *Dir) Rmdir(name string) error { return d.Unlink(name) }

func (d *Dir) Rename(name, to string, flags uint32) error {
	if err := goodNames(name, to); err != nil {
		return err
	}
	if flags&^RenameNoReplace != 0 {
		// To swap two names at once takes a system call that not every
		// host has; a program that asks for it has another way.
		return EINVAL
	}
	if flags&RenameNoReplace != 0 {
		// Looked at and then renamed: a file that a program of the host
		// makes in between is replaced. To rename without replacing takes
		// a system call of its own on every host, and none through a Root.
		if _, err := d.root.Lstat(to); err == nil {
			return EEXIST
		}
	}
	if err := d.root.Rename(name, to); err != nil {
		return err
	}
	d.moveMarks(name, to)
	return nil
}

func (d *Dir) SetAttr(name string, file File, set SetAttr) error {
	if set.Size != nil {
		var err error
		if f, ok := file.(interface{ Truncate(int64) error }); ok {
			err = f.Truncate(int64(*set.Size))
		} else if name != "" {
			err = d.truncate(name, int64(*set.Size))
		}
		if err != nil {
			return err
		}
	}
	if name == "" {
		// A file without a name has what its open file has, and one of
		// TempFile its owner until it gets a name.
		if f, ok := file.(*dirFile); ok && (set.UID != nil || set.GID != nil) {
			if owner := f.owner.Load(); owner != nil {
				o := *owner
				if set.UID != nil {
					o.UID = *set.UID
				}
				if set.GID != nil {
					o.GID = *set.GID
				}
				f.owner.Store(&o)
			}
		}
		if f, ok := file.(interface{ Chmod(fs.FileMode) error }); ok && set.Mode != nil {
			return f.Chmod(fileMode(*set.Mode))
		}
		return nil
	}
	if badName(name) {
		return EINVAL
	}
	if set.Mode != nil || set.Atime != nil || set.Mtime != nil {
		// A link's own mode and times are not the host's to change by
		// its name: the change would be to the file that it leads to.
		fi, err := d.root.Lstat(name)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			if set.Mode != nil {
				if err := d.root.Chmod(name, fileMode(*set.Mode)); err != nil {
					return err
				}
			}
			var atime, mtime time.Time
			if set.Atime != nil {
				atime = *set.Atime
			}
			if set.Mtime != nil {
				mtime = *set.Mtime
			}
			if set.Atime != nil || set.Mtime != nil {
				if err := d.root.Chtimes(name, atime, mtime); err != nil {
					return err
				}
			}
		}
	}
	if set.UID != nil || set.GID != nil {
		d.setMark(name, func(m *mark) {
			if !m.owned {
				m.owned, m.owner = true, d.Owner
			}
			if set.UID != nil {
				m.owner.UID = *set.UID
			}
			if set.GID != nil {
				m.owner.GID = *set.GID
			}
		})
	}
	return nil
}

func (d *Dir) truncate(name string, size int64) error {
	f, err := d.root.OpenFile(name, os.O_WRONLY|openNoWait, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Truncate(size)
}

func (d *Dir) StatFS() (StatFS, error) { return hostStatFS(d.root.Name()) }

// Sync syncs the host's file system that has the directory, or on macOS
// all of them.
func (d *Dir) Sync() error { return hostSync(d.root) }

// A dirFile is an open file of a Dir. end is the same file opened to
// append, for a guest's program that does (opened), and owner the owner of
// a file of TempFile, which has no name for a mark.
type dirFile struct {
	f, end *os.File
	d      *Dir
	flags  OpenFlags
	owner  atomic.Pointer[Owner]
}

func (f *dirFile) ReadAt(p []byte, offset int64) (int, error) { return f.f.ReadAt(p, offset) }

func (f *dirFile) WriteAt(p []byte, offset int64) (int, error) { return f.f.WriteAt(p, offset) }

// Append writes p at the file's end, wherever the host has it by now.
func (f *dirFile) Append(p []byte) (int, error) {
	if f.end != nil {
		return f.end.Write(p)
	}
	// Without the second open file: where the file ends at this moment,
	// which a program of the host may change before the write.
	fi, err := f.f.Stat()
	if err != nil {
		return 0, err
	}
	return f.f.WriteAt(p, fi.Size())
}

func (f *dirFile) Close() error {
	if f.end != nil {
		f.end.Close()
	}
	return f.f.Close()
}

// Sync is for the files that were written through this open file: a host
// does not sync one that was opened to read, or has no need to.
func (f *dirFile) Sync() error {
	if f.flags.Access() == ReadOnly {
		return nil
	}
	return f.f.Sync()
}

// Stat is what the open file says of itself, which is what there is to say
// of a file that has no name.
func (f *dirFile) Stat() (Attr, error) {
	fi, err := f.f.Stat()
	if err != nil {
		return Attr{}, err
	}
	a := f.d.attr("", fi)
	if owner := f.owner.Load(); owner != nil {
		a.UID, a.GID = owner.UID, owner.GID
	}
	if a.Btime.IsZero() {
		a.Btime = hostBirth(f.f)
	}
	return a, nil
}

// Link gives a file of TempFile a name, which is then the guest's that
// made the file.
func (f *dirFile) Link(name string) error {
	if err := goodNames(name); err != nil {
		return err
	}
	if err := hostLink(f.f, f.d.root, name); err != nil {
		return err
	}
	if owner := f.owner.Load(); owner != nil {
		f.d.made(name, *owner, 0, 0)
	}
	return nil
}

func (f *dirFile) Truncate(size int64) error { return f.f.Truncate(size) }

func (f *dirFile) Chmod(mode fs.FileMode) error { return f.f.Chmod(mode) }

func (f *dirFile) Allocate(mode uint32, offset, length int64) error {
	return hostAllocate(f.f, mode, offset, length)
}

func (f *dirFile) SeekData(offset int64, whence int) (int64, error) {
	return hostSeekData(f.f, offset, whence)
}

// CopyFrom copies between two files of the host in the host's kernel, where
// it can.
func (f *dirFile) CopyFrom(src File, srcOffset, offset, n int64) (int64, error) {
	if s, ok := src.(*dirFile); ok {
		if done, ok, err := hostCopy(f.f, s.f, offset, srcOffset, n); ok {
			return done, err
		}
	}
	return copyRange(f, src, offset, srcOffset, n)
}
