//go:build linux && (arm64 || amd64)

package kernel

import (
	"syscall"
	"time"
	"unsafe"
)

// On Linux an instance that waits sleeps in a futex of its own (waiter),
// and a notification wakes it there.
const hasFutex = true

const (
	futexWaitPrivate = 0 | 128
	futexWakePrivate = 1 | 128
)

// futexWait sleeps while the word holds val, for at most d if it is not
// negative. It returns 0 when woken, or why not: EAGAIN when the word held
// another value, ETIMEDOUT, or EINTR.
func futexWait(p *uint32, val uint32, d time.Duration) syscall.Errno {
	var ts *syscall.Timespec
	if d >= 0 {
		t := syscall.NsecToTimespec(int64(d))
		ts = &t
	}
	_, _, e := syscall.Syscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(p)), futexWaitPrivate, uintptr(val), uintptr(unsafe.Pointer(ts)), 0, 0)
	return e
}

// futexWake wakes up to n of those who sleep at the word, and returns how
// many it woke.
func futexWake(p *uint32, n uint32) uint32 {
	r, _, e := syscall.RawSyscall6(syscall.SYS_FUTEX, uintptr(unsafe.Pointer(p)), futexWakePrivate, uintptr(min(n, 1<<31-1)), 0, 0, 0)
	if e != 0 {
		return 0
	}
	return uint32(r)
}
