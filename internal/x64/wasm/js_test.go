//go:build js

package wasm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand"
	"runtime"
	"syscall/js"
	"testing"

	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/wasm/wasmtest"
	"github.com/adrianliechti/roomette/internal/x64"
)

var le = binary.LittleEndian

// These tests run in Node (GOOS=js): the blocks of x86-64 code run in its
// WebAssembly, against the interpreter on a copy of the same memory.

const (
	xtCPU    = wasmtest.CPU
	xtRegs   = wasmtest.Regs
	xtCode   = wasmtest.Code
	xtData   = wasmtest.Data
	xtStack  = wasmtest.Stack
	xtBudget = wasmtest.Budget
)

type xmachine struct{ *wasmtest.Machine }

func newXMachine() *xmachine { return &xmachine{wasmtest.NewMachine(mmu.R | mmu.X)} }

func (m *xmachine) code(b []byte) {
	for i, v := range b {
		m.RAM[m.Phys(xtCode+uint64(i))] = v
	}
}

type xstep = wasmtest.Step

func xRunRef(ram []byte, slice uint64) []xstep {
	cpu := x64.New(ram, mmu.NewSpace(ram))
	var steps []xstep
	for len(steps) < 100000 {
		le.PutUint64(ram[xtCPU+24:], slice)
		ev := cpu.Run(xtCPU, xtRegs)
		steps = append(steps, xstep{Event: ev, PC: le.Uint64(ram[xtRegs+xrRIP:])})
		if ev != x64.EvBudget {
			break
		}
	}
	return steps
}

type xjsGuest = wasmtest.Guest

var xtHot uint32 = 1

func newXJSGuest(t testing.TB, image []byte) *xjsGuest {
	g := wasmtest.NewGuest(image)
	mem := mmu.NewSpace(g.RAM)
	mem.Mirror = g.Mirror
	mem.OnStore(func(_ uint64, page []byte) { g.JIT.Written(page) })
	g.Start(t, NewISA(x64.New(g.RAM, mem), g.Mirror.Touch), xtHot)
	return g
}

var xtTotal, xtInterpreted, xtCompares uint64

func xcompare(t *testing.T, name string, image []byte, slice uint64) *xjsGuest {
	t.Helper()
	defer func() {
		if e := recover(); e != nil {
			t.Fatalf("%s: %v", name, e)
		}
	}()
	if xtCompares++; xtCompares%16 == 0 {
		runtime.GC()
	}
	ref := bytes.Clone(image)
	want := xRunRef(ref, slice)
	g := newXJSGuest(t, image)
	got := g.Run(slice, xrRIP, x64.EvBudget)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: steps %v, want %v", name, got[:min(len(got), 6)], want[:min(len(want), 6)])
		return g
	}
	mem := g.Memory()
	xtTotal += le.Uint64(mem[xtCPU+32:])
	xtInterpreted += g.JIT.Stats.Steps
	for i := range 16 {
		if a, b := le.Uint64(mem[xtRegs+8*i:]), le.Uint64(ref[xtRegs+8*i:]); a != b {
			t.Errorf("%s: %s = %#x, want %#x", name, x86Regs[i], a, b)
			return g
		}
	}
	for _, f := range []struct {
		name  string
		at, n int
	}{{"rip", xtRegs + xrRIP, 8}, {"rflags", xtRegs + xrFlags, 8}, {"budget", xtCPU + 24, 8}, {"count", xtCPU + 32, 8}, {"event", xtCPU + 40, 24}} {
		if !bytes.Equal(mem[f.at:][:f.n], ref[f.at:][:f.n]) {
			t.Errorf("%s: %s = %x, want %x", name, f.name, mem[f.at:][:f.n], ref[f.at:][:f.n])
			return g
		}
	}
	for i := range mem {
		if mem[i] != ref[i] {
			t.Errorf("%s: memory at %#x = %#x, want %#x", name, i, mem[i], ref[i])
			break
		}
	}
	return g
}

var x86Regs = [16]string{"rax", "rcx", "rdx", "rbx", "rsp", "rbp", "rsi", "rdi", "r8", "r9", "r10", "r11", "r12", "r13", "r14", "r15"}

// An encoder of the instructions that the tests use.
type xasm struct {
	b     []byte
	r     *rand.Rand
	avoid int   // a register that dst does not give either, if not zero
	only  []int // the cases of alu to take, if not all
}

// pick is a case of n, or one of only.
func (a *xasm) pick(n int) int {
	if a.only != nil {
		return a.only[a.r.Intn(len(a.only))]
	}
	return a.r.Intn(n)
}

// dst is a register that a program may change: not RSP, RBX (the data
// pointer) or R12 (an index).
func (a *xasm) dst() int {
	for {
		if v := a.r.Intn(16); v != 4 && v != 3 && v != 12 && (a.avoid == 0 || v != a.avoid) {
			return v
		}
	}
}

func (a *xasm) any() int { return a.r.Intn(16) }

// op emits an instruction of operand size w bytes with opcode op (one or
// two bytes), ModRM reg field reg and r/m register rm.
func (a *xasm) rr(w int, op []byte, reg, rm int) {
	if w == 2 {
		a.b = append(a.b, 0x66)
	}
	rex := byte(0x40)
	if w == 8 {
		rex |= 8
	}
	rex |= byte(reg>>3)<<2 | byte(rm>>3)
	if rex != 0x40 || w == 1 && (reg >= 4 || rm >= 4) && a.r.Intn(2) == 0 {
		a.b = append(a.b, rex)
	}
	a.b = append(a.b, op...)
	a.b = append(a.b, 0xc0|byte(reg&7)<<3|byte(rm&7))
}

// rm emits an instruction with a memory operand: [rbx + disp8], or with
// r12*scale too.
func (a *xasm) rm(w int, op []byte, reg int, seg bool) {
	if seg {
		a.b = append(a.b, 0x64) // FS
	}
	if w == 2 {
		a.b = append(a.b, 0x66)
	}
	rex := byte(0x40)
	if w == 8 {
		rex |= 8
	}
	rex |= byte(reg>>3) << 2
	index := a.r.Intn(3) == 0
	if index {
		rex |= 2 // REX.X: r12
	}
	if rex != 0x40 || w == 1 && reg >= 4 {
		a.b = append(a.b, rex)
	}
	a.b = append(a.b, op...)
	disp := byte(a.r.Intn(256) - 128)
	if index {
		a.b = append(a.b, 0x44|byte(reg&7)<<3, byte(a.r.Intn(4))<<6|4<<3|3, disp)
	} else {
		a.b = append(a.b, 0x43|byte(reg&7)<<3, disp)
	}
}

func (a *xasm) width() int { return []int{1, 2, 4, 8, 8, 4}[a.r.Intn(6)] }

func (a *xasm) alu() {
	r := a.r
	n := r.Intn(8)
	w := a.width()
	op8 := byte(0)
	if w == 1 {
		op8 = 1
	}
	switch a.pick(39) {
	case 37: // PUSHFQ, POPFQ: of the flags, or of a constant, rarely with TF
		switch r.Intn(3) {
		case 0:
			a.b = append(a.b, 0x9c, 0x9d)
		case 1:
			d := a.dst()
			a.b = append(a.b, 0x9c, 0x48|byte(d>>3), 0x58+byte(d&7))
		default:
			v := r.Uint32() & 0x240fd5
			if r.Intn(8) == 0 {
				v |= 0x100
			}
			a.b = append(a.b, 0x68)
			a.b = le.AppendUint32(a.b, v)
			a.b = append(a.b, 0x9d)
		}
	case 38: // STMXCSR, and LDMXCSR of what a MOV stores, which may not be allowed
		disp := byte(r.Intn(128))
		vex := r.Intn(2) == 0
		mx := func(ext byte) {
			if vex {
				a.b = append(a.b, 0xc5, 0xf8)
			} else {
				a.b = append(a.b, 0x0f)
			}
			a.b = append(a.b, 0xae, 0x43|ext<<3, disp)
		}
		if r.Intn(2) == 0 {
			mx(3)
		}
		v := []uint32{0x1f80, 0x1f80 | uint32(r.Intn(64)), 0x9f80, 0x3f80, 0x5f80, 0x7f80, 0x1f00, 0x1fbf, 0x11f80}[r.Intn(9)]
		a.b = append(a.b, 0xc7, 0x43, disp)
		a.b = le.AppendUint32(a.b, v)
		mx(2)
	case 33, 34: // floating point of SSE, SSE3 and SSE4.1, between XMM0 to XMM7
		x1, x2 := r.Intn(8), r.Intn(8)
		modrm := 0xc0 | byte(x1)<<3 | byte(x2)
		pre := []byte{0, 0x66, 0xf3, 0xf2}[r.Intn(4)]
		emit := func(p byte, op ...byte) {
			if p != 0 {
				a.b = append(a.b, p)
			}
			a.b = append(a.b, op...)
		}
		switch r.Intn(8) {
		case 0, 1: // ADD, MUL, SUB, DIV, SQRT, MIN, MAX; RSQRT, RCP
			if r.Intn(8) == 0 {
				emit([]byte{0, 0xf3}[r.Intn(2)], 0x0f, 0x52+byte(r.Intn(2)), modrm)
				break
			}
			emit(pre, 0x0f, []byte{0x58, 0x59, 0x5c, 0x5e, 0x51, 0x5d, 0x5f}[r.Intn(7)], modrm)
		case 2: // CMP
			emit(pre, 0x0f, 0xc2, modrm, byte(r.Intn(8)))
		case 3: // conversions between numbers, and of integers
			ops := [][]byte{{0xf3, 0x5a}, {0xf2, 0x5a}, {0, 0x5a}, {0x66, 0x5a}, {0, 0x5b}, {0x66, 0x5b}, {0xf3, 0x5b},
				{0xf3, 0xe6}, {0xf2, 0xe6}, {0x66, 0xe6}}
			o := ops[r.Intn(len(ops))]
			emit(o[0], 0x0f, o[1], modrm)
		case 4: // CVTSI2SS, CVTSI2SD; CVT(T)SS2SI, CVT(T)SD2SI
			g := a.dst()
			wide := byte(0x40 | byte(r.Intn(2))<<3)
			if r.Intn(2) == 0 {
				a.b = append(a.b, []byte{0xf3, 0xf2}[r.Intn(2)], wide|byte(g>>3), 0x0f, 0x2a, 0xc0|byte(x1)<<3|byte(g&7))
			} else {
				a.b = append(a.b, []byte{0xf3, 0xf2}[r.Intn(2)], wide|byte(g>>3)<<2, 0x0f, 0x2c+byte(r.Intn(2)), 0xc0|byte(g&7)<<3|byte(x2))
			}
		case 5: // SSE3: HADD, HSUB, ADDSUB; MOVSLDUP, MOVSHDUP, MOVDDUP
			ops := [][]byte{{0xf2, 0x7c}, {0x66, 0x7c}, {0xf2, 0x7d}, {0x66, 0x7d}, {0xf2, 0xd0}, {0x66, 0xd0}, {0xf3, 0x12}, {0xf3, 0x16}, {0xf2, 0x12}}
			o := ops[r.Intn(len(ops))]
			emit(o[0], 0x0f, o[1], modrm)
		case 6: // unpacks and shuffles, MOVHLPS, MOVLHPS
			ops := [][]byte{{0, 0x14}, {0, 0x15}, {0x66, 0x14}, {0x66, 0x15}, {0, 0x12}, {0, 0x16}}
			if r.Intn(3) == 0 {
				emit([]byte{0, 0x66}[r.Intn(2)], 0x0f, 0xc6, modrm, byte(r.Intn(256)))
				break
			}
			o := ops[r.Intn(len(ops))]
			emit(o[0], 0x0f, o[1], modrm)
		default: // SSE4.1: ROUND, BLEND, BLENDV, DPPS, DPPD
			if r.Intn(2) == 0 {
				emit(0x66, 0x0f, 0x3a, []byte{0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x40, 0x41}[r.Intn(8)], modrm, byte(r.Intn(256)))
			} else {
				emit(0x66, 0x0f, 0x38, 0x14+byte(r.Intn(2)), modrm)
			}
		}
	case 35, 36: // the integers of SSE2, SSSE3 and SSE4.1
		x1, x2 := r.Intn(16), r.Intn(16)
		rex := func() {
			if x1 >= 8 || x2 >= 8 {
				a.b = append(a.b, 0x40|byte(x1>>3)<<2|byte(x2>>3))
			}
		}
		modrm := 0xc0 | byte(x1&7)<<3 | byte(x2&7)
		a.b = append(a.b, 0x66)
		switch r.Intn(5) {
		case 0: // shifts by a register, PMULHW, PMULHUW, PSADBW
			rex()
			a.b = append(a.b, 0x0f, []byte{0xd1, 0xd2, 0xd3, 0xe1, 0xe2, 0xf1, 0xf2, 0xf3, 0xe5, 0xe4, 0xf6}[r.Intn(11)], modrm)
		case 1, 2: // SSSE3 and SSE4.1 of two registers
			rex()
			a.b = append(a.b, 0x0f, 0x38, []byte{0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x1c, 0x1d, 0x1e,
				0x10, 0x17, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x28, 0x29, 0x2b, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x37,
				0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x40, 0x41}[r.Intn(43)], modrm)
		case 3: // PALIGNR, PBLENDW, INSERTPS, MPSADBW
			rex()
			a.b = append(a.b, 0x0f, 0x3a, []byte{0x0f, 0x0e, 0x21, 0x42}[r.Intn(4)], modrm, byte(r.Intn(256)))
		default: // PINSRW, PEXTRW; PEXTRB, PEXTRD, PEXTRQ, EXTRACTPS; PINSRB, PINSRD, PINSRQ
			g := a.dst()
			wide := byte(r.Intn(2)) << 3
			switch r.Intn(3) {
			case 0:
				a.b = append(a.b, 0x40|byte(x1>>3)<<2|byte(g>>3), 0x0f, 0xc4, 0xc0|byte(x1&7)<<3|byte(g&7), byte(r.Intn(256)))
			case 1:
				a.b = append(a.b, 0x40|wide|byte(x1>>3)<<2|byte(g>>3), 0x0f, 0x3a, 0x14+byte(r.Intn(4)), 0xc0|byte(x1&7)<<3|byte(g&7), byte(r.Intn(256)))
			default:
				a.b = append(a.b, 0x40|wide|byte(x1>>3)<<2|byte(g>>3), 0x0f, 0x3a, []byte{0x20, 0x22}[r.Intn(2)], 0xc0|byte(x1&7)<<3|byte(g&7), byte(r.Intn(256)))
			}
		}
	case 26: // ROL, ROR, RCL, RCR by 1, CL or a constant
		ext := r.Intn(4)
		switch r.Intn(3) {
		case 0:
			a.rr(w, []byte{0xd1 - op8}, ext, a.dst())
		case 1:
			a.rr(w, []byte{0xd3 - op8}, ext, a.dst())
		default:
			a.rr(w, []byte{0xc1 - op8}, ext, a.dst())
			a.b = append(a.b, byte(r.Intn(70)))
		}
	case 27: // SHLD, SHRD by a constant or CL
		if w == 1 {
			w = 8
		}
		code := []byte{0xa4, 0xa5, 0xac, 0xad}[r.Intn(4)]
		a.rr(w, []byte{0x0f, code}, a.any(), a.dst())
		if code&1 == 0 {
			a.b = append(a.b, byte(r.Intn(70)))
		}
	case 28: // POPCNT, LZCNT, TZCNT; CLC, STC, CMC, LAHF, SAHF
		if r.Intn(3) == 0 {
			a.b = append(a.b, []byte{0xf8, 0xf9, 0xf5, 0x9f, 0x9e}[r.Intn(5)])
			break
		}
		if w == 1 {
			w = 4
		}
		if w == 2 {
			a.b = append(a.b, 0x66)
			w = 4
		}
		a.b = append(a.b, 0xf3)
		a.rr(w, []byte{0x0f, []byte{0xb8, 0xbd, 0xbc}[r.Intn(3)]}, a.dst(), a.any())
	case 29: // BMI1, BMI2
		d, v, m := a.dst()&7, r.Intn(8), r.Intn(8)
		W := byte(r.Intn(2)) << 7
		vex := func(mm, pp byte, code byte, reg, vreg, rm int) {
			a.b = append(a.b, 0xc4, 0xe0|mm, W|byte(^vreg&15)<<3|pp, code, 0xc0|byte(reg)<<3|byte(rm))
		}
		switch r.Intn(6) {
		case 0:
			vex(2, 0, 0xf2, d, v, m) // ANDN
		case 1:
			vex(2, 0, 0xf3, 1+r.Intn(3), d, m) // BLSR, BLSMSK, BLSI
		case 2:
			vex(2, byte(r.Intn(4)), 0xf7, d, v, m) // BEXTR, SHLX, SARX, SHRX
		case 3:
			vex(2, []byte{0, 2, 3}[r.Intn(3)], 0xf5, d, v, m) // BZHI, PEXT, PDEP
		case 4:
			e := a.dst() & 7
			vex(2, 3, 0xf6, d, e, m) // MULX
		default:
			a.b = append(a.b, 0xc4, 0xe3, W|0x7b, 0xf0, 0xc0|byte(d)<<3|byte(m), byte(r.Intn(256))) // RORX
		}
	case 30: // CRC32
		if r.Intn(2) == 0 {
			a.b = append(a.b, 0xf2)
			a.rr([]int{4, 8}[r.Intn(2)], []byte{0x0f, 0x38, 0xf0}, a.dst(), a.any())
		} else {
			if w == 2 {
				a.b = append(a.b, 0x66)
			}
			a.b = append(a.b, 0xf2)
			ww := w
			if ww < 4 {
				ww = 4
			}
			a.rr(ww, []byte{0x0f, 0x38, 0xf1}, a.dst(), a.any())
		}
	case 31, 32: // the string instructions, with or without REP, after what aims them
		d1, d2 := byte(r.Intn(256)), byte(r.Intn(256))
		a.b = append(a.b, 0x48, 0x8d, 0x73, d1, 0x48, 0x8d, 0x7b, d2, 0xb9)
		a.b = le.AppendUint32(a.b, uint32(r.Intn(40)))
		if r.Intn(5) == 0 {
			a.b = append(a.b, 0xfd) // STD
		}
		switch r.Intn(3) {
		case 0:
			a.b = append(a.b, 0xf3)
		case 1:
			a.b = append(a.b, 0xf2)
		}
		if r.Intn(2) == 0 {
			a.b = append(a.b, 0x66)
		} else if r.Intn(2) == 0 {
			a.b = append(a.b, 0x48)
		}
		a.b = append(a.b, []byte{0xa4, 0xa5, 0xaa, 0xab, 0xac, 0xad, 0xae, 0xaf, 0xa6, 0xa7}[r.Intn(10)], 0xfc) // and CLD
	case 23, 24: // packed integers of SSE2; their shifts and shuffles by a constant
		x1, x2 := r.Intn(16), r.Intn(16)
		rex := func() {
			if x1 >= 8 || x2 >= 8 {
				a.b = append(a.b, 0x40|byte(x1>>3)<<2|byte(x2>>3))
			}
		}
		switch r.Intn(4) {
		case 0, 1:
			ops := []byte{0xfc, 0xfd, 0xfe, 0xd4, 0xf8, 0xf9, 0xfa, 0xfb, 0xec, 0xed, 0xdc, 0xdd, 0xe8, 0xe9, 0xd8, 0xd9,
				0xda, 0xde, 0xea, 0xee, 0xe0, 0xe3, 0xd5, 0xf5, 0xf4, 0x64, 0x65, 0x66, 0x63, 0x67, 0x6b,
				0x60, 0x61, 0x62, 0x6c, 0x68, 0x69, 0x6a, 0x6d}
			a.b = append(a.b, 0x66)
			rex()
			a.b = append(a.b, 0x0f, ops[r.Intn(len(ops))], 0xc0|byte(x1&7)<<3|byte(x2&7))
		case 2:
			op, ext := []byte{0x71, 0x72, 0x73}[r.Intn(3)], []byte{2, 4, 6}[r.Intn(3)]
			if op == 0x73 {
				ext = []byte{2, 3, 6, 7}[r.Intn(4)]
			}
			x1 = 0
			a.b = append(a.b, 0x66)
			rex()
			a.b = append(a.b, 0x0f, op, 0xc0|ext<<3|byte(x2&7), []byte{0, 1, 7, 15, 16, 31, 33, 63, 64, 200}[r.Intn(10)])
		default:
			a.b = append(a.b, []byte{0x66, 0xf2, 0xf3}[r.Intn(3)])
			rex()
			a.b = append(a.b, 0x0f, 0x70, 0xc0|byte(x1&7)<<3|byte(x2&7), byte(r.Intn(256)))
		}
	case 25: // UCOMISD, COMISD, UCOMISS, COMISS; MOVMSKPS, MOVMSKPD
		x1, x2 := r.Intn(4), r.Intn(4)
		if r.Intn(4) == 0 {
			if r.Intn(2) == 0 {
				a.b = append(a.b, 0x66)
			}
			g := a.dst()
			if g >= 8 {
				a.b = append(a.b, 0x44)
			}
			a.b = append(a.b, 0x0f, 0x50, 0xc0|byte(g&7)<<3|byte(x2))
			break
		}
		if r.Intn(2) == 0 {
			a.b = append(a.b, 0x66)
		}
		a.b = append(a.b, 0x0f, 0x2e+byte(r.Intn(2)), 0xc0|byte(x1)<<3|byte(x2))
	case 20: // DIV, IDIV, after what makes the dividend fit, mostly
		switch r.Intn(4) {
		case 0:
			a.b = append(a.b, 0x31, 0xd2) // XOR EDX, EDX
		case 1:
			a.b = append(a.b, []byte{0x99, 0x48}[r.Intn(2)], 0x99) // CDQ, CQO
		case 2:
			a.b = append(a.b, 0x0f, 0xb6, 0xc0) // MOVZX EAX, AL
		}
		a.rr(w, []byte{0xf7 - op8}, 6+r.Intn(2), a.any())
	case 21: // XADD, CMPXCHG of registers
		a.rr(w, []byte{0x0f, []byte{0xc1, 0xb1}[r.Intn(2)] - op8}, a.dst(), a.dst())
	case 22: // XCHG r, r of any size
		a.rr(w, []byte{0x87 - op8}, a.dst(), a.dst())
	case 0, 1: // ADD OR ADC SBB AND SUB XOR CMP r/m, r
		code := []byte{0, 0x08, 0x20, 0x28, 0x30, 0x38, 0x10, 0x18}[n%8]
		a.rr(w, []byte{code + 1 - op8}, a.any(), a.dst())
	case 2: // ... r/m, imm8
		if w == 1 {
			a.rr(1, []byte{0x80}, []int{0, 1, 4, 5, 6, 7, 2, 3}[n], a.dst())
		} else {
			a.rr(w, []byte{0x83}, []int{0, 1, 4, 5, 6, 7, 2, 3}[n], a.dst())
		}
		a.b = append(a.b, byte(r.Intn(256)))
	case 3: // TEST r/m, r
		a.rr(w, []byte{0x85 - op8}, a.any(), a.dst())
	case 4: // INC DEC NOT NEG
		if r.Intn(2) == 0 {
			a.rr(w, []byte{0xff - op8}, r.Intn(2), a.dst())
		} else {
			a.rr(w, []byte{0xf7 - op8}, 2+r.Intn(2), a.dst())
		}
	case 5: // SHL SHR SAR by an immediate, or by one
		ext := []int{4, 5, 7}[r.Intn(3)]
		if r.Intn(3) == 0 {
			a.rr(w, []byte{0xd1 - op8}, ext, a.dst())
		} else {
			a.rr(w, []byte{0xc1 - op8}, ext, a.dst())
			a.b = append(a.b, byte(r.Intn(70)))
		}
	case 6: // IMUL r, r/m and r, r/m, imm8
		if w == 1 {
			w = 4
		}
		if r.Intn(2) == 0 {
			a.rr(w, []byte{0x0f, 0xaf}, a.dst(), a.any())
		} else {
			a.rr(w, []byte{0x6b}, a.dst(), a.any())
			a.b = append(a.b, byte(r.Intn(256)))
		}
	case 7: // MOV r/m, r; MOV r, imm
		if r.Intn(2) == 0 {
			a.rr(w, []byte{0x89 - op8}, a.any(), a.dst())
		} else {
			d := a.dst()
			if d >= 8 {
				a.b = append(a.b, 0x49)
			} else {
				a.b = append(a.b, 0x48)
			}
			a.b = append(a.b, 0xb8+byte(d&7))
			a.b = le.AppendUint64(a.b, r.Uint64())
		}
	case 8: // CMOVcc, SETcc
		if r.Intn(2) == 0 {
			if w == 1 {
				w = 8
			}
			a.rr(w, []byte{0x0f, 0x40 + byte(r.Intn(16))}, a.dst(), a.any())
		} else {
			a.rr(1, []byte{0x0f, 0x90 + byte(r.Intn(16))}, 0, a.dst())
		}
	case 9: // MOVZX, MOVSX, MOVSXD
		switch r.Intn(3) {
		case 0:
			a.rr([]int{2, 4, 8}[r.Intn(3)], []byte{0x0f, 0xb6 + byte(r.Intn(2))*8}, a.dst(), a.any())
		case 1:
			a.rr([]int{4, 8}[r.Intn(2)], []byte{0x0f, 0xb7 + byte(r.Intn(2))*8}, a.dst(), a.any())
		default:
			a.rr(8, []byte{0x63}, a.dst(), a.any())
		}
	case 10: // CBW CWDE CDQE CWD CDQ CQO
		ops := [][]byte{{0x66, 0x98}, {0x98}, {0x48, 0x98}, {0x66, 0x99}, {0x99}, {0x48, 0x99}}
		a.b = append(a.b, ops[r.Intn(len(ops))]...)
	case 12: // shifts by CL
		a.rr(w, []byte{0xd3 - op8}, []int{4, 5, 7}[r.Intn(3)], a.dst())
	case 13: // BSWAP, BSF, BSR
		switch r.Intn(3) {
		case 0:
			d := a.dst()
			rex := byte(0x40) | byte(d>>3)
			if r.Intn(2) == 0 {
				rex |= 8
			}
			a.b = append(a.b, rex, 0xc8+byte(d&7))
		default:
			if w == 1 {
				w = 4
			}
			a.rr(w, []byte{0x0f, 0xbc + byte(r.Intn(2))}, a.dst(), a.any())
		}
	case 14: // MUL, IMUL of one operand
		if w == 2 || w == 1 {
			w = []int{1, 4, 8}[r.Intn(3)]
		}
		op := []byte{0xf7}
		if w == 1 {
			op = []byte{0xf6}
		}
		a.rr(w, op, 4+r.Intn(2), a.any())
	case 15: // BT, BTS, BTR, BTC of a register, by a register or a constant
		if w == 1 {
			w = 8
		}
		ext := r.Intn(4)
		if r.Intn(2) == 0 {
			a.rr(w, []byte{0x0f, 0xa3 + byte(ext)*8}, a.any(), a.dst())
		} else {
			a.rr(w, []byte{0x0f, 0xba}, 4+ext, a.dst())
			a.b = append(a.b, byte(r.Intn(256)))
		}
	case 16, 17: // SSE moves, logic and byte compares between registers
		x1, x2 := r.Intn(16), r.Intn(16)
		ops := [][]byte{{0x0f, 0x10}, {0xf3, 0x0f, 0x6f}, {0x66, 0x0f, 0x6f}, {0x66, 0x0f, 0xef}, {0x0f, 0x57}, {0x66, 0x0f, 0xdb},
			{0x66, 0x0f, 0xeb}, {0x66, 0x0f, 0xdf}, {0x66, 0x0f, 0x74}, {0x66, 0x0f, 0x75}, {0x66, 0x0f, 0x76}, {0xf3, 0x0f, 0x7e},
			{0xf3, 0x0f, 0x10}, {0xf2, 0x0f, 0x10}, {0x66, 0x0f, 0x38, 0x00}}
		op := ops[r.Intn(len(ops))]
		pre, rest := op[:0], op
		if op[0] == 0x66 || op[0] == 0xf3 || op[0] == 0xf2 {
			pre, rest = op[:1], op[1:]
		}
		a.b = append(a.b, pre...)
		if x1 >= 8 || x2 >= 8 {
			a.b = append(a.b, 0x40|byte(x1>>3)<<2|byte(x2>>3))
		}
		a.b = append(a.b, rest...)
		a.b = append(a.b, 0xc0|byte(x1&7)<<3|byte(x2&7))
	case 18: // MOVD, MOVQ between general and XMM registers; PMOVMSKB
		xr, g := r.Intn(16), a.dst()
		wide := byte(0)
		if r.Intn(2) == 0 {
			wide = 8
		}
		code := []byte{0x6e, 0x7e, 0xd7}[r.Intn(3)]
		reg, rm := xr, g
		if code == 0xd7 {
			reg, rm, wide = g, xr, 0
		}
		a.b = append(a.b, 0x66, 0x40|wide|byte(reg>>3)<<2|byte(rm>>3), 0x0f, code, 0xc0|byte(reg&7)<<3|byte(rm&7))
	case 19: // VMOVDQU, VMOVDQA between registers, VZEROUPPER
		if r.Intn(4) == 0 {
			a.b = append(a.b, 0xc5, 0xf8, 0x77)
			break
		}
		y1, y2 := r.Intn(8), r.Intn(8)
		pp := []byte{1, 2}[r.Intn(2)] // 66: VMOVDQA, F3: VMOVDQU
		l := byte(r.Intn(2)) << 2
		a.b = append(a.b, 0xc5, 0xf8|l|pp, 0x6f, 0xc0|byte(y1)<<3|byte(y2))
	case 11: // XCHG r, r; LEA
		if r.Intn(2) == 0 {
			a.rr(8, []byte{0x87}, a.dst(), a.dst())
		} else {
			d := a.dst()
			a.b = append(a.b, 0x4a|byte(d>>3)<<2, 0x8d, 0x44|byte(d&7)<<3, byte(r.Intn(4))<<6|4<<3|3, byte(r.Intn(256)))
		}
	}
}

func (a *xasm) mem() {
	r := a.r
	w := a.width()
	op8 := byte(0)
	if w == 1 {
		op8 = 1
	}
	seg := r.Intn(8) == 0
	switch r.Intn(10) {
	case 9: // MOVBE, CMPXCHG16B, SHLD, ROL of memory
		switch r.Intn(4) {
		case 0:
			if w == 1 {
				w = 4
			}
			a.rm(w, []byte{0x0f, 0x38, 0xf0 + byte(r.Intn(2))}, a.dst(), seg)
		case 1: // CMPXCHG16B, CMPXCHG8B
			a.rm([]int{8, 4}[r.Intn(2)], []byte{0x0f, 0xc7}, 1, seg)
		case 2:
			if w == 1 {
				w = 8
			}
			a.rm(w, []byte{0x0f, 0xa5}, a.any(), seg)
		default:
			if r.Intn(2) == 0 {
				a.rm(w, []byte{0xd3 - op8}, r.Intn(4), seg)
			} else {
				if w == 1 {
					w = 4
				}
				a.rm(w, []byte{0x0f, 0xa3 + byte(r.Intn(4))*8}, 12, seg) // BT and its kin, by R12
			}
		}
	case 8: // XCHG, XADD, CMPXCHG with memory, locked or not; DIV of memory
		switch r.Intn(4) {
		case 0:
			a.rm(w, []byte{0x87 - op8}, a.dst(), seg)
		case 1, 2:
			if r.Intn(2) == 0 {
				a.b = append(a.b, 0xf0) // LOCK
			}
			a.rm(w, []byte{0x0f, []byte{0xc1, 0xb1}[r.Intn(2)] - op8}, a.dst(), seg)
		default:
			a.b = append(a.b, 0x31, 0xd2) // XOR EDX, EDX
			a.rm(w, []byte{0xf7 - op8}, 6+r.Intn(2), seg)
		}
	case 0: // MOV r, m
		a.rm(w, []byte{0x8b - op8}, a.dst(), seg)
	case 1: // MOV m, r
		a.rm(w, []byte{0x89 - op8}, a.any(), seg)
	case 2: // ALU m, r and r, m
		code := []byte{0, 0x08, 0x20, 0x28, 0x30, 0x38}[r.Intn(6)]
		a.rm(w, []byte{code + 1 - op8 + byte(r.Intn(2))*2}, a.dst(), seg)
	case 3: // MOVZX, MOVSX from memory
		a.rm([]int{4, 8}[r.Intn(2)], []byte{0x0f, []byte{0xb6, 0xb7, 0xbe, 0xbf}[r.Intn(4)]}, a.dst(), seg)
	case 4: // INC, NEG, SHL of memory
		if r.Intn(2) == 0 {
			a.rm(w, []byte{0xff - op8}, r.Intn(2), seg)
		} else {
			a.rm(w, []byte{0xc1 - op8}, 4, seg)
			a.b = append(a.b, byte(1+r.Intn(5)))
		}
	case 5: // PUSH and POP
		s := a.dst()
		d := a.dst()
		if s >= 8 {
			a.b = append(a.b, 0x41)
		}
		a.b = append(a.b, 0x50+byte(s&7))
		if d >= 8 {
			a.b = append(a.b, 0x41)
		}
		a.b = append(a.b, 0x58+byte(d&7))
	case 7: // SSE and AVX loads and stores, aligned or not
		x1 := r.Intn(8)
		switch r.Intn(7) {
		case 5: // MOVNTDQA, LDDQU
			if r.Intn(2) == 0 {
				a.b = append(a.b, 0x66)
				a.rm(4, []byte{0x0f, 0x38, 0x2a}, x1, seg)
			} else {
				a.b = append(a.b, 0xf2)
				a.rm(4, []byte{0x0f, 0xf0}, x1, seg)
			}
		case 0:
			a.rm(4, []byte{0x0f, 0x10 + byte(r.Intn(2))}, x1, seg) // MOVUPS
		case 1:
			a.b = append(a.b, 0x66)
			a.rm(4, []byte{0x0f, []byte{0x6f, 0x7f}[r.Intn(2)]}, x1, seg) // MOVDQA
		case 2:
			a.b = append(a.b, 0xf3)
			a.rm(4, []byte{0x0f, []byte{0x6f, 0x7f, 0x7e}[r.Intn(3)]}, x1, seg) // MOVDQU, MOVQ
		case 3:
			a.b = append(a.b, 0x66)
			a.rm(4, []byte{0x0f, []byte{0xd6, 0x6e, 0x7e, 0xef}[r.Intn(4)]}, x1, seg) // MOVQ, MOVD, PXOR
		case 4:
			a.b = append(a.b, []byte{0xf3, 0xf2}[r.Intn(2)])
			a.rm(4, []byte{0x0f, 0x10 + byte(r.Intn(2))}, x1, seg) // MOVSS, MOVSD
		default: // VMOVDQU, VMOVDQA of 128 or 256 bits
			pp := []byte{1, 2}[r.Intn(2)]
			l := byte(r.Intn(2)) << 2
			a.b = append(a.b, 0xc5, 0xf8|l|pp)
			a.b = append(a.b, []byte{0x6f, 0x7f}[r.Intn(2)], 0x43|byte(x1)<<3, byte(r.Intn(256)-128))
		}
	case 6: // MOV r, [rip + disp32], into the code
		d := a.dst()
		a.b = append(a.b, 0x48|byte(d>>3)<<2, 0x8b, 0x05|byte(d&7)<<3)
		a.b = le.AppendUint32(a.b, uint32(-int32(len(a.b))-4+int32(r.Intn(64))))
	}
}

// branch is a forward jump over the next instruction, which is a NOP:
// conditional, or not.
func (a *xasm) branch() {
	switch a.r.Intn(8) {
	case 0, 1:
		a.b = append(a.b, 0xeb, 1, 0x90)
	case 2: // LOOPNE, LOOPE, LOOP, JRCXZ, of RCX or ECX
		if a.r.Intn(4) == 0 {
			a.b = append(a.b, 0x67)
		}
		a.b = append(a.b, 0xe0+byte(a.r.Intn(4)), 1, 0x90)
	default:
		a.b = append(a.b, 0x70+byte(a.r.Intn(16)), 1, 0x90)
	}
}

var xtValues = []uint64{0, 1, 2, 0x7f, 0x80, 0xff, 0x7fff, 0x8000, 0xffff, 0x7fffffff, 0x80000000, 0xffffffff,
	0x100000000, 0x7fffffffffffffff, 0x8000000000000000, 0xffffffffffffffff}

// xtFloats are numbers for the comparisons of floating point: equal,
// ordered, NaNs, infinities, denormals and zeros of both signs.
var xtFloats = []float64{0, math.Copysign(0, -1), 1, -1, 1, 0.5, -2.5, 1e300, math.Inf(1), math.Inf(-1), math.NaN(),
	math.Float64frombits(0x7ff0000000000001), 0x1p-1030, 0x1p-130, 0x1p-1022, 0x1p-126, math.MaxFloat64}

func xRandomImage(r *rand.Rand, code []byte) []byte {
	return xRandomImageOn(r, newXMachine(), code)
}

// xRandomImageOn is xRandomImage of machine m, which may have more pages.
func xRandomImageOn(r *rand.Rand, m *xmachine, code []byte) []byte {
	m.code(append(code, 0x0f, 0x05)) // SYSCALL
	for i := range 16 {
		v := r.Uint64()
		if r.Intn(2) == 0 {
			v = xtValues[r.Intn(len(xtValues))]
		}
		le.PutUint64(m.RAM[xtRegs+8*i:], v)
	}
	le.PutUint64(m.RAM[xtRegs+8*3:], xtData+0x800) // rbx
	le.PutUint64(m.RAM[xtRegs+8*12:], uint64(r.Intn(64)))
	le.PutUint64(m.RAM[xtRegs+8*4:], xtStack+0x800)
	le.PutUint64(m.RAM[xtRegs+xrRIP:], xtCode)
	le.PutUint64(m.RAM[xtRegs+xrFlags:], 0x202|uint64(r.Intn(1<<12))&xArith)
	le.PutUint64(m.RAM[xtRegs+xrFS:], xtData+0x400)
	le.PutUint64(m.RAM[xtRegs+xrXCR0:], 7)
	le.PutUint32(m.RAM[xtRegs+284:], 0x1f80) // MXCSR
	// The YMM registers, the low halves of the ZMM registers, whose upper
	// halves stay zeros without AVX-512.
	for k := range 16 {
		r.Read(m.RAM[xtRegs+ymmOff(k):][:32])
	}
	// XMM0 to XMM7 have numbers, single or double, in their lanes; MXCSR
	// is now and then not the default, or has flags.
	for k := range 8 {
		single := r.Intn(2) == 0
		for e := range 4 {
			at := xtRegs + ymmOff(k) + 4*uint32(e)
			f := xtFloats[r.Intn(len(xtFloats))]
			if r.Intn(3) == 0 {
				f = (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(60)-30)
			}
			switch {
			case single:
				le.PutUint32(m.RAM[at:], math.Float32bits(float32(f)))
			case e%2 == 0:
				le.PutUint64(m.RAM[at:], math.Float64bits(f))
			}
		}
	}
	switch r.Intn(10) {
	case 0:
		le.PutUint32(m.RAM[xtRegs+284:], []uint32{0x9f80, 0x3f80, 0x1f00, 0x1f40, 0x5f80}[r.Intn(5)])
	case 1:
		le.PutUint32(m.RAM[xtRegs+284:], 0x1f80|uint32(r.Intn(64)))
	}
	r.Read(m.RAM[m.Phys(xtData):][:4096])
	r.Read(m.RAM[m.Phys(xtData+0x1000):][:4096])
	return m.RAM
}

// TestWasmRandomSSE runs programs of SSE alone: its floating point, with
// numbers at the edges in every lane of XMM0 to XMM7, and its integers.
func TestWasmRandomSSE(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	total, interpreted := xtTotal, xtInterpreted
	for n := range 3000 {
		a := &xasm{r: r, only: []int{16, 17, 18, 23, 24, 25, 33, 34, 35, 36, 38}}
		for range 30 {
			a.alu()
		}
		xcompare(t, fmt.Sprintf("program %d % x", n, a.b), xRandomImage(r, a.b), 1<<20)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", xtTotal-total, xtTotal-total-(xtInterpreted-interpreted))
}

func TestWasmRandomX86(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for n := range 3000 {
		a := &xasm{r: r}
		for k := range 30 {
			switch {
			case k < 28 && r.Intn(8) == 0:
				a.branch()
			case r.Intn(3) == 0:
				a.mem()
			default:
				a.alu()
			}
		}
		slice := uint64(xtBudget)
		if n%4 == 0 {
			slice = uint64(1 + r.Intn(9))
		}
		xcompare(t, fmt.Sprintf("program %d % x", n, a.b), xRandomImage(r, a.b), slice)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", xtTotal, xtTotal-xtInterpreted)
}

// TestWasmRandomLoopsX86 runs loops of random instructions, which the
// translator makes loops of WebAssembly: R13 counts the times round.
func TestWasmRandomLoopsX86(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	for n := range 1500 {
		a := &xasm{r: r, avoid: 13}
		a.b = append(a.b, 0x41, 0xbd)
		a.b = le.AppendUint32(a.b, uint32(1+r.Intn(20))) // mov r13d, k
		start := len(a.b)
		body := 2 + r.Intn(10)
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
		a.b = append(a.b, 0x49, 0xff, 0xcd, 0x0f, 0x85) // dec r13; jnz
		a.b = le.AppendUint32(a.b, uint32(start-len(a.b)-4))
		slice := uint64(xtBudget)
		if n%3 == 0 {
			slice = uint64(1 + r.Intn(40))
		}
		xcompare(t, fmt.Sprintf("loop %d % x", n, a.b), xRandomImage(r, a.b), slice)
		if t.Failed() {
			return
		}
	}
}

// xtLoop sums i*i for i below rdi into rax, with a call, a push and a pop
// on the way.
var xtLoop = []byte{
	0x31, 0xc0, // xor eax, eax
	0x31, 0xc9, // xor ecx, ecx
	// loop:
	0x48, 0x89, 0xca, // mov rdx, rcx
	0x48, 0x0f, 0xaf, 0xd1, // imul rdx, rcx
	0xe8, 0x10, 0x00, 0x00, 0x00, // call add
	0x48, 0xff, 0xc1, // inc rcx
	0x48, 0x39, 0xf9, // cmp rcx, rdi
	0x72, 0xec, // jb loop
	0x0f, 0x05, // syscall
	0x90, 0x90, 0x90, 0x90, 0x90, 0x90, // nops
	// add:
	0x52,             // push rdx
	0x48, 0x01, 0xd0, // add rax, rdx
	0x5a, // pop rdx
	0xc3, // ret
}

func TestWasmLoopX86(t *testing.T) {
	m := newXMachine()
	m.code(xtLoop)
	le.PutUint64(m.RAM[xtRegs+8*7:], 1000)
	le.PutUint64(m.RAM[xtRegs+8*4:], xtStack+0x800)
	le.PutUint64(m.RAM[xtRegs+xrRIP:], xtCode)
	le.PutUint64(m.RAM[xtRegs+xrFlags:], 0x202)
	g := xcompare(t, "loop", m.RAM, xtBudget)
	if v := g.Get(xtRegs); v != 332833500 {
		t.Errorf("rax = %d, want 332833500", v)
	}
	xcompare(t, "loop in slices", m.RAM, 97)
}

func BenchmarkWasmLoopX86(b *testing.B) {
	m := newXMachine()
	m.code(xtLoop)
	le.PutUint64(m.RAM[xtRegs+8*7:], 1_000_000)
	le.PutUint64(m.RAM[xtRegs+8*4:], xtStack+0x800)
	le.PutUint64(m.RAM[xtRegs+xrRIP:], xtCode)
	le.PutUint64(m.RAM[xtRegs+xrFlags:], 0x202)
	b.Run("interpreter", func(b *testing.B) {
		for range b.N {
			xRunRef(bytes.Clone(m.RAM), xtBudget)
		}
	})
	b.Run("wasm", func(b *testing.B) {
		for range b.N {
			newXJSGuest(b, m.RAM).Run(xtBudget, xrRIP, x64.EvBudget)
		}
	})
}

// TestWasmValidAnyBytes has WebAssembly validate what the translator makes
// of random bytes, at every offset of a page.
func TestWasmValidAnyBytes(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	page := make([]byte, 4096)
	cpu := x64.New(nil, nil)
	module := js.Global().Get("WebAssembly").Get("Module")
	for range 2 {
		r.Read(page)
		var funcs []wasm.Func
		for off := range uint64(4096) {
			if f, n, _ := translate(cpu, page, off, nil, xtFeatures); n > 0 {
				funcs = append(funcs, f)
			}
			if len(funcs) == 64 || off == 4095 && len(funcs) > 0 {
				b := wasm.BlockModule(funcs, 1)
				a := js.Global().Get("Uint8Array").New(len(b))
				js.CopyBytesToJS(a, b)
				func() {
					defer func() {
						if e := recover(); e != nil {
							t.Fatalf("near offset %d: %v", off, e)
						}
					}()
					module.New(a)
				}()
				funcs = funcs[:0]
			}
		}
	}
}
