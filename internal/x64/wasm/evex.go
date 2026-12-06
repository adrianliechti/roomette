package wasm

import (
	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// AVX-512 for the translator to WebAssembly: the EVEX instructions, as the
// interpreter's avx512.go runs them, and the VEX instructions of the
// opmask registers (kmask.go).
//
// A vector of up to 512 bits is four v128 locals, one for each 128-bit
// quarter, of which most instructions compute each as an instruction of
// SSE does a lane of a VEX one (vex.go). The opmask registers are the
// block's registers from xrK on, i64 locals as the general registers are.
// The elements that an opmask selects are a mask of v128 for each
// quarter, made from it, which merges what the instruction computed into
// the destination or zeros the rest; floating point computes those
// elements alone, so that the others raise nothing.
//
// Memory of which an opmask selects some elements is read where all of it
// may be read (w.Peek), and written by reading it and writing it back
// where all of it may be written (w.Modify), which the browser's one
// processor may do: where it may not, the interpreter, which accesses the
// selected elements alone, runs the instruction, and faults or not as the
// processor does.

// xrK is the block's register of opmask register K0.
const xrK = 16

// An xevex is what the translator has of the EVEX instruction being
// translated: its form, and the elements that its opmask selects.
type xevex struct {
	f x64.EVEXForm
	// masked says that an opmask selects the elements, which act, an i64
	// local, has a bit for each of; partial, that it selects of memory too.
	masked, partial bool
	act             uint32
	zero            uint32 // 1 + a v128 local of zeros, 0 for none yet
}

// A zvec is a vector of up to 64 bytes: the v128 locals of its quarters.
type zvec [4]uint32

// evexOps are the translators of the EVEX instructions, by op.
var evexOps = map[x.Op]func(*xwtr) bool{}

func init() {
	for op := range x64.VEXSSE {
		evexOps[op] = (*xwtr).evexSSE
	}
	for op := range x64.FMAShapes {
		evexOps[op] = (*xwtr).evexFMA
	}
	for _, op := range []x.Op{
		x.VMOVAPS, x.VMOVAPD, x.VMOVDQA32, x.VMOVDQA64, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQ, x.VMOVNTDQA,
		x.VMOVUPS, x.VMOVUPD, x.VMOVDQU8, x.VMOVDQU16, x.VMOVDQU32, x.VMOVDQU64,
	} {
		evexOps[op] = (*xwtr).evexMove
	}
	for _, op := range []x.Op{
		x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ, x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ,
		x.VPCMPEQB, x.VPCMPEQW, x.VPCMPEQD, x.VPCMPEQQ, x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ,
		x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ, x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ,
	} {
		evexOps[op] = (*xwtr).evexCompare
	}
	for _, op := range []x.Op{x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD} {
		evexOps[op] = (*xwtr).evexCompareFP
	}
	for _, op := range []x.Op{
		x.VPANDD, x.VPANDQ, x.VPANDND, x.VPANDNQ, x.VPORD, x.VPORQ, x.VPXORD, x.VPXORQ, x.VPTERNLOGD, x.VPTERNLOGQ,
		x.VPABSQ, x.VPMINSQ, x.VPMINUQ, x.VPMAXSQ, x.VPMAXUQ, x.VPMULLQ, x.VPROLD, x.VPROLQ, x.VPRORD, x.VPRORQ,
		x.VPSRAQ, x.VPBLENDMB, x.VPBLENDMW, x.VPBLENDMD, x.VPBLENDMQ, x.VBLENDMPS, x.VBLENDMPD,
	} {
		evexOps[op] = (*xwtr).evexInteger
	}
	for _, op := range []x.Op{
		x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ, x.VBROADCASTSS, x.VBROADCASTSD,
		x.VBROADCASTF32X2, x.VBROADCASTI32X2, x.VBROADCASTF32X4, x.VBROADCASTI32X4, x.VBROADCASTF64X2,
		x.VBROADCASTI64X2, x.VBROADCASTF32X8, x.VBROADCASTI32X8, x.VBROADCASTF64X4, x.VBROADCASTI64X4,
		x.VINSERTF32X4, x.VINSERTI32X4, x.VINSERTF64X2, x.VINSERTI64X2, x.VINSERTF32X8, x.VINSERTI32X8,
		x.VINSERTF64X4, x.VINSERTI64X4, x.VEXTRACTF32X4, x.VEXTRACTI32X4, x.VEXTRACTF64X2, x.VEXTRACTI64X2,
		x.VEXTRACTF32X8, x.VEXTRACTI32X8, x.VEXTRACTF64X4, x.VEXTRACTI64X4,
		x.VALIGND, x.VALIGNQ, x.VSHUFF32X4, x.VSHUFF64X2, x.VSHUFI32X4, x.VSHUFI64X2,
		x.VPERMD, x.VPERMPS, x.VPERMQ, x.VPERMPD, x.VPERMW, x.VPERMI2W, x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS,
		x.VPERMI2PD, x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD,
		x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
		x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ,
		x.VPMOVM2B, x.VPMOVM2W, x.VPMOVM2D, x.VPMOVM2Q, x.VPMOVB2M, x.VPMOVW2M, x.VPMOVD2M, x.VPMOVQ2M,
		x.VMOVSS, x.VMOVSD,
	} {
		evexOps[op] = (*xwtr).evexMoveAcross
	}
	evexOps[x.VCVTUSI2SS] = (*xwtr).evexUnsigned
	evexOps[x.VCVTUSI2SD] = (*xwtr).evexUnsigned
	// Of their own, which compute as the VEX ones do without an opmask.
	for _, op := range []x.Op{
		x.VMOVD, x.VMOVQ, x.VMOVLPS, x.VMOVLPD, x.VMOVHPS, x.VMOVHPD, x.VMOVHLPS, x.VMOVLHPS,
		x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS, x.VPINSRB, x.VPINSRW, x.VPINSRD, x.VPINSRQ,
		x.VINSERTPS, x.VCVTSI2SS, x.VCVTSI2SD, x.VCVTSS2SI, x.VCVTSD2SI, x.VCVTTSS2SI, x.VCVTTSD2SI,
		x.VCVTPS2PD, x.VCVTDQ2PD, x.VCVTPD2PS, x.VCVTPD2DQ, x.VCVTTPD2DQ, x.VCVTPH2PS, x.VCVTPS2PH,
		x.VPERMILPS, x.VPERMILPD, x.VPSLLVD, x.VPSLLVQ, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVD,
	} {
		evexOps[op] = (*xwtr).evexAsVEX
	}
}

// evex translates an EVEX instruction that it takes, which the guest may
// run only if it offers the instruction's extension of AVX-512 and XCR0
// enables the state: otherwise the interpreter says. One whose EVEX.b
// suppresses exceptions or rounds is the interpreter's.
func (t *xwtr) evex() bool {
	c := &t.C
	i := &t.inst
	h := evexOps[i.Op]
	if t.cpu == nil || h == nil || i.SAE || !t.cpu.EVEXOffered(i) {
		return false
	}
	t.avx512State()
	f := x64.EVEXFormOf(i)
	t.evs = xevex{f: f, masked: f.Mask != 0 && f.Elem != 0}
	ev := &t.evs
	ev.partial = ev.masked && !f.Whole
	if ev.masked {
		ev.act = t.Tmp(w.I64)
		t.Get(xrK + f.Mask)
		if f.Elements < 64 {
			c.I64Const(int64(1)<<f.Elements - 1)
			c.Op(w.I64And)
		}
		c.LocalSet(ev.act)
	}
	t.ev = ev
	ok := h(t)
	t.ev = nil
	return ok
}

// avx512State leaves the block for the interpreter unless XCR0 enables
// the state of AVX-512 with that of SSE and AVX: once in a block, of
// whose code it runs first, since the guest does not change XCR0.
func (t *xwtr) avx512State() {
	if t.k512 {
		return
	}
	c := &t.C
	c.LocalGet(xlRegs)
	c.Mem(w.I64Load, 0, 3, xrXCR0)
	c.I64Const(0xe6)
	c.Op(w.I64And)
	c.I64Const(0xe6)
	c.Op(w.I64Ne)
	t.bail()
	t.k512 = true
}

// zeroQ is a v128 local of zeros, the same for all of the instruction.
func (t *xwtr) zeroQ() uint32 {
	ev := t.ev
	if ev.zero == 0 {
		ev.zero = 1 + t.v128Local(func() { t.C.V128Const([16]byte{}) })
	}
	return ev.zero - 1
}

// vecOp emits a SIMD instruction of memory, op, at offset off of the
// address on the stack.
func (t *xwtr) vecOp(op byte, off uint32) {
	t.C.Op(0xfd)
	t.C.Mem(op, 0, 0, off)
}

// SIMD instructions that the translator emits by number.
const (
	vLoad32Splat = 0x09
	vLoad64Splat = 0x0a
	vLoad32Zero  = 0x5c
	vLoad64Zero  = 0x5d
	vI8x16Splat  = 0x0f
	vI16x8Splat  = 0x10
	vI32x4Splat  = 0x11
	vI8x16Add    = 0x6e
	vI8x16Sub    = 0x71
)

// vBitmask is the bitmask of v128 by the bytes of its lanes, and vNe
// their comparisons for inequality.
var (
	vBitmask = map[int]uint32{1: 0x64, 2: 0x84, 4: 0xa4, 8: 0xc4}
	vNe      = map[int]uint32{1: 0x24, 2: 0x2e, 4: 0x38, 8: 0xd7}
	vSize    = map[int]int{1: 0, 2: 1, 4: 2, 8: 3}
	vSplat   = map[int]uint32{1: vI8x16Splat, 2: vI16x8Splat, 4: vI32x4Splat, 8: w.I64x2Splat}
)

// zread prepares operand a to be read, in the v128 locals of its quarters:
// a vector register's, zeros above it, or the memory's that the
// instruction says how much of, zeros after it, of which EVEX.b may
// broadcast one element; and it returns how many bytes it has.
func (t *xwtr) zread(a x.Arg) (v zvec, size int, ok bool) {
	c := &t.C
	i := &t.inst
	ev := t.ev
	if n, size, isV := x64.VectorReg(a); isV {
		for q := range 4 {
			if q >= size/16 {
				v[q] = t.zeroQ()
				continue
			}
			off := ymmOff(n) + 16*uint32(q)
			v[q] = t.v128Local(func() { c.LocalGet(xlRegs); c.V128Load(0, off) })
		}
		return v, size, true
	}
	m, isMem := a.(x.Mem)
	if !isMem {
		return v, 0, false
	}
	access := w.Load
	if ev.partial {
		access = w.Peek
	}
	n := i.MemBytes
	if i.Broadcast {
		if n != 4 && n != 8 {
			return v, 0, false
		}
		h, ok := t.vmem(m, n, access, false)
		if !ok {
			return v, 0, false
		}
		l := t.v128Local(func() {
			c.LocalGet(h)
			t.vecOp(map[int]byte{4: vLoad32Splat, 8: vLoad64Splat}[n], 0)
		})
		return zvec{l, l, l, l}, ev.f.MemBytes, true
	}
	if n != 1 && n != 2 && n != 4 && n != 8 && n != 16 && n != 32 && n != 64 {
		return v, 0, false
	}
	h, ok := t.vmem(m, n, access, ev.f.Aligned)
	if !ok {
		return v, 0, false
	}
	for q := range 4 {
		off := 16 * uint32(q)
		switch {
		case n >= 16*(q+1):
			v[q] = t.v128Local(func() { c.LocalGet(h); c.V128Load(0, off) })
		case q > 0:
			v[q] = t.zeroQ()
		case n == 8 || n == 4:
			v[q] = t.v128Local(func() {
				c.LocalGet(h)
				t.vecOp(map[int]byte{4: vLoad32Zero, 8: vLoad64Zero}[n], 0)
			})
		default:
			v[q] = t.v128Local(func() {
				c.V128Const([16]byte{})
				c.LocalGet(h)
				if n == 1 {
					c.Mem(w.I32Load8U, 0, 0, 0)
					c.SIMDLane(w.I8x16Replace, 0)
				} else {
					c.Mem(w.I32Load16U, 0, 0, 0)
					c.SIMDLane(w.I16x8Replace, 0)
				}
			})
		}
	}
	return v, n, true
}

// A zdst is the destination of an EVEX instruction, made ready to be
// written: vector register reg, of size bytes, or memory, of size bytes
// at the kernel's address in local h.
type zdst struct {
	reg, size int
	h         uint32
	mem       bool
}

// zdest prepares the destination a to be written: memory is looked up
// before the instruction computes anything, so that a fault leaves all
// as it was.
func (t *xwtr) zdest(a x.Arg) (d zdst, ok bool) {
	ev := t.ev
	if n, size, isV := x64.VectorReg(a); isV {
		return zdst{reg: n, size: size}, true
	}
	m, isMem := a.(x.Mem)
	if !isMem {
		return d, false
	}
	n := t.inst.MemBytes
	access := w.Store
	switch {
	case !ev.masked && (n == 4 || n == 8 || n%16 == 0 && n <= 64):
	case ev.masked && ev.f.Scalar && (n == 4 || n == 8):
		access = w.Modify
	case ev.masked && n%16 == 0 && n <= 64 && n == ev.f.Elements*ev.f.Elem:
		access = w.Modify
	default:
		return d, false
	}
	h, ok := t.vmem(m, n, access, ev.f.Aligned)
	return zdst{size: n, h: h, mem: true}, ok
}

// zput writes v to the destination d, the elements that the opmask
// selects of it if masked: of a register, the others as they were or, with
// EVEX.z, zeros, and zeros above it; of memory, the others as they were.
func (t *xwtr) zput(d zdst, v zvec, masked bool) bool {
	c := &t.C
	ev := t.ev
	f := ev.f
	if !d.mem {
		t.zclean &^= 1 << d.reg
		t.zsince |= 1 << d.reg
	}
	if d.mem {
		switch {
		case !masked:
		case f.Scalar:
			c.LocalGet(ev.act)
			c.Op(w.I32WrapI64)
			c.I32Const(1)
			c.Op(w.I32And)
			c.If(w.Void)
		default:
			for q := range d.size / 16 {
				off := 16 * uint32(q)
				mask := t.qmask(q, f.Elem, ev.act)
				c.LocalGet(d.h)
				c.LocalGet(v[q])
				c.LocalGet(d.h)
				c.V128Load(0, off)
				c.LocalGet(mask)
				c.SIMD(w.V128Bitselect)
				c.V128Store(0, off)
			}
			return true
		}
		for q := range max(d.size/16, 1) {
			c.LocalGet(d.h)
			c.LocalGet(v[q])
			switch d.size {
			case 4:
				c.SIMDLane(w.I32x4Extract, 0)
				c.Mem(w.I32Store, 0, 0, 0)
			case 8:
				c.SIMDLane(w.I64x2Extract, 0)
				c.Mem(w.I64Store, 0, 0, 0)
			default:
				c.V128Store(0, 16*uint32(q))
			}
		}
		if masked && f.Scalar {
			c.End()
		}
		return true
	}
	// The elements past those that the opmask selects among, of a scalar
	// instruction or of a destination wider than them, are as computed.
	sel := ev.act
	if masked && f.Elements*f.Elem < d.size {
		sel = t.Tmp(w.I64)
		c.LocalGet(ev.act)
		c.I64Const(^(int64(1)<<f.Elements - 1))
		c.Op(w.I64Or)
		c.LocalSet(sel)
	}
	var out zvec
	for q := range d.size / 16 {
		out[q] = v[q]
		if !masked || q*16 >= f.Elements*f.Elem {
			continue
		}
		mask := t.qmask(q, f.Elem, sel)
		out[q] = t.v128Local(func() {
			c.LocalGet(v[q])
			if t.inst.Zeroing {
				c.LocalGet(mask)
				c.SIMD(w.V128And)
				return
			}
			c.LocalGet(xlRegs)
			c.V128Load(0, ymmOff(d.reg)+16*uint32(q))
			c.LocalGet(mask)
			c.SIMD(w.V128Bitselect)
		})
	}
	for q := range 4 {
		c.LocalGet(xlRegs)
		if q < d.size/16 {
			c.LocalGet(out[q])
		} else {
			c.V128Const([16]byte{})
		}
		c.V128Store(0, ymmOff(d.reg)+16*uint32(q))
	}
	return true
}

// qmask is a v128 local of the mask of quarter q of a vector of elements
// of eb bytes that the i64 local sel has a bit for each of: all ones in
// those whose bit is set, zeros in the others.
func (t *xwtr) qmask(q, eb int, sel uint32) uint32 {
	c := &t.C
	per := 16 / eb
	var bit [16]byte // each element's bit
	for e := range per {
		v := uint64(1) << e
		switch {
		case eb >= 4:
			v <<= q * per // the splat has all the bits
		case eb == 1:
			v = 1 << (e % 8) // of the byte of the splat that it has
		}
		for k := range eb {
			bit[e*eb+k] = byte(v >> (8 * k))
		}
	}
	return t.v128Local(func() {
		c.LocalGet(sel)
		switch eb {
		case 8:
			c.SIMD(w.I64x2Splat)
		case 4:
			c.Op(w.I32WrapI64)
			c.SIMD(vI32x4Splat)
		case 2:
			if q > 0 {
				c.I64Const(int64(8 * q))
				c.Op(w.I64ShrU)
			}
			c.Op(w.I32WrapI64)
			c.SIMD(vI16x8Splat)
		case 1:
			if q > 0 {
				c.I64Const(int64(16 * q))
				c.Op(w.I64ShrU)
			}
			c.Op(w.I32WrapI64)
			c.SIMD(vI16x8Splat)
			c.V128Const([16]byte{0, 0, 0, 0, 0, 0, 0, 0, 1, 1, 1, 1, 1, 1, 1, 1})
			c.SIMD(w.I8x16Swizzle)
		}
		c.V128Const(bit)
		c.SIMD(w.V128And)
		c.V128Const(bit)
		c.SIMD(w.VEq[vSize[eb]])
	})
}

// selected pushes an i32 of whether the opmask selects element e.
func (t *xwtr) selected(e int) {
	c := &t.C
	c.LocalGet(t.ev.act)
	if e > 0 {
		c.I64Const(int64(e))
		c.Op(w.I64ShrU)
	}
	c.Op(w.I32WrapI64)
	c.I32Const(1)
	c.Op(w.I32And)
}

// evexMove translates the moves of vectors: of the elements that the
// opmask selects, as the others are or zeros.
func (t *xwtr) evexMove() bool {
	a := t.inst.Args
	d, ok := t.zdest(a[0])
	if !ok {
		return false
	}
	v, _, ok := t.zread(a[1])
	return ok && t.zput(d, v, t.ev.masked)
}

// sseRaising are the instructions of SSE on a lane of floating point that
// may raise an exception, other than those of sseFloat, which compute the
// elements that an opmask selects alone (t.guard).
var sseRaising = map[x.Op]bool{
	x.CVTDQ2PS: true, x.CVTPS2DQ: true, x.CVTTPS2DQ: true, x.CVTSS2SD: true, x.CVTSD2SS: true,
	x.COMISS: true, x.COMISD: true, x.UCOMISS: true, x.UCOMISD: true,
	x.RCPPS: true, x.RSQRTPS: true, x.RCPSS: true, x.RSQRTSS: true,
	x.ROUNDPS: true, x.ROUNDPD: true, x.ROUNDSS: true, x.ROUNDSD: true,
	x.HADDPS: true, x.HADDPD: true, x.HSUBPS: true, x.HSUBPD: true, x.ADDSUBPS: true, x.ADDSUBPD: true,
}

// evexSSE translates an EVEX instruction that is one of SSE on each 128-bit
// lane of its operands (VEXSSE), with the operands as vexLanes has them.
func (t *xwtr) evexSSE() bool {
	c := &t.C
	saved := t.inst
	a := saved.Args
	ev := t.ev
	sf := x64.VEXSSE[saved.Op]
	_, size, isV := x64.VectorReg(a[0])
	if !isV || ev.masked && sseRaising[sf.Op] {
		return false
	}
	lanes := size / 16
	shift, compare := false, false
	switch sf.Op {
	case x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD, x.PSLLDQ, x.PSRLDQ:
		shift = true
	case x.COMISS, x.COMISD, x.UCOMISS, x.UCOMISD:
		compare, lanes = true, 1
	}
	_, constant := a[2].(x.Imm)
	z := t.zeroQ()
	d, s, m := zvec{z, z, z, z}, zvec{z, z, z, z}, zvec{z, z, z, z}
	last := a[2]
	var ok bool
	switch {
	case compare:
		if d, _, ok = t.zread(a[0]); ok {
			s, _, ok = t.zread(a[1])
		}
	case shift && constant:
		d, _, ok = t.zread(a[1])
	case a[2] == nil || constant:
		s, _, ok = t.zread(a[1])
	default:
		if d, _, ok = t.zread(a[1]); ok {
			var ssize int
			s, ssize, ok = t.zread(a[2])
			if ssize == 16 && !saved.Broadcast {
				s = zvec{s[0], s[0], s[0], s[0]} // a count in an XMM register shifts every lane
			}
		}
		last = a[3]
	}
	if !ok {
		return false
	}
	var imm x.Imm
	hasImm := false
	switch v := last.(type) {
	case x.Imm:
		imm, hasImm = v, true
	case x.Reg:
		if m, _, ok = t.zread(v); !ok {
			return false
		}
	}
	dst, ok := t.zdest(a[0])
	if !ok {
		return false
	}
	_, fp := sseFPs[sf.Op]
	per := 0
	if ev.masked && fp && ev.f.Elem != 0 {
		per = 16 / ev.f.Elem
	}
	var out zvec
	get := func(l uint32) func() { return func() { c.LocalGet(l) } }
	for k := range lanes {
		regs := [3]uint32{t.v128Local(get(m[k])), t.v128Local(get(d[k])), t.v128Local(get(s[k]))}
		inst := x.Inst{Op: sf.Op, Mode: 64, AddrSize: 64, DataSize: 32, Len: saved.Len, Args: x.Args{x.X1, x.X2}}
		if hasImm {
			v := x.Imm(byte(imm) >> (uint(sf.Shift) * uint(k)))
			if shift && constant {
				inst.Args[1] = v
			} else {
				inst.Args[2] = v
			}
		}
		if per != 0 {
			t.guard = func(e int) { t.selected(k*per + e) }
		}
		t.inst, t.lane = inst, &regs
		ok := t.sse()
		t.inst, t.lane, t.guard = saved, nil, nil
		if !ok {
			return false
		}
		out[k] = regs[1]
	}
	if compare {
		return true
	}
	return t.zput(dst, out, ev.masked)
}

// evexFMA translates an instruction of FMA, element by element with the
// Emitter's fused multiply-add, of those that the opmask selects.
func (t *xwtr) evexFMA() bool {
	c := &t.C
	a := t.inst.Args
	ev := t.ev
	sh := x64.FMAShapes[t.inst.Op]
	_, size, isV := x64.VectorReg(a[0])
	if !isV {
		return false
	}
	var v [3]zvec
	for j := range 3 {
		var ok bool
		if v[j], _, ok = t.zread(a[j]); !ok {
			return false
		}
	}
	dst, ok := t.zdest(a[0])
	if !ok {
		return false
	}
	k := fpKind(sh.N)
	elems := size / sh.N
	if sh.Scalar {
		elems = 1
	}
	perLane := 16 / sh.N
	get := func(j, e int) uint32 {
		return t.flocal(k, func() {
			c.LocalGet(v[j][e/perLane])
			if k.Dbl {
				c.SIMDLane(w.F64x2Extract, byte(e%perLane))
			} else {
				c.SIMDLane(w.F32x4Extract, byte(e%perLane))
			}
		})
	}
	e := t.fp()
	rs := make([]uint32, elems)
	for el := range elems {
		rs[el] = t.Tmp(k.Ty())
		if ev.masked {
			t.selected(el)
			c.If(w.Void)
		}
		s1, s2, s3 := get(0, el), get(1, el), get(2, el)
		ma, mb, ad := s2, s3, s1 // 231
		switch sh.Order {
		case 132:
			ma, mb, ad = s1, s3, s2
		case 213:
			ma, mb, ad = s2, s1, s3
		}
		subtract := sh.NegAdd
		switch sh.Alternate {
		case 1:
			subtract = el%2 == 0
		case 2:
			subtract = el%2 == 1
		}
		neg := func(l uint32) uint32 {
			return t.flocal(k, func() { c.LocalGet(l); c.Op(k.Op(w.F32Neg)) })
		}
		if sh.NegMul {
			ma = neg(ma)
		}
		if subtract {
			ad = neg(ad)
		}
		e.FMA(k, ad, ma, mb, rs[el])
		if ev.masked {
			c.End()
		}
	}
	// The destination's elements, the results in place of the first.
	var out zvec
	for q := range size / 16 {
		out[q] = t.v128Local(func() { c.LocalGet(v[0][q]) })
	}
	for el, r := range rs {
		l := out[el/perLane]
		c.LocalGet(l)
		c.LocalGet(r)
		if k.Dbl {
			c.SIMDLane(w.F64x2Replace, byte(el%perLane))
		} else {
			c.SIMDLane(w.F32x4Replace, byte(el%perLane))
		}
		c.LocalSet(l)
	}
	return t.zput(dst, out, ev.masked)
}

// evexAsVEX translates an EVEX instruction that no opmask selects
// elements of and that computes as the VEX one does, of 128 bits, or of
// 256 bits at most: as VEX ones do of x86-64-v4, it zeros the bits of its
// destination above them.
func (t *xwtr) evexAsVEX() bool {
	i := &t.inst
	if t.ev.masked || i.Broadcast || i.MemBytes > 32 {
		return false
	}
	for _, arg := range i.Args {
		if _, size, isV := x64.VectorReg(arg); isV && size > 32 {
			return false
		}
	}
	if vexOther[i.Op] {
		return t.vexOthers()
	}
	return t.vexOwn()
}
