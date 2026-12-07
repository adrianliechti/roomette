package roomette

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// hostShareFiles checks what else testdata/share.c left on the host, and
// what it printed: the files that it made without a name and named, and
// when the host's "big" was made, which the guest has from the host.
func hostShareFiles(t *testing.T, dir, out string) {
	t.Helper()
	for name, want := range map[string]string{"tmp-named": "unnamed", "xd/tmp-proc": "proc"} {
		if got, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(got) != want {
			t.Errorf("%s: %q, %v", name, got, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "tmp-excl")); err == nil {
		t.Error("a file that was never to have a name has one")
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "tmpd")); err != nil || len(entries) != 0 {
		t.Errorf("the directory of a file without a name has %v: %v", entries, err)
	}
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, filepath.Join(dir, "big"), 0, unix.STATX_BTIME, &st); err != nil {
		t.Fatal(err)
	}
	want := "birth 0 0\n"
	if st.Mask&unix.STATX_BTIME != 0 {
		want = fmt.Sprintf("birth 1 %d\n", st.Btime.Sec)
	}
	if !strings.Contains(out, want) {
		t.Errorf("the guest's console lacks %q", want)
	}
}
