//go:build linux || darwin

package virtiofs

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// A Dir's attributes are the host's: the guest's user. attributes as the
// host's user ones, and its others under names of their own, which the
// guest cannot reach as user. attributes. A read-only share reads them and
// changes none.
func TestDirXattrs(t *testing.T) {
	d, path := newDir(t)
	if err := os.WriteFile(filepath.Join(path, "f"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := unix.Setxattr(filepath.Join(path, "f"), xattrUser+"probe", []byte("1"), 0); err != nil {
		t.Skipf("the host's file system has no user attributes: %v", err)
	}
	wantNames := []string{"security.capability", "user.mime_type", "user.probe"}
	// Some macOS hosts tag new files with provenance. The share must
	// expose that host attribute alongside the ones this test creates.
	if _, err := unix.Getxattr(filepath.Join(path, "f"), "com.apple.provenance", nil); err == nil {
		wantNames = append(wantNames, "user.com.apple.provenance")
		slices.Sort(wantNames)
	}
	if err := d.SetXattr("f", "user.mime_type", []byte("text/plain"), 0); err != nil {
		t.Fatal(err)
	}
	if err := d.SetXattr("f", "security.capability", []byte{1, 2, 3}, XattrCreate); err != nil {
		t.Fatal(err)
	}
	if err := d.SetXattr("f", "security.capability", []byte{4}, XattrCreate); errno(err) != EEXIST {
		t.Errorf("create over one: %v", err)
	}
	if err := d.SetXattr("f", "user.none", []byte{4}, XattrReplace); errno(err) != ENODATA {
		t.Errorf("replace none: %v", err)
	}
	for attr, want := range map[string]Errno{"user." + xattrOwn + "security.capability": EPERM, "system.posix_acl_access": EOPNOTSUPP} {
		if err := d.SetXattr("f", attr, []byte{1}, 0); errno(err) != want {
			t.Errorf("%s: %v, not %v", attr, err, want)
		}
		if _, err := d.Xattr("f", attr); errno(err) != ENODATA {
			t.Errorf("%s: %v", attr, err)
		}
	}
	host := make([]byte, 64)
	if n, err := unix.Getxattr(filepath.Join(path, "f"), xattrUser+xattrOwn+"security.capability", host); err != nil || string(host[:n]) != "\x01\x02\x03" {
		t.Errorf("the host has % x, %v", host[:max(n, 0)], err)
	}
	if v, err := d.Xattr("f", "user.mime_type"); err != nil || string(v) != "text/plain" {
		t.Errorf("user.mime_type: %q, %v", v, err)
	}
	names, err := d.Xattrs("f")
	slices.Sort(names)
	if err != nil || !slices.Equal(names, wantNames) {
		t.Errorf("names %q, %v, want %q", names, err, wantNames)
	}
	if err := d.RemoveXattr("f", "security.capability"); err != nil {
		t.Error(err)
	}
	if err := d.RemoveXattr("f", "security.capability"); errno(err) != ENODATA {
		t.Errorf("removed twice: %v", err)
	}

	// A directory has them; a link has none.
	if err := d.Mkdir("dir", 0o755, Owner{}); err != nil {
		t.Fatal(err)
	}
	if err := d.SetXattr("dir", "user.dir", []byte("1"), 0); err != nil {
		t.Error(err)
	}
	if err := d.Symlink("f", "link", Owner{}); err != nil {
		t.Fatal(err)
	}
	if names, err := d.Xattrs("link"); err != nil || len(names) != 0 {
		t.Errorf("a link has %q, %v", names, err)
	}
	if err := d.SetXattr("link", "user.x", nil, 0); errno(err) != EPERM {
		t.Errorf("a link's: %v", err)
	}

	ro := ReadOnlyFS(d).(XattrFS)
	if v, err := ro.Xattr("f", "user.mime_type"); err != nil || string(v) != "text/plain" {
		t.Errorf("read-only: %q, %v", v, err)
	}
	if err := ro.SetXattr("f", "user.x", nil, 0); errno(err) != EROFS {
		t.Errorf("read-only: %v", err)
	}
	if _, err := FromFS(os.DirFS(path)).(XattrFS).Xattrs("f"); errno(err) != ENOSYS {
		t.Errorf("an fs.FS: %v", err)
	}
}
