package virtiofs

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

// A user's profile has junctions that nobody may look at, and files that
// another program holds for itself. A listing has what the host says
// something of.
func TestDirProtectedEntries(t *testing.T) {
	d, path := newDir(t)
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command(args[0], args[1:]...)
		cmd.Dir = path
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	for _, name := range []string{"A", "Z"} {
		if err := os.Mkdir(filepath.Join(path, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	run("cmd.exe", "/d", "/c", "mklink", "/J", "Application Data", "A")
	run("cmd.exe", "/d", "/c", "mklink", "/J", "J", "Z")
	run("icacls.exe", "Application Data", "/L", "/deny", "*S-1-1-0:(RD)")
	t.Cleanup(func() { run("icacls.exe", "Application Data", "/L", "/remove:d", "*S-1-1-0") })

	// A file that is open without others being let to read it.
	name, err := windows.UTF16PtrFromString(filepath.Join(path, "NTUSER.DAT"))
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ, 0, nil, windows.CREATE_NEW, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)

	if _, err := d.Stat("Application Data"); err == nil {
		t.Error("the junction that nobody may look at has attributes")
	}
	entries, err := d.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name)
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"A", "J", "NTUSER.DAT", "Z"}) {
		t.Errorf("the listing: %q", names)
	}
	if _, err := d.Stat("NTUSER.DAT"); err != nil {
		t.Errorf("the file that another program holds: %v", err)
	}
}
