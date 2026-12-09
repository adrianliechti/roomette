package virtiofs

import (
	"encoding/binary"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"golang.org/x/sys/windows"
)

// A user's profile has junctions that nobody may look at, and files that
// another program holds for itself. A listing has what the host says
// something of. A process that holds the privilege to back files up, as an
// administrator's elevated ones may, is let look at such a junction all the
// same: the host says something of it then, and it is listed.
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

	// Whether the host lets this process look at the junction itself, as
	// a Dir opens a file to say something of it.
	want := []string{"A", "J", "NTUSER.DAT", "Z"}
	junction, err := windows.UTF16PtrFromString(filepath.Join(path, "Application Data"))
	if err != nil {
		t.Fatal(err)
	}
	let, err := windows.CreateFile(junction, windows.FILE_GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil,
		windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	denied := err != nil
	if !denied {
		windows.CloseHandle(let)
		t.Log("this process is let look at what the junction denies everyone")
		want = []string{"A", "Application Data", "J", "NTUSER.DAT", "Z"}
	}
	if _, err := d.Stat("Application Data"); denied != (err != nil) {
		t.Errorf("the junction, which the host denies this process (%v): %v", denied, err)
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
	if !slices.Equal(names, want) {
		t.Errorf("the listing: %q, not %q", names, want)
	}
	if _, err := d.Stat("NTUSER.DAT"); err != nil {
		t.Errorf("the file that another program holds: %v", err)
	}
}

// NTFS keeps the owners and modes that the guest gives files, in the
// extended attributes that WSL keeps them in: another Dir of the directory
// has them. The host's files have the modes of a umask of 022.
func TestDirModesKept(t *testing.T) {
	d, path := newDir(t)
	if err := os.WriteFile(filepath.Join(path, "host"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "read-only"), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(path, "host-dir"), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, top := range []string{"", "."} {
		if a := stat(t, d, top); a.Mode != ModeDir|0o755 || a.UID != 1000 {
			t.Errorf("the top (%q): %o %d", top, a.Mode, a.UID)
		}
	}
	if _, err := d.Stat("none"); !errors.Is(err, fs.ErrNotExist) || errno(err) != ENOENT {
		t.Errorf("a file that is not there: %v", err)
	}
	f, err := d.Create("file", WriteOnly, 0o750, Owner{UID: 7, GID: 8})
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if err := d.Mkdir("dir", 0o700, Owner{}); err != nil {
		t.Fatal(err)
	}
	if err := d.Mknod("fifo", ModeFIFO|0o600, 0, Owner{UID: 5, GID: 5}); err != nil {
		t.Fatal(err)
	}
	setuid := uint32(0o4755)
	if err := d.SetAttr("host", nil, SetAttr{Mode: &setuid}); err != nil {
		t.Fatal(err)
	}
	// A file that becomes read-only, is given away while it is, and may
	// be written again.
	readOnly, uid, writable := uint32(0o440), uint32(9), uint32(0o640)
	if err := d.SetAttr("file", nil, SetAttr{Mode: &readOnly}); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(filepath.Join(path, "file")); err != nil || fi.Mode().Perm()&0o200 != 0 {
		t.Errorf("the host's file may be written: %v", err)
	}
	if a := stat(t, d, "file"); a.Mode&0o7777 != 0o440 {
		t.Errorf("the read-only file's mode: %o", a.Mode&0o7777)
	}
	if err := d.SetAttr("file", nil, SetAttr{UID: &uid}); err != nil {
		t.Fatal(err)
	}
	if len(d.marks) != 1 {
		// Only the FIFO's type is the Dir's to keep.
		t.Errorf("what the host did not keep: %v", d.marks)
	}
	if err := d.SetAttr("file", nil, SetAttr{Mode: &writable}); err != nil {
		t.Fatal(err)
	}

	next, err := NewDir(path)
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	next.Owner = d.Owner
	for name, want := range map[string]Attr{
		"host":      {Mode: ModeRegular | 0o4755, UID: 1000, GID: 1000},
		"read-only": {Mode: ModeRegular | 0o444, UID: 1000, GID: 1000},
		"host-dir":  {Mode: ModeDir | 0o755, UID: 1000, GID: 1000},
		"file":      {Mode: ModeRegular | 0o640, UID: 9, GID: 8},
		"dir":       {Mode: ModeDir | 0o700},
		// The FIFO is the host's empty file to another Dir, with the
		// guest's owner and mode.
		"fifo": {Mode: ModeRegular | 0o600, UID: 5, GID: 5},
	} {
		if a := stat(t, next, name); a.Mode != want.Mode || a.UID != want.UID || a.GID != want.GID {
			t.Errorf("%s: %o %d:%d, not %o %d:%d", name, a.Mode, a.UID, a.GID, want.Mode, want.UID, want.GID)
		}
	}

	// The attributes are WSL's: their names, and the numbers in
	// little-endian order, the mode with its type.
	got := rawEAs(t, filepath.Join(path, "file"))
	for name, want := range map[string]uint32{"$LXUID": 9, "$LXGID": 8, "$LXMOD": ModeRegular | 0o640} {
		if v := got[name]; len(v) != 4 || binary.LittleEndian.Uint32(v) != want {
			t.Errorf("%s is %x, not %d", name, v, want)
		}
	}

	// A link has its owner, kept where the host keeps it, and every bit.
	if err := d.Symlink("file", "link", Owner{UID: 3, GID: 4}); err != nil {
		t.Skip("no links on this host:", err)
	}
	if a := stat(t, d, "link"); a.Mode != ModeSymlink|0o777 || a.UID != 3 || a.GID != 4 {
		t.Errorf("the link: %o %d:%d", a.Mode, a.UID, a.GID)
	}
	t.Logf("kept by the Dir and not the host, for the link: %v", d.marks["link"])
}

// rawEAs reads every extended attribute of a file, without what the Dir
// does to read them.
func rawEAs(t *testing.T, path string) map[string][]byte {
	t.Helper()
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(name, windows.FILE_READ_EA, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	buf := make([]byte, 4096)
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtQueryEaFile(h, &iosb, &buf[0], uint32(len(buf)), false, nil, 0, nil, true); err != nil {
		t.Fatalf("NtQueryEaFile: %v", err)
	}
	eas := map[string][]byte{}
	for off := 0; ; {
		n, v := int(buf[off+5]), int(binary.LittleEndian.Uint16(buf[off+6:]))
		eas[string(buf[off+8:off+8+n])] = buf[off+8+n+1 : off+8+n+1+v]
		next := int(binary.LittleEndian.Uint32(buf[off:]))
		if next == 0 {
			return eas
		}
		off += next
	}
}

// A link to a file or a directory by its absolute path, such as one to
// another share, is one that the host follows too: Windows follows an
// absolute link only by the target's NT path, and lists a directory
// through a directory link alone. The guest reads the link back as it made
// it, and a target without a volume stays as it is.
func TestDirAbsoluteLinks(t *testing.T) {
	d, path := newDir(t)
	other := t.TempDir()
	if err := os.Mkdir(filepath.Join(other, "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"file.txt": "file", `dir\inner.txt`: "inner"} {
		if err := os.WriteFile(filepath.Join(other, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file, dir := filepath.Join(other, "file.txt"), filepath.Join(other, "dir")
	links := map[string]string{
		"file-link":    filepath.ToSlash(file),
		"dir-link":     filepath.ToSlash(dir),
		"nt-file-link": `\??\` + file,
		"nt-dir-link":  `\??\` + dir,
		"long-link":    `\\?\` + dir,
		"guest-link":   "/etc/passwd",
	}
	for name, target := range links {
		if err := d.Symlink(target, name, d.Owner); err != nil {
			t.Skip("no links on this host:", err)
		}
		if a := stat(t, d, name); a.Mode != ModeSymlink|0o777 {
			t.Errorf("%s: mode %o", name, a.Mode)
		}
	}
	for name, want := range map[string]string{
		"file-link": filepath.ToSlash(file), "dir-link": filepath.ToSlash(dir),
		"nt-file-link": filepath.ToSlash(file), "nt-dir-link": filepath.ToSlash(dir),
		"guest-link": "/etc/passwd",
	} {
		if got, err := d.Readlink(name); err != nil || got != want {
			t.Errorf("readlink %s = %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"file-link", "nt-file-link"} {
		if data, err := os.ReadFile(filepath.Join(path, name)); err != nil || string(data) != "file" {
			t.Errorf("the host reads %s as %q, %v", name, data, err)
		}
	}
	for _, name := range []string{"dir-link", "nt-dir-link", "long-link"} {
		if data, err := os.ReadFile(filepath.Join(path, name, "inner.txt")); err != nil || string(data) != "inner" {
			t.Errorf("the host reads through %s as %q, %v", name, data, err)
		}
		if entries, err := os.ReadDir(filepath.Join(path, name)); err != nil || len(entries) != 1 {
			t.Errorf("the host lists %s as %v, %v", name, entries, err)
		}
		// The guest removes a link as a file, whatever it leads to.
		if err := d.Unlink(name); err != nil {
			t.Errorf("unlink %s: %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "inner.txt")); err != nil {
			t.Errorf("unlink %s removed what it led to: %v", name, err)
		}
	}
}

func TestAbsoluteTarget(t *testing.T) {
	for target, want := range map[string][2]string{
		`C:\Users\me`:          {`C:\Users\me`, `\??\C:\Users\me`},
		`d:\`:                  {`d:\`, `\??\d:\`},
		`\\server\share\x`:     {`\\server\share\x`, `\??\UNC\server\share\x`},
		`\??\C:\x`:             {`\\?\C:\x`, `\??\C:\x`},
		`\\?\C:\x`:             {`\\?\C:\x`, `\??\C:\x`},
		`\??\UNC\server\share`: {`\\server\share`, `\??\UNC\server\share`},
		`\\?\UNC\server\share`: {`\\server\share`, `\??\UNC\server\share`},
	} {
		if dos, nt, ok := absoluteTarget(target); !ok || dos != want[0] || nt != want[1] {
			t.Errorf("absoluteTarget(%q) = %q, %q, %v; want %q, %q", target, dos, nt, ok, want[0], want[1])
		}
	}
	for _, target := range []string{`\etc\passwd`, `relative\x`, `C:x`, `\\.\pipe\x`, ``} {
		if _, _, ok := absoluteTarget(target); ok {
			t.Errorf("absoluteTarget(%q) has a volume", target)
		}
	}
}
