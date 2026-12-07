package roomette

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/unix"
)

// hostXattrs checks the attributes that testdata/share.c left on the host:
// the guest's user. attributes as they are, and its others under
// user.roomette.
func hostXattrs(t *testing.T, dir string) {
	t.Helper()
	names := func(name string) []string {
		buf := make([]byte, 4096)
		n, err := unix.Llistxattr(filepath.Join(dir, name), buf)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			return nil
		}
		var list []string
		for _, b := range bytes.Split(buf[:n], []byte{0}) {
			if len(b) > 0 {
				list = append(list, string(b))
			}
		}
		slices.Sort(list)
		return list
	}
	if got, want := names("x"), []string{"user.roomette.security.capability", "user.roomette.trusted.t"}; !slices.Equal(got, want) {
		t.Errorf("x has %q, not %q", got, want)
	}
	if got := names("xd"); !slices.Equal(got, []string{"user.dir"}) {
		t.Errorf("xd has %q", got)
	}
	if got := names("c"); len(got) != 0 {
		t.Errorf("a file that was written has %q", got)
	}
}
