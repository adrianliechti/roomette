//go:build !linux && (arm64 || amd64)

package host

// installFaults says that the host has no handler of faults for generated
// code: on macOS and Windows a fault of it ends the program.
func installFaults() bool { return false }

func faultRegister(int) uintptr { return 0 }
