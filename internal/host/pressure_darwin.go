//go:build arm64 || amd64

package host

import "golang.org/x/sys/unix"

// MemoryShort says whether macOS says that its memory is under pressure:
// at the level at which it warns its programs (2) or the critical one (4).
func MemoryShort() bool {
	level, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	return err == nil && level >= 2
}
