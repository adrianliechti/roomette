package x64

import (
	x "golang.org/x/arch/x86/x86asm"
)

// The instructions behind a VEX prefix on an ARM64 host: AVX and AVX2 on
// vectors, and BMI1 and BMI2 on general registers.
//
// The lower halves of the guest's YMM registers are its XMM registers, in
// V0 to V15; the upper halves stay in the task's register frame, where the
// interpreter has them too. An instruction of 256 bits computes each half
// with the host's instruction for it, the upper halves of its operands
// loaded from the frame and that of its result stored there; one of 128
// bits clears the upper half of its destination in the frame. Most of them
// are an instruction of SSE on each half, and the translation of that
// instruction (translate_vector_arm64.go) is what each half runs, on scratch
// registers: what an instruction writes is written when all of it is
// computed, so that an instruction that starts again on the interpreter
// finds its operands as they were.

// Scratch vectors of VEX instructions, which nothing else uses. The
// translation of an instruction of SSE names them X24 to X31.
const (
	vY0 = 24 + iota // the first operand of the lower half, and its result
	vY1             // the second
	vY2             // the same of the upper half
	vY3
	vY4 // the result of the upper half, where vY2 is taken
	vY5
	vY6
	vY7
)

// upperAt is where the frame has the upper half of YMM register n.
func upperAt(n uint32) int { return frameXMM + 64*int(n) + 16 }

// vecOf returns the number of an XMM or YMM register, and whether it is a
// YMM register.
func vecOf(a x.Arg) (n uint32, wide, ok bool) {
	r, isReg := a.(x.Reg)
	switch {
	case !isReg:
	case r >= x.X0 && r <= x.X15:
		return uint32(r - x.X0), false, true
	case r >= x.Y0 && r <= x.Y15:
		return uint32(r - x.Y0), true, true
	}
	return 0, false, false
}

// frame puts the address of the task's register frame in hT2.
func (t *translator) frame() { t.load(8, hT2, hSt, 8*slotRegs) }

// upper loads or stores the upper half of YMM register n through hT2. A
// store is of a VEX instruction, which also clears the rest of the ZMM
// register where the guest may have AVX-512.
func (t *translator) upper(load bool, v, n uint32) {
	if load {
		t.loadq(v, hT2, upperAt(n))
		return
	}
	t.storeq(v, hT2, upperAt(n))
	if SupportedISA&isaAVX512F != 0 {
		for k := range 4 {
			t.store(8, 31, hT2, upperAt(n)+16+8*k) // XZR
		}
	}
}

// clearUpper makes the upper half of YMM register n zeros, the last that
// an instruction does, which leaves vY7 free. It is one store of 16 bytes:
// the next instruction of 256 bits may load them, and the processor
// forwards the bytes of one store to a load but has to wait until two
// stores reach the cache.
func (t *translator) clearUpper(n uint32) {
	t.emit(0x6f00e400 | vY7) // MOVI: zeros
	t.upper(false, vY7, n)
}

// pairq loads or stores two vectors at the host's address of the bytes
// that lookup found.
func (t *translator) pairq(load bool, v1, v2 uint32) {
	t.rrr(opADD, true, hC, t.page, hOff)
	op := uint32(0xad000000)
	if load {
		op = 0xad400000
	}
	t.emit(op | v2<<10 | hC<<5 | v1)
}

// vexOperand makes vector operand a, of size bytes if it is memory, ready
// to be read: it returns the registers that have its lower half and, for
// an instruction of 256 bits, its upper half, loaded into lo and hi where
// it is not in a register of its own. An XMM register or 16 bytes in an
// instruction of 256 bits are the operand of both halves.
func (t *translator) vexOperand(a x.Arg, wide bool, lo, hi uint32, size int, align bool) (rlo, rhi uint32, ok bool) {
	if n, isWide, ok := vecOf(a); ok {
		if !wide || !isWide {
			return n, n, true
		}
		t.upper(true, hi, n)
		return n, hi, true
	}
	m, ok := a.(x.Mem)
	if !ok {
		return 0, 0, false
	}
	va, ok := t.ea(m)
	if !ok {
		return 0, 0, false
	}
	t.lookup(va, size, false, align)
	// The instruction may start again after a look at the table, from Go,
	// whose control of floating point is not the guest's.
	t.fpOn = false
	switch size {
	case 32:
		t.pairq(true, lo, hi)
		return lo, hi, true
	case 16:
		t.loadqx(lo, t.page, hOff)
	default:
		t.loadfx(size, lo, t.page, hOff)
	}
	return lo, lo, true
}

// vexArm64 reports whether the translator has a translation of the VEX
// instruction i on this host: what it says in translatable. What the
// interpreter does not run yet has none either.
func vexArm64(i *x.Inst) bool {
	switch i.Op {
	case OpANDN, OpBEXTR, OpBLSI, OpBLSMSK, OpBLSR, OpBZHI, OpMULX, OpRORX, OpSARX, OpSHLX, OpSHRX:
		return true
	}
	if IsVEX(i) && vexFeature(i) >= vexAVX512F {
		return opmaskArm64(i)
	}
	if !IsVEX(i) || !vexInterpreted(i.Op) {
		return false
	}
	if vexOwnArm64[i.Op] || vexFPArm64(i) {
		return true
	}
	f, ok := VEXSSE[i.Op]
	return ok && sseArm64(f.Op)
}

// vexOwnArm64 is the VEX instructions that vex translates without an
// instruction of SSE on each half.
var vexOwnArm64 = func() map[x.Op]bool {
	m := map[x.Op]bool{}
	for _, op := range []x.Op{
		x.VMOVDQU, x.VMOVDQA, x.VMOVUPS, x.VMOVAPS, x.VMOVUPD, x.VMOVAPD, x.VLDDQU,
		x.VMOVNTDQ, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQA,
		x.VPMOVMSKB, x.VMOVMSKPS, x.VMOVMSKPD, x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ,
		x.VBROADCASTSS, x.VBROADCASTSD, x.VBROADCASTI128, x.VBROADCASTF128,
		x.VZEROUPPER, x.VZEROALL, x.VMOVD, x.VMOVQ, x.VPTEST, x.VTESTPS, x.VTESTPD,
		x.VINSERTI128, x.VINSERTF128, x.VEXTRACTI128, x.VEXTRACTF128, x.VPERM2I128, x.VPERM2F128,
		x.VPBLENDVB, x.VBLENDVPS, x.VBLENDVPD, x.VPBLENDD, x.VPBLENDW, x.VBLENDPS, x.VBLENDPD,
		x.VMOVSS, x.VMOVSD, x.VMOVLPS, x.VMOVLPD, x.VMOVHPS, x.VMOVHPD, x.VMOVHLPS, x.VMOVLHPS,
		x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS, x.VPINSRB, x.VPINSRW, x.VPINSRD, x.VPINSRQ,
		x.VINSERTPS,
		x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
		x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ,
		x.VPERMQ, x.VPERMPD, x.VPERMD, x.VPERMPS, x.VPERMILPS, x.VPERMILPD,
		x.VPSLLVD, x.VPSLLVQ, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVD,
		x.VPCMPESTRI, x.VPCMPESTRM, x.VPCMPISTRI, x.VPCMPISTRM, x.VSTMXCSR,
		x.VMASKMOVPS, x.VMASKMOVPD, x.VPMASKMOVD, x.VPMASKMOVQ,
		x.VPABSB, x.VPABSW, x.VPABSD, x.VPHADDW, x.VPHADDD, x.VPHSUBW, x.VPHSUBD, x.VPHADDSW, x.VPHSUBSW,
		x.VPSIGNB, x.VPSIGNW, x.VPSIGND, x.VPMULHRSW, x.VPMADDUBSW, x.VPHMINPOSUW, x.VMASKMOVDQU, x.VMPSADBW,
		x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD,
	} {
		m[op] = true
	}
	return m
}()

// sseArm64 reports whether translate_vector_arm64.go may have a translation of the
// instruction of SSE op on registers.
func sseArm64(op x.Op) bool {
	if _, ok := packedOps[op]; ok {
		return true
	}
	if _, ok := floatOps[op]; ok {
		// Floating point too, for what VEXSSE has of it: a result that
		// the interpreter has to make starts the instruction again
		// there, and nothing of it is written before.
		return true
	}
	switch op {
	case x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD, x.PSLLDQ, x.PSRLDQ,
		x.PSHUFD, x.PSHUFLW, x.PSHUFHW, x.PSHUFB, x.PALIGNR, x.SHUFPS, x.SHUFPD,
		x.PACKSSWB, x.PACKUSWB, x.PACKSSDW, x.PACKUSDW, x.PMULUDQ, x.PMULDQ, x.PMULHW, x.PMULHUW, x.PMADDWD,
		x.PSADBW, x.MOVSLDUP, x.MOVSHDUP, x.MOVDDUP:
		return true
	}
	return false
}

// vex translates instruction i, which has a VEX prefix, if it can.
func (t *translator) vex(i *x.Inst) bool {
	if i.Op >= OpANDN {
		return t.bmi(i)
	}
	if vexFeature(i) >= vexAVX512F {
		return opmaskArm64(i) && t.kInst(i)
	}
	switch i.Op {
	case x.VMOVDQU, x.VMOVUPS, x.VMOVUPD, x.VLDDQU:
		return t.vexMove(i, false)
	case x.VMOVDQA, x.VMOVAPS, x.VMOVAPD, x.VMOVNTDQ, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQA:
		return t.vexMove(i, true)
	case x.VPMOVMSKB:
		return t.vexMask(i)
	case x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ, x.VBROADCASTSS, x.VBROADCASTSD,
		x.VBROADCASTI128, x.VBROADCASTF128:
		return t.vexBroadcast(i)
	case x.VZEROUPPER, x.VZEROALL:
		t.frame()
		t.emit(0x6f00e400 | vY0) // MOVI: zeros
		for n := range uint32(16) {
			t.upper(false, vY0, n)
			if i.Op == x.VZEROALL {
				t.vmov(n, vY0)
			}
		}
		return true
	case x.VMOVD, x.VMOVQ:
		return t.vexScalar(i)
	case x.VPTEST, x.VTESTPS, x.VTESTPD:
		return t.vexTest(i)
	case x.VINSERTI128, x.VINSERTF128, x.VEXTRACTI128, x.VEXTRACTF128, x.VPERM2I128, x.VPERM2F128:
		return t.vexHalves(i)
	case x.VPBLENDVB, x.VBLENDVPS, x.VBLENDVPD:
		return t.vexBlend(i)
	case x.VPBLENDD, x.VPBLENDW, x.VBLENDPS, x.VBLENDPD:
		return t.vexSelect(i)
	case x.VMOVSS, x.VMOVSD, x.VMOVLPS, x.VMOVLPD, x.VMOVHPS, x.VMOVHPD, x.VMOVHLPS, x.VMOVLHPS:
		return t.vexParts(i)
	case x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS, x.VPINSRB, x.VPINSRW, x.VPINSRD, x.VPINSRQ, x.VINSERTPS:
		return t.vexElement(i)
	case x.VMOVMSKPS, x.VMOVMSKPD:
		return t.vexSigns(i)
	case x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
		x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ:
		return t.vexWiden(i)
	case x.VPERMQ, x.VPERMPD, x.VPERMD, x.VPERMPS, x.VPERMILPS, x.VPERMILPD:
		return t.vexPermute(i)
	case x.VPSLLVD, x.VPSLLVQ, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVD:
		return t.vexShiftEach(i)
	case x.VPCMPESTRI, x.VPCMPESTRM, x.VPCMPISTRI, x.VPCMPISTRM:
		legacy := *i
		legacy.Op = map[x.Op]x.Op{x.VPCMPESTRI: x.PCMPESTRI, x.VPCMPESTRM: x.PCMPESTRM,
			x.VPCMPISTRI: x.PCMPISTRI, x.VPCMPISTRM: x.PCMPISTRM}[i.Op]
		if !t.vector(&legacy) {
			return false
		}
		if i.Op == x.VPCMPESTRM || i.Op == x.VPCMPISTRM {
			t.frame()
			t.clearUpper(0)
		}
		return true
	case x.VSTMXCSR:
		legacy := *i
		legacy.Op = x.STMXCSR
		return t.mxcsr(&legacy)
	case x.VMASKMOVPS, x.VMASKMOVPD, x.VPMASKMOVD, x.VPMASKMOVQ:
		return t.vexMasked(i)
	case x.VPABSB, x.VPABSW, x.VPABSD, x.VPHADDW, x.VPHADDD, x.VPHSUBW, x.VPHSUBD, x.VPHADDSW, x.VPHSUBSW,
		x.VPSIGNB, x.VPSIGNW, x.VPSIGND, x.VPMULHRSW, x.VPMADDUBSW:
		return t.vexPairs(i)
	case x.VMPSADBW:
		return t.vexMPSAD(i)
	case x.VPHMINPOSUW:
		return t.vexMinPos(i)
	case x.VMASKMOVDQU:
		return t.maskStoreBytes(i)
	case x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD:
		return t.vexGather(i)
	}
	if vexFPArm64(i) {
		return t.vexFP(i)
	}
	if f, ok := VEXSSE[i.Op]; ok && sseArm64(f.Op) {
		switch {
		case shiftByCount(i, f.Op):
			return t.vexShiftCount(i, f.Op)
		case f.Op == x.COMISS || f.Op == x.COMISD || f.Op == x.UCOMISS || f.Op == x.UCOMISD:
			// The flags of two numbers, as SSE's.
			legacy := *i
			legacy.Op = f.Op
			return t.vector(&legacy)
		}
		if p, ok := packedOps[f.Op]; ok && i.Args[3] == nil {
			return t.vexPacked(i, p.word, p.swap, false)
		}
		if g, ok := floatOps[f.Op]; ok && hostAFP && g.packed && (g.kind == fArith || g.kind == fSelect) && i.Args[3] == nil {
			return t.vexPacked(i, g.word, false, true)
		}
		return t.vexLanes(i, f)
	}
	return false
}

// vexPacked translates an instruction of V H W whose instruction of SSE is
// one of the host's on each half, word: with its first operand the guest's
// first source, or its second if swap says so. Nothing in it starts again,
// so the destination's lower half is written in place. One on numbers
// (fp) runs with the guest's control of floating point, where the host's
// alternate handling makes its instruction the guest's.
func (t *translator) vexPacked(i *x.Inst, word uint32, swap, fp bool) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	h, _, ok2 := vecOf(a[1])
	if !ok || !ok2 {
		return false
	}
	t.frame()
	s, shi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
	if !ok {
		return false
	}
	if fp {
		t.fp()
	}
	op := func(r, first, second uint32) {
		if swap {
			first, second = second, first
		}
		t.v3(word, r, first, second)
	}
	if wide {
		t.upper(true, vY4, h)
		op(vY2, vY4, shi)
	}
	op(d, h, s)
	if wide {
		t.upper(false, vY2, d)
	} else {
		t.clearUpper(d)
	}
	return true
}

// shiftByCount reports whether i shifts by the count in an XMM register
// or memory, which has no translation of SSE here.
func shiftByCount(i *x.Inst, op x.Op) bool {
	switch op {
	case x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD:
		_, constant := i.Args[2].(x.Imm)
		return !constant
	}
	return false
}

// commit writes what a VEX instruction computed: the lower half from lo
// to XMM register d, and the upper half from hi to the frame, or zeros
// there for an instruction of 128 bits. hT2 has the frame.
func (t *translator) commit(d uint32, wide bool, lo, hi uint32) {
	t.vmov(d, lo)
	if wide {
		t.upper(false, hi, d)
	} else {
		t.clearUpper(d)
	}
}

// halves makes the first source of an instruction of V H W ready: its
// lower half in its register, its upper half loaded into hi.
func (t *translator) halves(a x.Arg, wide bool, hi uint32) (uint32, uint32, bool) {
	n, _, ok := vecOf(a)
	if !ok {
		return 0, 0, false
	}
	if wide {
		t.upper(true, hi, n)
		return n, hi, true
	}
	return n, n, true
}

// vexSelect translates the blends by a constant: the elements of the
// second source whose bit the constant has set, of the first elsewhere.
// The words of VPBLENDW take the same eight bits in both halves.
func (t *translator) vexSelect(i *x.Inst) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	imm, ok2 := a[3].(x.Imm)
	if !ok || !ok2 {
		return false
	}
	t.frame()
	h, hhi, ok := t.halves(a[1], wide, vY2)
	if !ok {
		return false
	}
	slo, shi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
	if !ok {
		return false
	}
	size := map[x.Op]uint32{x.VPBLENDD: 2, x.VPBLENDW: 1, x.VBLENDPS: 2, x.VBLENDPD: 3}[i.Op]
	per := uint32(16) >> size // elements in a half
	k := uint32(uint8(imm))
	t.vmov(vY0, h)
	t.vmov(vY4, hhi)
	for j := range per {
		bit, bitHi := j, j+per
		if i.Op == x.VPBLENDW {
			bitHi = j
		}
		if k>>bit&1 != 0 {
			t.ins(size, vY0, j, slo, j)
		}
		if wide && k>>bitHi&1 != 0 {
			t.ins(size, vY4, j, shi, j)
		}
	}
	t.commit(d, wide, vY0, vY4)
	return true
}

// vexParts translates the moves of parts of XMM registers: VMOVSS and
// VMOVSD, the halves of VMOVLPS and its kin, and VMOVHLPS and VMOVLHPS.
func (t *translator) vexParts(i *x.Inst) bool {
	a := i.Args
	n := 8
	if i.Op == x.VMOVSS {
		n = 4
	}
	high := uint32(0)
	switch i.Op {
	case x.VMOVHPS, x.VMOVHPD, x.VMOVLHPS:
		high = 1
	}
	if m, isMem := a[0].(x.Mem); isMem {
		// The low element, or the high half, to memory.
		s, _, ok := vecOf(a[1])
		va, ok2 := t.ea(m)
		if !ok || !ok2 {
			return false
		}
		t.lookup(va, n, true, false)
		if high == 0 {
			t.storefx(n, s, t.page, hOff)
		} else {
			t.emit(0x4e183c00 | s<<5 | hT0) // UMOV: the upper eight bytes
			t.storex(8, hT0, t.page, hOff)
		}
		return true
	}
	d, _, ok := vecOf(a[0])
	if !ok {
		return false
	}
	if a[2] == nil {
		// VMOVSS and VMOVSD from memory: zeros above.
		m, isMem := a[1].(x.Mem)
		if !isMem {
			return false
		}
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, n, false, false)
		t.loadfx(n, d, t.page, hOff)
		t.frame()
		t.clearUpper(d)
		return true
	}
	h, _, ok := vecOf(a[1])
	if !ok {
		return false
	}
	size := uint32(3)
	if n == 4 {
		size = 2
	}
	from, at := uint32(0), uint32(0)
	switch i.Op {
	case x.VMOVHLPS:
		from = 1
	case x.VMOVLHPS, x.VMOVHPS, x.VMOVHPD:
		at = 1
	}
	var s uint32
	switch src := a[2].(type) {
	case x.Mem:
		va, ok := t.ea(src)
		if !ok {
			return false
		}
		t.lookup(va, n, false, false)
		t.loadfx(n, vY1, t.page, hOff)
		s = vY1
	default:
		if s, _, ok = vecOf(src); !ok {
			return false
		}
	}
	t.frame()
	t.vmov(vY0, h)
	t.ins(size, vY0, at, s, from)
	t.commit(d, false, vY0, vY0)
	return true
}

// vexElement translates the extracts and inserts of one element: those
// of SSE's translations, with the first source of an insert copied first.
func (t *translator) vexElement(i *x.Inst) bool {
	legacy := *i
	switch i.Op {
	case x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS:
		legacy.Op = map[x.Op]x.Op{x.VPEXTRB: x.PEXTRB, x.VPEXTRW: x.PEXTRW, x.VPEXTRD: x.PEXTRD,
			x.VPEXTRQ: x.PEXTRQ, x.VEXTRACTPS: x.PEXTRD}[i.Op]
		return t.extract(&legacy)
	}
	a := i.Args
	d, _, ok := vecOf(a[0])
	h, _, ok2 := vecOf(a[1])
	imm, ok3 := a[3].(x.Imm)
	if !ok || !ok2 || !ok3 {
		return false
	}
	t.vmov(vY0, h)
	if i.Op == x.VINSERTPS {
		k := uint32(uint8(imm))
		switch src := a[2].(type) {
		case x.Mem:
			va, ok := t.ea(src)
			if !ok {
				return false
			}
			t.lookup(va, 4, false, false)
			t.loadfx(4, vY1, t.page, hOff)
			t.ins(2, vY0, k>>4&3, vY1, 0)
		default:
			s, _, ok := vecOf(src)
			if !ok {
				return false
			}
			t.ins(2, vY0, k>>4&3, s, k>>6)
		}
		for j := range uint32(4) {
			if k>>j&1 != 0 {
				t.emit(0x4e001c00 | (j<<1|1)<<2<<16 | zr<<5 | vY0) // INS: zero from WZR
			}
		}
	} else {
		legacy.Op = map[x.Op]x.Op{x.VPINSRB: x.PINSRB, x.VPINSRW: x.PINSRW, x.VPINSRD: x.PINSRD, x.VPINSRQ: x.PINSRQ}[i.Op]
		legacy.Args = x.Args{x.X24, a[2], a[3]}
		if !t.insert(&legacy) {
			return false
		}
	}
	t.frame()
	t.commit(d, false, vY0, vY0)
	return true
}

// vexSigns translates VMOVMSKPS and VMOVMSKPD with SSE's translation on
// each half, the upper half's bits above the lower's.
func (t *translator) vexSigns(i *x.Inst) bool {
	s, wide, ok := vecOf(i.Args[1])
	g, _, _, ok2 := gpr(i.Args[0].(x.Reg))
	if !ok || !ok2 {
		return false
	}
	legacy := *i
	legacy.Op = map[x.Op]x.Op{x.VMOVMSKPS: x.MOVMSKPS, x.VMOVMSKPD: x.MOVMSKPD}[i.Op]
	legacy.Args = x.Args{i.Args[0], x.X0 + x.Reg(s)}
	if !wide {
		return t.vector(&legacy)
	}
	t.frame()
	t.upper(true, vY2, s)
	upper := legacy
	upper.Args[1] = x.X26
	if !t.vector(&upper) {
		return false
	}
	t.mov(false, hT1, g)
	if !t.vector(&legacy) {
		return false
	}
	shift := uint32(4)
	if i.Op == x.VMOVMSKPD {
		shift = 2
	}
	t.rrs(opORR, false, g, g, hT1, shift)
	return true
}

// vexWiden translates VPMOVSX and VPMOVZX with SSE's translation, on the
// lower and the upper part of the source for 256 bits.
func (t *translator) vexWiden(i *x.Inst) bool {
	d, wide, ok := vecOf(i.Args[0])
	if !ok {
		return false
	}
	legacy := *i
	legacy.Op = map[x.Op]x.Op{x.VPMOVSXBW: x.PMOVSXBW, x.VPMOVSXBD: x.PMOVSXBD, x.VPMOVSXBQ: x.PMOVSXBQ,
		x.VPMOVSXWD: x.PMOVSXWD, x.VPMOVSXWQ: x.PMOVSXWQ, x.VPMOVSXDQ: x.PMOVSXDQ,
		x.VPMOVZXBW: x.PMOVZXBW, x.VPMOVZXBD: x.PMOVZXBD, x.VPMOVZXBQ: x.PMOVZXBQ,
		x.VPMOVZXWD: x.PMOVZXWD, x.VPMOVZXWQ: x.PMOVZXWQ, x.VPMOVZXDQ: x.PMOVZXDQ}[i.Op]
	legacy.Args[0] = x.X24
	if !wide {
		if !t.widen(&legacy) {
			return false
		}
		t.frame()
		t.commit(d, false, vY0, vY0)
		return true
	}
	// All of the source in X25, and its upper half at the bottom of X27.
	n := i.MemBytes
	if m, isMem := i.Args[1].(x.Mem); isMem {
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, n, false, false)
		if n == 16 {
			t.loadqx(vY1, t.page, hOff)
		} else {
			t.loadfx(n, vY1, t.page, hOff)
		}
	} else if s, _, ok := vecOf(i.Args[1]); ok {
		n = map[x.Op]int{x.PMOVSXBW: 16, x.PMOVSXBD: 8, x.PMOVSXBQ: 4, x.PMOVSXWD: 16, x.PMOVSXWQ: 8, x.PMOVSXDQ: 16,
			x.PMOVZXBW: 16, x.PMOVZXBD: 8, x.PMOVZXBQ: 4, x.PMOVZXWD: 16, x.PMOVZXWQ: 8, x.PMOVZXDQ: 16}[legacy.Op]
		t.vmov(vY1, s)
	} else {
		return false
	}
	t.emit(0x6e000000 | vY1<<16 | uint32(n/2)<<11 | vY1<<5 | vY3) // EXT
	legacy.Args[1] = x.X25
	if !t.widen(&legacy) {
		return false
	}
	upper := legacy
	upper.Args[0], upper.Args[1] = x.X26, x.X27
	if !t.widen(&upper) {
		return false
	}
	t.frame()
	t.commit(d, true, vY0, vY2)
	return true
}

// dupConst puts the 32 or 64 bits of v in every element of vector d of
// that size. It uses hA.
func (t *translator) dupConst(d uint32, v uint64, size uint32) {
	t.movImm(hA, v)
	t.emit(0x4e000c00 | (1<<size)<<16 | hA<<5 | d) // DUP from a general register
}

// vexPermute translates the permutes of elements: VPERMQ and VPERMPD by a
// constant, VPERMD and VPERMPS by the doublewords of a register, across
// the halves, and VPERMILPS and VPERMILPD by a constant or a register,
// within each half.
func (t *translator) vexPermute(i *x.Inst) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	if !ok {
		return false
	}
	t.frame()
	_, constant := a[2].(x.Imm)
	switch {
	case i.Op == x.VPERMQ || i.Op == x.VPERMPD:
		k, _ := a[2].(x.Imm)
		slo, shi, ok := t.vexOperand(a[1], true, vY1, vY3, i.MemBytes, false)
		if !ok {
			return false
		}
		from := [2]uint32{slo, shi}
		for j := range uint32(4) {
			sel := uint32(k) >> (2 * j) & 3
			out := []uint32{vY0, vY4}[j>>1]
			t.ins(3, out, j&1, from[sel>>1], sel&1)
		}
		t.commit(d, true, vY0, vY4)
		return true
	case i.Op == x.VPERMD || i.Op == x.VPERMPS:
		// TBL of the two halves of the table, which have to be in
		// consecutive registers, by the bytes of each doubleword's: four
		// times its number, and 0, 1, 2 and 3 added.
		slo, shi, ok := t.vexOperand(a[2], true, vY1, vY2, i.MemBytes, false)
		if !ok {
			return false
		}
		t.vmov(vY1, slo)
		t.vmov(vY2, shi)
		h, hhi, ok := t.halves(a[1], true, vY3)
		if !ok {
			return false
		}
		t.emit(0x4f000400 | 7<<5 | vY6) // MOVI: 7 in each doubleword
		t.dupConst(vY7, 0x04040404, 2)
		t.dupConst(vY5, 0x03020100, 2)
		for k, out := range [2]uint32{vY0, vY4} {
			idx := []uint32{h, hhi}[k]
			t.v3(0x4e201c00, out, idx, vY6) // AND
			t.v3(0x4ea09c00, out, out, vY7) // MUL
			t.v3(0x4ea08400, out, out, vY5) // ADD
			t.v3(0x4e002000, out, vY1, out) // TBL of two
		}
		t.commit(d, true, vY0, vY4)
		return true
	case constant:
		// VPERMILPS by a constant is PSHUFD on each half; VPERMILPD
		// moves quadwords, by a bit each.
		k := uint32(uint8(a[2].(x.Imm)))
		slo, shi, ok := t.vexOperand(a[1], wide, vY1, vY3, i.MemBytes, false)
		if !ok {
			return false
		}
		from := [2]uint32{slo, shi}
		for half, out := range [2]uint32{vY0, vY4} {
			if half == 1 && !wide {
				break
			}
			for j := range uint32(4) {
				if i.Op == x.VPERMILPS {
					t.ins(2, out, j, from[half], k>>(2*j)&3)
				} else if j < 2 {
					t.ins(3, out, j, from[half], k>>(2*uint32(half)+j)&1)
				}
			}
		}
		t.commit(d, wide, vY0, vY4)
		return true
	}
	// By the elements of a register or memory, within each half: TBL of
	// one register by bytes made from them.
	h, hhi, ok := t.halves(a[1], wide, vY2)
	if !ok {
		return false
	}
	slo, shi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
	if !ok {
		return false
	}
	if i.Op == x.VPERMILPS {
		t.emit(0x4f000400 | 3<<5 | vY6) // MOVI: 3 in each doubleword
		t.dupConst(vY7, 0x04040404, 2)
		t.dupConst(vY5, 0x03020100, 2)
	} else {
		t.dupConst(vY6, 1, 3)
		t.dupConst(vY7, 0x0808080808080808, 3)
		t.dupConst(vY5, 0x0706050403020100, 3)
	}
	for half, out := range [2]uint32{vY0, vY4} {
		if half == 1 && !wide {
			break
		}
		sel, table := []uint32{slo, shi}[half], []uint32{h, hhi}[half]
		if i.Op == x.VPERMILPS {
			t.v3(0x4e201c00, out, sel, vY6) // AND
			t.v3(0x4ea09c00, out, out, vY7) // MUL
		} else {
			t.emit(0x6f7f0400 | sel<<5 | out) // USHR #1
			t.v3(0x4e201c00, out, out, vY6)   // AND 1
			t.emit(0x6ee0b800 | out<<5 | out) // NEG: all ones for the upper quadword
			t.v3(0x4e201c00, out, out, vY7)   // AND 8 in each byte
		}
		t.v3(0x4e208400|map[bool]uint32{true: 2 << 22, false: 3 << 22}[i.Op == x.VPERMILPS], out, out, vY5) // ADD
		t.v3(0x4e000000, out, table, out)                                                                   // TBL of one
	}
	t.commit(d, wide, vY0, vY4)
	return true
}

// vexShiftEach translates the shifts by a count for each element: USHL
// and SSHL, by the count, which is at most the element's bits, negated
// for a shift to the right.
func (t *translator) vexShiftEach(i *x.Inst) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	if !ok {
		return false
	}
	t.frame()
	h, hhi, ok := t.halves(a[1], wide, vY2)
	if !ok {
		return false
	}
	clo, chi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
	if !ok {
		return false
	}
	size := uint32(2)
	if i.Op == x.VPSLLVQ || i.Op == x.VPSRLVQ {
		size = 3
	}
	t.dupConst(vY6, 8<<size, size)
	shl := uint32(0x6e204400) // USHL
	if i.Op == x.VPSRAVD {
		shl = 0x4e204400 // SSHL
	}
	for half, out := range [2]uint32{vY0, vY4} {
		if half == 1 && !wide {
			break
		}
		cnt := []uint32{clo, chi}[half]
		// The count, or the element's bits if it is more.
		t.v3(0x6e203400|size<<22, vY7, cnt, vY6) // CMHI: more than the bits
		t.v3(0x4e201c00, vY5, vY6, vY7)          // the bits where it is
		t.v3(0x4e601c00, out, cnt, vY7)          // the count where it is not
		t.v3(0x4ea01c00, out, out, vY5)
		if i.Op != x.VPSLLVD && i.Op != x.VPSLLVQ {
			t.emit(0x6e20b800 | size<<22 | out<<5 | out) // NEG
		}
		t.v3(shl|size<<22, out, []uint32{h, hhi}[half], out)
	}
	t.commit(d, wide, vY0, vY4)
	return true
}

// vexShiftCount translates the shifts of each element by the count in
// the low quadword of an XMM register or of memory: the count, or the
// element's bits if it is more, in every element, for USHL or SSHL.
func (t *translator) vexShiftCount(i *x.Inst, op x.Op) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	if !ok {
		return false
	}
	t.frame()
	h, hhi, ok := t.halves(a[1], wide, vY2)
	if !ok {
		return false
	}
	c, _, ok := t.vexOperand(a[2], false, vY1, vY1, i.MemBytes, false)
	if !ok {
		return false
	}
	size := map[x.Op]uint32{x.PSLLW: 1, x.PSRLW: 1, x.PSRAW: 1, x.PSLLD: 2, x.PSRLD: 2, x.PSRAD: 2,
		x.PSLLQ: 3, x.PSRLQ: 3}[op]
	// The count, or the bits if it is more, by vector instructions,
	// which leave the guest's flags alone; then in every byte, which is
	// what USHL and SSHL take of each element.
	t.emit(0x4e080400 | c<<5 | vY5) // DUP: the count's quadword
	t.dupConst(vY6, 8<<size, 3)
	t.v3(0x6ee03400, vY7, vY5, vY6)   // CMHI: more than the bits
	t.v3(0x6ea01c00, vY5, vY6, vY7)   // BIT: the bits where it is
	t.emit(0x4e010400 | vY5<<5 | vY5) // DUP: its lowest byte
	shl := uint32(0x6e204400)         // USHL
	switch op {
	case x.PSRAW, x.PSRAD:
		shl = 0x4e204400 // SSHL
		fallthrough
	case x.PSRLW, x.PSRLD, x.PSRLQ:
		t.emit(0x6e20b800 | vY5<<5 | vY5) // NEG
	}
	t.v3(shl|size<<22, vY0, h, vY5)
	if wide {
		t.v3(shl|size<<22, vY4, hhi, vY5)
	}
	t.commit(d, wide, vY0, vY4)
	return true
}

// vexMasked translates the masked loads and stores. The table has all of
// their bytes in one page, or the interpreter makes them: then no byte
// that the mask leaves out can fault. A load takes all of them and keeps
// what the mask says; a store writes back what is there but where the mask
// says, which no other task can see in between on one processor.
func (t *translator) vexMasked(i *x.Inst) bool {
	a := i.Args
	size := uint32(2)
	if i.Op == x.VMASKMOVPD || i.Op == x.VPMASKMOVQ {
		size = 3
	}
	cmlt := 0x4e20a800 | size<<22 // CMLT #0: all ones where the sign is set
	n := i.MemBytes
	wide := n == 32
	m, store := a[0].(x.Mem)
	if !store {
		m = a[2].(x.Mem)
	}
	t.frame()
	mlo, mhi, ok := t.halves(a[1], wide, vY2)
	if !ok {
		return false
	}
	va, ok := t.ea(m)
	if !ok {
		return false
	}
	t.lookup(va, n, store, false)
	if wide {
		t.pairq(true, vY1, vY3)
	} else {
		t.loadqx(vY1, t.page, hOff)
	}
	t.emit(cmlt | mlo<<5 | vY0)
	if wide {
		t.emit(cmlt | mhi<<5 | vY4)
	}
	if !store {
		d, _, ok := vecOf(a[0])
		if !ok {
			return false
		}
		t.v3(0x4e201c00, vY0, vY0, vY1) // AND
		if wide {
			t.v3(0x4e201c00, vY4, vY4, vY3)
		}
		t.commit(d, wide, vY0, vY4)
		return true
	}
	s, _, ok := vecOf(a[2])
	if !ok {
		return false
	}
	t.v3(0x6ea01c00, vY1, s, vY0) // BIT: the source's bits where the mask is set
	if wide {
		t.upper(true, vY5, s)
		t.v3(0x6ea01c00, vY3, vY5, vY4)
		t.pairq(false, vY1, vY3)
	} else {
		t.storeqx(vY1, t.page, hOff)
	}
	return true
}

// vexPairs translates VPABS, VPHADD and VPHSUB of words and doublewords
// on each half: ABS, ADDP, and the differences of UZP1 and UZP2.
func (t *translator) vexPairs(i *x.Inst) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	if !ok {
		return false
	}
	size := map[x.Op]uint32{x.VPABSB: 0, x.VPABSW: 1, x.VPABSD: 2, x.VPHADDW: 1, x.VPHADDD: 2, x.VPHSUBW: 1, x.VPHSUBD: 2,
		x.VPHADDSW: 1, x.VPHSUBSW: 1, x.VPSIGNB: 0, x.VPSIGNW: 1, x.VPSIGND: 2}[i.Op] << 22
	t.frame()
	switch i.Op {
	case x.VPABSB, x.VPABSW, x.VPABSD:
		slo, shi, ok := t.vexOperand(a[1], wide, vY1, vY3, i.MemBytes, false)
		if !ok {
			return false
		}
		t.emit(0x4e20b800 | size | slo<<5 | vY0)
		t.emit(0x4e20b800 | size | shi<<5 | vY4)
	default:
		h, hhi, ok := t.halves(a[1], wide, vY2)
		if !ok {
			return false
		}
		slo, shi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
		if !ok {
			return false
		}
		for half, out := range [2]uint32{vY0, vY4} {
			if half == 1 && !wide {
				break
			}
			n, m := []uint32{h, hhi}[half], []uint32{slo, shi}[half]
			switch i.Op {
			case x.VPHADDW, x.VPHADDD:
				t.v3(0x4e20bc00|size, out, n, m) // ADDP
			case x.VPHSUBW, x.VPHSUBD, x.VPHADDSW, x.VPHSUBSW:
				t.v3(0x4e001800|size, out, n, m)                                    // UZP1: the even elements
				t.v3(0x4e005800|size, vY5, n, m)                                    // UZP2: the odd ones
				op := map[x.Op]uint32{x.VPHSUBW: 0x6e208400, x.VPHSUBD: 0x6e208400, // SUB
					x.VPHADDSW: 0x4e200c00, x.VPHSUBSW: 0x4e202c00}[i.Op] // SQADD, SQSUB
				t.v3(op|size, out, out, vY5)
			case x.VPSIGNB, x.VPSIGNW, x.VPSIGND:
				// The first source negated where the second's element is
				// negative, and zeros where it is zero.
				t.emit(0x6e20b800 | size | n<<5 | vY5) // NEG
				t.emit(0x4e20a800 | size | m<<5 | out) // CMLT #0
				t.emit(0x4e209800 | size | m<<5 | vY7) // CMEQ #0
				t.v3(0x6e601c00, out, vY5, n)          // BSL
				t.v3(0x4e601c00, out, out, vY7)        // BIC
			case x.VPMULHRSW:
				// The products of 32 bits, rounded at bit 14 and shifted
				// right by 15: RSHRN.
				t.v3(0x0e60c000, vY5, n, m)       // SMULL
				t.v3(0x4e60c000, vY6, n, m)       // SMULL2
				t.emit(0x0f118c00 | vY5<<5 | out) // RSHRN #15
				t.emit(0x4f118c00 | vY6<<5 | out) // RSHRN2 #15
			case x.VPMADDUBSW:
				// The first source's bytes without sign times the
				// second's with it, in words, and each two of those
				// added with signed saturation.
				t.emit(0x2f08a400 | n<<5 | vY5) // UXTL
				t.emit(0x6f08a400 | n<<5 | vY6) // UXTL2
				t.emit(0x0f08a400 | m<<5 | vY7) // SXTL
				t.v3(0x4e609c00, vY5, vY5, vY7) // MUL
				t.emit(0x4f08a400 | m<<5 | vY7) // SXTL2
				t.v3(0x4e609c00, vY6, vY6, vY7)
				t.v3(0x4e401800, out, vY5, vY6) // UZP1
				t.v3(0x4e405800, vY7, vY5, vY6) // UZP2
				t.v3(0x4e600c00, out, out, vY7) // SQADD
			}
		}
	}
	t.commit(d, wide, vY0, vY4)
	return true
}

// vexMPSAD translates VMPSADBW: on each half, eight sums of the absolute
// differences of four bytes of the first source from eight places with
// the same four bytes of the second, which bits of the constant choose:
// UABDL and UABAL of the first source moved by EXT and of each byte of
// the second in all eight places.
func (t *translator) vexMPSAD(i *x.Inst) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	imm, ok2 := a[3].(x.Imm)
	if !ok || !ok2 {
		return false
	}
	t.frame()
	h, hhi, ok := t.halves(a[1], wide, vY2)
	if !ok {
		return false
	}
	slo, shi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
	if !ok {
		return false
	}
	k := uint32(uint8(imm))
	for half, out := range [2]uint32{vY0, vY4} {
		if half == 1 && !wide {
			break
		}
		n, m := []uint32{h, hhi}[half], []uint32{slo, shi}[half]
		sel := k >> (3 * uint32(half))
		first, second := sel&4, (sel&3)*4
		for b := range uint32(4) {
			t.emit(0x6e000000 | n<<16 | (first+b)<<11 | n<<5 | vY5) // EXT: the first source from there
			t.emit(0x0e010400 | ((second+b)<<1|1)<<16 | m<<5 | vY6) // DUP: one byte of the second
			if b == 0 {
				t.v3(0x2e207000, out, vY5, vY6) // UABDL
			} else {
				t.v3(0x2e205000, out, vY5, vY6) // UABAL
			}
		}
	}
	t.commit(d, wide, vY0, vY4)
	return true
}

// vexMinPos translates VPHMINPOSUW: the least word without sign, and the
// position of the first that has it.
func (t *translator) vexMinPos(i *x.Inst) bool {
	d, _, ok := vecOf(i.Args[0])
	if !ok {
		return false
	}
	s, _, ok := t.vexOperand(i.Args[1], false, vY1, vY1, 16, false)
	if !ok {
		return false
	}
	t.emit(0x6e71a800 | s<<5 | vY5)   // UMINV: the least
	t.emit(0x4e020400 | vY5<<5 | vY6) // DUP of it
	t.v3(0x6e608c00, vY6, s, vY6)     // CMEQ: where it is
	t.movImm(hA, 0x0003000200010000)
	t.emit(0x4e081c00 | hA<<5 | vY7) // INS: the positions
	t.movImm(hA, 0x0007000600050004)
	t.emit(0x4e181c00 | hA<<5 | vY7)
	t.v3(0x4e201c00, vY7, vY7, vY6)   // AND: a position where it is,
	t.v3(0x4ee01c00, vY7, vY7, vY6)   // ORN: all ones elsewhere
	t.emit(0x6e71a800 | vY7<<5 | vY7) // UMINV: the first
	t.emit(0x6f00e400 | vY0)          // MOVI: zeros
	t.ins(1, vY0, 0, vY5, 0)
	t.ins(1, vY0, 1, vY7, 0)
	t.frame()
	t.commit(d, false, vY0, vY0)
	return true
}

// maskStoreBytes translates both encodings of MASKMOVDQU. Once the table
// has all sixteen bytes in one writable page, BIT merges the selected
// source bytes with the bytes already at the destination.
func (t *translator) maskStoreBytes(i *x.Inst) bool {
	v, _, ok := vecOf(i.Args[0])
	mk, _, ok2 := vecOf(i.Args[1])
	if !ok || !ok2 {
		return false
	}
	va, ok := t.address(maskStoreAddress(i), hA)
	if !ok {
		return false
	}
	t.lookup(va, 16, true, false)
	t.loadqx(vY1, t.page, hOff)
	t.emit(0x4e20a800 | mk<<5 | vY0) // CMLT #0
	t.v3(0x6ea01c00, vY1, v, vY0)    // BIT
	t.storeqx(vY1, t.page, hOff)
	return true
}

// vexGather translates the gathers: each element whose element of the
// mask has its sign set, from its own address, which the table has to
// have. The destination and the mask are written when all elements are
// loaded: an element that is not in the table makes the interpreter run
// the instruction from its start.
func (t *translator) vexGather(i *x.Inst) bool {
	a := i.Args
	d, dwide, ok := vecOf(a[0])
	msk, mwide, ok2 := vecOf(a[2])
	mem, ok3 := a[1].(x.Mem)
	if !ok || !ok2 || !ok3 {
		return false
	}
	ix, iwide, ok := vecOf(mem.Index)
	if !ok || i.AddrSize == 32 && (mem.Segment == x.FS || mem.Segment == x.GS) {
		return false
	}
	n := uint32(i.MemBytes) // an element
	w := uint32(4)          // an index
	switch i.Op {
	case x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERQPS, x.VGATHERQPD:
		w = 8
	}
	count := min(16<<b2u(dwide)/n, 16<<b2u(iwide)/w)
	t.frame()
	// The destination as it is in X24 and X28, the mask in X25 and X27,
	// the indexes in X29 and X30.
	t.vmov(vY0, d)
	t.vmov(vY1, msk)
	t.vmov(vY5, ix)
	if dwide {
		t.upper(true, vY4, d)
	}
	if mwide {
		t.upper(true, vY3, msk)
	}
	if iwide {
		t.upper(true, vY6, ix)
	}
	base := mem
	base.Index, base.Scale = 0, 0
	va, ok := t.address(base, hT1)
	if !ok {
		return false
	}
	t.mov(true, hT1, va)
	t.sp = false
	log := func(v uint32) uint32 { return uint32(map[uint32]int{1: 0, 2: 1, 4: 2, 8: 3}[v]) }
	for j := range count {
		at := func(size uint32, lo, hi uint32) (uint32, uint32) {
			if j*size >= 16 {
				return hi, (j*size - 16) / size
			}
			return lo, j * size / size
		}
		mreg, mk := at(n, vY1, vY3)
		if n == 4 {
			t.emit(0x0e003c00 | (mk<<3|4)<<16 | mreg<<5 | hT0) // UMOV W
		} else {
			t.emit(0x4e003c00 | (mk<<4|8)<<16 | mreg<<5 | hT0) // UMOV X
		}
		skip := t.tbz(hT0, 8*n-1)
		ireg, ik := at(w, vY5, vY6)
		if w == 4 {
			t.emit(0x4e002c00 | (ik<<3|4)<<16 | ireg<<5 | hC) // SMOV X
		} else {
			t.emit(0x4e003c00 | (ik<<4|8)<<16 | ireg<<5 | hC) // UMOV X
		}
		t.rrs(opADD, true, hA, hT1, hC, log(uint32(mem.Scale)))
		if i.AddrSize == 32 {
			t.mov(false, hA, hA)
		}
		t.lookup(hA, int(n), false, false)
		t.loadx(int(n), hT0, t.page, hOff)
		dreg, dk := at(n, vY0, vY4)
		t.emit(0x4e001c00 | (dk<<1|1)<<log(n)<<16 | hT0<<5 | dreg) // INS
		t.bind(skip)
	}
	// Zeros above the elements, and in all of the mask.
	t.emit(0x6f00e400 | vY7)
	if count*n == 8 {
		t.ins(3, vY0, 1, vY7, 0)
	}
	hi := uint32(vY4)
	if count*n <= 16 {
		hi = vY7
	}
	t.frame()
	t.vmov(d, vY0)
	t.upper(false, hi, d)
	t.vmov(msk, vY7)
	t.upper(false, vY7, msk)
	return true
}

// vexMove translates the moves of 16 or 32 bytes.
func (t *translator) vexMove(i *x.Inst, align bool) bool {
	dst, src := i.Args[0], i.Args[1]
	dn, dwide, dreg := vecOf(dst)
	sn, swide, sreg := vecOf(src)
	wide := dwide || swide
	size := 16
	if wide {
		size = 32
	}
	switch {
	case dreg && sreg:
		t.frame()
		if wide {
			t.upper(true, vY2, sn)
			t.vmov(dn, sn)
			t.upper(false, vY2, dn)
		} else {
			t.vmov(dn, sn)
			t.clearUpper(dn)
		}
	case dreg:
		m, ok := src.(x.Mem)
		if !ok {
			return false
		}
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, size, false, align)
		t.frame()
		if wide {
			t.pairq(true, dn, vY2)
			t.upper(false, vY2, dn)
		} else {
			t.loadqx(dn, t.page, hOff)
			t.clearUpper(dn)
		}
	case sreg:
		m, ok := dst.(x.Mem)
		if !ok {
			return false
		}
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, size, true, align)
		if wide {
			t.frame()
			t.upper(true, vY2, sn)
			t.pairq(false, sn, vY2)
		} else {
			t.storeqx(sn, t.page, hOff)
		}
	default:
		return false
	}
	return true
}

// mask16 leaves in g the signs of the sixteen bytes of vector s, each in
// its bit. It uses vT0 and hT0.
func (t *translator) mask16(g, s uint32) {
	t.emit(0x6f090400 | s<<5 | vT0) // USHR: each byte's sign to its lowest bit
	t.emit(0x6f191400 | vT0<<5 | vT0)
	t.emit(0x6f321400 | vT0<<5 | vT0)
	t.emit(0x6f641400 | vT0<<5 | vT0)
	t.emit(0x0e013c00 | vT0<<5 | g)   // the lower eight
	t.emit(0x0e113c00 | vT0<<5 | hT0) // the upper
	t.rrs(opORR, false, g, g, hT0, 8)
}

// vexMask translates VPMOVMSKB.
func (t *translator) vexMask(i *x.Inst) bool {
	g, _, _, ok := gpr(i.Args[0].(x.Reg))
	s, wide, ok2 := vecOf(i.Args[1])
	if !ok || !ok2 {
		return false
	}
	if !wide {
		t.mask16(g, s)
		return true
	}
	t.frame()
	t.upper(true, vY2, s)
	// Each negative byte contributes its bit within a group of eight.
	// Three pairwise sums pack the four groups into the low 32 bits.
	t.loadq(vT2, hSt, strBit8)
	t.emit(0x4e20a800 | s<<5 | vT0) // CMLT #0
	t.emit(0x4e20a800 | vY2<<5 | vT1)
	t.v3(vAND, vT0, vT0, vT2)
	t.v3(vAND, vT1, vT1, vT2)
	t.v3(0x4e20bc00, vT0, vT0, vT1) // ADDP .16b
	t.v3(0x4e20bc00, vT0, vT0, vT0)
	t.v3(0x4e20bc00, vT0, vT0, vT0)
	t.emit(0x1e260000 | vT0<<5 | g) // FMOV Wd, Sn
	return true
}

// vexBroadcast translates the broadcasts of an element, from the lowest
// of an XMM register or from memory, and of 16 bytes from memory.
func (t *translator) vexBroadcast(i *x.Inst) bool {
	d, wide, ok := vecOf(i.Args[0])
	if !ok {
		return false
	}
	size := map[x.Op]uint32{x.VPBROADCASTB: 0, x.VPBROADCASTW: 1, x.VPBROADCASTD: 2, x.VPBROADCASTQ: 3,
		x.VBROADCASTSS: 2, x.VBROADCASTSD: 3, x.VBROADCASTI128: 4, x.VBROADCASTF128: 4}[i.Op]
	if s, _, ok := vecOf(i.Args[1]); ok {
		if size == 4 {
			return false
		}
		t.emit(0x4e000400 | (1<<size)<<16 | s<<5 | vY0) // DUP
	} else {
		m, ok := i.Args[1].(x.Mem)
		if !ok {
			return false
		}
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, 1<<size, false, false)
		if size == 4 {
			t.loadqx(vY0, t.page, hOff)
		} else {
			t.rrr(opADD, true, hC, t.page, hOff)
			t.emit(0x4d40c000 | size<<10 | hC<<5 | vY0) // LD1R
		}
	}
	t.frame()
	t.vmov(d, vY0)
	if wide {
		t.upper(false, vY0, d)
	} else {
		t.clearUpper(d)
	}
	return true
}

// vexScalar translates VMOVD and VMOVQ: between an XMM register and a
// general register or memory, and VMOVQ between XMM registers. What they
// write of an XMM register is all of it, with zeros above.
func (t *translator) vexScalar(i *x.Inst) bool {
	dst, src := i.Args[0], i.Args[1]
	n := 4
	wide := uint32(0)
	if i.Op == x.VMOVQ {
		n, wide = 8, 1<<31
	}
	if d, _, ok := vecOf(dst); ok {
		switch s := src.(type) {
		case x.Reg:
			if v, _, ok := vecOf(s); ok {
				t.emit(0x1e604000 | v<<5 | d) // FMOV D: the lower eight bytes
				break
			}
			g, _, _, ok := gpr(s)
			if !ok {
				return false
			}
			t.emit(0x1e270000 | wide | wide>>9 | g<<5 | d) // FMOV from a general register
		case x.Mem:
			va, ok := t.ea(s)
			if !ok {
				return false
			}
			t.lookup(va, n, false, false)
			t.loadfx(n, d, t.page, hOff)
		default:
			return false
		}
		t.frame()
		t.clearUpper(d)
		return true
	}
	s, _, ok := vecOf(src)
	if !ok {
		return false
	}
	switch d := dst.(type) {
	case x.Reg:
		g, _, _, ok := gpr(d)
		if !ok {
			return false
		}
		t.emit(0x1e260000 | wide | wide>>9 | s<<5 | g) // FMOV to a general register
	case x.Mem:
		va, ok := t.ea(d)
		if !ok {
			return false
		}
		t.lookup(va, n, true, false)
		t.storefx(n, s, t.page, hOff)
	default:
		return false
	}
	return true
}

// vexTest translates VPTEST: zero says that the two operands have no bit
// in common, the carry that the second has none outside the first. Every
// other flag is clear.
func (t *translator) vexTest(i *x.Inst) bool {
	d, wide, ok := vecOf(i.Args[0])
	if !ok {
		return false
	}
	if wide {
		t.frame()
	}
	slo, shi, ok := t.vexOperand(i.Args[1], wide, vY1, vY3, 16<<b2u(wide), false)
	if !ok {
		return false
	}
	dhi := d
	if wide {
		t.upper(true, vY2, d)
		dhi = vY2
	}
	t.movImm(hPF, 1)
	t.movImm(hAF, 1)
	t.v3(0x4e201c00, vT1, d, slo) // AND
	t.v3(0x4e601c00, vT2, slo, d) // BIC: the second's bits outside the first
	if wide {
		t.v3(0x4e201c00, vY4, dhi, shi)
		t.v3(0x4ea01c00, vT1, vT1, vY4) // ORR
		t.v3(0x4e601c00, vY4, shi, dhi)
		t.v3(0x4ea01c00, vT2, vT2, vY4)
	}
	switch i.Op {
	case x.VTESTPS, x.VTESTPD:
		// The signs alone: CMLT #0 makes each element of them all ones.
		size := uint32(2)
		if i.Op == x.VTESTPD {
			size = 3
		}
		t.emit(0x4e20a800 | size<<22 | vT1<<5 | vT1)
		t.emit(0x4e20a800 | size<<22 | vT2<<5 | vT2)
	}
	t.emit(0x6e30a800 | vT1<<5 | vT1) // the largest byte
	t.emit(0x1e260000 | vT1<<5 | hA)
	t.emit(0x6e30a800 | vT2<<5 | vT2)
	t.emit(0x1e260000 | vT2<<5 | hC)
	// A sum that is zero for no common bit, and carries if the second
	// has a bit outside the first: the carry is the guest's inverted.
	t.rrr(opSUBS, false, zr, hC, zr)
	t.csetm(hT0, cNE)
	t.cset(hT1, cNE)
	t.rrr(opSUBS, false, zr, hA, zr)
	t.emit(0x1a800400 | hT1<<16 | cEQ<<12 | hT1<<5 | hT1) // one more if not zero
	t.rrr(opADDS, false, zr, hT0, hT1)
	t.carry = false
	return true
}

func b2u(b bool) int {
	if b {
		return 1
	}
	return 0
}

// vexHalves translates the instructions that move halves of 16 bytes:
// VINSERTI128 (V H Wx I), VEXTRACTI128 (Wx V I) and VPERM2I128 (V H W I).
func (t *translator) vexHalves(i *x.Inst) bool {
	a := i.Args
	t.frame()
	switch i.Op {
	case x.VINSERTI128, x.VINSERTF128:
		d, _, ok := vecOf(a[0])
		h, _, ok2 := vecOf(a[1])
		imm, ok3 := a[3].(x.Imm)
		if !ok || !ok2 || !ok3 {
			return false
		}
		s, _, ok := t.vexOperand(a[2], false, vY1, vY1, 16, false)
		if !ok {
			return false
		}
		if imm&1 == 0 {
			t.upper(true, vY2, h)
			t.vmov(d, s)
			t.upper(false, vY2, d)
		} else {
			t.vmov(vY2, s)
			t.vmov(d, h)
			t.upper(false, vY2, d)
		}
	case x.VEXTRACTI128, x.VEXTRACTF128:
		s, _, ok := vecOf(a[1])
		imm, ok2 := a[2].(x.Imm)
		if !ok || !ok2 {
			return false
		}
		half := s
		if imm&1 != 0 {
			t.upper(true, vY0, s)
			half = vY0
		}
		if m, isMem := a[0].(x.Mem); isMem {
			va, ok := t.ea(m)
			if !ok {
				return false
			}
			t.lookup(va, 16, true, false)
			t.storeqx(half, t.page, hOff)
			return true
		}
		d, _, ok := vecOf(a[0])
		if !ok {
			return false
		}
		t.vmov(d, half)
		t.clearUpper(d)
	default: // VPERM2I128
		d, _, ok := vecOf(a[0])
		h, _, ok2 := vecOf(a[1])
		imm, ok3 := a[3].(x.Imm)
		if !ok || !ok2 || !ok3 {
			return false
		}
		slo, shi, ok := t.vexOperand(a[2], true, vY1, vY3, 32, false)
		if !ok {
			return false
		}
		t.upper(true, vY2, h)
		from := [4]uint32{h, vY2, slo, shi}
		k := uint32(uint8(imm))
		for half, out := range [2]uint32{vY0, vY4} {
			sel := k >> (4 * half)
			if sel&8 != 0 {
				t.emit(0x6f00e400 | out)
			} else {
				t.vmov(out, from[sel&3])
			}
		}
		t.vmov(d, vY0)
		t.upper(false, vY4, d)
	}
	return true
}

// vexBlend translates VPBLENDVB, VBLENDVPS and VBLENDVPD (V H W L): the
// bytes, or elements, of the second source where the sign of the mask's is
// set, of the first elsewhere.
func (t *translator) vexBlend(i *x.Inst) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	h, _, ok2 := vecOf(a[1])
	m, _, ok3 := vecOf(a[3])
	if !ok || !ok2 || !ok3 {
		return false
	}
	if wide {
		t.frame()
	}
	slo, shi, ok := t.vexOperand(a[2], wide, vY1, vY3, 16<<b2u(wide), false)
	if !ok {
		return false
	}
	// CMLT #0 makes each element of the mask all ones or zeros by its
	// sign; BSL then takes the second source where it is ones.
	cmlt := map[x.Op]uint32{x.VPBLENDVB: 0x4e20a800, x.VBLENDVPS: 0x4ea0a800, x.VBLENDVPD: 0x4ee0a800}[i.Op]
	blend := func(out, mask, first, second uint32) {
		t.emit(cmlt | mask<<5 | out)
		t.v3(0x6e601c00, out, second, first) // BSL
	}
	if !wide {
		blend(vY0, m, h, slo)
		t.frame()
		t.vmov(d, vY0)
		t.clearUpper(d)
		return true
	}
	t.upper(true, vY2, h)
	t.upper(true, vY4, m)
	blend(vY5, vY4, vY2, shi)
	blend(vY0, m, h, slo)
	t.vmov(d, vY0)
	t.upper(false, vY5, d)
	return true
}

// vexLanes translates an instruction of VEXSSE with the translation of its
// instruction of SSE, on each half: X24 (V24) and X25 for the lower one,
// X26 and X27 for the upper one. Their operands are as the interpreter's
// vexLanes has them.
func (t *translator) vexLanes(i *x.Inst, f SSEForm) bool {
	a := i.Args
	d, wide, ok := vecOf(a[0])
	if !ok {
		return false
	}
	t.frame()
	_, constant := a[2].(x.Imm)
	shift := false
	switch f.Op {
	case x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD, x.PSLLDQ, x.PSRLDQ:
		shift = true
	}
	legacy := x.Inst{Op: f.Op, Mode: 64, AddrSize: 64, DataSize: 32, Len: i.Len}
	var last x.Arg
	switch {
	case shift && constant:
		// What the instruction shifts is its source; the result is
		// where it was.
		s, _, ok := vecOf(a[1])
		if !ok {
			return false
		}
		t.vmov(vY0, s)
		if wide {
			t.upper(true, vY2, s)
		}
		legacy.Args = x.Args{x.X24, a[2]}
	case a[2] == nil || constant:
		lo, hi, ok := t.vexOperand(a[1], wide, vY1, vY3, i.MemBytes, false)
		if !ok {
			return false
		}
		t.vmov(vY1, lo)
		t.vmov(vY3, hi)
		legacy.Args = x.Args{x.X24, x.X25, a[2]}
		last = a[2]
	default:
		h, _, ok := vecOf(a[1])
		if !ok {
			return false
		}
		lo, hi, ok := t.vexOperand(a[2], wide, vY1, vY3, i.MemBytes, false)
		if !ok {
			return false
		}
		t.vmov(vY1, lo)
		t.vmov(vY3, hi)
		t.vmov(vY0, h)
		if wide {
			t.upper(true, vY2, h)
		}
		legacy.Args = x.Args{x.X24, x.X25, a[3]}
		last = a[3]
	}
	if _, isReg := last.(x.Reg); isReg {
		return false
	}
	if !t.vector(&legacy) {
		return false
	}
	if wide {
		// The same on the upper half, with its own constant.
		upper := legacy
		upper.Args[0] = x.X26
		if upper.Args[1] == x.X25 {
			upper.Args[1] = x.X27
		}
		for k, arg := range upper.Args {
			if imm, ok := arg.(x.Imm); ok && !(shift && constant) {
				upper.Args[k] = x.Imm(byte(imm) >> f.Shift)
			}
		}
		if !t.vector(&upper) {
			return false
		}
	}
	// The translations of SSE may have used hT2.
	t.frame()
	t.commit(d, wide, vY0, vY2)
	return true
}

// bmi translates the instructions of BMI1 and BMI2 that the host has an
// instruction or a few for: all but PDEP and PEXT. Those that set
// flags set them only where something reads them, as the interpreter
// does: the sign and zero of the result, a carry of their own, no
// overflow, and PF and AF clear.
func (t *translator) bmi(i *x.Inst) bool {
	a := i.Args
	g, n, _, ok := gpr(a[0].(x.Reg))
	if !ok || n < 4 {
		return false
	}
	wide := n == 8
	w := uint32(8 * n)
	// The operand in ModRM.rm, which may be memory.
	rm := a[2]
	switch i.Op {
	case OpBEXTR, OpBLSI, OpBLSMSK, OpBLSR, OpRORX, OpSARX, OpSHLX, OpSHRX, OpBZHI:
		rm = a[1]
	}
	src, ok := t.value(rm, n, hT0)
	if !ok {
		return false
	}
	// A carry of its own, in hT1: bit 0 is the guest's CF.
	ownCarry := false
	switch i.Op {
	case OpANDN:
		v, _, _, ok := gpr(a[1].(x.Reg))
		if !ok {
			return false
		}
		t.rrr(opBIC, wide, hT2, src, v)
	case OpBLSI:
		t.rrr(opSUB, wide, hT1, zr, src)
		t.rrr(opAND, wide, hT2, src, hT1)
		t.rrr(opSUBS, wide, zr, src, zr)
		t.cset(hT1, cNE)
		ownCarry = true
	case OpBLSMSK, OpBLSR:
		t.addImm(wide, hT1, src, -1, hT1)
		o := uint32(opEOR)
		if i.Op == OpBLSR {
			o = opAND
		}
		t.rrr(o, wide, hT2, src, hT1)
		t.rrr(opSUBS, wide, zr, src, zr)
		t.cset(hT1, cEQ)
		ownCarry = true
	case OpBEXTR, OpBZHI:
		v, _, _, ok := gpr(a[2].(x.Reg))
		if !ok {
			return false
		}
		t.ubfx(false, hT1, v, 0, 8)
		if i.Op == OpBEXTR {
			// Shift out the start bits. A start at or past the width
			// yields zero even though the host's shift count wraps.
			t.shiftv(1, wide, hT0, src, hT1)
			t.addsImm(false, true, zr, hT1, w)
			t.csel(wide, hT0, hT0, zr, cLO)
			src = hT0
			t.ubfx(false, hT1, v, 8, 8) // length
		}
		// Keep the low count bits, or all of them for count >= width.
		t.movImm(hA, ^uint64(0))
		t.shiftv(0, wide, hA, hA, hT1)
		t.rrr(opBIC, wide, hT2, src, hA)
		t.addsImm(true, true, zr, hT1, w)
		t.csel(wide, hT2, src, hT2, cHS)
		if i.Op == OpBZHI {
			t.cset(hT1, cHS)
			ownCarry = true
		}
	case OpSARX, OpSHLX, OpSHRX:
		v, _, _, ok := gpr(a[2].(x.Reg))
		if !ok {
			return false
		}
		kind := map[x.Op]uint32{OpSHLX: 0, OpSHRX: 1, OpSARX: 2}[i.Op]
		t.shiftv(kind, wide, g, src, v)
		return true
	case OpRORX:
		imm, ok := a[2].(x.Imm)
		if !ok {
			return false
		}
		t.ror(wide, g, src, uint32(imm)&(w-1))
		return true
	case OpMULX:
		// The halves of RDX times the source: the lower to the second
		// operand, then the upper to the first, which wins if both are
		// one register.
		lo, _, _, ok := gpr(a[1].(x.Reg))
		if !ok {
			return false
		}
		if wide {
			t.emit(0x9bc07c00 | src<<16 | 2<<5 | hT1) // UMULH
			t.emit(0x9b007c00 | src<<16 | 2<<5 | hT2) // MUL
		} else {
			t.emit(0x9ba07c00 | src<<16 | 2<<5 | hT2) // UMULL
			t.lsr(true, hT1, hT2, 32)
		}
		t.mov(wide, lo, hT2)
		t.mov(wide, g, hT1)
		return true
	default:
		return false
	}
	if t.need != 0 {
		t.rrr(opANDS, wide, zr, hT2, hT2)
		t.carry = true
		if ownCarry {
			t.flagBit(flagC, hT1, 0)
		}
		if t.parity {
			t.movImm(hPF, 1)
			t.movImm(hAF, 1)
		}
	}
	t.mov(wide, g, hT2)
	return true
}
