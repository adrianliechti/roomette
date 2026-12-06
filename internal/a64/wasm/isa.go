package wasm

import (
	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/wasm"
)

// ISA is AArch64 for the JIT of internal/wasm: the translator to
// WebAssembly and the interpreter for what it leaves.
type ISA struct {
	ref  *a64.Interpreter
	feat wasm.Features
}

// NewISA makes the architecture for a JIT whose interpreter is ref. The
// JIT has to hear of the interpreter's stores: written is called with the
// page of each.
func NewISA(ref *a64.Interpreter, written func(page []byte)) *ISA {
	ref.SetForeign(func(page []byte) bool { written(page); return false })
	return &ISA{ref: ref}
}

func (a *ISA) PC() uint32    { return a64.RegPC }
func (a *ISA) Guard() int32  { return -1 }
func (a *ISA) Align() uint64 { return 4 }

// Data are the S-boxes of AES, which translated code finds at
// wasm.DataAt and 256 bytes on, and after them the room that an access
// that crosses into the next page goes through (scratchAt).
func (a *ISA) Data() []byte {
	d := append(a64.AESSbox[:], a64.AESInvSbox[:]...)
	return append(d, make([]byte, scratchN)...)
}

var _ wasm.ISA = (*ISA)(nil)

func (a *ISA) ExecPage(pc uint64) []byte { return a.ref.UserPage(pc, a64.AccExec) }

func (a *ISA) SetFeatures(f wasm.Features) { a.feat = f }

// Translate makes blocks that end in their page.
func (a *ISA) Translate(page []byte, off uint64, _ func() []byte) (wasm.Func, int, []uint64) {
	return translate(page, off, a.ref.ISA(), 0, a.feat)
}

func (a *ISA) Takes(page []byte, off uint64) bool { return translates(page, off, a.ref.ISA()) }

func (a *ISA) Interpret(cpu, regs, limit uint64, stop func(pc uint64) bool, monitor *uint64) int {
	return a.ref.Interpret(cpu, regs, limit, stop, monitor)
}
