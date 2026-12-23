//go:build !windows && !darwin

package hostfile

import "os"

func GrowSparse(f *os.File, size int64) error { return f.Truncate(size) }
