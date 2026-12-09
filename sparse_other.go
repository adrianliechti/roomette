//go:build !windows && !darwin

package roomette

import "os"

func growSparse(f *os.File, size int64) error { return f.Truncate(size) }
