//go:build (arm64 || amd64) && !linux && !darwin && !windows

package host

// MemoryShort says nothing of a host that this package does not know how to
// ask: never short.
func MemoryShort() bool { return false }
