//go:build (arm64 || amd64) && !darwin && !linux && !windows

package host

// Discard gives the memory of whole pages of a commitment back to the
// system, where there is a way to.
func Discard([]byte) {}
