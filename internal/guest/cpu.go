// Package guest runs a Linux guest's user code on the interpreters, for a
// host that has no translator to its own code: a browser. There the
// kernel's memory belongs to another WebAssembly instance than Go's, and
// ram is a copy of it that an mmu.Mirror keeps.
package guest

import (
	"encoding/binary"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/x64"
)

// The parts of struct kw_cpu (kw_emu.h) that this reads.
const (
	cpuIRQ    = 16
	cpuBudget = 24
	cpuBytes  = 64
	x64Frame  = 2624 // struct kw_x64_regs
)

// CPU serves the kernel's guest CPU imports (cpu_run, cpu_x64_run and
// the rest) on the interpreters.
type CPU struct {
	ram    []byte
	mirror *mmu.Mirror
	ref    *a64.Interpreter
	x86    *x64.CPU
}

// New makes a CPU on ram: the kernel's memory, or with mirror a copy of it.
func New(ram []byte, mirror *mmu.Mirror) *CPU {
	c := &CPU{ram: ram, mirror: mirror, ref: a64.NewInterpreter(ram, nil)}
	if mirror != nil {
		c.ref.SetMirror(mirror)
	}
	c.x86 = x64.New(ram, c.ref.Space())
	return c
}

// SetClock makes the guest's counter, CNTVCT_EL0 and the time-stamp
// counter, read clock: the host's monotonic clock in nanoseconds that the
// kernel's clocksource reads.
func (c *CPU) SetClock(clock func() uint64) {
	c.ref.SetClock(clock)
	c.x86.SetClock(clock)
}

// Interpreter is the AArch64 interpreter, for a translator that leaves to
// it what it does not take; X86 is the x86-64 one.
func (c *CPU) Interpreter() *a64.Interpreter { return c.ref }
func (c *CPU) X86() *x64.CPU                 { return c.x86 }

func (c *CPU) touch(off, n uint64) {
	if c.mirror != nil {
		c.mirror.Touch(off, n, true)
	}
}

// Run is cpu_run: AArch64 code from the task whose struct kw_regs is at
// regs, until an event or the end of the budget in struct kw_cpu.
func (c *CPU) Run(cpu, regs uint64) uint32 {
	c.touch(cpu, cpuBytes)
	budget := func() uint64 { return binary.LittleEndian.Uint64(c.ram[cpu+cpuBudget:]) }
	for {
		event := c.ref.Run(cpu, regs, budget())
		if event != 0 || budget() == 0 {
			return uint32(event)
		}
	}
}

// RunX64 is cpu_x64_run: x86-64 code, from struct kw_x64_regs at regs.
func (c *CPU) RunX64(cpu, regs uint64) uint32 {
	c.touch(cpu, cpuBytes)
	c.touch(regs, x64Frame)
	if irq := binary.LittleEndian.Uint64(c.ram[cpu+cpuIRQ:]); irq != 0 && c.mirror != nil {
		c.mirror.Touch(irq, 4, false)
	}
	return uint32(c.x86.Run(cpu, regs))
}

// LoadSegment is cpu_x64_load_segment.
func (c *CPU) LoadSegment(regs uint64, seg, selector uint32) uint64 {
	c.touch(regs, x64Frame)
	return c.x86.LoadSegment(regs, seg, selector)
}

// Flush is cpu_flush: the kernel changed the mappings of [start, end).
func (c *CPU) Flush(start, end uint64) {
	c.ref.Flush(start, end)
	c.x86.Flush(start, end)
}

// Clear is cpu_clear: the exclusive monitor ends at an entry into the
// kernel.
func (c *CPU) Clear() { c.ref.ClearReservation() }

// SetISA is cpu_set_isa, X64ISA cpu_x64_isa_supported and SetX64ISA
// cpu_x64_set_isa.
func (c *CPU) SetISA(mask uint64) uint64    { return c.ref.SetISA(mask) }
func (c *CPU) X64ISA() uint64               { return x64.SupportedISA }
func (c *CPU) SetX64ISA(mask uint64) uint64 { return c.x86.SetISA(mask) }
