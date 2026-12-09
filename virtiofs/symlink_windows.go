package virtiofs

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"golang.org/x/sys/windows"
)

// hostSymlink makes the file of a name in r a link that leads to target,
// one that the host follows too. os.Root writes a target as it is given,
// and makes a directory link only for a relative target that names a
// directory in the root. But Windows follows an absolute link only by the
// target's NT path (\??\C:\x for C:\x), and opens a file link to a
// directory as a file, which it does not list. So a target with a volume,
// such as another share's, is written as its NT path, and a link to such
// a directory is a directory with the link's reparse point, as
// CreateSymbolicLink makes one. A target without a volume, such as a
// guest's /etc/passwd, stays as it is.
func hostSymlink(r *os.Root, target, name string) error {
	dos, nt, ok := absoluteTarget(target)
	if !ok {
		return r.Symlink(target, name)
	}
	if fi, err := os.Stat(dos); err != nil || !fi.IsDir() {
		return r.Symlink(nt, name)
	}
	if err := r.Mkdir(name, 0o777); err != nil {
		return err
	}
	if err := setLink(r, name, nt, dos); err != nil {
		r.Remove(name)
		return err
	}
	return nil
}

// absoluteTarget is the path and the NT path of a target with a volume: a
// drive's (C:\x), a share's (\\server\share\x), or a path that names its
// volume for the NT namespace already (\\?\C:\x, \??\C:\x). A device's
// (\\.\pipe\x) or a path on the current drive (\x) is not one.
func absoluteTarget(target string) (dos, nt string, ok bool) {
	switch {
	case strings.HasPrefix(target, `\??\UNC\`), strings.HasPrefix(target, `\\?\UNC\`):
		rest := target[len(`\??\UNC\`):]
		return `\\` + rest, `\??\UNC\` + rest, true
	case strings.HasPrefix(target, `\??\`), strings.HasPrefix(target, `\\?\`):
		rest := target[len(`\??\`):]
		return `\\?\` + rest, `\??\` + rest, true
	case strings.HasPrefix(target, `\\.\`):
		return "", "", false
	case strings.HasPrefix(target, `\\`):
		return target, `\??\UNC\` + target[len(`\\`):], true
	case filepath.VolumeName(target) != "" && filepath.IsAbs(target):
		return target, `\??\` + target, true
	}
	return "", "", false
}

// maxReparse is the most that a reparse point holds
// (MAXIMUM_REPARSE_DATA_BUFFER_SIZE).
const maxReparse = 16 << 10

// setLink makes the empty directory of a name in r a symbolic link to nt,
// which shows as dos: its reparse point (REPARSE_DATA_BUFFER), with the
// tag, the length of what follows the first eight bytes, the offsets and
// lengths of the two names in bytes, the flags (0, an absolute target) and
// the names.
func setLink(r *os.Root, name, nt, dos string) error {
	substitute, err := windows.UTF16FromString(nt)
	if err != nil {
		return err
	}
	show, err := windows.UTF16FromString(dos)
	if err != nil {
		return err
	}
	substitute, show = substitute[:len(substitute)-1], show[:len(show)-1]
	names := 2 * (len(substitute) + len(show))
	if 20+names > maxReparse {
		return ENAMETOOLONG
	}
	b := make([]byte, 0, 20+names)
	b = binary.LittleEndian.AppendUint32(b, windows.IO_REPARSE_TAG_SYMLINK)
	b = binary.LittleEndian.AppendUint16(b, uint16(12+names))
	b = binary.LittleEndian.AppendUint16(b, 0)
	b = binary.LittleEndian.AppendUint16(b, 0)
	b = binary.LittleEndian.AppendUint16(b, uint16(2*len(substitute)))
	b = binary.LittleEndian.AppendUint16(b, uint16(2*len(substitute)))
	b = binary.LittleEndian.AppendUint16(b, uint16(2*len(show)))
	b = binary.LittleEndian.AppendUint32(b, 0)
	for _, c := range append(substitute, show...) {
		b = binary.LittleEndian.AppendUint16(b, c)
	}
	f, err := openOwn(r, name, windows.FILE_WRITE_ATTRIBUTES)
	if err != nil {
		return err
	}
	defer f.Close()
	return withLinkPrivilege(func() error {
		var n uint32
		return windows.DeviceIoControl(windows.Handle(f.Fd()), windows.FSCTL_SET_REPARSE_POINT, &b[0], uint32(len(b)), nil, 0, &n, nil)
	})
}

// withLinkPrivilege calls f with the privilege to make links enabled, if
// the process holds it: an administrator's elevated process holds it but
// not enabled, and CreateSymbolicLink, and os.Root, enable it for the
// call, on the thread alone.
func withLinkPrivilege(f func() error) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	if windows.ImpersonateSelf(windows.SecurityImpersonation) != nil {
		return f()
	}
	defer windows.RevertToSelf()
	var token windows.Token
	if windows.OpenThreadToken(windows.CurrentThread(), windows.TOKEN_QUERY|windows.TOKEN_ADJUST_PRIVILEGES, false, &token) != nil {
		return f()
	}
	defer token.Close()
	var p windows.Tokenprivileges
	name, _ := windows.UTF16PtrFromString("SeCreateSymbolicLinkPrivilege")
	if windows.LookupPrivilegeValue(nil, name, &p.Privileges[0].Luid) == nil {
		p.PrivilegeCount = 1
		p.Privileges[0].Attributes = windows.SE_PRIVILEGE_ENABLED
		windows.AdjustTokenPrivileges(token, false, &p, 0, nil, nil)
	}
	return f()
}
