package virtiofs

import (
	"os"
	"path/filepath"
	"testing"
)

// A Dir makes files without a name where a guest asks for them, which get
// one when the guest links them, and are then the files of whoever made
// them; one that is never to have a name keeps none.
func TestDirTempFile(t *testing.T) {
	d, path := newDir(t)
	if err := os.Mkdir(filepath.Join(path, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := d.TempFile("sub", ReadWrite, 0o640, Owner{UID: 7, GID: 8})
	if errno(err) == EOPNOTSUPP {
		t.Skip("the host's file system has no files without a name")
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteAt([]byte("nameless"), 0); err != nil {
		t.Fatal(err)
	}
	file := f.(*dirFile)
	a, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	if a.Nlink != 0 || a.UID != 7 || a.GID != 8 || a.Mode != ModeRegular|0o640 {
		t.Errorf("a file without a name: %d links, owner %d:%d, mode %o", a.Nlink, a.UID, a.GID, a.Mode)
	}
	if entries, _ := os.ReadDir(filepath.Join(path, "sub")); len(entries) != 0 {
		t.Errorf("the directory has %v", entries)
	}
	// The owner changes with the open file until there is a name.
	uid := uint32(9)
	if err := d.SetAttr("", f, SetAttr{UID: &uid}); err != nil {
		t.Fatal(err)
	}
	if err := file.Link("named"); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(path, "named")); err != nil || string(data) != "nameless" {
		t.Errorf("named: %q, %v", data, err)
	}
	if a := stat(t, d, "named"); a.UID != 9 || a.GID != 8 || a.Nlink != 1 {
		t.Errorf("named: owner %d:%d, %d links", a.UID, a.GID, a.Nlink)
	}
	if err := file.Link("named"); errno(err) != EEXIST {
		t.Errorf("a second name that is taken: %v", err)
	}

	never, err := d.TempFile(".", ReadWrite|Exclusive, 0o600, d.Owner)
	if err != nil {
		t.Fatal(err)
	}
	defer never.Close()
	if err := never.(*dirFile).Link("never"); err == nil {
		t.Error("a file that is never to have a name got one")
	}
	if _, err := d.TempFile("named", ReadWrite, 0o600, d.Owner); err == nil {
		t.Error("a file without a name in a file that is not a directory")
	}
}

// A Dir says when a file was made where the host's file system keeps it,
// when the server asks: Stat does not, which would take another system call
// for each.
func TestDirBirth(t *testing.T) {
	d, path := newDir(t)
	if err := os.WriteFile(filepath.Join(path, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if a := stat(t, d, "f"); !a.Btime.IsZero() {
		t.Errorf("Stat says when the file was made: %v", a.Btime)
	}
	birth := d.birth("f")
	if birth.IsZero() {
		t.Skip("the host's file system does not keep when a file was made")
	}
	if mtime := stat(t, d, "f").Mtime; birth.After(mtime) {
		t.Errorf("made at %v, after it was written at %v", birth, mtime)
	}
	if !d.birth("missing").IsZero() {
		t.Error("a file that is not there was made")
	}
	if got := ReadOnlyFS(d).(births).birth("f"); !got.Equal(birth) {
		t.Errorf("read-only: made at %v, not %v", got, birth)
	}
	f, err := d.Open("f", ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if a, err := f.(*dirFile).Stat(); err != nil || !a.Btime.Equal(birth) {
		t.Errorf("the open file: made at %v, not %v: %v", a.Btime, birth, err)
	}
}
