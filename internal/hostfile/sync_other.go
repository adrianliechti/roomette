//go:build !darwin && !linux && !windows

package hostfile

import "os"

// Sync has what was written to f reach the drive.
func Sync(f *os.File) error {
	return f.Sync()
}
