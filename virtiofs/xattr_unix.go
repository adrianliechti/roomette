//go:build linux || darwin

package virtiofs

import (
	"bytes"
	"errors"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// A Dir's extended attributes are the host's. The guest's user. attributes
// are the host's in the namespace that any program may write in (xattrUser),
// and those of the guest's security. and trusted. namespaces, which only a
// privileged program of the host could set, are there too, under names
// that begin with xattrOwn: a program of the host sets them without
// privileges, and a program of the guest cannot set them as user.
// attributes. The guest's kernel keeps POSIX ACLs (system.) only where a
// share takes part in its checks, which a share does not: they are not
// kept.
const xattrOwn = "roomette."

// hostXattr is the host's name for an attribute of the guest, and false for
// one that the host does not keep.
func hostXattr(attr string) (string, bool) {
	if rest, ok := strings.CutPrefix(attr, "user."); ok {
		if strings.HasPrefix(rest, xattrOwn) {
			return "", false
		}
		return xattrUser + rest, true
	}
	if strings.HasPrefix(attr, "security.") || strings.HasPrefix(attr, "trusted.") {
		return xattrUser + xattrOwn + attr, true
	}
	return "", false
}

// guestXattr is the guest's name for an attribute of the host, and "" for
// one that is not the guest's.
func guestXattr(host string) string {
	rest, ok := strings.CutPrefix(host, xattrUser)
	if !ok || rest == "" {
		return ""
	}
	if own, ok := strings.CutPrefix(rest, xattrOwn); ok {
		if strings.HasPrefix(own, "security.") || strings.HasPrefix(own, "trusted.") {
			return own
		}
		return ""
	}
	return "user." + rest
}

// xattrFile opens a file to read or change its attributes, which only
// regular files and directories have: nil for any other.
func (d *Dir) xattrFile(name string) (*os.File, error) {
	if badName(name) {
		return nil, ENOENT
	}
	fi, err := d.root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return nil, nil
	}
	return d.root.OpenFile(name, os.O_RDONLY|openNoWait, 0)
}

// xattrErr is the guest's error for an error of the host's calls.
func xattrErr(err error) error {
	if errors.Is(err, noXattr) {
		return ENODATA
	}
	return err
}

// sized calls get with a buffer of the size that it asks for, as the
// host's calls that read a value of any size do: with none, they say its
// size.
func sized(get func(buf []byte) (int, error)) ([]byte, error) {
	for {
		n, err := get(nil)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n)
		if n, err = get(buf); err != unix.ERANGE {
			return buf[:n], err
		}
		// It grew in between.
	}
}

func (d *Dir) Xattr(name, attr string) ([]byte, error) {
	host, ok := hostXattr(attr)
	if !ok {
		return nil, ENODATA
	}
	f, err := d.xattrFile(name)
	if f == nil {
		if err == nil {
			err = ENODATA
		}
		return nil, err
	}
	defer f.Close()
	var value []byte
	err = fd(f, func(fd int) error {
		var err error
		value, err = sized(func(buf []byte) (int, error) { return unix.Fgetxattr(fd, host, buf) })
		return err
	})
	return value, xattrErr(err)
}

func (d *Dir) Xattrs(name string) ([]string, error) {
	f, err := d.xattrFile(name)
	if f == nil {
		return nil, err
	}
	defer f.Close()
	var list []byte
	if err := fd(f, func(fd int) error {
		var err error
		list, err = sized(func(buf []byte) (int, error) { return unix.Flistxattr(fd, buf) })
		return err
	}); err != nil {
		return nil, err
	}
	var names []string
	for host := range bytes.SplitSeq(list, []byte{0}) {
		if name := guestXattr(string(host)); name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

func (d *Dir) SetXattr(name, attr string, value []byte, flags int) error {
	host, ok := hostXattr(attr)
	switch {
	case !ok && strings.HasPrefix(attr, "user."):
		return EPERM
	case !ok:
		return EOPNOTSUPP
	}
	f, err := d.xattrFile(name)
	if f == nil {
		if err == nil {
			err = EPERM
		}
		return err
	}
	defer f.Close()
	hostFlags := 0
	if flags&XattrCreate != 0 {
		hostFlags |= xattrCreate
	}
	if flags&XattrReplace != 0 {
		hostFlags |= xattrReplace
	}
	return xattrErr(fd(f, func(fd int) error { return unix.Fsetxattr(fd, host, value, hostFlags) }))
}

func (d *Dir) RemoveXattr(name, attr string) error {
	host, ok := hostXattr(attr)
	if !ok {
		return ENODATA
	}
	f, err := d.xattrFile(name)
	if f == nil {
		if err == nil {
			err = ENODATA
		}
		return err
	}
	defer f.Close()
	return xattrErr(fd(f, func(fd int) error { return unix.Fremovexattr(fd, host) }))
}
