//go:build arm64 || amd64

package capybara

import (
	"runtime"
	"syscall"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/hostcpu"
	"github.com/adrianliechti/roomette/internal/x64"
)

func shadowCall(op, a, b, c, d, e uintptr) (uintptr, uintptr, syscall.Errno) {
	return syscall.RawSyscall6(sysShadow, op, a, b, c, d, e)
}

func supportedFeatures(features uint64) uint64 {
	// The kernel saves FP and AdvSIMD on ARM64, x87, SSE and AVX on AMD64.
	if runtime.GOARCH == "arm64" {
		features &^= a64.IsaSVE
	} else {
		features &^= x64.V4ISA
	}
	return hostcpu.Features(features)
}
