package virtiofs

import (
	"os"
	"time"
)

// A path from the top costs the host a lookup for each of its names, every
// time: os.Root, which keeps a Dir's files from leading out of it, opens
// each directory on the way. The server holds the directories that the
// guest looks into open instead, and names a file to a Dir by the nearest
// one of them and the rest of its path, most often one name: a call of the
// host's at any depth. A file eight directories deep is looked at in a
// tenth of the time.
//
// A directory that is held is the node's for as long as the guest knows
// the node, wherever the host moves it meanwhile, as an open file is. What
// a Dir keeps by name, its marks, is still by the path in the tree, and so
// are renames, links and extended attributes. An FS other than a Dir gets
// paths, as before, and so does a Dir on Windows (holdDirs).

// maxHeld is how many directories the server holds open for a share: those
// that the guest looks into, the first that it does, while it knows them.
// Below the rest of them, a path goes from the nearest one that is held.
// It leaves most of the host's limit of open files to the rest of the
// program.
const maxHeld = 1024

// An at is a file as the server names it to the FS: its path from the top,
// and a directory that the FS holds open (dir, or the top if nil) with the
// file's path below it (name).
type at struct {
	path string
	dir  *os.Root
	name string
}

// top is the file of a path, named from the top.
func top(path string) at { return at{path: path, name: path} }

// child is the file of a name in a directory.
func (a at) child(name string) at {
	return at{path: join(a.path, name), dir: a.dir, name: join(a.name, name)}
}

// atFS is what the server asks of an FS for files that it names by an at:
// a Dir does what it is asked through the directory, any other FS by the
// path (pathFS).
type atFS interface {
	statAt(a at) (Attr, error)
	readDirAt(a at) ([]Entry, error)
	readlinkAt(a at) (string, error)
	openAt(a at, flags OpenFlags) (File, error)
	createAt(a at, flags OpenFlags, mode uint32, as Owner) (File, error)
	mkdirAt(a at, mode uint32, as Owner) error
	mknodAt(a at, mode, rdev uint32, as Owner) error
	symlinkAt(target string, a at, as Owner) error
	unlinkAt(a at) error
	rmdirAt(a at) error
	setAttrAt(a at, file File, set SetAttr) error
	// birthAt is when the file was made, where the FS knows it only when
	// it is asked: Dir on Linux, which takes another system call for it.
	birthAt(a at) time.Time
}

// A holder is an atFS that holds directories open for the server: hold
// opens one, and says what it is.
type holder interface {
	hold(a at) (*os.Root, Attr, error)
}

// atOf is how the server names the files of an FS.
func atOf(files FS) atFS {
	switch f := files.(type) {
	case *Dir:
		return f
	case readOnlyFS:
		if d, ok := f.reads.(*Dir); ok {
			return readOnlyDir{d}
		}
	}
	return pathFS{files}
}

// pathFS is an FS that has its files named by their paths.
type pathFS struct{ fs FS }

func (p pathFS) statAt(a at) (Attr, error)       { return p.fs.Stat(a.path) }
func (p pathFS) readDirAt(a at) ([]Entry, error) { return p.fs.ReadDir(a.path) }
func (p pathFS) readlinkAt(a at) (string, error) { return p.fs.Readlink(a.path) }
func (p pathFS) unlinkAt(a at) error             { return p.fs.Unlink(a.path) }
func (p pathFS) rmdirAt(a at) error              { return p.fs.Rmdir(a.path) }
func (p pathFS) mkdirAt(a at, mode uint32, as Owner) error {
	return p.fs.Mkdir(a.path, mode, as)
}
func (p pathFS) openAt(a at, flags OpenFlags) (File, error) { return p.fs.Open(a.path, flags) }

func (p pathFS) createAt(a at, flags OpenFlags, mode uint32, as Owner) (File, error) {
	return p.fs.Create(a.path, flags, mode, as)
}

func (p pathFS) mknodAt(a at, mode, rdev uint32, as Owner) error {
	return p.fs.Mknod(a.path, mode, rdev, as)
}

func (p pathFS) symlinkAt(target string, a at, as Owner) error {
	return p.fs.Symlink(target, a.path, as)
}

func (p pathFS) setAttrAt(a at, file File, set SetAttr) error {
	return p.fs.SetAttr(a.path, file, set)
}

func (p pathFS) birthAt(a at) time.Time {
	if b, ok := p.fs.(births); ok {
		return b.birth(a.path)
	}
	return time.Time{}
}

// readOnlyDir is a Dir that refuses every change (ReadOnlyFS).
type readOnlyDir struct{ d *Dir }

func (r readOnlyDir) hold(a at) (*os.Root, Attr, error) { return r.d.hold(a) }
func (r readOnlyDir) statAt(a at) (Attr, error)         { return r.d.statAt(a) }
func (r readOnlyDir) readDirAt(a at) ([]Entry, error)   { return r.d.readDirAt(a) }
func (r readOnlyDir) readlinkAt(a at) (string, error)   { return r.d.readlinkAt(a) }
func (r readOnlyDir) birthAt(a at) time.Time            { return r.d.birthAt(a) }

func (r readOnlyDir) openAt(a at, flags OpenFlags) (File, error) {
	if flags.Access() != ReadOnly || flags&Truncate != 0 {
		return nil, EROFS
	}
	return r.d.openAt(a, flags)
}

func (readOnlyDir) createAt(at, OpenFlags, uint32, Owner) (File, error) { return nil, EROFS }
func (readOnlyDir) mkdirAt(at, uint32, Owner) error                     { return EROFS }
func (readOnlyDir) mknodAt(at, uint32, uint32, Owner) error             { return EROFS }
func (readOnlyDir) symlinkAt(string, at, Owner) error                   { return EROFS }
func (readOnlyDir) unlinkAt(at) error                                   { return EROFS }
func (readOnlyDir) rmdirAt(at) error                                    { return EROFS }
func (readOnlyDir) setAttrAt(at, File, SetAttr) error                   { return EROFS }
