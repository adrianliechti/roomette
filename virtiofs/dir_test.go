package virtiofs

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func newDir(t *testing.T) (*Dir, string) {
	t.Helper()
	path := t.TempDir()
	d, err := NewDir(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	d.Owner = Owner{UID: 1000, GID: 1000}
	return d, path
}

// The guest's mode of the top of a share outlasts the Dir, as that of any
// file below it does: a volume's directory keeps the mode of the image's.
func TestTopMode(t *testing.T) {
	d, path := newDir(t)
	mode := uint32(0o750)
	if err := d.SetAttr(".", nil, SetAttr{Mode: &mode}); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "."); a.Mode != ModeDir|0o750 {
		t.Errorf("the top's mode: %o", a.Mode)
	}
	again, err := NewDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if a := stat(t, again, "."); a.Mode != ModeDir|0o750 {
		t.Errorf("the top's mode in the next Dir: %o", a.Mode)
	}
}

func stat(t *testing.T, d *Dir, name string) Attr {
	t.Helper()
	a, err := d.Stat(name)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// The host's files have what the host says of them and the Dir's owner;
// what a program of the guest makes or gives away has the owner it was
// given, wherever a rename takes it.
func TestDirOwners(t *testing.T) {
	d, path := newDir(t)
	if err := os.WriteFile(filepath.Join(path, "host"), []byte("data"), 0o640); err != nil {
		t.Fatal(err)
	}
	a := stat(t, d, "host")
	if a.UID != 1000 || a.GID != 1000 || a.Size != 4 || a.Mode&ModeType != ModeRegular {
		t.Fatalf("a file of the host: %+v", a)
	}
	// Windows keeps of the host's modes whether the file may be written.
	if want := map[bool]uint32{false: 0o640, true: 0o644}[runtime.GOOS == "windows"]; a.Mode&0o7777 != want {
		t.Errorf("mode %o, not %o", a.Mode&0o7777, want)
	}
	if err := d.Mkdir("dir", 0o755, Owner{UID: 0, GID: 0}); err != nil {
		t.Fatal(err)
	}
	f, err := d.Create("dir/file", WriteOnly, 0o600, Owner{UID: 7, GID: 8})
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := d.Create("dir/file", WriteOnly, 0o600, Owner{}); errno(err) != EEXIST {
		t.Errorf("a second create: %v", err)
	}
	uid := uint32(42)
	if err := d.SetAttr("host", nil, SetAttr{UID: &uid}); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "host"); a.UID != 42 || a.GID != 1000 {
		t.Errorf("after chown: %d:%d", a.UID, a.GID)
	}
	if err := d.Rename("dir", "moved", 0); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "moved"); a.UID != 0 || a.Mode&ModeType != ModeDir {
		t.Errorf("the directory after its rename: %+v", a)
	}
	if a := stat(t, d, "moved/file"); a.UID != 7 || a.GID != 8 {
		t.Errorf("the file after its directory's rename: %d:%d", a.UID, a.GID)
	}
	if err := d.Link("moved/file", "link"); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "link"); a.UID != 7 {
		t.Errorf("another name of the file: %d", a.UID)
	}
	// What the Dir keeps of owners goes to another Dir of the directory.
	// On Windows the host keeps them, and the other Dir has them from it.
	owners, want := d.Owners(), map[string]Owner{"host": {42, 1000}, "moved": {}, "moved/file": {7, 8}, "link": {7, 8}}
	if runtime.GOOS == "windows" {
		want = map[string]Owner{}
	}
	if !maps.Equal(owners, want) {
		t.Errorf("owners %v, want %v", owners, want)
	}
	next, err := NewDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.Owner = d.Owner
	for name, owner := range owners {
		next.SetOwner(name, owner)
	}
	if a := stat(t, next, "moved/file"); a.UID != 7 || a.GID != 8 {
		t.Errorf("the file in another Dir: %d:%d", a.UID, a.GID)
	}
	next.SetOwner("host", next.Owner)
	if a, kept := stat(t, next, "host"), next.Owners(); a.UID != 1000 || len(kept) != max(len(want)-1, 0) {
		t.Errorf("a file given back to the Dir's owner: %d, kept %v", a.UID, kept)
	}
	// Back to the Dir's owner, a file has no mark.
	uid, gid := uint32(1000), uint32(1000)
	for _, name := range []string{"host", "moved/file", "link"} {
		if err := d.SetAttr(name, nil, SetAttr{UID: &uid, GID: &gid}); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.Unlink("moved/file"); err != nil {
		t.Fatal(err)
	}
	if err := d.Rmdir("moved"); err != nil {
		t.Fatal(err)
	}
	if len(d.marks) != 0 {
		t.Errorf("marks left: %v", d.marks)
	}
	if _, err := d.Stat("moved"); !errors.Is(err, fs.ErrNotExist) || errno(err) != ENOENT {
		t.Errorf("a file that is gone: %v", err)
	}
}

// A FIFO, socket or device of the guest is an empty file of the host, and
// what it is for as long as the Dir is.
func TestDirSpecialFiles(t *testing.T) {
	d, path := newDir(t)
	if err := d.Mknod("fifo", ModeFIFO|0o644, 0, d.Owner); err != nil {
		t.Fatal(err)
	}
	if err := d.Mknod("null", ModeChar|0o666, 1<<8|3, d.Owner); err != nil {
		t.Fatal(err)
	}
	if err := d.Mknod("plain", ModeRegular|0o644, 0, d.Owner); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "fifo"); a.Mode&ModeType != ModeFIFO {
		t.Errorf("the FIFO's mode: %o", a.Mode)
	}
	if a := stat(t, d, "null"); a.Mode&ModeType != ModeChar || a.Rdev != 1<<8|3 {
		t.Errorf("the device: %o %x", a.Mode, a.Rdev)
	}
	if fi, err := os.Lstat(filepath.Join(path, "fifo")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("the host's file for the FIFO: %v", err)
	}
	entries, err := d.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	types := map[string]uint32{}
	for _, e := range entries {
		types[e.Name] = e.Mode
	}
	if len(types) != 3 || types["fifo"] != ModeFIFO || types["null"] != ModeChar || types["plain"] != ModeRegular {
		t.Errorf("the directory: %v", types)
	}
	if err := d.Rename("fifo", "pipe", RenameNoReplace); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "pipe"); a.Mode&ModeType != ModeFIFO {
		t.Errorf("the FIFO after its rename: %o", a.Mode)
	}
	if err := d.Rename("pipe", "null", RenameNoReplace); errno(err) != EEXIST {
		t.Errorf("a rename that is not to replace: %v", err)
	}
	if err := d.Rename("plain", "pipe", 0); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "pipe"); a.Mode&ModeType != ModeRegular {
		t.Errorf("a file in the place of the FIFO: %o", a.Mode)
	}

	// What stood for the guest's special files goes with the Dir, but not
	// a file that the host has put in the place of one.
	if err := d.Mknod("socket", ModeSocket|0o755, 0, d.Owner); err != nil {
		t.Fatal(err)
	}
	if err := d.Mknod("taken", ModeFIFO|0o644, 0, d.Owner); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "taken"), []byte("the host's"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]bool{"null": false, "socket": false, "pipe": true, "taken": true} {
		if _, err := os.Lstat(filepath.Join(path, name)); (err == nil) != want {
			t.Errorf("%s after Close: %v", name, err)
		}
	}
}

// What a guest's program does with files: read, write, truncate, times,
// links that are never followed, and a share that is not to be written.
func TestDirFiles(t *testing.T) {
	d, path := newDir(t)
	f, err := d.Create("file", ReadWrite, 0o644, d.Owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteAt([]byte("hello, world"), 0); err != nil {
		t.Fatal(err)
	}
	size := uint64(5)
	if err := d.SetAttr("file", f, SetAttr{Size: &size}); err != nil {
		t.Fatal(err)
	}
	// A file without a name goes on through what is open.
	if err := d.Unlink("file"); err != nil {
		if runtime.GOOS == "windows" {
			t.Skip("an open file that Windows does not remove:", err)
		}
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	if n, _ := f.ReadAt(buf, 0); string(buf[:n]) != "hello" {
		t.Errorf("read %q", buf[:n])
	}
	if a, err := f.(interface{ Stat() (Attr, error) }).Stat(); err != nil || a.Size != 5 || a.UID != 1000 {
		t.Errorf("the open file: %+v, %v", a, err)
	}
	size = 2
	if err := d.SetAttr("", f, SetAttr{Size: &size}); err != nil {
		t.Fatal(err)
	}
	if n, _ := f.ReadAt(buf, 0); n != 2 {
		t.Errorf("%d bytes after the truncation", n)
	}
	f.Close()

	if err := os.WriteFile(filepath.Join(path, "target"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := d.Symlink("target", "link", d.Owner); err != nil {
		t.Skip("no links on this host:", err)
	}
	if target, err := d.Readlink("link"); err != nil || target != "target" {
		t.Errorf("the link: %q, %v", target, err)
	}
	// A link has every bit, as on Linux, whatever the host's umask made.
	if a := stat(t, d, "link"); a.Mode != ModeSymlink|0o777 {
		t.Errorf("the link's mode: %o", a.Mode)
	}
	// A change of the link's time or mode is not one of the file's.
	when, mode := time.Unix(1000000000, 0), uint32(0o600)
	if err := d.SetAttr("link", nil, SetAttr{Mtime: &when, Mode: &mode}); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "target"); a.Mtime.Equal(when) || a.Mode&0o777 != 0o644 {
		t.Errorf("the file behind the link changed: %+v", a)
	}
	if err := d.SetAttr("target", nil, SetAttr{Mtime: &when}); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "target"); !a.Mtime.Equal(when) {
		t.Errorf("the file's time: %v", a.Mtime)
	}
	// What is not a regular file is not opened.
	if err := d.Mkdir("dir", 0o755, d.Owner); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Open("dir", ReadOnly); err == nil {
		t.Error("a directory opened as a file")
	}
	if _, err := d.ReadDir("target"); err == nil {
		t.Error("a file read as a directory")
	}
	if err := d.Rmdir("dir"); err != nil {
		t.Fatal(err)
	}
	if s, err := d.StatFS(); err != nil || s.Blocks == 0 {
		t.Errorf("the file system: %+v, %v", s, err)
	}

	ro := ReadOnlyFS(d)
	f, err = ro.Open("target", ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if n, _ := f.ReadAt(buf, 0); string(buf[:n]) != "data" {
		t.Errorf("read %q", buf[:n])
	}
	if a, err := ro.Stat("target"); err != nil || a.Size != 4 {
		t.Errorf("attributes: %+v, %v", a, err)
	}
	for what, err := range map[string]error{
		"open to write": func() error { _, err := ro.Open("target", ReadWrite); return err }(),
		"truncate":      func() error { _, err := ro.Open("target", ReadOnly|Truncate); return err }(),
		"create":        func() error { _, err := ro.Create("new", WriteOnly, 0o644, d.Owner); return err }(),
		"mkdir":         ro.Mkdir("new", 0o755, d.Owner),
		"unlink":        ro.Unlink("target"),
		"rename":        ro.Rename("target", "other", 0),
		"chmod":         ro.SetAttr("target", nil, SetAttr{Mode: &mode}),
		"symlink":       ro.Symlink("target", "other", d.Owner),
	} {
		if errno(err) != EROFS {
			t.Errorf("%s in a share that is not to be written: %v", what, err)
		}
	}
}

// A file that the guest opened to append is written at the end that the
// host has for it, which a program of the host moved since the guest's
// kernel looked.
func TestDirAppend(t *testing.T) {
	d, path := newDir(t)
	host := filepath.Join(path, "log")
	if err := os.WriteFile(host, []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := d.Open("log", WriteOnly|Append)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	end, ok := f.(interface{ Append([]byte) (int, error) })
	if !ok {
		t.Fatal("a file of a Dir has no Append")
	}
	theirs, err := os.OpenFile(host, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer theirs.Close()
	for _, line := range []string{"two\n", "three\n"} {
		if _, err := theirs.WriteString("host " + line); err != nil {
			t.Fatal(err)
		}
		if n, err := end.Append([]byte("guest " + line)); n != len("guest "+line) || err != nil {
			t.Fatalf("append: %d, %v", n, err)
		}
	}
	// What the kernel writes of a mapped page has its place, through the
	// same open file.
	if _, err := f.WriteAt([]byte("ONE"), 0); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(host)
	if want := "ONE\nhost two\nguest two\nhost three\nguest three\n"; err != nil || string(got) != want {
		t.Fatalf("the file is %q, not %q: %v", got, want, err)
	}
	// A file opened to read, or to write at its offsets, has one open file.
	plain, err := d.Open("log", WriteOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer plain.Close()
	if plain.(*dirFile).end != nil || f.(*dirFile).end == nil {
		t.Fatal("the second open file is for appending alone")
	}
}

// A file's attributes three directories down: the host's own lookup, and a
// Dir's, which on Windows reads what the host keeps for the guest too, of
// a file of the host's and of one that the guest made.
func BenchmarkDirStat(b *testing.B) {
	path := b.TempDir()
	if err := os.MkdirAll(filepath.Join(path, "a", "b", "c"), 0o755); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "a", "b", "c", "host"), nil, 0o644); err != nil {
		b.Fatal(err)
	}
	d, err := NewDir(path)
	if err != nil {
		b.Fatal(err)
	}
	defer d.Close()
	f, err := d.Create("a/b/c/guest", WriteOnly, 0o640, Owner{UID: 7, GID: 8})
	if err != nil {
		b.Fatal(err)
	}
	f.Close()
	b.Run("lookup", func(b *testing.B) {
		for b.Loop() {
			if _, err := d.root.Lstat("a/b/c/host"); err != nil {
				b.Fatal(err)
			}
		}
	})
	for _, name := range []string{"host", "guest"} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				if _, err := d.Stat("a/b/c/" + name); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
