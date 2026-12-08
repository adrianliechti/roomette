//go:build !windows

package virtiofs

import (
	"io/fs"
	"os"
)

// The host keeps a file's mode itself, with the chmod that comes first,
// and no owner but its own: the Dir keeps the guest's (mark).
func hostKept(*os.Root, string) keep              { return keep{} }
func hostKeptOpen(*os.File) keep                  { return keep{} }
func hostKeep(_ *os.Root, _ string, k keep) uint8 { return k.has & keepMode }
func hostKeepOpen(_ *os.File, k keep) uint8       { return k.has & keepMode }

// hostLstat is the Lstat of the file of a name, of which the host keeps
// nothing more for the guest.
func hostLstat(r *os.Root, name string) (fs.FileInfo, keep, error) {
	fi, err := r.Lstat(name)
	return fi, keep{}, err
}
