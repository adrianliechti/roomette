package virtiofs

import (
	"encoding/binary"
	"io/fs"
	"os"
	"path"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Windows keeps a file's owner and mode for the guest where WSL keeps them:
// in the file's extended attributes $LXUID, $LXGID and $LXMOD, each a
// 32-bit number in little-endian order, the mode with the type bits that
// Linux has. A file that WSL made on a drive it mounted with metadata has
// them, and WSL sees the guest's owners and modes. They take no privileges:
// writing them takes the right to write the file's extended attributes,
// which the right to write the file has. NTFS has them; FAT and exFAT do
// not, and there the Dir keeps them (mark).
var lxNames = [...]string{"$LXUID", "$LXGID", "$LXMOD"}

// lxBits is which of the three each is.
var lxBits = [...]uint8{keepUID, keepGID, keepMode}

// lxQuery is the list of the three's names that NtQueryEaFile takes
// (FILE_GET_EA_INFORMATION): for each, the offset of the next, the name's
// length, and the name, ended with a zero and padded to a multiple of four.
var lxQuery = func() []byte {
	var b []byte
	for i, name := range lxNames {
		entry := make([]byte, (5+len(name)+1+3)&^3)
		if i < len(lxNames)-1 {
			binary.LittleEndian.PutUint32(entry, uint32(len(entry)))
		}
		entry[4] = byte(len(name))
		copy(entry[5:], name)
		b = append(b, entry...)
	}
	return b
}()

// openOwn opens the file of a name itself, a link too and not what it
// leads to, with the access asked: by its name in its directory, which the
// root opens as it opens every file, so no link on the way leads out. It is
// how os.Root's Lstat opens a file. An open that asks only for a file's
// extended attributes conflicts with no other program's, and a virus
// scanner does not read the file for it. The top is os.Root's own open of
// it, with what a stat takes (FILE_GENERIC_READ), and for more, such as the
// right to write its extended attributes, opened again through that.
func openOwn(r *os.Root, name string, access uint32) (*os.File, error) {
	dir, base := path.Dir(name), path.Base(name)
	switch base {
	case ".":
		top, err := r.Open(".")
		if err != nil || access&^windows.FILE_GENERIC_READ == 0 {
			return top, err
		}
		defer top.Close()
		// A name of nothing in a directory is the directory itself.
		return openIn(top, "", name, access)
	case "..":
		return nil, EINVAL
	}
	parent, err := r.Open(dir)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	return openIn(parent, base, name, access)
}

// openIn opens the file of a name in an open directory, itself and not
// what a link leads to, with the access asked. name is its name for an
// error.
func openIn(parent *os.File, base, name string, access uint32) (*os.File, error) {
	object, err := windows.NewNTUnicodeString(base)
	if err != nil {
		return nil, err
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()),
		ObjectName:    object,
		// As os.Root finds names: in any case.
		Attributes: windows.OBJ_CASE_INSENSITIVE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &attrs, &windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		if s, ok := err.(windows.NTStatus); ok {
			// As Win32 has it, which says what Go and errno know.
			err = s.Errno()
		}
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(h), name), nil
}

// hostLstat is the Lstat of the file of a name, and what the host keeps of
// it for the guest, from one open of the file: os.Root's Lstat opens it as
// openOwn does, with the same access, and has the same of it. Reading the
// attributes by a second open would take as long again, for the lookup
// through the directories on the way.
func hostLstat(r *os.Root, name string) (fs.FileInfo, keep, error) {
	f, err := openOwn(r, name, windows.FILE_GENERIC_READ)
	if err != nil {
		return nil, keep{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, keep{}, err
	}
	return fi, readLX(windows.Handle(f.Fd())), nil
}

// hostKept is what the host keeps for the guest of the file of a name.
func hostKept(r *os.Root, name string) keep {
	f, err := openOwn(r, name, windows.FILE_READ_EA)
	if err != nil {
		return keep{}
	}
	defer f.Close()
	return readLX(windows.Handle(f.Fd()))
}

// hostKeptOpen is hostKept of an open file, which os.Root opens with the
// right to read its extended attributes.
func hostKeptOpen(f *os.File) keep { return readLX(windows.Handle(f.Fd())) }

// readLX reads the three attributes of an open file, of which it may have
// none, or other attributes and not these, which come back empty.
func readLX(h windows.Handle) keep {
	var buf [128]byte
	var iosb windows.IO_STATUS_BLOCK
	if err := windows.NtQueryEaFile(h, &iosb, &buf[0], uint32(len(buf)), false, &lxQuery[0], uint32(len(lxQuery)), nil, true); err != nil {
		return keep{}
	}
	var k keep
	values := [...]*uint32{&k.uid, &k.gid, &k.mode}
	// Each entry (FILE_FULL_EA_INFORMATION): the offset of the next, flags,
	// the name's length, the value's, the name and a zero, the value.
	b := buf[:min(int(iosb.Information), len(buf))]
	for off := 0; off+8 <= len(b); {
		n, v := int(b[off+5]), int(binary.LittleEndian.Uint16(b[off+6:]))
		if value := off + 8 + n + 1; v == 4 && value+v <= len(b) {
			for i, name := range lxNames {
				if strings.EqualFold(string(b[off+8:off+8+n]), name) {
					*values[i] = binary.LittleEndian.Uint32(b[value:])
					k.has |= lxBits[i]
				}
			}
		}
		next := int(binary.LittleEndian.Uint32(b[off:]))
		if next == 0 {
			break
		}
		off += next
	}
	return k
}

// hostKeep has the host keep what k has of the file of a name, and says
// what it kept: all of it, or on a file system without extended attributes,
// or for a file whose attributes this process may not write, nothing.
func hostKeep(r *os.Root, name string, k keep) uint8 {
	f, err := openOwn(r, name, windows.FILE_WRITE_EA)
	if err != nil {
		return 0
	}
	defer f.Close()
	return writeLX(windows.Handle(f.Fd()), k)
}

// hostKeepOpen is hostKeep of an open file: one that was made, which was
// opened to be written.
func hostKeepOpen(f *os.File, k keep) uint8 { return writeLX(windows.Handle(f.Fd()), k) }

// writeLX writes what k has as the three attributes, at once: entries as
// readLX reads them, each but the last padded to a multiple of four.
func writeLX(h windows.Handle, k keep) uint8 {
	var b []byte
	last := -1
	for i, name := range lxNames {
		if k.has&lxBits[i] == 0 {
			continue
		}
		if last >= 0 {
			for len(b)%4 != 0 {
				b = append(b, 0)
			}
			binary.LittleEndian.PutUint32(b[last:], uint32(len(b)-last))
		}
		last = len(b)
		b = append(b, 0, 0, 0, 0, 0, byte(len(name)), 4, 0)
		b = append(append(b, name...), 0)
		b = binary.LittleEndian.AppendUint32(b, [...]uint32{k.uid, k.gid, k.mode}[i])
	}
	if len(b) == 0 {
		return 0
	}
	if err := windows.NtSetEaFile(h, &windows.IO_STATUS_BLOCK{}, &b[0], uint32(len(b))); err != nil {
		return 0
	}
	return k.has
}
