//go:build unix

package cache

import (
	"fmt"
	"io/fs"
	"os"
	"syscall"
)

// private fails unless path is a directory of the user's that no one else
// can write to.
func private(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("cache: %s is not a directory", path)
	}
	if err := owned(info); err != nil {
		return err
	}
	return nil
}

// owned fails unless the file is the user's and no one else can write to
// it.
func owned(info fs.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return fmt.Errorf("cache: %s is not the user's", info.Name())
	}
	if info.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("cache: others can write to %s", info.Name())
	}
	return nil
}
