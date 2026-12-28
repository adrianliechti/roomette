//go:build !amd64

package x64

// Counter is for hosts with an x86-64 CPU (UseCounter).
func Counter() uint64 { panic("x64: no time-stamp counter") }

// A Clock is for those hosts too.
type Clock struct{}

func NewClock([]byte, uint64, uint64) *Clock { panic("x64: no time-stamp counter") }

func (*Clock) Asked(uint64)                 {}
func (*Clock) Native() (code, data uintptr) { return 0, 0 }
