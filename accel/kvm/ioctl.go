//go:build linux && (amd64 || arm64)

package kvm

import (
	"syscall"
	"unsafe"
)

// From Linux's include/uapi/linux/kvm.h, for every architecture.
const (
	kvmGetAPIVersion       = 0xae00
	kvmCreateVM            = 0xae01
	kvmCheckExtension      = 0xae03
	kvmGetVCPUMmapSize     = 0xae04
	kvmCreateVCPU          = 0xae41
	kvmSetUserMemoryRegion = 0x4020ae46
	kvmRun                 = 0xae80

	exitWindow = 7 // KVM_EXIT_IRQ_WINDOW_OPEN
)

type memoryRegion struct {
	slot, flags   uint32
	address, size uint64
	host          uintptr
}

// ioctl repeats a call that a signal interrupted, for all but KVM_RUN.
func ioctl(fd int, request, argument uintptr) (uintptr, error) {
	for {
		result, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), request, argument)
		switch errno {
		case 0:
			return result, nil
		case syscall.EINTR, syscall.EAGAIN:
		default:
			return 0, errno
		}
	}
}

func address(b []byte) uintptr { return uintptr(unsafe.Pointer(&b[0])) }

// monitorCode is where the monitor is in the program. Its code does not
// depend on its own address.
func monitorCode() unsafe.Pointer
