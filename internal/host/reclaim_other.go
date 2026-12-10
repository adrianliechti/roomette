//go:build (arm64 || amd64) && !darwin && !windows

package host

// Reclaim releases the backing pages of an unused range in a guest mapping
// made by Reserve and Commit.
func Reclaim(b []byte) { Discard(b) }
