//go:build arm64 || amd64

package host

import (
	"sync"
	"sync/atomic"
)

// Generated code may let the processor check its accesses for it: one that
// lands where nothing is mapped faults. Where the host lets a program
// handle its own faults (fault_linux.go), the handler of the signal looks
// at where the code was: a fault of watched code goes on at a stub of that
// code, which leaves for the host. Any other fault goes to the handler that
// was there before, Go's, which ends the program as it always did.
//
// The stub learns where the fault was and which instruction made it in one
// of two ways. Code that has registers to spare finds them in two
// registers (WatchFaults). Code that keeps all of its registers finds them
// in memory that one of its registers points at (WatchFaultsInto).

// faultSlots is how many ranges of code may be watched at a time: each
// guest's compiled kernel and each cache of translated code takes one.
// Code beyond them faults as it would without a handler.
const faultSlots = 256

// A faultRange is code whose faults go on at stub. The handler reads it
// without a lock: end is written last and taken back first. base is not
// zero for code that keeps its registers: the place in the signal's context
// of the register that points at the memory, and save is how far into that
// memory the instruction and the address go.
type faultRange struct {
	// +checkatomic
	start uintptr
	// +checkatomic
	end uintptr
	// +checkatomic
	stub uintptr
	// +checkatomic
	base uintptr
	// +checkatomic
	save uintptr
}

var (
	faultMu sync.Mutex
	// +checklocks:faultMu
	faultCode [faultSlots]faultRange
)

// WatchFaults has a fault of the code in [start, end) go on at stub, with
// where the fault was (si_addr) in R11 and the instruction that made it in
// R10 on amd64, in X16 and X17 on arm64, until the function that it
// returns is called. It returns nil if the host has no way for it, or no
// slot is free.
func WatchFaults(start, end, stub uintptr) func() {
	return watchFaults(faultRange{start: start, end: end, stub: stub})
}

// WatchFaultsInto is WatchFaults for code that keeps every register: the
// stub finds the instruction's address at save bytes past where register
// reg points (the host's number of the register), and the fault's address
// in the word after.
func WatchFaultsInto(start, end, stub uintptr, reg int, save uintptr) func() {
	return watchFaults(faultRange{start: start, end: end, stub: stub, base: faultRegister(reg), save: save})
}

func watchFaults(f faultRange) func() {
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
		atomic.StoreUintptr(&r.stub, f.stub)
		atomic.StoreUintptr(&r.base, f.base)
		atomic.StoreUintptr(&r.save, f.save)
		atomic.StoreUintptr(&r.start, f.start)
		atomic.StoreUintptr(&r.end, f.end)
		return func() {
			faultMu.Lock()
			atomic.StoreUintptr(&r.end, 0)
			atomic.StoreUintptr(&r.start, 0)
			faultMu.Unlock()
		}
	}
	return nil
}
