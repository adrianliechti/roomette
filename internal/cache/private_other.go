//go:build !unix

package cache

import (
	"fmt"
	"io/fs"
	"os"
)

// On Windows a file's owner and who may write to it are in its access
// control list, which is not checked: the user's cache directory, below
// %LocalAppData%, is the user's alone.

func private(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("cache: %s is not a directory", path)
	}
	return nil
}

func owned(fs.FileInfo) error { return nil }
