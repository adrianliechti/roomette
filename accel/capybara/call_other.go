//go:build !linux || (!arm64 && !amd64)

package capybara

import "syscall"

func shadowCall(op, a, b, c, d, e uintptr) (uintptr, uintptr, syscall.Errno) {
	return 0, 0, syscall.ENOSYS
}

func supportedFeatures(features uint64) uint64 { return 0 }
