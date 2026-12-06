package roomette

import (
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"gvisor.dev/gvisor/pkg/tcpip"
)

var (
	kernel32                  = windows.NewLazySystemDLL("kernel32.dll")
	queryPerformanceCounter   = kernel32.NewProc("QueryPerformanceCounter")
	queryPerformanceFrequency = kernel32.NewProc("QueryPerformanceFrequency")
)

// networkClock is the clock of the network's TCP. Go's monotonic clock on
// Windows reads the interrupt time, which moves when the system's timer
// fires: every 15.6 ms unless a program asked for less. A guest answers in
// microseconds, so nearly every round trip would measure as none, and what
// was sent in one tick as sent at once, which TCP takes for loss. The
// performance counter has a resolution of about 100 ns. Go 1.28 gives the
// monotonic clock that resolution, and this file can go then. It follows
// gvisor-tap-vsock's clock for the same stack (pkg/virtualnetwork).
func networkClock() tcpip.Clock {
	var frequency int64
	if queryPerformanceCounter.Find() != nil {
		return nil
	}
	if r, _, _ := queryPerformanceFrequency.Call(uintptr(unsafe.Pointer(&frequency))); r == 0 || frequency <= 0 {
		return nil
	}
	c := &counterClock{Clock: tcpip.NewStdClock(), counter: queryPerformanceCounter.Addr(), frequency: frequency}
	c.base = c.ticks()
	return c
}

// A counterClock is the standard clock with a monotonic time from the
// performance counter.
type counterClock struct {
	tcpip.Clock
	counter   uintptr
	frequency int64
	base      int64
}

func (c *counterClock) NowMonotonic() tcpip.MonotonicTime {
	ticks := c.ticks() - c.base
	elapsed := time.Duration(ticks/c.frequency)*time.Second + time.Duration(ticks%c.frequency*int64(time.Second)/c.frequency)
	return tcpip.MonotonicTime{}.Add(elapsed)
}

func (c *counterClock) ticks() int64 {
	var ticks int64
	// A call by its address keeps ticks off the heap.
	syscall.SyscallN(c.counter, uintptr(unsafe.Pointer(&ticks)))
	return ticks
}
