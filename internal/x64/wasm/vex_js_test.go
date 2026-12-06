//go:build js

package wasm

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"strconv"
	"testing"

	"github.com/adrianliechti/roomette/internal/wasm/wasmtest"
)

// The VEX instructions of the random programs: AVX and AVX2 on the lanes
// of SSE, FMA, and those of their own, of registers and of memory.

// Kinds of the VEX instructions that vexInst encodes.
const (
	vNDS       = iota // V, H, W: reg, vvvv, rm
	vNDSI             // and a constant
	v2                // V, W
	v2I               // and a constant
	vS                // scalar V, H, W, of 128 bits
	vSI               // and a constant
	vShift            // a shift by a constant: vvvv, rm (a register), /n
	vIs4              // V, H, W, and a register in the constant's top bits
	v128              // V, W of 128 bits
	vYmm              // V, W of 256 bits
	vYmmI             // and a constant
	vNDSYmmI          // V, H, W of 256 bits and a constant
	vExtract          // W (rm), V (reg) of 256 bits, and a constant
	vMask             // a general register, and an XMM or YMM register
	vRegOnly          // V, H, W, with W a register
	vMemOnly          // V, W of 256 bits, W memory
	vSIAll            // V, H, W of 128 bits, and any constant
	vFromGPR          // V, H, E: E a general register or memory
	vFromGPRI         // and a constant
	vToGPR            // G, W: G a general register
	vToGPRI           // G, U, I: of registers alone
	vToE              // E, V, I: E a general register or memory
	vStore            // M, V of 128 bits
	vMemL             // V, M or M, V, of either size
	vNDSYmm           // V, H, W of 256 bits
	vHalf             // V, H, M; or V, H, U if there is a register form
	vHalfStore        // W, V, I of either size: VCVTPS2PH
)

// A vexOp is an instruction to encode: its map (1: 0F, 2: 0F38, 3: 0F3A),
// prefix (0, 1: 66, 2: F3, 3: F2), W (0, 1, or 2 for either), opcode and
// kind; ext is the /n of a shift.
type vexOp struct {
	m, pp, w, op byte
	kind         int
	ext          byte
}

var vexOps = func() []vexOp {
	var ops []vexOp
	add := func(m, pp, w byte, kind int, codes ...byte) {
		for _, op := range codes {
			ops = append(ops, vexOp{m: m, pp: pp, w: w, op: op, kind: kind})
		}
	}
	// Integers on the lanes of SSE.
	add(1, 1, 2, vNDS, 0xfc, 0xfd, 0xfe, 0xd4, 0xf8, 0xf9, 0xfa, 0xfb, 0xec, 0xed, 0xdc, 0xdd, 0xe8, 0xe9, 0xd8, 0xd9,
		0xd5, 0xe5, 0xe4, 0xf4, 0xf5, 0xf6, 0xe0, 0xe3, 0xda, 0xde, 0xea, 0xee, 0x74, 0x75, 0x76, 0x64, 0x65, 0x66,
		0xdb, 0xdf, 0xeb, 0xef, 0x60, 0x61, 0x62, 0x6c, 0x68, 0x69, 0x6a, 0x6d, 0x63, 0x6b, 0x67,
		0xd1, 0xd2, 0xd3, 0xe1, 0xe2, 0xf1, 0xf2, 0xf3)
	for _, pp := range []byte{1, 2, 3} {
		add(1, pp, 2, v2I, 0x70)
	}
	for _, s := range []struct{ op, ext byte }{{0x71, 2}, {0x71, 4}, {0x71, 6}, {0x72, 2}, {0x72, 4}, {0x72, 6},
		{0x73, 2}, {0x73, 3}, {0x73, 6}, {0x73, 7}} {
		ops = append(ops, vexOp{m: 1, pp: 1, w: 2, op: s.op, kind: vShift, ext: s.ext})
	}
	add(2, 1, 0, vNDS, 0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b,
		0x38, 0x39, 0x3a, 0x3b, 0x3c, 0x3d, 0x3e, 0x3f, 0x28, 0x40, 0x29, 0x37, 0x2b)
	add(2, 1, 0, v2, 0x1c, 0x1d, 0x1e)
	add(2, 1, 0, v128, 0x41)
	add(3, 1, 0, vNDSI, 0x0f, 0x0e, 0x42, 0x0c, 0x0d)
	add(3, 1, 0, v2I, 0x08, 0x09)
	add(3, 1, 0, vSI, 0x0a, 0x0b)
	add(3, 1, 0, vIs4, 0x4c, 0x4a, 0x4b)
	// Floating point on the lanes of SSE.
	for _, pp := range []byte{0, 1} {
		add(1, pp, 2, vNDS, 0x58, 0x59, 0x5c, 0x5e, 0x5d, 0x5f, 0x54, 0x55, 0x56, 0x57, 0x14, 0x15)
		add(1, pp, 2, v2, 0x51, 0x5b)
		add(1, pp, 2, vNDSI, 0xc6)
		add(1, pp, 2, v128, 0x2e, 0x2f)
	}
	for _, pp := range []byte{2, 3} {
		add(1, pp, 2, vS, 0x58, 0x59, 0x5c, 0x5e, 0x5d, 0x5f, 0x51, 0x5a)
	}
	for _, pp := range []byte{1, 3} {
		add(1, pp, 2, vNDS, 0x7c, 0x7d, 0xd0)
	}
	add(1, 2, 2, v2, 0x5b, 0x12, 0x16)
	add(1, 3, 2, v2, 0x12)
	add(1, 0, 2, v2, 0x52, 0x53)
	add(1, 2, 2, vS, 0x52, 0x53)
	// FMA.
	add(2, 1, 2, vNDS, 0x96, 0x97, 0x98, 0x9a, 0x9c, 0x9e, 0xa6, 0xa7, 0xa8, 0xaa, 0xac, 0xae, 0xb6, 0xb7, 0xb8, 0xba, 0xbc, 0xbe)
	add(2, 1, 2, vS, 0x99, 0x9b, 0x9d, 0x9f, 0xa9, 0xab, 0xad, 0xaf, 0xb9, 0xbb, 0xbd, 0xbf)
	// Their own.
	add(1, 2, 2, vS, 0x10, 0x11) // VMOVSS
	add(1, 3, 2, vS, 0x10, 0x11) // VMOVSD
	add(1, 2, 2, v128, 0x7e)     // VMOVQ xmm, xmm/m64
	add(2, 1, 0, v2, 0x78, 0x79, 0x58, 0x59, 0x18, 0x17)
	add(2, 1, 0, vYmm, 0x19)
	add(2, 1, 0, vMemOnly, 0x1a, 0x5a)
	add(3, 1, 0, vNDSYmmI, 0x18, 0x38, 0x06, 0x46)
	add(3, 1, 0, vExtract, 0x19, 0x39)
	add(3, 1, 1, vYmmI, 0x00, 0x01)
	add(3, 1, 0, vNDSI, 0x02)
	add(1, 1, 2, vMask, 0xd7, 0x50)
	add(1, 0, 2, vMask, 0x50)
	// Comparisons, dot products and conversions.
	add(1, 0, 2, vNDSI, 0xc2)
	add(1, 1, 2, vNDSI, 0xc2)
	add(1, 2, 2, vSIAll, 0xc2)
	add(1, 3, 2, vSIAll, 0xc2)
	add(3, 1, 0, vNDSI, 0x40)
	add(3, 1, 0, vSIAll, 0x41)
	add(1, 0, 2, v2, 0x5a)
	add(1, 1, 2, v2, 0x5a, 0xe6)
	add(1, 2, 2, v2, 0xe6)
	add(1, 3, 2, v2, 0xe6)
	add(1, 2, 2, vFromGPR, 0x2a)
	add(1, 3, 2, vFromGPR, 0x2a)
	add(1, 2, 2, vToGPR, 0x2c, 0x2d)
	add(1, 3, 2, vToGPR, 0x2c, 0x2d)
	// Elements in and out.
	add(3, 1, 2, vToE, 0x14, 0x15, 0x16, 0x17)
	add(1, 1, 0, vToGPRI, 0xc5)
	add(3, 1, 2, vFromGPRI, 0x20, 0x22)
	add(1, 1, 0, vFromGPRI, 0xc4)
	add(3, 1, 0, vSIAll, 0x21)
	// Halves, widenings, permutes, shifts by a count each, tests.
	add(1, 0, 2, vHalf, 0x12, 0x16)
	add(1, 1, 2, vHalf, 0x12, 0x16)
	add(1, 0, 2, vStore, 0x13, 0x17)
	add(1, 1, 2, vStore, 0x13, 0x17)
	add(2, 1, 0, v2, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35, 0x0e, 0x0f)
	add(3, 1, 0, v2I, 0x04, 0x05)
	add(2, 1, 0, vNDS, 0x0c, 0x0d, 0x47, 0x45, 0x46)
	add(2, 1, 1, vNDS, 0x47, 0x45)
	add(2, 1, 0, vNDSYmm, 0x36, 0x16)
	// F16C: VCVTPH2PS, VCVTPS2PH.
	add(2, 1, 0, v2, 0x13)
	add(3, 1, 0, vHalfStore, 0x1d)
	// Non-temporal moves and VLDDQU.
	add(1, 0, 2, vMemL, 0x2b)
	add(1, 1, 2, vMemL, 0x2b, 0xe7)
	add(2, 1, 0, vMemL, 0x2a)
	add(1, 3, 2, vMemL, 0xf0)
	return ops
}()

// vex emits a VEX instruction: its prefix, opcode, a ModRM of register
// reg and r/m register rm or memory, and the constant if it has one.
func (a *xasm) vex(o vexOp, l, w, reg, vvvv, rm int, mem bool, imm ...byte) {
	r := a.r
	index := mem && r.Intn(3) == 0
	rx, bx := byte(reg>>3), byte(rm>>3)
	xx := byte(0)
	if mem {
		bx = 0
		if index {
			xx = 1 // r12
		}
	}
	b2 := byte(w)<<7 | byte(^vvvv&15)<<3 | byte(l)<<2 | o.pp
	if o.m == 1 && xx == 0 && bx == 0 && w == 0 && r.Intn(2) == 0 {
		a.b = append(a.b, 0xc5, (rx^1)<<7|b2&0x7f)
	} else {
		a.b = append(a.b, 0xc4, (rx^1)<<7|(xx^1)<<6|(bx^1)<<5|o.m, b2)
	}
	a.b = append(a.b, o.op)
	switch {
	case !mem:
		a.b = append(a.b, 0xc0|byte(reg&7)<<3|byte(rm&7))
	case index:
		a.b = append(a.b, 0x44|byte(reg&7)<<3, byte(r.Intn(4))<<6|4<<3|3, byte(r.Intn(256)))
	default:
		a.b = append(a.b, 0x43|byte(reg&7)<<3, byte(r.Intn(256)))
	}
	a.b = append(a.b, imm...)
}

// vexInst emits a random VEX instruction, of memory if mem.
func (a *xasm) vexInst(mem bool) {
	r := a.r
	if !mem && r.Intn(40) == 0 {
		a.b = append(a.b, 0xc5, 0xfc, 0x77) // VZEROALL
		return
	}
	o := vexOps[r.Intn(len(vexOps))]
	for mem && (o.kind == vShift || o.kind == vMask || o.kind == vToGPRI) ||
		!mem && (o.kind == vMemOnly || o.kind == vStore || o.kind == vMemL || o.kind == vHalf && o.pp == 1) {
		o = vexOps[r.Intn(len(vexOps))]
	}
	l := r.Intn(2)
	w := int(o.w)
	if w == 2 {
		w = r.Intn(2)
	}
	// Mostly XMM0 to XMM7, which have numbers of floating point.
	x := func() int {
		if r.Intn(4) == 0 {
			return r.Intn(16)
		}
		return r.Intn(8)
	}
	imm := byte(r.Intn(256))
	switch o.kind {
	case vNDS:
		a.vex(o, l, w, x(), x(), x(), mem)
	case vNDSI:
		a.vex(o, l, w, x(), x(), x(), mem, imm)
	case v2:
		a.vex(o, l, w, x(), 0, x(), mem)
	case v2I:
		if o.m == 3 && o.op <= 0x09 { // ROUNDPS, ROUNDPD: no precision exception, or with it
			imm &= 0x0f
		}
		a.vex(o, l, w, x(), 0, x(), mem, imm)
	case vS:
		if o.op == 0x10 || o.op == 0x11 {
			// VMOVSS, VMOVSD: of two registers, or of memory alone.
			if mem {
				a.vex(o, 0, w, x(), 0, 0, true)
				return
			}
		}
		a.vex(o, 0, w, x(), x(), x(), mem)
	case vSI:
		a.vex(o, 0, w, x(), x(), x(), mem, imm&0x0f)
	case vShift:
		a.vex(o, l, w, int(o.ext), x(), x(), false, byte(r.Intn(70)))
	case vIs4:
		a.vex(o, l, 0, x(), x(), x(), mem, byte(x())<<4)
	case v128:
		a.vex(o, 0, w, x(), 0, x(), mem)
	case vYmm:
		a.vex(o, 1, w, x(), 0, x(), mem)
	case vMemOnly:
		a.vex(o, 1, w, x(), 0, 0, true)
	case vYmmI:
		a.vex(o, 1, 1, x(), 0, x(), mem, imm)
	case vNDSYmmI:
		a.vex(o, 1, w, x(), x(), x(), mem, imm)
	case vExtract:
		a.vex(o, 1, w, x(), 0, x(), mem, imm)
	case vMask:
		a.vex(o, l, 0, a.dst(), 0, x(), false)
	case vSIAll:
		a.vex(o, 0, w, x(), x(), x(), mem, imm)
	case vFromGPR:
		a.vex(o, 0, w, x(), x(), a.any(), mem)
	case vFromGPRI:
		a.vex(o, 0, w, x(), x(), a.any(), mem, imm)
	case vToGPR:
		a.vex(o, 0, w, a.dst(), 0, x(), mem)
	case vToGPRI:
		a.vex(o, 0, w, a.dst(), 0, x(), false, imm)
	case vToE:
		a.vex(o, 0, w, x(), 0, a.dst(), mem, imm)
	case vStore, vHalf:
		a.vex(o, 0, w, x(), x(), x(), mem)
	case vMemL:
		a.vex(o, l, w, x(), 0, 0, true)
		if r.Intn(2) == 0 {
			a.b[len(a.b)-1] &^= 0x1f // aligned, mostly
		}
	case vNDSYmm:
		a.vex(o, 1, w, x(), x(), x(), mem)
	case vHalfStore:
		a.vex(o, l, 0, x(), 0, x(), mem, imm&7)
	}
}

// vexGeneral emits VMOVD and VMOVQ between general and XMM registers or
// memory.
func (a *xasm) vexGeneral(mem bool) {
	r := a.r
	o := vexOp{m: 1, pp: 1, op: []byte{0x6e, 0x7e, 0xd6}[r.Intn(3)]}
	w := r.Intn(2)
	if o.op == 0xd6 {
		w = 0
		a.vex(o, 0, w, r.Intn(16), 0, r.Intn(16), mem)
		return
	}
	a.vex(o, 0, w, r.Intn(16), 0, a.dst(), mem)
}

// vexImage is a random image whose YMM registers' upper halves have
// numbers of floating point too.
func vexImage(r *rand.Rand, code []byte) []byte {
	ram := xRandomImage(r, code)
	for k := range 8 {
		single := r.Intn(2) == 0
		for e := 4; e < 8; e++ {
			at := xtRegs + ymmOff(k) + 4*uint32(e)
			f := xtFloats[r.Intn(len(xtFloats))]
			if r.Intn(3) == 0 {
				f = (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(60)-30)
			}
			switch {
			case single:
				le.PutUint32(ram[at:], math.Float32bits(float32(f)))
			case e%2 == 0:
				le.PutUint64(ram[at:], math.Float64bits(f))
			}
		}
	}
	// Numbers in memory as well, now and then.
	if r.Intn(2) == 0 {
		m := &xmachine{&wasmtest.Machine{RAM: ram}}
		for at := uint64(0); at < 0x2000; at += 8 {
			p := m.Phys(xtData + at)
			f := xtFloats[r.Intn(len(xtFloats))]
			if r.Intn(3) == 0 {
				f = (2*r.Float64() - 1) * math.Ldexp(1, r.Intn(60)-30)
			}
			if r.Intn(2) == 0 {
				le.PutUint32(ram[p:], math.Float32bits(float32(f)))
				le.PutUint32(ram[p+4:], math.Float32bits(float32(xtFloats[r.Intn(len(xtFloats))])))
			} else {
				le.PutUint64(ram[p:], math.Float64bits(f))
			}
		}
	}
	return ram
}

// TestWasmRandomVEX runs programs of AVX, AVX2 and FMA.
func TestWasmRandomVEX(t *testing.T) {
	seed := int64(7)
	if v, err := strconv.ParseInt(os.Getenv("WT_SEED"), 10, 64); err == nil {
		seed = v
	}
	r := rand.New(rand.NewSource(seed))
	total, interpreted := xtTotal, xtInterpreted
	for n := range 3000 {
		a := &xasm{r: r}
		for range 20 {
			switch k := r.Intn(10); {
			case k < 6:
				a.vexInst(false)
			case k < 9:
				a.vexInst(true)
			default:
				a.vexGeneral(r.Intn(2) == 0)
			}
		}
		xcompare(t, fmt.Sprintf("program %d % x", n, a.b), vexImage(r, a.b), 1<<20)
		if t.Failed() {
			return
		}
	}
	t.Logf("%d instructions, %d of them translated", xtTotal-total, xtTotal-total-(xtInterpreted-interpreted))
}
