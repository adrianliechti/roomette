//go:build js

package wasm

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/wasm/wasmtest"
	"github.com/adrianliechti/roomette/internal/x64"
)

// Blocks that go on into the page after their own: instructions that
// straddle the two, and loops whose bodies do.

// newXMachineApart is a machine whose second page of code is not the page
// of the kernel's memory after its first: the page after is the guest's.
func newXMachineApart(codeFlags uint64) *xmachine {
	m := &xmachine{wasmtest.NewMachine(codeFlags)}
	m.MapPage(xtCode+0x1000, codeFlags)
	return m
}

// codeAt writes b at guest address at.
func (m *xmachine) codeAt(at uint64, b []byte) {
	for i, v := range b {
		m.RAM[m.Phys(at+uint64(i))] = v
	}
}

// leaf is where the page tables have the entry of guest page va.
func (m *xmachine) leaf(va uint64) uint64 {
	table := uint64(wasmtest.PGD)
	for level := 3; level > 0; level-- {
		table = le.Uint64(m.RAM[table+(va>>(12+9*uint(level))&511)*8:]) >> 10 << 12
	}
	return table + (va>>12&511)*8
}

// TestWasmStraddleX86 runs random programs and loops that start near the
// end of a page and go on into the next.
func TestWasmStraddleX86(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	total, interpreted := xtTotal, xtInterpreted
	for n := range 1500 {
		a := &xasm{r: r, avoid: 13}
		loop := n%2 == 1
		start := 0
		if loop {
			a.b = append(a.b, 0x41, 0xbd)
			a.b = le.AppendUint32(a.b, uint32(1+r.Intn(20))) // mov r13d, k
			start = len(a.b)
		}
		body := 2 + r.Intn(12)
		for k := range body {
			switch {
			case k < body-1 && r.Intn(8) == 0:
				a.branch()
			case r.Intn(3) == 0:
				a.mem()
			default:
				a.alu()
			}
		}
		if loop {
			a.b = append(a.b, 0x49, 0xff, 0xcd, 0x0f, 0x85) // dec r13; jnz
			a.b = le.AppendUint32(a.b, uint32(start-len(a.b)-4))
		}
		code := append(a.b, 0x0f, 0x05) // SYSCALL
		// The page ends somewhere in the program, or in its loop.
		at := xtCode + 0x1000 - uint64(1+r.Intn(len(code)-1))
		m := newXMachineApart(mmu.R | mmu.X)
		ram := xRandomImageOn(r, m, nil)
		m.codeAt(at, code)
		le.PutUint64(ram[xtRegs+xrRIP:], at)
		slice := uint64(xtBudget)
		if n%3 == 0 {
			slice = uint64(1 + r.Intn(40))
		}
		xcompare(t, fmt.Sprintf("program %d at %#x % x", n, at, code), ram, slice)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", xtTotal-total, xtTotal-total-(xtInterpreted-interpreted))
}

// xtStraddle is a loop that a page ends in, at offset 0xff7 of the first
// page of code: an instruction straddles the two pages, and the branch
// back is in the second. It adds 3, the count and the immediate of the
// straddling add (at xtStraddleImm) to rax, 100 times, and then stores
// 0x55667788 over that immediate (xtStraddleStore), which it runs the loop
// with once more.
var xtStraddle = func() []byte {
	b := []byte{
		0x31, 0xc0, // xor eax, eax
		0x41, 0xb9, 2, 0, 0, 0, // mov r9d, 2
		// outer:
		0xb9, 100, 0, 0, 0, // mov ecx, 100
		// loop:
		0x48, 0x83, 0xc0, 0x03, // add rax, 3
		0x48, 0x01, 0xc8, // add rax, rcx
		0x48, 0x05, 0x44, 0x33, 0x22, 0x11, // add rax, 0x11223344
		0xff, 0xc9, // dec ecx
		0x75, 0x100 - 17, // jnz loop
		0xc7, 0x05, 0, 0, 0, 0, 0x88, 0x77, 0x66, 0x55, // mov dword [rip+disp], 0x55667788
		0x41, 0xff, 0xc9, // dec r9d
		0x75, 0x100 - 37, // jnz outer
		0x0f, 0x05, // syscall
	}
	// The store's displacement: to the immediate, from its end.
	disp := int32(xtStraddleImm - (xtStraddleAt + 40))
	le.PutUint32(b[32:], uint32(disp))
	return b
}()

const (
	xtStraddleAt    = xtCode + 0x1000 - 22 // where the program starts
	xtStraddleImm   = xtStraddleAt + 22    // the immediate: the second page's first bytes
	xtStraddleStore = xtStraddleAt + 30    // the store into it
)

// xtStraddleSum is what xtStraddle adds to rax with imm, each time.
func xtStraddleSum(imm uint64) uint64 { return 100*3 + 5050 + 100*imm }

// straddleImage is xtStraddle in a machine whose code pages allow
// codeFlags.
func straddleImage(codeFlags uint64) *xmachine {
	m := newXMachineApart(codeFlags)
	m.codeAt(xtStraddleAt, xtStraddle)
	le.PutUint64(m.RAM[xtRegs+8*4:], xtStack+0x800)
	le.PutUint64(m.RAM[xtRegs+xrRIP:], xtStraddleAt)
	le.PutUint64(m.RAM[xtRegs+xrFlags:], 0x202)
	return m
}

// TestWasmStraddleLoop checks that a loop that a page ends in is one
// block, with nothing for the interpreter but the store into the code,
// and that the block goes when its second page changes under it: the
// program stores into its own code there.
func TestWasmStraddleLoop(t *testing.T) {
	m := straddleImage(mmu.R | mmu.W | mmu.X | mmu.D)
	if xtStraddleImm != xtCode+0x1000 || xtStraddle[22] != 0x44 || xtStraddle[30] != 0xc7 {
		t.Fatal("the program is not where the page ends")
	}
	g := xcompare(t, "straddle", m.RAM, xtBudget)
	if t.Failed() {
		return
	}
	if v, want := g.Get(xtRegs), xtStraddleSum(0x11223344)+xtStraddleSum(0x55667788); v != want {
		t.Errorf("rax = %#x, want %#x", v, want)
	}
	if s := g.JIT.Stats; s.Steps > 4 {
		t.Errorf("the interpreter ran %d instructions: %+v", s.Steps, s)
	}
	xcompare(t, "straddle in slices", m.RAM, 7)
}

// TestWasmStraddleChanged runs the loop of xtStraddle, and then again
// after the kernel changed the page after: it stores into it, or has
// another page there, and flushes that page alone. The blocks that go on
// into the page have to go with what they were made of.
func TestWasmStraddleChanged(t *testing.T) {
	for _, remap := range []bool{false, true} {
		m := straddleImage(mmu.R | mmu.X)
		// Without its store: the program runs the loop twice as it is.
		m.codeAt(xtStraddleStore, bytes.Repeat([]byte{0x90}, 10))
		g := wasmtest.NewGuest(m.RAM)
		mem := mmu.NewSpace(g.RAM)
		mem.Mirror = g.Mirror
		mem.OnStore(func(_ uint64, page []byte) { g.JIT.Written(page) })
		g.Start(t, NewISA(x64.New(g.RAM, mem), g.Mirror.Touch), xtHot)
		run := func(want uint64) {
			t.Helper()
			g.Put(xtRegs, 0)
			g.Put(xtRegs+xrRIP, xtStraddleAt)
			if steps := g.Run(xtBudget, xrRIP, 0); len(steps) != 1 || steps[0].Event != 1 {
				t.Fatalf("remap %v: steps %v", remap, steps)
			}
			if v := g.Get(xtRegs); v != want {
				t.Errorf("remap %v: rax = %#x, want %#x", remap, v, want)
			}
		}
		run(2 * xtStraddleSum(0x11223344))
		run(2 * xtStraddleSum(0x11223344))
		if remap {
			// The same code in another page, with the other immediate.
			page := g.Read(int(m.Phys(xtCode+0x1000)), 4096)
			le.PutUint32(page, 0x55667788)
			at := m.MapPage(xtCode+0x1000, mmu.R|mmu.X)
			g.Write(int(at), page)
			e := m.leaf(xtCode + 0x1000)
			g.Write(int(e), m.RAM[e:e+8])
		} else {
			g.Write(int(m.Phys(xtStraddleImm)), le.AppendUint32(nil, 0x55667788))
		}
		// The kernel's flush, of the translator and the interpreter.
		g.Call(func() int { g.JIT.Flush(xtCode+0x1000, xtCode+0x2000); return 0 })
		mem.Flush()
		run(2 * xtStraddleSum(0x55667788))
		run(2 * xtStraddleSum(0x55667788))
		if s := g.JIT.Stats; s.Steps > 0 {
			t.Errorf("remap %v: the interpreter ran %d instructions: %+v", remap, s.Steps, s)
		}
	}
}
