//go:build !windows

package virtiofs

import "os"

// hostSymlink makes the file of a name in r a link that leads to target.
func hostSymlink(r *os.Root, target, name string) error { return r.Symlink(target, name) }
