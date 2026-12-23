// Package hostfile does I/O on the files of the host that are a guest's
// disks, with what each system has for it: vectored reads and writes, holes,
// sparse files, and flushes that keep writes in order.
package hostfile

import (
	"errors"
	"io"
	"os"
)

// ErrNoPunch is what Punch says on a host or file system that does not
// free part of a file.
var ErrNoPunch = errors.New("the file system does not free part of a file")

// Zeros is what WriteZeros writes at a time.
var Zeros [256 << 10]byte

// WriteZeros writes n zeros to f at off.
func WriteZeros(f *os.File, off, n int64) error {
	for n > 0 {
		k := min(n, int64(len(Zeros)))
		if _, err := f.WriteAt(Zeros[:k], off); err != nil {
			return err
		}
		off, n = off+k, n-k
	}
	return nil
}

// ReadAll reads bufs from an image at off, one after the other, and zeroes
// what lies past its end.
func ReadAll(image io.ReaderAt, bufs [][]byte, off int64) error {
	for _, b := range bufs {
		n, err := image.ReadAt(b, off)
		if err != nil && err != io.EOF {
			return err
		}
		clear(b[n:])
		off += int64(len(b))
	}
	return nil
}
