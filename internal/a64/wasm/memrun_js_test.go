//go:build js

package wasm

import (
	"fmt"
	"testing"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/mmu"
)

// Consecutive loads and stores using x1. Check the second page, a
// protected page, and an unmapped page against the interpreter.
func TestWasmMemoryRuns(t *testing.T) {
	for _, words := range [][]uint32{
		{0xf9400022, 0xf9400423, 0xf9400824}, // ldr x2..4, [x1, #0/8/16]
		{0xf9000022, 0xf9000423, 0xf9000824}, // str
		{0x39400022, 0x39400423},             // ldrb
		{0x79000022, 0x79000423},             // strh
		{0xb9800022, 0xb9800423},             // ldrsw
		{0xf90003e2, 0xf90007e3},             // str x2, [sp]; str x3, [sp, #8]
		{0xa9400c22, 0xa9411424},             // ldp x2, x3, [x1]; ldp x4, x5, [x1, #16]
		{0xf9400021, 0xf9400423},             // the first load changes the base
		{0xf9400022, 0xf9000423},             // a read gives no permission to write
		{0xf9000022, 0xf9400423},             // a store, then a load
		{0xf9400422, 0xf9400023},             // the second address is lower
		{0xf9400022, 0xf8408423, 0xf9400424}, // post-index writeback
	} {
		for _, at := range []uint64{wtData, wtData + 4096 - 12, wtData + 4096 - 8, wtData + 4096 - 3,
			wtData + 4096 - 1, wtData + 8192 - 8, wtData + 8192 - 3, wtCode} {
			m := newWMachine(mmu.R | mmu.X)
			// Adjacent guest pages need not be adjacent in physical memory.
			p := m.MapPage(wtData+4096, mmu.R|mmu.W|mmu.D)
			le.PutUint64(m.RAM[p:], 0x8877665544332211)
			m.code(wtCode, append(words, 0xd4000001))
			m.setReg(1, at)
			m.setReg(31, at&^15)
			m.setReg(2, 42)
			m.setReg(3, 43)
			le.PutUint64(m.RAM[m.Phys(wtData):], wtData+128)
			le.PutUint64(m.RAM[m.Phys(wtData+8):], 123)
			le.PutUint64(m.RAM[m.Phys(wtData+136):], 456)
			le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
			compare(t, fmt.Sprintf("%08x at %#x", words, at), m.RAM, wtBudget)
		}
	}
}

// Four adjacent accesses, on one page, straddling two, or moving
// through a page in steps of 16 bytes. Keep the guest and code warm.
func BenchmarkWasmMemoryRuns(b *testing.B) {
	for _, op := range []struct {
		name string
		word uint32
	}{{"load", 0xf9400022}, {"store", 0xf9000022}} {
		for _, mode := range []string{"same", "boundary", "moving"} {
			b.Run(op.name+"/"+mode, func(b *testing.B) {
				m := newWMachine(mmu.R | mmu.X)
				w := op.word
				m.setReg(1, wtData)
				var loop []uint32
				switch mode {
				case "boundary":
					m.setReg(1, wtData+4096-16)
				case "moving":
					m.setReg(7, wtData)
					loop = append(loop, 0x8b2010e1) // add x1, x7, w0, uxtb #4
				}
				loop = append(loop, w, w+0x401, w+0x802, w+0xc03, 0xf1000400) // subs x0, x0, #1
				back := uint32(-len(loop)) & 0x7ffff
				loop = append(loop, 0x54000001|back<<5) // b.ne
				m.code(wtCode, append(loop, 0xd4000001))
				g := newJSGuest(b, m.RAM)
				const rounds = 10000
				run := func() {
					g.Put(wtRegs, rounds)
					g.Put(wtRegs+a64.RegPC, wtCode)
					g.Put(wtCPU+a64.CPUBudget, wtBudget)
					if ev := g.CPURun(); ev != a64.EvSyscall {
						b.Fatalf("event %d", ev)
					}
				}
				run()
				if got, want := g.Get(wtCPU+a64.CPUICount), uint64(len(loop)*rounds+1); got != want {
					b.Fatalf("ran %d instructions, want %d", got, want)
				}
				b.ResetTimer()
				for range b.N {
					run()
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*rounds), "ns/loop")
			})
		}
	}
}
