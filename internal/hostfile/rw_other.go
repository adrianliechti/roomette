//go:build !linux && !darwin && !windows

package hostfile

import "os"

// Readv reads bufs from f at off, and zeroes what lies past the end of f.
func Readv(f *os.File, bufs [][]byte, off int64) error { return ReadAll(f, bufs, off) }

// Writev writes bufs to f at off.
func Writev(f *os.File, bufs [][]byte, off int64) error {
	for _, b := range bufs {
		if _, err := f.WriteAt(b, off); err != nil {
			return err
		}
		off += int64(len(b))
	}
	return nil
}
