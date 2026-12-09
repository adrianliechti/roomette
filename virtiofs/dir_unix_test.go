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

// A file keeps set-user-ID and set-group-ID through what the Dir writes and
// truncates for the guest, also where the host takes them from a file that
// a process without privileges changes: which program of the guest loses
// them is for the guest's kernel to say.
func TestDirSetIDKept(t *testing.T) {
	if !hostTakesSetID && os.Geteuid() != 0 {
		t.Skip("what this host takes is not known")
	}
	d, path := newDir(t)
	f, err := d.Create("s", ReadWrite, 0o755, Owner{})
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	mode := uint32(0o6755)
	if err := d.SetAttr("s", nil, SetAttr{Mode: &mode}); err != nil {
		t.Fatal(err)
	}
	// The guest hears of the mode before it changes the file.
	if a := stat(t, d, "s"); a.Mode&0o4000 == 0 {
		t.Skipf("the host's file system keeps no set-user-ID: %o", a.Mode)
	}
	fi, err := os.Stat(filepath.Join(path, "s"))
	if err != nil {
		t.Fatal(err)
	}
	want := fi.Mode()
	check := func(what string, err error) {
		t.Helper()
		if fi, e := os.Stat(filepath.Join(path, "s")); err != nil || e != nil || fi.Mode() != want {
			t.Errorf("after %s: %v, not %v: %v %v", what, fi.Mode(), want, err, e)
		}
	}
	_, err = f.WriteAt([]byte("written"), 0)
	check("a write", err)
	_, err = f.(interface{ Append([]byte) (int, error) }).Append([]byte(" and more"))
	check("a write at the end", err)
	size := uint64(3)
	check("a truncation of the open file", d.SetAttr("s", f, SetAttr{Size: &size}))
	size = 1
	check("a truncation by the name", d.SetAttr("s", nil, SetAttr{Size: &size}))
	g, err := d.Open("s", WriteOnly|Truncate)
	if err == nil {
		g.Close()
	}
	check("an open that truncates", err)

	// A file that had neither gets neither.
	h, err := d.Create("plain", ReadWrite, 0o755, Owner{})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.WriteAt([]byte("x"), 0); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(path, "plain")); err != nil || fi.Mode() != 0o755 {
		t.Errorf("a plain file: %v, %v", fi.Mode(), err)
	}
}
