//go:build arm64 || amd64

package kernel

import (
	"sync"
	"sync/atomic"
)

// Compiled code checks few of its accesses of the memory: one beyond the
// memory lands in the address space that the memory reserves, where
// nothing is mapped, and the processor faults. Where the host lets a
// program handle its own faults (fault_linux.go), the handler of the
// signal looks at where the code was: a fault of a module's code goes on
// at a stub of the code (stubs.fault), which leaves for the host with a
// trap (trapFault), and Run returns that as an error. Any other fault goes
// to the handler that was there before, Go's, which ends the program as it
// always did.

// faultSlots is how many modules' code may be watched at a time: each guest
// compiles its kernel once, so as many guests at a time as a program runs.
// Code beyond them faults as it would without a handler.
const faultSlots = 256

// A faultRange is code whose faults go on at stub. The handler reads it
// without a lock: end is written last and taken back first.
type faultRange struct {
	// +checkatomic
	start uintptr
	// +checkatomic
	end uintptr
	// +checkatomic
	stub uintptr
}

var (
	faultMu sync.Mutex
	// +checklocks:faultMu
	faultCode [faultSlots]faultRange
)

// watchFaults has a fault of the code in [start, end) go on at stub, until
// the function that it returns is called. It returns nil if the host has
// no way for it, or no slot is free.
func watchFaults(start, end, stub uintptr) func() {
	if !installFaults() {
		return nil
	}
	faultMu.Lock()
	defer faultMu.Unlock()
	for i := range faultCode {
		r := &faultCode[i]
		if atomic.LoadUintptr(&r.end) != 0 {
			continue
		}
		atomic.StoreUintptr(&r.stub, stub)
		atomic.StoreUintptr(&r.start, start)
		atomic.StoreUintptr(&r.end, end)
		return func() {
			faultMu.Lock()
			atomic.StoreUintptr(&r.end, 0)
			atomic.StoreUintptr(&r.start, 0)
			faultMu.Unlock()
		}
	}
	return nil
}
