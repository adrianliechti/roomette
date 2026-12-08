//go:build !windows

package virtiofs

import "os"

// The host keeps a file's mode itself, with the chmod that comes first,
// and no owner but its own: the Dir keeps the guest's (mark).
func hostKept(*os.Root, string) keep              { return keep{} }
func hostKeptOpen(*os.File) keep                  { return keep{} }
func hostKeep(_ *os.Root, _ string, k keep) uint8 { return k.has & keepMode }
func hostKeepOpen(_ *os.File, k keep) uint8       { return k.has & keepMode }
