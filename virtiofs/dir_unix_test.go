//go:build unix

package virtiofs

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// What a program of the guest makes has the mode that the guest gave it,
// which its kernel has masked already: this process's mask does not take
// more away.
func TestDirModesOfTheGuest(t *testing.T) {
	old := syscall.Umask(0o077)
	defer syscall.Umask(old)
	d, path := newDir(t)
	root := Owner{}
	f, err := d.Create("file", WriteOnly, 0o666, root)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := d.Mkdir("dir", 0o1777, root); err != nil {
		t.Fatal(err)
	}
	if err := d.Mknod("node", ModeRegular|0o640, 0, root); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]os.FileMode{"file": 0o666, "dir": os.ModeDir | os.ModeSticky | 0o777, "node": 0o640} {
		fi, err := os.Lstat(filepath.Join(path, name))
		if err != nil || fi.Mode() != want {
			t.Errorf("%s: mode %v, not %v: %v", name, fi.Mode(), want, err)
		}
	}
}
