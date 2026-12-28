// Package accel defines the experimental interface for running Linux user
// code directly on a CPU of the same architecture. Roomette still runs
// the WebAssembly kernel and owns the guest's clock, devices and syscalls.
//
// Backends are trusted code. They have access to all of the guest's RAM
// and must isolate user code from the kernel, the VMM and the host.
package accel

import (
	"context"
	"errors"

	"github.com/adrianliechti/roomette/internal/mmu"
)

// ABIVersion is the register and page table ABI in tools/kernel/include/kw_emu.h.
// It is checked against the guest kernel before opening a backend.
const ABIVersion = 7

// ErrUnavailable means the backend cannot run on this host. Run returns it
// if the program or ROOMETTE_ACCEL asked for the backend.
var ErrUnavailable = errors.New("accelerator unavailable")

// A Backend opens a fresh VM for one call of roomette.Run. The context
// lives for the guest's lifetime. On error the backend cleans up any
// resources it acquired. Without an error a nil VM leaves the guest to
// Roomette's translators (None).
type Backend func(context.Context, Config) (VM, error)

// None is the Backend for a guest that only the translators run, whatever
// the host has. A nil Backend selects one that suits the host and the guest.
func None(context.Context, Config) (VM, error) { return nil, nil }

// Config describes the CPU and memory already allocated by Roomette.
type Config struct {
	Arch       string // "arm64" or "amd64", matching the host
	CPUs       int    // currently one
	ABIVersion uint32 // guest register layout
	Features   uint64 // optional features, KW_ISA_* or KW_X64_ISA_* for Arch

	// Memory is the guest kernel's linear memory. Its address and size
	// are stable until VM.Close returns. Only expose pages to user code
	// with the permissions allowed by its current address space. Linux
	// can release unused backing pages at any time, with madvise: the
	// mapping itself is never replaced.
	Memory []byte
	// ClockNS reads the same monotonic nanosecond counter as Linux.
	ClockNS func() uint64
}

// A VM owns resources shared by a guest's virtual CPUs. Roomette calls
// Close once, after closing all vCPUs, even when creating a vCPU fails.
type VM interface {
	// SupportedFeatures returns the subset of Config.Features that the
	// host's CPU has and the backend can preserve. Programs avoid the
	// others. Those that do not ask get them from the interpreter if the
	// backend reports InterpretOne, one costly exit each.
	SupportedFeatures() uint64
	// CanSwitch reports whether Roomette may translate a program for a
	// while and then run it directly again, whichever is faster for what
	// it does. What the program finds out about its CPU has to be the same
	// both ways, as it may keep it: on ARM64 a read of CTR_EL0 exits with
	// InterpretOne, and DC ZVA clears 64 bytes. Mapping an executable page
	// has to clean the caches. Without it programs always run directly,
	// which makes those that call Linux often many times slower where an
	// exit goes through a hypervisor.
	CanSwitch() bool
	NewVCPU(id int) (VCPU, error)
	Close() error
}

// A CounterVM is a VM on a host whose monotonic clock is a function of the
// CPU's counter alone: ticks * scale >> 32 nanoseconds, on every CPU, for as
// long as the host runs. One that follows a time server is not.
type CounterVM interface {
	VM
	// NativeCounter has AMD64 programs read the CPU's own counter with
	// RDTSC from now on, not ClockNS, which saves a trap. Roomette then
	// has Linux, the vDSO and the translator go by it too, and calls this
	// before the first vCPU, only if the guest's kernel can. A scale of 0
	// leaves things as they are.
	NativeCounter() (scale uint64)
}

// A VCPU runs one virtual CPU. NewVCPU, Run, Flush and Close run on the
// same locked OS thread. Only Interrupt can run concurrently. Errors from
// Run and Flush stop the guest. Use InterpretSlice for a recoverable exit.
type VCPU interface {
	// Run loads the indicated register frame, runs a bounded slice of
	// user code, and writes the resulting registers back before returning.
	// Roomette handles the CPU event record and instruction accounting.
	Run(Entry) (Exit, error)
	// Flush revokes cached translations before the next Run.
	Flush(Invalidation) error
	// Interrupt has a current Run return soon, with TimeSliceExpired, for
	// a device or at the end of the guest. Another goroutine calls it, also
	// while nothing runs. It must not leave a Run that starts meanwhile
	// without an end. A CPU with short, bounded slices can rely on its
	// timer for all of this. Roomette calls Close after it returns.
	Interrupt()
	Close() error
}

// A NativeVCPU can also run a program for Linux's compiled code without Go in
// between, as long as each run ends with a system call.
type NativeVCPU interface {
	VCPU
	// Native returns machine code that runs the program that the Link
	// allows, or 0 if there is none. Roomette calls it once, on the vCPU's
	// thread, and fills in the Link before runs. The code is called as
	// internal/kernel's SetNative says, with the arguments CPUOffset and
	// RegistersOffset and the Link as its data. A run that ends another
	// way has Link.Exited set, and the next Run returns that exit.
	Native() (code uintptr, link *Link)
}

// A Link is what native code knows of the program that it may run. Its layout
// is known to assembly code.
type Link struct {
	RAM   uintptr      // where Config.Memory is
	Space AddressSpace // the program's
	Left  uint64       // runs until Roomette wants to be asked
	// Invalidations for the next run, in the backend's own form.
	Flushes, Pending uintptr
	// What the runs to a system call took, and the shortest of them, in
	// ticks of the CPU's counter (CounterVM).
	Took, Shortest uint64
	// The last exit, if Exited is not zero, and what that run took.
	Event, Address, Last, Exited uint64

	Scale uint64 // CounterVM's
}

// AddressSpace identifies Linux's four-level page tables. PhysicalBase is
// the offset of physical address zero in Memory. PageTableRoot is the physical
// byte address of the root table, relative to PhysicalBase.
type AddressSpace struct {
	PhysicalBase, PageTableRoot uint64
}

// Translate resolves one user virtual address to a byte offset in Config.Memory.
// It walks the current tables without caching or changing them. A failed walk
// requires Linux to handle the fault, including copy-on-write on a store.
func (s AddressSpace) Translate(memory []byte, address uint64, access Access) (uint64, bool) {
	tables := mmu.Tables{RAM: memory, PhysBase: s.PhysicalBase, PGD: s.PageTableRoot}
	return tables.UserOffset(address, uint32(access))
}

// Entry describes one slice. CPUOffset and RegistersOffset locate kw_cpu
// and kw_regs (ARM64) or kw_x64_regs (AMD64) in Config.Memory, in bytes.
// Linux can change tasks, frames and page tables between any two runs.
type Entry struct {
	CPUOffset, RegistersOffset uint64
	Space                      AddressSpace
	Features                   uint64 // features Linux enabled for this architecture
	Budget                     uint64 // remaining guest instructions, always greater than one
}

// Invalidation drops the virtual address range [Start, End) in Space.
// Linux uses [0, ^uint64(0)) for a whole address space. When AllSpaces is
// true, drop every cached mapping and ignore the other fields.
type Invalidation struct {
	Space      AddressSpace
	Start, End uint64
	AllSpaces  bool
}

// ExitReason identifies an exit at a guest instruction boundary.
type ExitReason uint8

const (
	InterpretSlice   ExitReason = iota // interpret the rest of this slice from the saved PC
	InterpretOne                       // interpret one instruction at the saved PC, then retry
	TimeSliceExpired                   // let Linux schedule the next task
	Syscall                            // SVC or 64-bit SYSCALL retired, PC already advanced
	PageFault                          // memory access failed, PC still at the instruction
)

// Access is the kind of a faulting memory access.
type Access uint8

const (
	Read Access = iota
	Write
	Execute
)

// Exit reports what stopped the CPU. Only PageFault uses Address and Access.
// Retired counts instructions completed before exit, including a syscall.
// Zero means unknown. A timer exit uses the remaining budget. A syscall
// costs at least one instruction. Handled counts the page faults that the
// backend took and resolved by itself before this exit, if each cost about
// as much as an exit: that time is not the program's.
type Exit struct {
	Reason  ExitReason
	Access  Access
	Address uint64
	Retired uint64
	Handled int
}
