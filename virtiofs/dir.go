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
// is in it: their data, names, times, permission bits and links. What it
// cannot hold, a Dir keeps for as long as it is in use, by the file's name:
//
//   - A file's owner. The files belong to Owner, except those that a
//     program of the guest made as another user, or gave to another with
//     chown. On Windows, NTFS holds the owner, in the extended attributes
//     that WSL keeps it in.
//   - On Windows, a file's mode where the file system has no extended
//     attributes, such as FAT. NTFS holds it with the owner, and Windows
//     holds of it, as of every file, whether the file may be written. A
//     file without a mode of the guest's has 644, or 444 if it may not be
//     written, and a directory 755.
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
	// setIDs says that a file of the directory had set-user-ID or
	// set-group-ID when the guest last heard of it (setID).
	setIDs atomic.Bool
}

// A mark is what the host does not keep of a file: an owner that is not
// the Dir's Owner, a mode (permission bits, set-user-ID, set-group-ID and
// sticky), and the type and device number of a file that the host has an
// empty file for.
type mark struct {
	owned bool
	owner Owner
	moded bool
	mode  uint32
	typ   uint32
	rdev  uint32
}

// A keep is what the host keeps of a file for the guest where it has no
// place of its own for it: on Windows the owner and mode (keep_windows.go).
// has says which of them there are. The mode has the type of the host's
// file.
type keep struct {
	has      uint8
	uid, gid uint32
	mode     uint32
}

const (
	keepUID = 1 << iota
	keepGID
	keepMode
	keepOwner = keepUID | keepGID
)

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

// attr is a file's attributes: the host's, what the host keeps for the
// guest (k), and the file's mark.
func (d *Dir) attr(name string, fi fs.FileInfo, k keep) Attr {
	a := Attr{
		Mode:  Mode(fi.Mode()),
		Size:  uint64(fi.Size()),
		Mtime: fi.ModTime(),
		UID:   d.Owner.UID,
		GID:   d.Owner.GID,
	}
	hostAttr(fi, &a, k)
	// A link has every bit, as on Linux: macOS keeps the mode that the
	// umask of whoever made the link gave it.
	if a.Mode&ModeType == ModeSymlink {
		a.Mode = ModeSymlink | 0o777
	}
	if k.has&keepUID != 0 {
		a.UID = k.uid
	}
	if k.has&keepGID != 0 {
		a.GID = k.gid
	}
	if a.Atime.IsZero() {
		a.Atime = a.Mtime
	}
	if a.Ctime.IsZero() {
		a.Ctime = a.Mtime
	}
	if hostTakesSetID && a.Mode&0o6000 != 0 && a.Mode&ModeType == ModeRegular && !d.setIDs.Load() {
		d.setIDs.Store(true)
	}
	if m, ok := d.mark(name); ok {
		if m.owned {
			a.UID, a.GID = m.owner.UID, m.owner.GID
		}
		if m.moded && a.Mode&ModeType != ModeSymlink {
			a.Mode = a.Mode&ModeType | m.mode
		}
		if m.typ != 0 && a.Mode&ModeType == ModeRegular {
			a.Mode = m.typ | a.Mode&^ModeType
			a.Rdev, a.Size, a.Blocks = m.rdev, 0, 0
		}
	}
	return a
}

// setID is the mode of a regular file that has set-user-ID or
// set-group-ID, and 0 of any other, before this process writes or truncates
// the file: the host takes the two from a file that a process without
// privileges changes, whoever changes it in the guest. Which of the guest's
// programs loses them is for the guest's kernel to say, and it has the
// server take them where one does (request.kill): what the host took
// besides, the file gets back afterwards (kept). A guest hears of a file's
// mode before it changes the file, so a Dir that has reported no such file
// has none to look for.
func (d *Dir) setID(stat func() (fs.FileInfo, error)) fs.FileMode {
	if !hostTakesSetID || !d.setIDs.Load() {
		return 0
	}
	fi, err := stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Mode()&(fs.ModeSetuid|fs.ModeSetgid) == 0 {
		return 0
	}
	return fi.Mode()
}

// kept gives an open file the mode back that setID found before a change,
// if the change took of it.
func kept(f *os.File, mode fs.FileMode) {
	if mode == 0 {
		return
	}
	if fi, err := f.Stat(); err == nil && fi.Mode() != mode {
		f.Chmod(mode)
	}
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
	if !m.moded {
		m.mode = 0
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

// Owners returns the owners of the files that are not Owner's and that the
// host does not keep, by the files' names: what programs of the guest made
// as another user or gave away. A program that wants them to outlast the
// Dir keeps them, and gives them to the next one with SetOwner. On Windows,
// NTFS keeps them all.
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
	d.keep(top(name), nil, keep{has: keepOwner, uid: owner.UID, gid: owner.GID})
}

// keep has the host keep what k has of a file where it can, and the file's
// mark the rest. f is the file open, if it is, else nil.
func (d *Dir) keep(a at, f *os.File, k keep) {
	kept := d.hostKeep(a, f, k)
	if a.path != "" {
		d.setMark(a.path, func(m *mark) { m.rest(k, kept) })
	}
}

// hostKeep has the host keep what k has of a file, and says what it kept.
func (d *Dir) hostKeep(a at, f *os.File, k keep) uint8 {
	if f != nil {
		return hostKeepOpen(f, k)
	}
	r, name := d.in(a)
	return hostKeep(r, name, k)
}

// rest has a mark what the host did not keep of k.
func (m *mark) rest(k keep, kept uint8) {
	if k.has&keepOwner != 0 {
		m.owned, m.owner = kept&keepOwner != keepOwner, Owner{UID: k.uid, GID: k.gid}
	}
	if k.has&keepMode != 0 {
		m.moded, m.mode = kept&keepMode == 0, k.mode&0o7777
	}
}

// made is for a file that a program of the guest made: it is that user's.
// f is the file, if it is open. mode, with the type of the host's file, is
// the guest's, which its kernel has masked already: whoever makes the file
// sets it once more, because the host made the file with less, by this
// process's own mask and without the bits above the permissions. A link
// has no mode (0). typ and rdev are those of a FIFO, socket or device.
func (d *Dir) made(a at, f *os.File, as Owner, mode, typ, rdev uint32) {
	k := keep{has: keepOwner, uid: as.UID, gid: as.GID, mode: mode}
	if mode != 0 {
		k.has |= keepMode
	}
	kept := d.hostKeep(a, f, k)
	d.setMark(a.path, func(m *mark) {
		*m = mark{typ: typ, rdev: rdev}
		m.rest(k, kept)
	})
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

// in is the directory that names a file, and the file's path below it.
func (d *Dir) in(a at) (*os.Root, string) {
	if a.dir != nil {
		return a.dir, a.name
	}
	return d.root, a.name
}

// hold opens a directory for the server to name the files in it by, and
// says what it is: the directory that is held, whatever is under the name
// by now.
func (d *Dir) hold(a at) (*os.Root, Attr, error) {
	if badName(a.path) {
		return nil, Attr{}, ENOENT
	}
	r, name := d.in(a)
	dir, err := r.OpenRoot(name)
	if err != nil {
		return nil, Attr{}, err
	}
	fi, err := dir.Lstat(".")
	if err != nil {
		dir.Close()
		return nil, Attr{}, err
	}
	return dir, d.attr(a.path, fi, hostKept(r, name)), nil
}

func (d *Dir) Stat(name string) (Attr, error) { return d.statAt(top(name)) }

func (d *Dir) statAt(a at) (Attr, error) {
	if badName(a.path) {
		return Attr{}, ENOENT
	}
	r, name := d.in(a)
	fi, k, err := hostLstat(r, name)
	if err != nil {
		return Attr{}, err
	}
	return d.attr(a.path, fi, k), nil
}

func (d *Dir) ReadDir(name string) ([]Entry, error) { return d.readDirAt(top(name)) }

func (d *Dir) readDirAt(a at) ([]Entry, error) {
	if badName(a.path) {
		return nil, ENOENT
	}
	r, rel := d.in(a)
	f, err := r.OpenFile(rel, os.O_RDONLY|openDirectory, 0)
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
			if _, err := r.Lstat(join(rel, entry.Name)); err != nil {
				continue
			}
		}
		if marked && entry.Mode == ModeRegular {
			if m, ok := d.mark(join(a.path, entry.Name)); ok && m.typ != 0 {
				entry.Mode = m.typ
			}
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (d *Dir) Readlink(name string) (string, error) { return d.readlinkAt(top(name)) }

func (d *Dir) readlinkAt(a at) (string, error) {
	if badName(a.path) {
		return "", ENOENT
	}
	r, name := d.in(a)
	target, err := r.Readlink(name)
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

func (d *Dir) Open(name string, flags OpenFlags) (File, error) { return d.openAt(top(name), flags) }

func (d *Dir) openAt(a at, flags OpenFlags) (File, error) {
	if badName(a.path) {
		return nil, ENOENT
	}
	r, name := d.in(a)
	var mode fs.FileMode
	if flags&Truncate != 0 {
		mode = d.setID(func() (fs.FileInfo, error) { return r.Lstat(name) })
	}
	f, err := r.OpenFile(name, hostFlags(flags), 0)
	if err != nil {
		return nil, err
	}
	// The guest's kernel opens only what it takes for a regular file. If
	// the host has something else there now, the kernel has to look again.
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		f.Close()
		return nil, ESTALE
	}
	kept(f, mode)
	return d.opened(a, f, flags), nil
}

// opened is the open file f of a name, as the guest opened it. For a
// program that appends, the file is opened once more, to append: the host
// then puts each write at the file's end as it is at that moment, also when
// its own programs append to the file.
func (d *Dir) opened(a at, f *os.File, flags OpenFlags) *dirFile {
	file := &dirFile{f: f, d: d, flags: flags}
	if flags&Append == 0 || flags.Access() == ReadOnly {
		return file
	}
	r, name := d.in(a)
	end, err := r.OpenFile(name, os.O_WRONLY|os.O_APPEND|openNoWait, 0)
	if err != nil {
		return file
	}
	// The name may be another file's by now.
	fa, err1 := f.Stat()
	fb, err2 := end.Stat()
	if err1 != nil || err2 != nil || !os.SameFile(fa, fb) {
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
	return d.createAt(top(name), flags, mode, as)
}

func (d *Dir) createAt(a at, flags OpenFlags, mode uint32, as Owner) (File, error) {
	if err := goodNames(a.path); err != nil {
		return nil, err
	}
	r, name := d.in(a)
	f, err := r.OpenFile(name, hostFlags(flags)|os.O_CREATE|os.O_EXCL, fileMode(mode).Perm())
	if err != nil {
		return nil, err
	}
	f.Chmod(fileMode(mode))
	d.made(a, f, as, ModeRegular|mode&0o7777, 0, 0)
	return d.opened(a, f, flags), nil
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
func (d *Dir) birth(name string) time.Time { return d.birthAt(top(name)) }

func (d *Dir) birthAt(a at) time.Time {
	if badName(a.path) {
		return time.Time{}
	}
	r, name := d.in(a)
	return hostBirthOf(r, name)
}

func (d *Dir) Mkdir(name string, mode uint32, as Owner) error {
	return d.mkdirAt(top(name), mode, as)
}

func (d *Dir) mkdirAt(a at, mode uint32, as Owner) error {
	if err := goodNames(a.path); err != nil {
		return err
	}
	r, name := d.in(a)
	if err := r.Mkdir(name, fileMode(mode).Perm()); err != nil {
		return err
	}
	r.Chmod(name, fileMode(mode))
	d.made(a, nil, as, ModeDir|mode&0o7777, 0, 0)
	return nil
}

func (d *Dir) Mknod(name string, mode, rdev uint32, as Owner) error {
	return d.mknodAt(top(name), mode, rdev, as)
}

func (d *Dir) mknodAt(a at, mode, rdev uint32, as Owner) error {
	if err := goodNames(a.path); err != nil {
		return err
	}
	r, name := d.in(a)
	f, err := r.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, fileMode(mode).Perm())
	if err != nil {
		return err
	}
	f.Chmod(fileMode(mode))
	typ := mode & ModeType
	if typ == ModeRegular {
		typ, rdev = 0, 0
	}
	d.made(a, f, as, ModeRegular|mode&0o7777, typ, rdev)
	f.Close()
	return nil
}

func (d *Dir) Symlink(target, name string, as Owner) error {
	return d.symlinkAt(target, top(name), as)
}

func (d *Dir) symlinkAt(target string, a at, as Owner) error {
	if err := goodNames(a.path); err != nil {
		return err
	}
	r, name := d.in(a)
	if err := hostSymlink(r, filepath.FromSlash(target), name); err != nil {
		return err
	}
	d.made(a, nil, as, 0, 0, 0)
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

func (d *Dir) Unlink(name string) error { return d.unlinkAt(top(name)) }

func (d *Dir) unlinkAt(a at) error {
	if err := goodNames(a.path); err != nil {
		return err
	}
	r, name := d.in(a)
	if err := r.Remove(name); err != nil {
		return err
	}
	d.setMark(a.path, func(m *mark) { *m = mark{} })
	return nil
}

func (d *Dir) Rmdir(name string) error { return d.unlinkAt(top(name)) }
func (d *Dir) rmdirAt(a at) error      { return d.unlinkAt(a) }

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
	return d.setAttrAt(top(name), file, set)
}

func (d *Dir) setAttrAt(a at, file File, set SetAttr) error {
	r, name := d.in(a)
	if set.Size != nil {
		var err error
		if f, ok := file.(interface{ Truncate(int64) error }); ok {
			err = f.Truncate(int64(*set.Size))
		} else if a.path != "" {
			err = d.truncate(r, name, int64(*set.Size))
		}
		if err != nil {
			return err
		}
	}
	if a.path == "" {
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
	if badName(a.path) {
		return EINVAL
	}
	if set.Mode != nil || set.Atime != nil || set.Mtime != nil {
		// A link's own mode and times are not the host's to change by
		// its name: the change would be to the file that it leads to.
		fi, err := r.Lstat(name)
		if err != nil {
			return err
		}
		if fi.Mode()&fs.ModeSymlink == 0 {
			if set.Mode != nil {
				if err := r.Chmod(name, fileMode(*set.Mode)); err != nil {
					return err
				}
				d.keep(a, nil, keep{has: keepMode, mode: Mode(fi.Mode())&ModeType | *set.Mode&0o7777})
			}
			var atime, mtime time.Time
			if set.Atime != nil {
				atime = *set.Atime
			}
			if set.Mtime != nil {
				mtime = *set.Mtime
			}
			if set.Atime != nil || set.Mtime != nil {
				if err := r.Chtimes(name, atime, mtime); err != nil {
					return err
				}
			}
		}
	}
	if set.UID != nil || set.GID != nil {
		var o Owner
		if set.UID == nil || set.GID == nil {
			o = d.owner(a)
		}
		if set.UID != nil {
			o.UID = *set.UID
		}
		if set.GID != nil {
			o.GID = *set.GID
		}
		d.keep(a, nil, keep{has: keepOwner, uid: o.UID, gid: o.GID})
	}
	return nil
}

// owner is a file's owner: its mark's, else the one that the host keeps
// for the guest, else Owner.
func (d *Dir) owner(a at) Owner {
	if m, ok := d.mark(a.path); ok && m.owned {
		return m.owner
	}
	o := d.Owner
	r, name := d.in(a)
	k := hostKept(r, name)
	if k.has&keepUID != 0 {
		o.UID = k.uid
	}
	if k.has&keepGID != 0 {
		o.GID = k.gid
	}
	return o
}

// truncate truncates the file of a name in a directory.
func (d *Dir) truncate(r *os.Root, name string, size int64) error {
	f, err := r.OpenFile(name, os.O_WRONLY|openNoWait, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	mode := d.setID(f.Stat)
	err = f.Truncate(size)
	kept(f, mode)
	return err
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

func (f *dirFile) WriteAt(p []byte, offset int64) (int, error) {
	mode := f.d.setID(f.f.Stat)
	n, err := f.f.WriteAt(p, offset)
	kept(f.f, mode)
	return n, err
}

// Append writes p at the file's end, wherever the host has it by now.
func (f *dirFile) Append(p []byte) (int, error) {
	mode := f.d.setID(f.f.Stat)
	defer kept(f.f, mode)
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
	a := f.d.attr("", fi, hostKeptOpen(f.f))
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
		f.d.made(top(name), f.f, *owner, 0, 0, 0)
	}
	return nil
}

func (f *dirFile) Truncate(size int64) error {
	mode := f.d.setID(f.f.Stat)
	err := f.f.Truncate(size)
	kept(f.f, mode)
	return err
}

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
