//go:build linux && (arm64 || amd64)

package host

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/unix"
)

// On Linux the handler of SIGSEGV and SIGBUS is faultHandler, in assembly:
// it runs on the signal's stack, touches only faultCode, what the kernel
// gives it and the memory that watched code that keeps its registers
// points it at, and passes any fault that is not of watched code to the
// handler that was there before, as if the kernel had called that one.

// faultHandler is entered as the kernel enters a handler of a signal.
func faultHandler()

var (
	// faultHandlerAddr is faultHandler's address (fault_linux_*.s).
	faultHandlerAddr uintptr
	// oldSegv and oldBus are the handlers that were there before.
	oldSegv, oldBus uintptr

	faultOnce sync.Once
	faultOn   bool
)

// sigaction is the kernel's struct sigaction, as rt_sigaction(2) takes it
// on amd64 and arm64.
type sigaction struct {
	handler, flags, restorer, mask uintptr
}

func rtSigaction(sig uintptr, act, old *sigaction) bool {
	_, _, e := unix.RawSyscall6(unix.SYS_RT_SIGACTION, sig, uintptr(unsafe.Pointer(act)), uintptr(unsafe.Pointer(old)), 8, 0, 0)
	return e == 0
}

// installFaults puts faultHandler in front of the handlers of SIGSEGV and
// SIGBUS, once, with what they were installed with otherwise: Go's flags,
// mask and return to the kernel. It reports whether it is there.
func installFaults() bool {
	faultOnce.Do(func() {
		var segv, bus sigaction
		if !rtSigaction(uintptr(unix.SIGSEGV), nil, &segv) || !rtSigaction(uintptr(unix.SIGBUS), nil, &bus) {
			return
		}
		// A default or ignored signal has no handler to pass faults to.
		if segv.handler <= 1 || bus.handler <= 1 {
			return
		}
		oldSegv, oldBus = segv.handler, bus.handler
		segv.handler, bus.handler = faultHandlerAddr, faultHandlerAddr
		faultOn = rtSigaction(uintptr(unix.SIGSEGV), &segv, nil) && rtSigaction(uintptr(unix.SIGBUS), &bus, nil)
	})
	return faultOn
}
