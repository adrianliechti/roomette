//go:build !darwin

package hostfile

import "os"

// Order has what was written to f reach the drive before later writes do.
// These systems have nothing cheaper for it than Sync.
func Order(f *os.File) error { return Sync(f) }
