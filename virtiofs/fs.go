package virtiofs

import (
	"io"
	"io/fs"
	"sync"
)

// FromFS returns the files of fsys as an FS that the guest reads and cannot
// change: what a program embeds (embed.FS), an archive (zip.Reader), files
// that it has in memory (fstest.MapFS), a directory (os.DirFS).
//
// The files are root's, with the modes that fsys says, or for a file
// without one, that all may read it. Links are there if fsys has them
// (fs.ReadLinkFS).
//
// The guest's kernel reads a file at the offsets that its programs ask for.
// A file of fsys that reads at any offset (io.ReaderAt) or seeks (io.Seeker)
// is read as asked. Any other, as a compressed file of an archive, is read
// whole into memory when the guest first reads it, until the guest closes
// it.
func FromFS(fsys fs.FS) FS { return readOnly{fsys} }

type readOnly struct{ fsys fs.FS }

func (readOnly) attr(fi fs.FileInfo) Attr {
	a := Attr{Mode: Mode(fi.Mode()), Mtime: fi.ModTime(), Atime: fi.ModTime(), Ctime: fi.ModTime()}
	switch a.Mode & ModeType {
	case ModeDir:
		if a.Mode&0o777 == 0 {
			a.Mode |= 0o555
		}
	case ModeSymlink:
		a.Mode |= 0o777
		a.Size = uint64(max(fi.Size(), 0))
	default:
		if a.Mode&0o777 == 0 {
			a.Mode |= 0o444
		}
		a.Size = uint64(max(fi.Size(), 0))
	}
	return a
}

func (r readOnly) Stat(name string) (Attr, error) {
	fi, err := fs.Lstat(r.fsys, name)
	if err != nil {
		return Attr{}, err
	}
	return r.attr(fi), nil
}

func (r readOnly) ReadDir(name string) ([]Entry, error) {
	list, err := fs.ReadDir(r.fsys, name)
	if err != nil && len(list) == 0 {
		return nil, err
	}
	entries := make([]Entry, len(list))
	for i, e := range list {
		entries[i] = Entry{Name: e.Name(), Mode: Mode(e.Type()) & ModeType}
	}
	return entries, nil
}

func (r readOnly) Readlink(name string) (string, error) { return fs.ReadLink(r.fsys, name) }

func (r readOnly) Open(name string, flags OpenFlags) (File, error) {
	if flags.Access() != ReadOnly || flags&Truncate != 0 {
		return nil, EROFS
	}
	f, err := r.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	file := &fsFile{f: f, fs: r}
	file.at, _ = f.(io.ReaderAt)
	return file, nil
}

func (readOnly) Create(string, OpenFlags, uint32, Owner) (File, error) { return nil, EROFS }
func (readOnly) Mkdir(string, uint32, Owner) error                     { return EROFS }
func (readOnly) Mknod(string, uint32, uint32, Owner) error             { return EROFS }
func (readOnly) Symlink(string, string, Owner) error                   { return EROFS }
func (readOnly) Link(string, string) error                             { return EROFS }
func (readOnly) Unlink(string) error                                   { return EROFS }
func (readOnly) Rmdir(string) error                                    { return EROFS }
func (readOnly) Rename(string, string, uint32) error                   { return EROFS }
func (readOnly) SetAttr(string, File, SetAttr) error                   { return EROFS }

func (readOnly) StatFS() (StatFS, error) { return StatFS{BlockSize: 4096, NameLength: 255}, nil }

// An fsFile is an open file of an fs.FS.
type fsFile struct {
	f  fs.File
	fs readOnly
	// at is the file itself if it reads at any offset.
	at io.ReaderAt
	// For a file that does not: one read at a time, and the file's data
	// once it is read whole.
	mu     sync.Mutex
	loaded bool
	data   []byte
}

func (f *fsFile) ReadAt(p []byte, offset int64) (int, error) {
	if f.at != nil {
		return f.at.ReadAt(p, offset)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := f.f.(io.Seeker); ok {
		if _, err := s.Seek(offset, io.SeekStart); err != nil {
			return 0, err
		}
		n, err := io.ReadFull(f.f, p)
		if err == io.ErrUnexpectedEOF {
			err = io.EOF
		}
		return n, err
	}
	if !f.loaded {
		data, err := io.ReadAll(f.f)
		if err != nil {
			return 0, err
		}
		f.data, f.loaded = data, true
	}
	if offset >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[offset:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (f *fsFile) WriteAt([]byte, int64) (int, error) { return 0, EROFS }
func (f *fsFile) Sync() error                        { return nil }
func (f *fsFile) Close() error                       { return f.f.Close() }

func (f *fsFile) Stat() (Attr, error) {
	fi, err := f.f.Stat()
	if err != nil {
		return Attr{}, err
	}
	return f.fs.attr(fi), nil
}

// ReadOnlyFS returns the files of another FS as one that refuses every
// change: for a guest that is to read what others write, the host's programs
// or another guest whose share is the FS itself.
func ReadOnlyFS(files FS) FS { return readOnlyFS{files} }

type readOnlyFS struct{ FS }

func (r readOnlyFS) Open(name string, flags OpenFlags) (File, error) {
	if flags.Access() != ReadOnly || flags&Truncate != 0 {
		return nil, EROFS
	}
	return r.FS.Open(name, flags)
}

func (readOnlyFS) Create(string, OpenFlags, uint32, Owner) (File, error) { return nil, EROFS }
func (readOnlyFS) Mkdir(string, uint32, Owner) error                     { return EROFS }
func (readOnlyFS) Mknod(string, uint32, uint32, Owner) error             { return EROFS }
func (readOnlyFS) Symlink(string, string, Owner) error                   { return EROFS }
func (readOnlyFS) Link(string, string) error                             { return EROFS }
func (readOnlyFS) Unlink(string) error                                   { return EROFS }
func (readOnlyFS) Rmdir(string) error                                    { return EROFS }
func (readOnlyFS) Rename(string, string, uint32) error                   { return EROFS }
func (readOnlyFS) SetAttr(string, File, SetAttr) error                   { return EROFS }
