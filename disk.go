package roomette

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
)

// Disk is a guest block device. Size is the capacity in bytes, rounded up
// to a full sector. Reads beyond the backing data are zero-filled. A
// writable File gives back to the host the space that the guest discards,
// where the host's file system can free part of a file. The guest reads and
// writes File at offsets, which on Windows moves File's own offset: to read
// what the guest wrote, read at an offset or seek first.
type Disk struct {
	File     *os.File
	Size     int64
	ReadOnly bool
	// Image supplies an immutable backing store in place of File. An image
	// is always presented to the guest as a read-only device.
	Image io.ReaderAt
	// Overlay, in place of File, is a writable disk over a read-only
	// image, whose changes are in a file of their own. A Size of 0 is the
	// overlay's.
	Overlay *Overlay
	// Sync is what a guest flush, such as an fsync, does to File.
	Sync SyncMode
}

// SyncMode trades the durability of a disk's data for the cost of a flush.
// Whatever the mode, data that the guest wrote survives the guest and this
// process, because it is in the host's file.
type SyncMode int

const (
	// SyncFull makes flushed data survive a power failure. It is the
	// default. On macOS each flush then takes milliseconds, because the
	// drive has to empty its cache.
	SyncFull SyncMode = iota
	// SyncOrdered makes writes reach the drive in the order of the flushes
	// between them. After a power failure the file system is consistent, but
	// what the guest flushed last may be missing. macOS does this far
	// faster than a full flush; other hosts treat it as SyncFull.
	SyncOrdered
	// SyncNone leaves the data in the host's cache, to be written when the
	// host chooses. A power failure or host crash can then corrupt the
	// guest's file system.
	SyncNone
)

func (d Disk) readOnly() bool { return d.ReadOnly || d.Image != nil }

// errNoPunch is what punchHole says on a host or file system that does not
// free part of a file.
var errNoPunch = errors.New("the file system does not free part of a file")

// punch frees the range of the disk's file, which then reads as zeros, or
// says why not.
func (d *disk) punch(off, n int64) error {
	if d.noPunch.Load() {
		return errNoPunch
	}
	err := punchHole(d.File, off, n)
	if errors.Is(err, errNoPunch) {
		d.noPunch.Store(true)
	}
	return err
}

var zeros [256 << 10]byte

func writeZeros(f *os.File, off, n int64) error {
	for n > 0 {
		k := min(n, int64(len(zeros)))
		if _, err := f.WriteAt(zeros[:k], off); err != nil {
			return err
		}
		off, n = off+k, n-k
	}
	return nil
}

// Seed makes f the data disk of the kernel's compressed KWSPARS1 template:
// what f held is gone, f is as long as the template's disk, or as it was if
// that is longer, and only the template's nonzero blocks are written. f is
// then a sparse file, which takes no space but for those blocks and what
// the guest writes later, and gives back what the guest discards. On
// Windows, where a file is sparse only once it is marked so, Seed marks it
// where the file system has sparse files.
func Seed(f *os.File, template []byte) error {
	z, err := gzip.NewReader(bytes.NewReader(template))
	if err != nil {
		return err
	}
	defer z.Close()
	var head [24]byte
	if _, err = io.ReadFull(z, head[:]); err != nil {
		return err
	}
	if string(head[:8]) != "KWSPARS1" {
		return fmt.Errorf("invalid data disk template")
	}
	size := binary.LittleEndian.Uint64(head[8:])
	block, n := binary.LittleEndian.Uint32(head[16:]), binary.LittleEndian.Uint32(head[20:])
	if block < 512 || block > 1<<20 || block&(block-1) != 0 || n > 1<<20 {
		return fmt.Errorf("invalid data disk geometry")
	}
	if size > math.MaxInt64 {
		return fmt.Errorf("invalid data disk size %d", size)
	}
	indices := make([]uint64, n)
	if err = binary.Read(z, binary.LittleEndian, indices); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		return err
	}
	if err = f.Truncate(0); err != nil {
		return err
	}
	markSparse(f)
	if err = f.Truncate(max(st.Size(), int64(size))); err != nil {
		return err
	}
	b := make([]byte, block)
	for i, idx := range indices {
		if idx >= size/uint64(block) || (i > 0 && idx <= indices[i-1]) {
			return fmt.Errorf("invalid data disk block %d", idx)
		}
		if _, err = io.ReadFull(z, b); err != nil {
			return err
		}
		if _, err = f.WriteAt(b, int64(idx*uint64(block))); err != nil {
			return err
		}
	}
	if _, err = z.Read(b[:1]); err != io.EOF {
		return fmt.Errorf("invalid data disk trailer: %v", err)
	}
	return f.Sync()
}

// DataDiskTemplate returns the sparse ext4 template that Seed writes to a data disk.
func DataDiskTemplate(kernel []byte) ([]byte, error) {
	return Section(kernel, "roomette.datadisk")
}

// Append a newc archive containing the builder init. Linux accepts
// concatenated initramfs archives, leaving upstream files intact.
func initArchive(files map[string][]byte) []byte {
	var out bytes.Buffer
	add := func(name string, data []byte, mode uint32) {
		fmt.Fprintf(&out, "070701%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x%08x", 0, mode, 0, 0, 1, 0, len(data), 0, 0, 0, 0, len(name)+1, 0)
		out.WriteString(name)
		out.WriteByte(0)
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
		out.Write(data)
		for out.Len()%4 != 0 {
			out.WriteByte(0)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(files)) {
		if strings.HasSuffix(name, "/") {
			add(strings.TrimSuffix(name, "/"), nil, 0040755)
		} else {
			add(name, files[name], 0100755)
		}
	}
	add("TRAILER!!!", nil, 0)
	return out.Bytes()
}

// Section locates a custom section without allocating or compiling the kernel.
func Section(wasm []byte, name string) ([]byte, error) {
	if len(wasm) < 8 || string(wasm[:4]) != "\x00asm" {
		return nil, fmt.Errorf("invalid WebAssembly bundle")
	}
	for p := 8; p < len(wasm); {
		id := wasm[p]
		p++
		l, n := binary.Uvarint(wasm[p:])
		if n <= 0 || l > uint64(len(wasm)-p-n) {
			break
		}
		p += n
		section := wasm[p : p+int(l)]
		p += int(l)
		if id != 0 {
			continue
		}
		size, n := binary.Uvarint(section)
		if n > 0 && size <= uint64(len(section)-n) && string(section[n:n+int(size)]) == name {
			return section[n+int(size):], nil
		}
	}
	return nil, fmt.Errorf("missing kernel section %q", name)
}
