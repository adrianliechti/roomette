//go:build !linux && !darwin && !windows

package virtiofs

import (
	"io/fs"
	"os"
	"time"
)

const (
	openNoWait    = 0
	openDirectory = 0
)

// hostTakesSetID: not known of this host (Dir.setID).
const hostTakesSetID = false

// holdDirs: the server names files by the directories that it holds
// (at.go).
const holdDirs = false

// badName says whether the host has no file of a name.
func badName(string) bool { return false }

// hostAttr adds what the host says of a file beyond what Go's FileInfo
// has: nothing that this package knows how to ask this host for.
func hostAttr(fs.FileInfo, *Attr, keep) {}

// hostStatFS is a file system of a size that no program finds too small.
func hostStatFS(string) (StatFS, error) {
	return StatFS{Blocks: 1 << 28, BlocksFree: 1 << 27, BlocksAvailable: 1 << 27}, nil
}

func hostAllocate(*os.File, uint32, int64, int64) error                       { return ENOSYS }
func hostSeekData(*os.File, int64, int) (int64, error)                        { return 0, ENOSYS }
func hostCopy(_, _ *os.File, _, _, _ int64) (int64, bool, error)              { return 0, false, nil }
func hostSync(*os.Root) error                                                 { return ENOSYS }
func hostBirth(*os.File) time.Time                                            { return time.Time{} }
func hostBirthOf(*os.Root, string) time.Time                                  { return time.Time{} }
func hostTempFile(*os.Root, string, OpenFlags, fs.FileMode) (*os.File, error) { return nil, ENOSYS }
func hostLink(*os.File, *os.Root, string) error                               { return ENOSYS }
