package x64

import "unsafe"

// Counter reads the CPU's time-stamp counter, after all loads before it.
func Counter() uint64

// A Clock answers the kernel's clock_time_get for its monotonic clock without
// Go, where that is a function of the counter alone (Counter). Every so often
// it has the host asked instead, which looks after the devices then.
type Clock struct {
	mem           uintptr
	last          uint64 // the last address in the memory for a time
	scale, offset uint64 // the time is the counter times scale>>32, less offset
	asked, every  uint64 // when the host was asked last, and for how long it need not be
}

// NewClock makes a clock for the memory.
func NewClock(mem []byte, scale, offset uint64) *Clock {
	return &Clock{mem: uintptr(unsafe.Pointer(&mem[0])), last: uint64(len(mem) - 8), scale: scale, offset: offset, every: 50_000}
}

// Asked says that the host was asked, at a time of the clock.
func (c *Clock) Asked(now uint64) { c.asked = now }

// Native is the clock's code and data, for kernel.Instance.SetNative.
func (c *Clock) Native() (code, data uintptr) { return clockCode(), uintptr(unsafe.Pointer(c)) }

func clockCode() uintptr
