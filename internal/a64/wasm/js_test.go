//go:build js

package wasm

import (
	"bytes"
	"fmt"
	"math"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"syscall/js"
	"testing"

	"github.com/adrianliechti/roomette/internal/a64"
	"github.com/adrianliechti/roomette/internal/mmu"
	"github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/wasm/wasmtest"
)

// These tests run in Node (GOOS=js): the blocks run in its WebAssembly,
// against the interpreter on a copy of the same memory.
//
//	GOOS=js GOARCH=wasm go test -exec="$(go env GOROOT)/lib/wasm/go_js_wasm_exec" -run Wasm ./internal/a64

const (
	wtCPU    = wasmtest.CPU
	wtRegs   = wasmtest.Regs
	wtCode   = wasmtest.Code
	wtData   = wasmtest.Data
	wtStack  = wasmtest.Stack
	wtBudget = wasmtest.Budget
)

// A wmachine is guest memory with page tables, a struct kw_cpu and a
// struct kw_regs, as the kernel would have them.
type wmachine struct{ *wasmtest.Machine }

func newWMachine(codeFlags uint64) *wmachine { return &wmachine{wasmtest.NewMachine(codeFlags)} }

func (m *wmachine) code(at uint64, words []uint32) {
	for i, w := range words {
		le.PutUint32(m.RAM[m.Phys(at+4*uint64(i)):], w)
	}
}

func (m *wmachine) setReg(g int, v uint64) { le.PutUint64(m.RAM[wtRegs+regOff(g):], v) }

// A step is what one cpu_run ended with.
type wstep = wasmtest.Step

// runRef runs the program on the interpreter, cpu_run by cpu_run with
// budget instructions each, until an event other than the budget's.
func runRef(ram []byte, budget uint64) []wstep {
	ref := a64.NewInterpreter(ram, nil)
	var steps []wstep
	for len(steps) < 100000 {
		le.PutUint64(ram[wtCPU+a64.CPUBudget:], budget)
		var ev int
		for {
			ev = ref.Run(wtCPU, wtRegs, le.Uint64(ram[wtCPU+a64.CPUBudget:]))
			if ev != 0 || le.Uint64(ram[wtCPU+a64.CPUBudget:]) == 0 {
				break
			}
		}
		steps = append(steps, wstep{Event: uint64(ev), PC: le.Uint64(ram[wtRegs+a64.RegPC:])})
		if ev != a64.EvBudget {
			break
		}
	}
	return steps
}

// A jsGuest is the kernel's memory in a WebAssembly.Memory, and a JIT on a
// mirror of it.
type jsGuest = wasmtest.Guest

func newJSGuest(t testing.TB, image []byte) *jsGuest {
	g := wasmtest.NewGuest(image)
	ref := a64.NewInterpreter(g.RAM, nil)
	ref.SetMirror(g.Mirror)
	isa := NewISA(ref, func(page []byte) { g.JIT.Written(page) })
	g.Start(t, isa, wtHot)
	if wtExactFMA {
		isa.SetFeatures(wasm.Features{})
	}
	return g
}

// wtExactFMA has the blocks make every fused multiply-add by arithmetic,
// as for a host whose relaxed multiply-adds are not fused.
var wtExactFMA bool

// wtHot is the JIT's Hot in the tests: 1 translates everything.
var wtHot uint32 = 1

// How many instructions the comparisons ran, and how many of them the
// interpreter ran for the JIT.
var wtTotal, wtInterpreted, wtCompares uint64

// compare runs image both ways and reports the first difference.
func compare(t *testing.T, name string, image []byte, budget uint64) *jsGuest {
	t.Helper()
	// Go's collector gets little time while JavaScript calls Go back.
	if wtCompares++; wtCompares%16 == 0 {
		runtime.GC()
	}
	ref := bytes.Clone(image)
	want := runRef(ref, budget)
	g := newJSGuest(t, image)
	got := g.Run(budget, a64.RegPC, a64.EvBudget)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: steps %v, want %v", name, short(got), short(want))
		return g
	}
	mem := g.Memory()
	wtTotal += le.Uint64(mem[wtCPU+a64.CPUICount:])
	wtInterpreted += g.JIT.Stats.Steps
	if d := diffState(mem, ref); d != "" {
		t.Errorf("%s: %s", name, d)
	}
	return g
}

func short(s []wstep) []wstep {
	if len(s) > 6 {
		return append(s[:3:3], s[len(s)-3:]...)
	}
	return s
}

func diffState(got, want []byte) string {
	for g := range 32 {
		a, b := le.Uint64(got[wtRegs+regOff(g):]), le.Uint64(want[wtRegs+regOff(g):])
		if a != b {
			return fmt.Sprintf("x%d = %#x, want %#x", g, a, b)
		}
	}
	for _, f := range []struct {
		name string
		at   int
		n    int
	}{{"pc", wtRegs + a64.RegPC, 8}, {"nzcv", wtRegs + a64.RegNZCV, 4}, {"tpidr", wtRegs + a64.RegTPIDR, 8}, {"v", wtRegs + a64.RegV, 512},
		{"budget", wtCPU + a64.CPUBudget, 8}, {"count", wtCPU + a64.CPUICount, 8}, {"event", wtCPU + a64.CPUEvent, 24}} {
		if !bytes.Equal(got[f.at:][:f.n], want[f.at:][:f.n]) {
			return fmt.Sprintf("%s = %x, want %x", f.name, got[f.at:][:f.n], want[f.at:][:f.n])
		}
	}
	if i := firstDiff(got, want); i >= 0 {
		return fmt.Sprintf("memory at %#x = %#x, want %#x", i, got[i], want[i])
	}
	return ""
}

func firstDiff(a, b []byte) int {
	for i := range a {
		if a[i] != b[i] {
			return i
		}
	}
	return -1
}

var wtValues = []uint64{0, 1, 2, 31, 32, 63, 64, 0x7f, 0x80, 0xff, 0x7fff, 0x8000, 0xffff, 0x7fffffff, 0x80000000, 0xffffffff,
	0x100000000, 0x7fffffffffffffff, 0x8000000000000000, 0xffffffffffffffff, 0xfffffffffffffffe, 0x123456789abcdef0}

// wtFloats are numbers for the floating-point instructions: exact and
// inexact results, the edges of the conversions, NaNs, infinities, tiny
// and huge numbers.
var wtFloats = []float64{
	0, math.Copysign(0, -1), 1, -1, 0.5, 3, -2.25, 10, 1.0 / 3, -2.0 / 3, 0.1, 1e10, -7.5, 2.5, 3.5,
	1 << 31, -(1 << 31), 1<<32 - 1, 1 << 32, 1 << 52, 1 << 53, 1<<53 + 2, 1 << 63, -(1 << 63), 1 << 64,
	2147483647.5, -2147483648.5, 4294967295.5, 9007199254740993,
	math.Inf(1), math.Inf(-1), math.NaN(), math.Float64frombits(0x7ff0000000000001),
	math.SmallestNonzeroFloat64, 0x1p-1022, 0x1p-970, 0x1p-126, 0x1p-149, 0x1.8p-127, math.MaxFloat64, 0x1p996, 0x1p1000,
	math.MaxFloat32, 0x1p127, 0x1p-100, 1e-300, 1e300, 1.5e-45,
}

func wtValue(r *rand.Rand) uint64 {
	if r.Intn(3) == 0 {
		return r.Uint64()
	}
	return wtValues[r.Intn(len(wtValues))]
}

// A form is an instruction class: the bits it always has and those that
// vary.
type wform struct{ fixed, free uint32 }

var aluForms = []wform{
	{0x11000000, 0xe07fffff}, // add, sub (immediate)
	{0x12000000, 0xe07fffff}, // logical (immediate)
	{0x12800000, 0xe07fffff}, // move wide
	{0x13000000, 0xe07fffff}, // bitfield
	{0x13800000, 0xe07fffff}, // extract
	{0x0a000000, 0xe0ffffff}, // logical (shifted register)
	{0x0b000000, 0xe0dfffff}, // add, sub (shifted register)
	{0x0b200000, 0xe01fffff}, // add, sub (extended register)
	{0x1a000000, 0xe01f03ff}, // adc, sbc
	{0x3a400000, 0xc01ff3ef}, // ccmn, ccmp (register)
	{0x3a400800, 0xc01ff3ef}, // ccmn, ccmp (immediate)
	{0x1a800000, 0xc01ff7ff}, // conditional select
	{0x1b000000, 0x80ffffff}, // three sources
}

// legal says whether the interpreter takes inst, which reaches no memory.
func legal(inst uint32) bool { return a64.Defined(inst) }

func aluWord(r *rand.Rand) uint32 {
	for {
		if w := anyALUWord(r); legal(w) {
			return w
		}
	}
}

func anyALUWord(r *rand.Rand) uint32 {
	pick := func(ops ...uint32) uint32 { return ops[r.Intn(len(ops))] }
	fr := func() uint32 { return uint32(r.Intn(8)) } // the registers of wtFloats
	switch r.Intn(45) {
	case 43, 44: // half precision; FMLAL and its kin; BFCVT, BFCVTN
		fr := func() uint32 { return uint32(r.Intn(8)) }
		rd := r.Uint32() & 31
		q := uint32(r.Intn(2)) << 30
		switch r.Intn(18) {
		case 16: // FCMLA, FCADD
			size := uint32(1+r.Intn(3)) << 22
			if r.Intn(2) == 0 {
				return 0x2e00c400 | q | size | fr()<<16 | uint32(r.Intn(4))<<11 | fr()<<5 | rd
			}
			return 0x2e00e400 | q | size | fr()<<16 | uint32(r.Intn(2))<<12 | fr()<<5 | rd
		case 17: // FCMLA by element
			return 0x2f001000 | q | uint32(1+r.Intn(2))<<22 | r.Uint32()&0x00300800 | fr()<<16 | uint32(r.Intn(4))<<13 | fr()<<5 | rd
		case 0: // FMUL, FDIV, FADD, FSUB, FMAX, FMIN, FMAXNM, FMINNM, FNMUL
			return 0x1ee00800 | fr()<<16 | uint32(r.Intn(9))<<12 | fr()<<5 | rd
		case 1: // FMOV, FABS, FNEG, FSQRT, FCVT, FRINT*
			return 0x1e204000 | pick(3<<22, 3<<22, 0, 1<<22) | pick(0, 1, 2, 3, 4, 5, 7, 8, 9, 10, 11, 12, 14, 15)<<15 | fr()<<5 | rd
		case 2: // FMADD and its kin
			return 0x1fc00000 | uint32(r.Intn(2))<<21 | fr()<<16 | uint32(r.Intn(2))<<15 | fr()<<10 | fr()<<5 | rd
		case 3: // FCMP, FCCMP, FCSEL, FMOV of a constant
			switch r.Intn(4) {
			case 0:
				return 0x1ee02000 | fr()<<16 | fr()<<5 | pick(0, 8, 16, 24)
			case 1:
				return 0x1ee00400 | fr()<<16 | r.Uint32()&0xf01f | fr()<<5
			case 2:
				return 0x1ee00c00 | fr()<<16 | r.Uint32()&0xf000 | fr()<<5 | rd
			}
			return 0x1ee01000 | r.Uint32()&0x1fe000 | rd
		case 4: // FCVT*, SCVTF, UCVTF of halves; FMOV to and from general registers
			w := 0x1ee00000 | uint32(r.Intn(2))<<31 | rd
			switch r.Intn(3) {
			case 0:
				return w | uint32(r.Intn(4))<<19 | uint32(r.Intn(2))<<16 | fr()<<5
			case 1:
				return w | uint32(2+r.Intn(4))<<16 | r.Uint32()&31<<5
			}
			return w | uint32(6+r.Intn(2))<<16 | r.Uint32()&31<<5
		case 5: // fixed point
			return 0x1ec00000 | uint32(r.Intn(2))<<31 | pick(2, 3, 24, 25)<<16 | uint32(32+r.Intn(32))<<10 | fr()<<5 | rd
		case 6, 7: // three same of halves, of vectors and scalars
			w := 0x0e400400 | q | uint32(r.Intn(2))<<29 | uint32(r.Intn(2))<<23 | fr()<<16 | uint32(r.Intn(8))<<11 | fr()<<5 | rd
			if r.Intn(3) == 0 {
				w |= 0x50000000
			}
			return w
		case 8: // two-register miscellaneous of halves
			w := 0x0e780800 | q | uint32(r.Intn(2))<<29 | uint32(r.Intn(2))<<23 | pick(0x0c, 0x0d, 0x0e, 0x0f, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1f)<<12 | fr()<<5 | rd
			if r.Intn(3) == 0 {
				w |= 0x50000000
			}
			return w
		case 9: // by element of halves
			w := 0x0f000000 | q | uint32(r.Intn(2))<<29 | r.Uint32()&0x00300800 | fr()<<16 | pick(1, 5, 9)<<12 | fr()<<5 | rd
			if r.Intn(3) == 0 {
				w |= 0x50000000
			}
			return w
		case 10: // across lanes of halves; pairwise of a scalar
			if r.Intn(2) == 0 {
				return 0x0e300800 | q | uint32(r.Intn(2))<<23 | pick(0x0c, 0x0f)<<12 | fr()<<5 | rd
			}
			return 0x5e300800 | uint32(r.Intn(2))<<23 | pick(0x0c, 0x0d, 0x0f)<<12 | fr()<<5 | rd
		case 11: // FMLAL, FMLSL, FMLAL2, FMLSL2
			if r.Intn(2) == 0 {
				return pick(0x0e20ec00, 0x0ea0ec00, 0x2e20cc00, 0x2ea0cc00) | q | fr()<<16 | fr()<<5 | rd
			}
			return 0x0f800000 | q | r.Uint32()&0x00300800 | fr()<<16 | pick(0, 4, 0x18, 0x1c)<<12&0xf000 | pick(0, 1)<<29 | fr()<<5 | rd
		case 12: // BFCVT, BFCVTN
			if r.Intn(2) == 0 {
				return 0x1e634000 | fr()<<5 | rd
			}
			return 0x0ea16800 | q | fr()<<5 | rd
		case 13: // FCVTN, FCVTL of halves
			return pick(0x0e216800, 0x0e217800) | q | fr()<<5 | rd
		case 14: // fixed point of vectors of halves
			return pick(0x0f00e400, 0x2f00e400, 0x0f00fc00, 0x2f00fc00) | q | uint32(0x10+r.Intn(16))<<16 | fr()<<5 | rd
		}
		return 0x1ee20000 | uint32(r.Intn(4))<<19 | fr()<<5 | rd // FCVT*S of a half
	case 36: // FMADD, FMSUB, FNMADD, FNMSUB; fixed point; MRS, MSR of FPCR and FPSR
		switch r.Intn(4) {
		case 0:
			return 0x1e000000 | uint32(r.Intn(2))<<31 | uint32(r.Intn(2))<<22 | pick(2, 3, 24, 25)<<16 | uint32(r.Intn(64))<<10 | fr()<<5 | r.Uint32()&31
		case 1:
			return []uint32{0xd53b4400, 0xd51b4400, 0xd53b4420, 0xd51b4420}[r.Intn(4)] | r.Uint32()&31
		}
		return 0x1f000000 | uint32(r.Intn(2))<<22 | uint32(r.Intn(2))<<21 | fr()<<16 | uint32(r.Intn(2))<<15 | fr()<<10 | fr()<<5 | r.Uint32()&31
	case 37: // AdvSIMD three same of floating point, of vectors and scalars
		w := 0x0e20c400 | uint32(r.Intn(2))<<30 | r.Uint32()&0x20c00000 | fr()<<16 | uint32(r.Intn(8))<<11 | fr()<<5 | r.Uint32()&31
		if r.Intn(3) == 0 {
			w |= 0x50000000
		}
		return w
	case 38: // AdvSIMD two-register miscellaneous of floating point
		w := 0x0e200800 | uint32(r.Intn(2))<<30 | r.Uint32()&0x20c00000 | pick(0x0c, 0x0d, 0x0e, 0x0f, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f)<<12 | fr()<<5 | r.Uint32()&31
		if r.Intn(3) == 0 {
			w |= 0x50000000
		}
		return w
	case 39: // FMLA, FMLS, FMUL, FMULX by element, of vectors and scalars
		w := 0x0f000000 | uint32(r.Intn(2))<<30 | uint32(r.Intn(2))<<29 | uint32(2+r.Intn(2))<<22 | r.Uint32()&0x00300800 |
			fr()<<16 | pick(1, 5, 9)<<12 | fr()<<5 | r.Uint32()&31
		if r.Intn(3) == 0 {
			w |= 0x50000000
		}
		return w
	case 41: // SHA512H, SHA512H2, SHA512SU1, RAX1; SHA512SU0; EOR3, BCAX; XAR
		switch r.Intn(4) {
		case 0:
			return 0xce608000 | r.Uint32()&0x001f0fff
		case 1:
			return 0xcec08000 | r.Uint32()&0x3ff
		case 2:
			return 0xce000000 | r.Uint32()&0x003f7fff
		}
		return 0xce800000 | r.Uint32()&0x001fffff
	case 42: // fixed point of vectors and scalars; FCVTN, FCVTXN, FCVTL
		if r.Intn(2) == 0 {
			w := 0x0f00e400 | uint32(r.Intn(2))<<30 | uint32(r.Intn(2))<<29 | uint32(4+r.Intn(12))<<19 | uint32(r.Intn(8))<<16 |
				uint32(r.Intn(2))<<11 | fr()<<5 | r.Uint32()&31
			if r.Intn(3) == 0 {
				w |= 0x50000000
			}
			return w
		}
		return 0x0e216800 | uint32(r.Intn(2))<<30 | uint32(r.Intn(2))<<29 | uint32(r.Intn(2))<<22 | uint32(r.Intn(2))<<12 | fr()<<5 | r.Uint32()&31
	case 40: // FADDP and its kin of a scalar; FMAXV and its kin
		if r.Intn(2) == 0 {
			return 0x6e300800 | uint32(r.Intn(2))<<23 | pick(0x0c, 0x0f)<<12 | fr()<<5 | r.Uint32()&31
		}
		return 0x7e300800 | r.Uint32()&0x00c00000 | pick(0x0c, 0x0d, 0x0f)<<12 | fr()<<5 | r.Uint32()&31
	case 29: // AdvSIMD three same of integers, element by element; of scalars
		if r.Intn(2) == 0 {
			return 0x5e200400 | r.Uint32()&0x20df03ff | pick(0x01, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x10, 0x11, 0x16)<<11
		}
		return 0x0e200400 | r.Uint32()&0x60df03ff | pick(0x00, 0x01, 0x02, 0x04, 0x05, 0x08, 0x09, 0x0a, 0x0b, 0x0f, 0x12, 0x13, 0x16)<<11
	case 30: // AdvSIMD two-register miscellaneous, element by element; of scalars
		if r.Intn(2) == 0 {
			return 0x5e200800 | r.Uint32()&0x20c003ff | pick(3, 7, 8, 9, 10, 11, 0x12, 0x14)<<12
		}
		return 0x0e200800 | r.Uint32()&0x60c003ff | pick(2, 3, 4, 5, 6, 7, 0x12, 0x13, 0x14)<<12
	case 31: // AdvSIMD three different; of scalars
		if r.Intn(4) == 0 {
			return 0x5e200000 | r.Uint32()&0x00df03ff | pick(9, 11, 13)<<12
		}
		return 0x0e200000 | r.Uint32()&0x60df03ff | uint32(r.Intn(14))<<12
	case 32: // AdvSIMD by element; of scalars
		if r.Intn(4) == 0 {
			return 0x5f000000 | r.Uint32()&0x20fff3ff | pick(3, 7, 11, 12, 13, 15)<<12
		}
		return 0x0f000000 | r.Uint32()&0x60fff3ff | pick(0, 2, 3, 4, 6, 7, 8, 10, 11, 12, 13, 15)<<12
	case 33: // AdvSIMD shift by immediate, all of them; of scalars
		op := pick(0, 2, 4, 6, 8, 0x0a, 0x0c, 0x0e, 0x10, 0x11, 0x12, 0x13, 0x14)
		if r.Intn(3) == 0 {
			return 0x5f000400 | r.Uint32()&0x207f03ff | uint32(1+r.Intn(15))<<19 | op<<11
		}
		return 0x0f000400 | r.Uint32()&0x607f03ff | uint32(1+r.Intn(15))<<19 | op<<11
	case 34: // INS (element), DUP (element) of a scalar
		if r.Intn(2) == 0 {
			return 0x6e000400 | r.Uint32()&0x001f7bff
		}
		return 0x5e000400 | r.Uint32()&0x001f03ff
	case 35: // RBIT, CLZ, CLS; SQRDMLAH, SQRDMLSH, SDOT, UDOT; PMUL, PMULL
		switch r.Intn(4) {
		case 0:
			return 0x2e605800 | r.Uint32()&0x400003ff | uint32(r.Intn(2))<<29 | uint32(r.Intn(2))<<22 | 4<<12&^(1<<14)
		case 1:
			return 0x0e008400 | r.Uint32()&0x60df03ff | pick(0, 1, 2)<<11
		case 2:
			return 0x0e20e000 | r.Uint32()&0x40df03ff
		}
		return 0x2e209c00 | r.Uint32()&0x401f03ff

	case 26: // FMUL, FDIV, FADD, FSUB, FMAX, FMIN, FMAXNM, FMINNM, FNMUL
		return 0x1e200800 | uint32(r.Intn(2))<<22 | fr()<<16 | uint32(r.Intn(9))<<12 | fr()<<5 | r.Uint32()&31
	case 27: // FABS, FNEG, FSQRT, FCVT, FRINT; FCMP, FCCMP, FCSEL, FMOV
		ty := uint32(r.Intn(2)) << 22
		switch r.Intn(5) {
		case 0:
			return 0x1e202000 | ty | fr()<<16 | fr()<<5 | pick(0, 8, 16, 24)
		case 1:
			return 0x1e200400 | ty | fr()<<16 | r.Uint32()&0xf01f | fr()<<5
		case 2:
			return 0x1e200c00 | ty | fr()<<16 | r.Uint32()&0xf01f | fr()<<5
		case 3:
			return 0x1e201000 | ty | r.Uint32()&0x1fe01f
		}
		return 0x1e204000 | ty | pick(1, 2, 3, 4, 5, 8, 9, 10, 11, 12, 14, 15, 16, 17, 18, 19)<<15 | fr()<<5 | r.Uint32()&31
	case 28: // FCVT[NPMZ][SU], SCVTF, UCVTF
		w := 0x1e200000 | uint32(r.Intn(2))<<31 | uint32(r.Intn(2))<<22 | r.Uint32()&31
		if r.Intn(2) == 0 {
			if r.Intn(4) == 0 {
				return w | uint32(4+r.Intn(2))<<16 | fr()<<5 // FCVTAS, FCVTAU
			}
			return w | uint32(r.Intn(4))<<19 | uint32(r.Intn(2))<<16 | fr()<<5
		}
		return w | uint32(2+r.Intn(2))<<16 | r.Uint32()&31<<5
	case 8: // AdvSIMD three same, of integers
		return 0x0e200400 | r.Uint32()&0x60df03ff | pick(0x06, 0x07, 0x10, 0x11, 0x0c, 0x0d, 0x0e, 0x12, 0x13, 0x14, 0x15, 0x17)<<11
	case 9: // AdvSIMD two-register miscellaneous
		return 0x0e200800 | r.Uint32()&0x60c003ff | pick(0, 1, 2, 5, 8, 9, 10, 11, 0x12)<<12
	case 10: // AdvSIMD across lanes
		return 0x0e300800 | r.Uint32()&0x60c003ff | pick(0x03, 0x0a, 0x1a, 0x1b)<<12
	case 11: // AdvSIMD shift by immediate
		return 0x0f000400 | r.Uint32()&0x607f03ff | uint32(1+r.Intn(15))<<19 | pick(0, 2, 0x0a, 0x10, 0x14)<<11
	case 12: // UZP, TRN, ZIP; EXT; TBL, TBX
		switch r.Intn(3) {
		case 0:
			return 0x0e000800 | r.Uint32()&0x40df03ff | pick(1, 2, 3, 5, 6, 7)<<12
		case 1:
			return 0x2e000000 | r.Uint32()&0x401f7bff
		}
		return 0x0e000000 | r.Uint32()&0x401f73ff
	case 13: // SHA1, SHA256; ADDP of a scalar
		switch r.Intn(3) {
		case 0:
			return 0x5e000000 | r.Uint32()&0x1f03ff | uint32(r.Intn(7))<<12
		case 1:
			return 0x5e280800 | r.Uint32()&0x3ff | uint32(r.Intn(3))<<12
		}
		return 0x5ef1b800 | r.Uint32()&0x3ff
	case 0: // two sources; CRC32, CRC32C; PACGA
		ops := []uint32{2, 3, 8, 9, 10, 11, 12, 16, 17, 18, 19, 20, 21, 22, 23}
		return 0x1ac00000 | uint32(r.Intn(2))<<31 | r.Uint32()&0x1f03ff | ops[r.Intn(len(ops))]<<10
	case 1: // one source; PACIA to AUTDB, XPACI, XPACD
		if r.Intn(3) == 0 {
			op := uint32(r.Intn(18))
			n := r.Uint32() & 31
			if op >= 8 {
				n = 31
			}
			return 0xdac10000 | op<<10 | n<<5 | r.Uint32()&31
		}
		return 0x5ac00000 | uint32(r.Intn(2))<<31 | r.Uint32()&0x3ff | uint32(r.Intn(6))<<10
	case 2: // MRS, MSR of NZCV and TPIDR_EL0, MRS of constants; hints of pointer authentication
		if r.Intn(3) == 0 {
			return 0xd503201f | pick(7, 8, 10, 12, 14, 24, 25, 26, 27, 28, 29, 30, 31)<<5
		}
		return []uint32{0xd53b4200, 0xd51b4200, 0xd53bd040, 0xd51bd040, 0xd53b0020, 0xd53b00e0}[r.Intn(6)] | r.Uint32()&31
	case 3: // AdvSIMD copy
		return 0x0e000400 | r.Uint32()&0x401f7bff
	case 4: // AdvSIMD modified immediate
		return 0x0f000400 | r.Uint32()&0x6007fbff
	case 5: // AdvSIMD logic
		return 0x0e201c00 | r.Uint32()&0x60df03ff
	case 6: // FMOV
		return []uint32{0x1e260000, 0x9e660000, 0x9eae0000, 0x1e270000, 0x9e670000, 0x9eaf0000, 0x1e204000, 0x1e604000}[r.Intn(8)] | r.Uint32()&0x3ff
	case 7: // AESE, AESD, AESMC, AESIMC
		return 0x4e284800 | uint32(4+r.Intn(4))<<12 | r.Uint32()&0x3ff
	}
	f := aluForms[r.Intn(len(aluForms))]
	return f.fixed | r.Uint32()&f.free
}

// branchWord is a forward branch over the next instruction.
func branchWord(r *rand.Rand) uint32 {
	switch r.Intn(4) {
	case 0:
		return 0x54000040 | r.Uint32()&15
	case 1:
		return 0x34000040 | uint32(r.Intn(2))<<31 | uint32(r.Intn(2))<<24 | r.Uint32()&31
	case 2:
		return 0x36000040 | uint32(r.Intn(2))<<31 | uint32(r.Intn(2))<<24 | r.Uint32()&0xf8001f
	}
	return 0x14000002
}

// memWord is a load or store that the interpreter takes: with no memory to
// reach, one it takes panics.
func memWord(r *rand.Rand) uint32 {
	for {
		w := anyMemWord(r)
		if func() (ok bool) {
			defer func() {
				if recover() != nil {
					ok = true
				}
			}()
			return legal(w)
		}() {
			return w
		}
	}
}

func anyMemWord(r *rand.Rand) uint32 {
	rt := uint32(5 + r.Intn(11))
	if r.Intn(8) == 0 {
		rt = 31
	}
	base := []uint32{1, 1, 1, 2, 3, 31}[r.Intn(6)]
	if r.Intn(24) == 0 { // LDRAA, LDRAB, now and then pre-indexed
		off := uint32(r.Intn(64)-32) & 0x3ff
		return 0xf8200400 | uint32(r.Intn(2))<<23 | off>>9<<22 | off&0x1ff<<12 | uint32(r.Intn(2))<<11 | base<<5 | rt
	}
	size, opc := uint32(r.Intn(4)), uint32(r.Intn(4))
	v := uint32(0)
	if r.Intn(4) == 0 {
		v = 1 << 26
	}
	switch r.Intn(6) {
	case 0: // unsigned offset
		return 0x39000000 | size<<30 | v | opc<<22 | uint32(r.Intn(16))<<10 | base<<5 | rt
	case 1: // unscaled, post- and pre-indexed
		mode := []uint32{0, 1, 3}[r.Intn(3)]
		return 0x38000000 | size<<30 | v | opc<<22 | uint32(r.Intn(512)-256)&0x1ff<<12 | mode<<10 | base<<5 | rt
	case 2: // pair
		mode := []uint32{1, 2, 3}[r.Intn(3)]
		return 0x28000000 | uint32(r.Intn(3))<<30 | v | mode<<23 | uint32(r.Intn(2))<<22 | uint32(r.Intn(32)-16)&0x7f<<15 | uint32(5+r.Intn(11))<<10 | base<<5 | rt
	case 3: // register offset
		option := []uint32{2, 3, 6, 7}[r.Intn(4)]
		return 0x38200800 | size<<30 | v | opc<<22 | 4<<16 | option<<13 | uint32(r.Intn(2))<<12 | base<<5 | rt
	case 4: // literal
		return 0x18000000 | uint32(r.Intn(3))<<30 | v | uint32(r.Intn(64)-32)&0x7ffff<<5 | rt
	}
	switch r.Intn(6) {
	case 4: // LD1, ST1 of one to four registers
		q, op := uint32(r.Intn(2)), []uint32{7, 10, 6, 2, 0, 4, 8}[r.Intn(7)]
		w := 0x0c000000 | q<<30 | uint32(r.Intn(2))<<22 | op<<12 | uint32(r.Intn(4))<<10 | base<<5 | uint32(r.Intn(32))
		if r.Intn(2) == 0 {
			w |= 1<<23 | []uint32{31, 4}[r.Intn(2)]<<16 // post-indexed
		}
		return w
	case 5: // LD1, ST1 of one element; LD1R
		w := 0x0d000000 | uint32(r.Intn(2))<<30 | uint32(r.Intn(2))<<22 | uint32(r.Intn(2))<<21 | uint32(r.Intn(8))<<13 |
			uint32(r.Intn(2))<<12 | uint32(r.Intn(4))<<10 | base<<5 | uint32(r.Intn(32))
		if r.Intn(2) == 0 {
			w |= 1<<23 | []uint32{31, 4}[r.Intn(2)]<<16
		}
		return w
	case 0:
		switch r.Intn(5) {
		case 0: // LDTR, STTR and their kin
			return 0x38000800 | size<<30 | opc<<22 | uint32(r.Intn(512))<<12 | base<<5 | rt
		case 1: // LDAPUR, STLUR
			return 0x19000000 | size<<30 | opc<<22 | uint32(r.Intn(512))<<12 | base<<5 | rt
		case 2: // LDXP, STXP and their acquire and release forms
			return 0x88200000 | uint32(r.Intn(2))<<30 | uint32(r.Intn(2))<<22 | uint32(5+r.Intn(11))<<16 |
				uint32(r.Intn(2))<<15 | uint32(5+r.Intn(11))<<10 | base<<5 | rt
		case 3: // CASP
			return 0x08207c00 | uint32(r.Intn(2))<<30 | uint32(r.Intn(2))<<22 | uint32(6+2*r.Intn(5))<<16 |
				uint32(r.Intn(2))<<15 | base<<5 | uint32(6+2*r.Intn(5))
		}
		return 0xd50b7420 | base // DC ZVA
	case 3: // the atomic memory operations, SWP and LDAPR; CAS
		ar := uint32(r.Intn(4))
		switch r.Intn(4) {
		case 0:
			return 0x38200000 | size<<30 | ar<<22 | uint32(5+r.Intn(11))<<16 | 1<<15 | base<<5 | rt
		case 1:
			return 0x38bfc000 | size<<30 | base<<5 | rt
		case 2:
			return 0x08a07c00 | size<<30 | ar&1<<22 | uint32(5+r.Intn(11))<<16 | ar>>1<<15 | base<<5 | rt
		}
		return 0x38200000 | size<<30 | ar<<22 | uint32(5+r.Intn(11))<<16 | uint32(r.Intn(8))<<12 | base<<5 | rt
	case 1, 2: // LDXR, STXR, their acquire and release forms; LDAR, STLR
		if r.Intn(4) == 0 {
			return 0x08dffc00 | size<<30 | uint32(r.Intn(2))<<22 | base<<5 | rt
		}
		return 0x08000000 | size<<30 | uint32(r.Intn(2))<<22 | uint32(5+r.Intn(11))<<16 | uint32(r.Intn(2))<<15 | 0x7c00 | base<<5 | rt
	}
	return 0xd503201f // NOP
}

func randomImage(r *rand.Rand, words []uint32) []byte {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, append(words, 0xd4000001)) // SVC #0
	for g := range 31 {
		m.setReg(g, wtValue(r))
	}
	m.setReg(1, wtData+0x800)
	m.setReg(2, wtData+0xff8)
	m.setReg(3, wtData+0x3000) // not mapped
	m.setReg(4, uint64(r.Intn(64)))
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	le.PutUint32(m.RAM[wtRegs+a64.RegNZCV:], r.Uint32()&0xf0000000)
	le.PutUint64(m.RAM[wtRegs+a64.RegTPIDR:], r.Uint64())
	for i := range 512 {
		m.RAM[wtRegs+a64.RegV+i] = byte(r.Intn(256))
	}
	// V8 to V11 have the edges of saturation, a byte to a half.
	for v := 8; v < 12; v++ {
		for h := range 2 {
			at := wtRegs + a64.RegV + 16*v + 8*h
			if b := []int{0, 0x7f, 0x80, 0xff, -1}[r.Intn(5)]; b >= 0 {
				for k := range 8 {
					m.RAM[at+k] = byte(b)
				}
			}
		}
	}
	// V0 to V7 have numbers of single or double precision, and now and
	// then FPCR is not the default and FPSR has flags.
	for v := range 8 {
		if r.Intn(3) == 0 {
			// Halves: mostly normal numbers, now and then denormal ones,
			// infinities and NaNs, of few bits or many.
			for e := range 8 {
				ex := uint16(1 + r.Intn(30))
				switch r.Intn(16) {
				case 0:
					ex = 0
				case 1:
					ex = 31
				}
				frac := uint16(r.Intn(1 << 10))
				if r.Intn(2) == 0 {
					frac &= 0x3c0
				}
				le.PutUint16(m.RAM[wtRegs+a64.RegV+16*v+2*e:], uint16(r.Intn(2))<<15|ex<<10|frac)
			}
			continue
		}
		single := r.Intn(2) == 0
		for e := range 4 {
			at := wtRegs + a64.RegV + 16*v + 4*e
			x := wtFloats[r.Intn(len(wtFloats))]
			switch r.Intn(4) {
			case 0:
				x = math.Ldexp(float64(r.Intn(1<<20)-1<<19), r.Intn(40)-20)
			case 1: // all 53 bits
				x = (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(60)-30)
			}
			switch {
			case single:
				le.PutUint32(m.RAM[at:], math.Float32bits(float32(x)))
			case e%2 == 0:
				le.PutUint64(m.RAM[at:], math.Float64bits(x))
			}
		}
	}
	if r.Intn(8) == 0 {
		le.PutUint32(m.RAM[wtRegs+a64.RegFPCR:], []uint32{a64.FpcrFZ, 1 << 22, 2 << 22, a64.FpcrDN, a64.FpcrAH, a64.FpcrNEP, a64.FpcrFZ16, a64.FpcrAHP}[r.Intn(8)])
	}
	if r.Intn(4) == 0 {
		le.PutUint32(m.RAM[wtRegs+a64.RegFPSR:], r.Uint32()&a64.FpsrMask)
	}
	r.Read(m.RAM[m.Phys(wtData):][:4096])
	r.Read(m.RAM[m.Phys(wtData+0x1000):][:4096])
	return m.RAM
}

func TestWasmRandomALU(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for n := range 3000 {
		var words []uint32
		for k := range 40 {
			if k < 38 && r.Intn(6) == 0 {
				words = append(words, branchWord(r))
				continue
			}
			words = append(words, aluWord(r))
		}
		image := randomImage(r, words)
		budget := uint64(wtBudget)
		if n%4 == 0 {
			budget = uint64(1 + r.Intn(9))
		}
		compare(t, fmt.Sprintf("program %d %08x", n, words), image, budget)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", wtTotal, wtTotal-wtInterpreted)
}

func TestWasmRandomMemory(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	for n := range 3000 {
		var words []uint32
		for range 24 {
			switch r.Intn(5) {
			case 0:
				words = append(words, aluWord(r))
			default:
				words = append(words, memWord(r))
			}
		}
		image := randomImage(r, words)
		budget := uint64(wtBudget)
		if n%4 == 0 {
			budget = uint64(1 + r.Intn(9))
		}
		compare(t, fmt.Sprintf("program %d %08x", n, words), image, budget)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", wtTotal, wtTotal-wtInterpreted)
}

// TestWasmRandomFloat runs programs of floating point, most of which the
// translation runs, but for the numbers whose exceptions it leaves to the
// interpreter.
func TestWasmRandomFloat(t *testing.T) {
	seed := int64(5)
	if v, err := strconv.ParseInt(os.Getenv("WT_SEED"), 10, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewSource(seed))
	total, interpreted := wtTotal, wtInterpreted
	for n := range 3000 {
		var words []uint32
		for len(words) < 30 {
			if w := anyALUWord(r); (w>>24&0x5e == 0x1e || w>>25&7 == 7 && w>>24&0x1f != 0x1e && r.Intn(2) == 0) && legal(w) {
				words = append(words, w)
			}
		}
		compare(t, fmt.Sprintf("program %d %08x", n, words), randomImage(r, words), wtBudget)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", wtTotal-total, wtTotal-total-(wtInterpreted-interpreted))
}

// TestWasmFPCRChecked runs blocks whose floating point needs FPCR's default,
// which a block checks once before its first such instruction: an MSR of
// FPCR between two of them has the second checked again, and a block that
// starts with another FPCR leaves at its first.
func TestWasmFPCRChecked(t *testing.T) {
	const (
		faddD0  = 0x1e622820 // fadd d0, d1, d2
		faddD3  = 0x1e622823 // fadd d3, d1, d2
		faddS4  = 0x1e2728c4 // fadd s4, s6, s7
		fcmpD12 = 0x1e622020 // fcmp d1, d2
		msrX5   = 0xd51b4405 // msr fpcr, x5
		faddLp  = 0x1e622842 // fadd d2, d2, d2
		subs    = 0xf1000400 // subs x0, x0, #1
	)
	for _, tc := range []struct {
		name       string
		words      []uint32
		fpcr, x5   uint32
		iterations uint64
	}{
		{"msr to round up", []uint32{faddD0, msrX5, faddD3}, 0, 1 << 22, 0},
		{"msr to flush", []uint32{faddD0, msrX5, faddS4, fcmpD12}, 0, a64.FpcrFZ, 0},
		{"msr to the default", []uint32{faddD0, msrX5, faddD3}, 2 << 22, 0, 0},
		{"round down from the start", []uint32{faddD0, faddD3, faddS4}, 2 << 22, 0, 0},
		{"msr in a loop", []uint32{faddD0, msrX5, faddD3, subs, 0x54ffff81}, 0, 1 << 22, 3}, // b.ne to the start
	} {
		m := newWMachine(mmu.R | mmu.X)
		m.code(wtCode, append(tc.words, 0xd4000001))
		m.setReg(0, tc.iterations)
		m.setReg(5, uint64(tc.x5))
		// A sum that rounds, and denormal singles for FZ.
		le.PutUint64(m.RAM[wtRegs+a64.RegV+16:], math.Float64bits(1))
		le.PutUint64(m.RAM[wtRegs+a64.RegV+32:], math.Float64bits(0x1p-60))
		le.PutUint32(m.RAM[wtRegs+a64.RegV+96:], math.Float32bits(0x1p-140))
		le.PutUint32(m.RAM[wtRegs+a64.RegV+112:], math.Float32bits(0x1p-145))
		le.PutUint32(m.RAM[wtRegs+a64.RegFPCR:], tc.fpcr)
		le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
		compare(t, tc.name, m.RAM, wtBudget)
	}
}

// TestWasmFusedMultiplyAdd runs FMADD and its kin, of vectors too, on
// sums that nearly cancel: c is minus the rounded product a*b, moved a few
// units in the last place, where the fused sum shows what the product
// rounded off. Now and then an element is one whose fused sum the host's
// multiply-add must leave to the interpreter: tiny, near the least that it
// keeps, zero, infinite or NaN. It runs the blocks with the host's fused
// multiply-adds, where it has them, with FPSR.IXC raised before or not, and
// with arithmetic alone.
func TestWasmFusedMultiplyAdd(t *testing.T) {
	fused := wasm.HostFeatures().FusedMulAdd
	t.Logf("the host's relaxed multiply-adds are fused: %v", fused)
	for _, exact := range []bool{false, true} {
		if !exact && !fused {
			continue
		}
		wtExactFMA = exact
		testFusedMultiplyAdd(t)
		wtExactFMA = false
		if t.Failed() {
			return
		}
	}
}

func testFusedMultiplyAdd(t *testing.T) {
	r := rand.New(rand.NewSource(8))
	total, interpreted := wtTotal, wtInterpreted
	defer func() {
		t.Logf("exact %v: %d instructions, %d of them translated", wtExactFMA, wtTotal-total, wtTotal-total-(wtInterpreted-interpreted))
	}()
	words := []uint32{
		0x1f420020, // fmadd d0, d1, d2, d0
		0x1f428044, // fmsub d4, d2, d2, d0 (another)
		0x1f22a0a5, // fnmadd s5, s5, s2, s8
		0x1f02a0c6, // fmsub s6, s6, s2, s8
		0x4e62cc27, // fmla v7.2d, v1.2d, v2.2d
		0x4ea2cd28, // fmls v8.4s, v9.4s, v2.4s
		0x0f821923, // fmla v3.2s, v9.2s, v2.s[2]
		0x4fc2582b, // fmls v11.2d, v1.2d, v2.d[1]
	}
	for n := range 2000 {
		image := randomImage(r, words)
		le.PutUint32(image[wtRegs+a64.RegFPCR:], 0)
		fpsr := uint32(0)
		if n%4 < 2 {
			fpsr = fpsrIXC
		}
		le.PutUint32(image[wtRegs+a64.RegFPSR:], fpsr)
		set := func(v, e int, single bool, x float64) {
			at := wtRegs + a64.RegV + 16*v
			if single {
				le.PutUint32(image[at+4*e:], math.Float32bits(float32(x)))
			} else {
				le.PutUint64(image[at+8*e:], math.Float64bits(x))
			}
		}
		for e := range 4 {
			single := e >= 2 || n%2 == 1
			k := e
			if !single {
				k = e % 2
			}
			a := (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(40)-20)
			b := (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(40)-20)
			if single {
				a, b = float64(float32(a)), float64(float32(b))
			}
			p := a * b
			if single {
				p = float64(float32(a) * float32(b))
			}
			ulp := math.Abs(p) * 0x1p-52
			if single {
				ulp = math.Abs(p) * 0x1p-23
			}
			c := -p + float64(r.Intn(9)-4)*ulp
			least := 0x1p-1022
			if single {
				least = 0x1p-126
			}
			switch r.Intn(12) {
			case 0: // a sum near the least normal number
				a, b = least*float64(1+r.Intn(4)), 1+float64(r.Intn(3))/4
				c = -least * float64(r.Intn(5))
			case 1: // zeros: of a factor, the addend or both
				a, c = 0, []float64{0, math.Copysign(0, -1), 1}[r.Intn(3)]
			case 2: // a sum that cancels exactly
				a, b, c = 3, 5, -15
			case 3: // infinities and NaNs
				a = []float64{math.Inf(1), math.Inf(-1), math.NaN()}[r.Intn(3)]
				b = []float64{0, 2, math.Inf(1)}[r.Intn(3)]
			case 4: // overflow
				a, b = math.MaxFloat64, 2
				if single {
					a = math.MaxFloat32
				}
			}
			for _, v := range []int{1, 9} {
				set(v, k, single, a)
			}
			set(2, k, single, b)
			for _, v := range []int{0, 3, 7, 8, 11} {
				set(v, k, single, c)
			}
			set(5, k, single, a)
			set(6, k, single, a)
		}
		compare(t, fmt.Sprintf("program %d", n), image, wtBudget)
		if t.Failed() {
			return
		}
	}
}

// TestWasmFusedCancels takes a product from itself, and from what it rounds
// to, by a fused multiply-add of a guest that has Inexact raised already.
// The first is an exact zero, which translated code finds. The second is the
// product's last bit, which rounds to zero for a small product and then
// raises Underflow: FPSR is compared after each.
func TestWasmFusedCancels(t *testing.T) {
	if !wasm.HostFeatures().FusedMulAdd {
		t.Skip("the host's relaxed multiply-adds are not fused")
	}
	run := func(name string, word uint32, set func(v int, x float64), m *wmachine, a, b, c float64) uint64 {
		m.code(wtCode, []uint32{word, 0xd4000001}) // and svc #0
		le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
		le.PutUint32(m.RAM[wtRegs+a64.RegFPSR:], fpsrIXC)
		set(0, c)
		set(1, a)
		set(2, b)
		return compare(t, name, m.RAM, wtBudget).JIT.Stats.Steps
	}
	for _, single := range []bool{false, true} {
		m := newWMachine(mmu.R | mmu.X)
		word, last, low, least := uint32(0x1f420020), 0x1p-52, -537, 0x1p-900 // fmadd d0, d1, d2, d0
		set := func(v int, x float64) { le.PutUint64(m.RAM[wtRegs+a64.RegV+16*v:], math.Float64bits(x)) }
		if single {
			word, last, low, least = 0x1f020020, 0x1p-23, -74, 0x1p-75 // fmadd s0, s1, s2, s0
			set = func(v int, x float64) { le.PutUint32(m.RAM[wtRegs+a64.RegV+16*v:], math.Float32bits(float32(x))) }
		}
		for e := low; e < 60; e += 1 + (e-low)/8 {
			x := math.Ldexp(1+last, e)
			p := x * x
			if single {
				p = float64(float32(x) * float32(x))
			}
			run(fmt.Sprintf("single %v, 2^%d, rounded", single, e), word, set, m, x, x, -p)
			y := math.Ldexp(3, e)
			if n := run(fmt.Sprintf("single %v, 2^%d, exact", single, e), word, set, m, y, y, -y*y); n != 0 && y*y >= least {
				t.Errorf("single %v, 2^%d: the interpreter ran %d instructions", single, e, n)
			}
		}
	}
}

// TestWasmRandomVector runs programs of AdvSIMD, of vectors and scalars,
// with the edges of saturation in V8 to V11.
func TestWasmRandomVector(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	total, interpreted := wtTotal, wtInterpreted
	for n := range 3000 {
		var words []uint32
		for len(words) < 30 {
			if w := anyALUWord(r); w>>25&7 == 7 && w>>24&0x5f != 0x1e && legal(w) {
				words = append(words, w)
			}
		}
		compare(t, fmt.Sprintf("program %d %08x", n, words), randomImage(r, words), wtBudget)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", wtTotal-total, wtTotal-total-(wtInterpreted-interpreted))
}

// TestWasmRandomLoops runs loops of random instructions, which the
// translator makes loops of WebAssembly: x28 counts the times round.
func TestWasmRandomLoops(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	counter := func(w uint32) bool { // whether w may write x28
		return w&31 == 28 || w&0x3a000000 == 0x28000000 && w>>10&31 == 28
	}
	for n := range 1500 {
		words := []uint32{0xd2800000 | uint32(1+r.Intn(20))<<5 | 28} // mov x28, #k
		body := 2 + r.Intn(12)
		for k := 0; k < body; k++ {
			var w uint32
			for {
				switch {
				case k < body-1 && r.Intn(8) == 0:
					w = branchWord(r)
				case r.Intn(3) == 0:
					w = memWord(r)
				default:
					w = aluWord(r)
				}
				if !counter(w) {
					break
				}
			}
			words = append(words, w)
		}
		// subs x28, x28, #1; b.ne to the first of the body
		words = append(words, 0xf1000780|28<<5|28, 0x54000001|uint32(-(body+1))&0x7ffff<<5)
		budget := uint64(wtBudget)
		if n%3 == 0 {
			budget = uint64(1 + r.Intn(40))
		}
		compare(t, fmt.Sprintf("loop %d %08x", n, words), randomImage(r, words), budget)
		if t.Failed() {
			return
		}
	}
}

// loop is a program that sums i*i for i below x0 (in x1), with a call, a
// load and a store on the way, and makes the system call.
var wtLoop = []uint32{
	0xd2800001, // mov x1, #0
	0xd2800002, // mov x2, #0
	0x910003e3, // mov x3, sp
	// loop:
	0x9b027c44, // mul x4, x2, x2
	0x94000008, // bl add
	0xf9000064, // str x4, [x3]
	0xf9400065, // ldr x5, [x3]
	0x91000442, // add x2, x2, #1
	0xeb00005f, // cmp x2, x0
	0x54ffff43, // b.cc loop
	0xd4000001, // svc #0
	0xd503201f, // nop
	// add:
	0x8b040021, // add x1, x1, x4
	0xd65f03c0, // ret
}

func TestWasmLoop(t *testing.T) {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, wtLoop)
	m.setReg(0, 1000)
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	compare(t, "loop", m.RAM, wtBudget)
	compare(t, "loop in slices", m.RAM, 97)
}

// TestWasmZeroBlock clears two pages with DC ZVA and goes on into the next,
// which is not there: its fault is at the address in the register, not where
// the block begins.
func TestWasmZeroBlock(t *testing.T) {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, []uint32{
		0xd50b7421, // again: dc zva, x1
		0x91010021, // add x1, x1, #64
		0x17fffffe, // b again
	})
	for i := range 0x2000 {
		m.RAM[m.Phys(wtData+uint64(i))] = 0xff
	}
	m.setReg(1, wtData+0x3b)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	mem := compare(t, "dc zva", m.RAM, wtBudget).Memory()
	if va := le.Uint64(mem[wtCPU+48:]); va != wtData+0x203b {
		t.Errorf("fault at %#x, want %#x", va, wtData+0x203b)
	}
	for i := range 0x2000 {
		if b := mem[m.Phys(wtData+uint64(i))]; b != 0 {
			t.Fatalf("byte %#x is %#x", i, b)
		}
	}
}

// TestWasmSelfModifying stores an instruction into its own page and runs
// it: the store goes through the interpreter, and the block is made again.
func TestWasmSelfModifying(t *testing.T) {
	m := newWMachine(mmu.R | mmu.W | mmu.X | mmu.D)
	m.code(wtCode, []uint32{
		0xd2800020, // mov x0, #1
		0xd2800003, // mov x3, #0
		// again:
		0x94000009, // bl f
		0x91000463, // add x3, x3, #1
		0xf100087f, // cmp x3, #2
		0x540000a0, // b.eq done
		0x100000a1, // adr x1, f
		0x58000122, // ldr x2, insn
		0xb9000022, // str w2, [x1]
		0x17fffff9, // b again
		// done:
		0xd4000001, // svc #0
		// f:
		0x91000400, // add x0, x0, #1
		0xd65f03c0, // ret
		0xd503201f, // nop
		0xd503201f, // nop
		0xd503201f, // nop
		0x91002800, // insn: add x0, x0, #10
	})
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	g := compare(t, "self-modifying", m.RAM, wtBudget)
	if mem := g.Memory(); le.Uint64(mem[wtRegs:]) != 12 {
		t.Errorf("x0 = %d, want 12", le.Uint64(mem[wtRegs:]))
	}
}

// TestWasmColdPatch has cold code, which the interpreter runs, store into a
// block that is translated in its own page and then call it: the block runs
// as it is after the store.
func TestWasmColdPatch(t *testing.T) {
	defer func(h uint32) { wtHot = h }(wtHot)
	wtHot = 3
	m := newWMachine(mmu.R | mmu.W | mmu.X | mmu.D)
	m.code(wtCode, []uint32{
		0xd2800000, // mov x0, #0
		0xd2800003, // mov x3, #0
		// loop:
		0x9400000a, // bl f
		0x91000463, // add x3, x3, #1
		0xf100147f, // cmp x3, #5
		0x54000040, // b.eq out
		0x17fffffc, // b loop
		// out:
		0x100000a1, // adr x1, f
		0x180000c2, // ldr w2, insn
		0xb9000022, // str w2, [x1]
		0x94000002, // bl f
		0xd4000001, // svc #0
		// f:
		0x91000400, // add x0, x0, #1
		0xd65f03c0, // ret
		// insn:
		0x91002800, // add x0, x0, #10
	})
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	g := newJSGuest(t, m.RAM)
	g.JIT.Spec = 0
	g.Run(wtBudget, a64.RegPC, a64.EvBudget)
	if x0 := le.Uint64(g.Memory()[wtRegs:]); x0 != 15 {
		t.Errorf("x0 = %d, want 15", x0)
	}
}

// TestWasmTiers runs the random programs with code translated only when
// hot, as in a browser.
func TestWasmTiers(t *testing.T) {
	defer func(h uint32) { wtHot = h }(wtHot)
	wtHot = wasm.DefaultHot
	r := rand.New(rand.NewSource(3))
	for n := range 300 {
		var words []uint32
		for k := range 40 {
			if k < 38 && r.Intn(6) == 0 {
				words = append(words, branchWord(r))
				continue
			}
			if r.Intn(3) == 0 {
				words = append(words, memWord(r))
				continue
			}
			words = append(words, aluWord(r))
		}
		compare(t, fmt.Sprintf("program %d %08x", n, words), randomImage(r, words), uint64(1+r.Intn(30)))
		if t.Failed() {
			return
		}
	}
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, wtLoop)
	m.setReg(0, 1000)
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	if g := compare(t, "loop", m.RAM, wtBudget); g.JIT.Stats.Blocks == 0 {
		t.Errorf("the loop was not translated")
	}
}

func BenchmarkWasmLoop(b *testing.B) {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, wtLoop)
	m.setReg(0, 1_000_000)
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	image := m.RAM
	b.Run("interpreter", func(b *testing.B) {
		for range b.N {
			ram := bytes.Clone(image)
			runRef(ram, wtBudget)
		}
	})
	b.Run("wasm", func(b *testing.B) {
		for range b.N {
			g := newJSGuest(b, image)
			g.Run(wtBudget, a64.RegPC, a64.EvBudget)
		}
	})
}

// TestWasmFlush has the kernel put other code in a page that ran, as an
// exec does, and flush it: the next run has the new code.
func TestWasmFlush(t *testing.T) {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, []uint32{
		0xd2800540, // mov x0, #42
		0xd4000001, // svc #0
	})
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	g := newJSGuest(t, m.RAM)
	reg0 := func() uint64 {
		var b [8]byte
		js.CopyBytesToGo(b[:], g.View.Call("subarray", wtRegs, wtRegs+8))
		return le.Uint64(b[:])
	}
	for round, want := range []uint64{42, 42, 42, 7, 7} {
		switch round {
		case 2:
			// A flush that changes nothing: the runtime finds the page
			// good by its hash, without the JIT.
			g.JIT.Flush(wtCode, wtCode+0x1000)
		}
		if round == 3 {
			// The kernel writes the page and flushes it.
			var b [4]byte
			le.PutUint32(b[:], 0xd28000e0) // mov x0, #7
			at := m.Phys(wtCode)
			js.CopyBytesToJS(g.View.Call("subarray", at, at+4), b[:])
			g.JIT.Flush(wtCode, wtCode+0x1000)
		}
		var pc [8]byte
		le.PutUint64(pc[:], wtCode)
		js.CopyBytesToJS(g.View.Call("subarray", wtRegs+a64.RegPC, wtRegs+a64.RegPC+8), pc[:])
		g.Put(wtCPU+a64.CPUBudget, wtBudget)
		if ev := g.CPURun(); ev != a64.EvSyscall {
			t.Fatalf("round %d: event %d", round, ev)
		}
		if got := reg0(); got != want {
			t.Errorf("round %d: x0 = %d, want %d", round, got, want)
		}
	}
	if g.JIT.Stats.Changed != 1 {
		t.Errorf("%d pages found changed, want 1", g.JIT.Stats.Changed)
	}
	if g.JIT.Stats.Compares != 1 {
		t.Errorf("the JIT compared the page %d times, want 1 (after it changed)", g.JIT.Stats.Compares)
	}
}

// TestWasmExclusive counts to ten with an exclusive load and store, with
// an instruction that the interpreter runs between them: the monitor goes
// from translated code to the interpreter and back.
func TestWasmExclusive(t *testing.T) {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, []uint32{
		0xd2800144, // mov x4, #10
		0x885ffc22, // again: ldaxr w2, [x1]
		0x11000442, // add w2, w2, #1
		0x1ac640a5, // crc32b w5, w5, w6
		0x8803fc22, // stlxr w3, w2, [x1]
		0x35ffff83, // cbnz w3, again
		0xf1000484, // subs x4, x4, #1
		0x54ffff41, // b.ne again
		0xd4000001, // svc #0
	})
	m.setReg(1, wtData+0x800)
	m.setReg(31, wtStack+0x800)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	g := compare(t, "exclusive", m.RAM, wtBudget)
	if v := le.Uint32(g.Memory()[m.Phys(wtData+0x800):]); v != 10 {
		t.Errorf("counted to %d, want 10", v)
	}
}

// Branches to tagged addresses, and loads, stores and exclusives through
// tagged pointers, reach the addresses without their tags, as Linux sets
// TCR_EL1.TBI0: the blocks leave them to the interpreter.
func TestWasmTagged(t *testing.T) {
	for name, tc := range map[string]struct {
		code  []uint32
		check func(regs func(int) uint64) string
	}{
		"branch": {[]uint32{
			0xd2e20001, // mov x1, #1<<60
			0x10000129, // adr x9, f
			0xaa010129, // orr x9, x9, x1
			0xd63f0120, // blr x9
			0xd2ffe002, // mov x2, #0xff<<56
			0x1000008a, // adr x10, g
			0xaa02014a, // orr x10, x10, x2
			0xd61f0140, // br x10
			0xd4200020, // brk #1
			0xd4000001, // g: svc #0
			0xaa0103de, // f: orr x30, x30, x1
			0xd2800540, // mov x0, #42
			0xd65f03c0, // ret
		}, func(x func(int) uint64) string {
			if x(0) != 42 || x(30) != wtCode+0x10|1<<60 {
				return fmt.Sprintf("x0 = %d, x30 = %#x", x(0), x(30))
			}
			return ""
		}},
		"data": {[]uint32{
			0xd2e20001, // mov x1, #1<<60
			0x910003e2, // mov x2, sp
			0xaa010042, // orr x2, x2, x1
			0xd2e0400a, // mov x10, #2<<56
			0x910003eb, // mov x11, sp
			0xaa0b014a, // orr x10, x10, x11
			0xd2824683, // mov x3, #0x1234
			0xf9000443, // str x3, [x2, #8]
			0xf9400440, // ldr x0, [x2, #8]
			0xa9010c43, // stp x3, x3, [x2, #16]
			0xa9411544, // ldp x4, x5, [x10, #16]
			0x885f7c46, // ldxr w6, [x2]
			0x88077c43, // stxr w7, w3, [x2]
			0xc85f7c48, // ldxr x8, [x2]
			0xc8097d40, // stxr w9, x0, [x10]
			0xd4000001, // svc #0
		}, func(x func(int) uint64) string {
			if x(0) != 0x1234 || x(5) != 0x1234 || x(8) != 0x1234 || x(7) != 0 || x(9) != 0 {
				return fmt.Sprintf("x0 = %#x, x5 = %#x, x8 = %#x, w7 = %d, w9 = %d", x(0), x(5), x(8), x(7), x(9))
			}
			return ""
		}},
	} {
		m := newWMachine(mmu.R | mmu.X)
		m.code(wtCode, tc.code)
		m.setReg(31, wtStack+0x800)
		le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
		g := compare(t, name, m.RAM, wtBudget)
		mem := g.Memory()
		if d := tc.check(func(r int) uint64 { return le.Uint64(mem[wtRegs+regOff(r):]) }); d != "" {
			t.Errorf("%s: %s", name, d)
		}
	}
}

// wtTight sums the numbers below x0 in a loop of four instructions.
var wtTight = []uint32{
	0xd2800001, // mov x1, #0
	0xd2800002, // mov x2, #0
	0x8b020021, // loop: add x1, x1, x2
	0x91000442, // add x2, x2, #1
	0xeb00005f, // cmp x2, x0
	0x54ffffa3, // b.lo loop
	0xd4000001, // svc #0
}

func BenchmarkWasmTightLoop(b *testing.B) {
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, wtTight)
	m.setReg(0, 10_000_000)
	le.PutUint64(m.RAM[wtRegs+a64.RegPC:], wtCode)
	b.Run("blocks", func(b *testing.B) {
		optLoops = false
		defer func() { optLoops = true }()
		for range b.N {
			newJSGuest(b, m.RAM).Run(wtBudget, a64.RegPC, a64.EvBudget)
		}
	})
	b.Run("loops", func(b *testing.B) {
		for range b.N {
			g := newJSGuest(b, m.RAM)
			g.Run(wtBudget, a64.RegPC, a64.EvBudget)
			if v := g.Memory(); le.Uint64(v[wtRegs+8:]) != 49999995000000 {
				b.Fatalf("x1 = %d", le.Uint64(v[wtRegs+8:]))
			}
		}
	})
}

// BenchmarkWasmFloat runs a loop of eight scalar additions and
// multiplications of doubles, which keep their numbers normal and raise
// Inexact, as most programs' arithmetic does.
func BenchmarkWasmFloat(b *testing.B) {
	loop := []uint32{
		0x1e612800, // fadd d0, d0, d1
		0x1e630842, // fmul d2, d2, d3
		0x1e652884, // fadd d4, d4, d5
		0x1e6708c6, // fmul d6, d6, d7
		0x1e612800, 0x1e630842, 0x1e652884, 0x1e6708c6,
		0xf1000400, // subs x0, x0, #1
		0x54fffee1, // b.ne to the start
	}
	m := newWMachine(mmu.R | mmu.X)
	m.code(wtCode, append(loop, 0xd4000001))
	for v, x := range []float64{1, 0x1p-40, 1, 1 + 0x1p-30, 3, 0x1p-41, 1, 1 - 0x1p-31} {
		le.PutUint64(m.RAM[wtRegs+a64.RegV+16*v:], math.Float64bits(x))
	}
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
	b.ResetTimer()
	for range b.N {
		run()
	}
	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*rounds), "ns/loop")
}

// TestWasmValidAnyWord has WebAssembly validate what the translator makes
// of random words, at every offset of a page.
func TestWasmValidAnyWord(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	page := make([]byte, 4096)
	module := js.Global().Get("WebAssembly").Get("Module")
	for round := range 4 {
		for i := range 1024 {
			w := r.Uint32()
			if round%2 == 1 {
				w = aluWord(r) // instructions that are allocated, mostly
			}
			le.PutUint32(page[4*i:], w)
		}
		var funcs []wasm.Func
		for off := uint64(0); off < 4096; off += 4 {
			if f, n, _ := translate(page, off, a64.SupportedISA, 0, wtFeatures); n > 0 {
				funcs = append(funcs, f)
			}
			if len(funcs) == 64 || off == 4092 && len(funcs) > 0 {
				b := wasm.BlockModule(funcs, 4)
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
