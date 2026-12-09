//go:build !linux && (arm64 || amd64)

package host

// PreferHuge does nothing: macOS and Windows give a program huge pages only
// when it maps memory for them alone, and then never in pieces.
func PreferHuge([]byte) {}

func avoidHuge([]byte) {}
