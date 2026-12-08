package virtiofs

import (
	"encoding/binary"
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
// leads to, with the access asked and no more. It opens the file by its
// name in its directory, which the root opens as it opens every file
// (os.Root), so no link on the way leads out. An open that asks only for a
// file's extended attributes conflicts with no other program's, and a virus
// scanner does not read the file for it.
func openOwn(r *os.Root, name string, access uint32) (windows.Handle, error) {
	dir, base := path.Dir(name), path.Base(name)
	switch base {
	case ".":
		// The directory itself (the top), opened again: by a name of no
		// length in it.
		base = ""
	case "..":
		return 0, EINVAL
	}
	parent, err := r.Open(dir)
	if err != nil {
		return 0, err
	}
	defer parent.Close()
	var object windows.NTUnicodeString
	if base != "" {
		s, err := windows.NewNTUnicodeString(base)
		if err != nil {
			return 0, err
		}
		object = *s
	}
	attrs := windows.OBJECT_ATTRIBUTES{
		RootDirectory: windows.Handle(parent.Fd()),
		ObjectName:    &object,
		// As os.Root finds names: in any case.
		Attributes: windows.OBJ_CASE_INSENSITIVE,
	}
	attrs.Length = uint32(unsafe.Sizeof(attrs))
	var h windows.Handle
	err = windows.NtCreateFile(&h, access|windows.SYNCHRONIZE, &attrs, &windows.IO_STATUS_BLOCK{}, nil, 0,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, windows.FILE_OPEN,
		windows.FILE_SYNCHRONOUS_IO_NONALERT|windows.FILE_OPEN_FOR_BACKUP_INTENT|windows.FILE_OPEN_REPARSE_POINT, 0, 0)
	if err != nil {
		return 0, err
	}
	return h, nil
}

// hostKept is what the host keeps for the guest of the file of a name.
func hostKept(r *os.Root, name string) keep {
	h, err := openOwn(r, name, windows.FILE_READ_EA)
	if err != nil {
		return keep{}
	}
	defer windows.CloseHandle(h)
	return readLX(h)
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
	h, err := openOwn(r, name, windows.FILE_WRITE_EA)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	return writeLX(h, k)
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
