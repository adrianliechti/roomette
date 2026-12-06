package wasm

import (
	"github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
)

// ISA is x86-64 for the JIT of internal/wasm: the translator to
// WebAssembly and the interpreter for what it leaves.
type ISA struct {
	cpu   *x64.CPU
	touch func(off, n uint64, write bool)
	feat  wasm.Features
}

// NewISA makes the architecture for a JIT whose interpreter is cpu. If
// cpu's memory is a copy of the kernel's, touch makes parts of it current
// (mmu.Mirror's Touch).
func NewISA(cpu *x64.CPU, touch func(off, n uint64, write bool)) *ISA {
	return &ISA{cpu: cpu, touch: touch}
}

func (a *ISA) PC() uint32                         { return xrRIP }
func (a *ISA) Guard() int32                       { return xrCompat }
func (a *ISA) Align() uint64                      { return 1 }
func (a *ISA) Data() []byte                       { return nil }
func (a *ISA) Takes(page []byte, off uint64) bool { return false }
func (a *ISA) ExecPage(pc uint64) []byte          { return a.cpu.ExecPage(pc) }
func (a *ISA) SetFeatures(f wasm.Features)        { a.feat = f }

func (a *ISA) Translate(page []byte, off uint64, more func() []byte) (wasm.Func, int, []uint64) {
	return translate(a.cpu, page, off, more, a.feat)
}

func (a *ISA) Interpret(cpu, regs, limit uint64, stop func(pc uint64) bool, monitor *uint64) int {
	return a.cpu.Interpret(cpu, regs, limit, stop, a.touch)
}

var _ wasm.ISA = (*ISA)(nil)
