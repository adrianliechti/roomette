//go:build !linux && (arm64 || amd64)

package kernel

// installFaults says that the host has no handler of faults for compiled
// code: on macOS and Windows a fault of it ends the program.
func installFaults() bool { return false }
