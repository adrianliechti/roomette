package x64

import (
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// The instructions of AVX-512 on an ARM64 host: those with an EVEX
// prefix, and the VEX instructions of the opmask registers.
//
// A vector of 512 bits is four of 128 bits, its chunks, and an instruction
// on one computes each chunk with the host's instruction for 128 bits, as
// one of AVX on 256 bits computes each half (translate_vex_arm64.go). The
// lowest chunk of ZMM0 to ZMM15 is the XMM register in V0 to V15; the rest
// of them, ZMM16 to ZMM31 whole and the opmask registers K0 to K7 stay in
// the task's register frame, where the interpreter has them too: the host
// has no vector register to spare for them.
//
// An opmask register is a general register's worth of bits in the frame.
// An instruction with an opmask turns the bits of each chunk's elements
// into a vector of all ones or zeros (maskChunk), which BIT and AND then
// apply. A comparison into an opmask register narrows its vectors of ones
// and zeros to a byte for each element and adds up those bytes, each
// weighted by its place, into a general register (movemask). The
// instructions of the opmask registers are those of general registers. A
// comparison leaves what it wrote in a general register too, where the
// instruction right after it takes it if it reads that opmask register, as
// KMOVD after VPCMPEQB does in most code that compares.
//
// What an instruction writes is written when all of it is computed, so
// that one that starts again on the interpreter finds its operands as they
// were. Memory is looked up whole: where the table does not have all of an
// operand that an opmask selects elements of, the interpreter runs the
// instruction, which reads and writes only those elements. Floating point
// is computed with the elements that the opmask leaves out made ones,
// which raise no exception, and otherwise as for VEX instructions
// (translate_vexfp_arm64.go).

// Scratch vectors of EVEX instructions, which share them with the VEX
// instructions and the packed string comparisons: none of those runs while
// one of these does.
const (
	vE0  = 19 + iota // a chunk of a source
	vE1              // of another
	vE2              // of the opmask, as ones and zeros
	vE3              // the weights of its bits
	vE4              // the indexes of its bytes, or zeros
	vMem = vY0       // V24 to V27: the chunks of memory
	vRes = vY4       // V28 to V31: the chunks of a result
)

// The constants that the opmasks need are in the state from this slot on,
// with those of the packed string comparisons (strConsts): the byte of a
// mask of 16 bits that each byte of a chunk takes its bit from, and the bit
// of each doubleword and quadword.
const (
	slotEvexConst = 34
	evexIdx8      = 8 * slotEvexConst
	evexBit32     = evexIdx8 + 16
	evexBit64     = evexBit32 + 16
)

// evexConsts puts the constants of the opmasks in the state.
func (e *engine) evexConsts() {
	s := e.st.slot[slotEvexConst:]
	s[0], s[1] = 0, 0x0101010101010101
	s[2], s[3] = 0x0000000200000001, 0x0000000800000004
	s[4], s[5] = 1, 2
}

// A kHold is an opmask register that the instruction before wrote, whose
// bits a general register has too.
type kHold struct {
	ok  bool
	at  int // the instruction that may take them
	k   uint32
	reg uint32
}

// zmmAt is where the frame has chunk c of ZMM register n, and kAt where it
// has opmask register k.
func zmmAt(n uint32, c int) int { return frameXMM + 64*int(n) + 16*c }
func kAt(k uint32) int          { return frameK + 8*int(k) }

// zget returns a vector with chunk c of ZMM register n: its XMM register,
// or tmp loaded from the frame, which hT2 has.
func (t *translator) zget(n uint32, c int, tmp uint32) uint32 {
	if n < 16 && c == 0 {
		return n
	}
	t.loadq(tmp, hT2, zmmAt(n, c))
	return tmp
}

// zput writes vector v to chunk c of ZMM register n.
func (t *translator) zput(n uint32, c int, v uint32) {
	if n < 16 && c == 0 {
		t.vmov(n, v)
		return
	}
	t.storeq(v, hT2, zmmAt(n, c))
}

// zwrite writes the chunks rs to ZMM register n, and zeros above them. It
// uses vE4 and hC. The XMM register is written last: the other chunks may
// be what it has.
func (t *translator) zwrite(n uint32, rs []uint32) {
	from := 0
	if n < 16 {
		from = 1
	}
	if len(rs) < 4 {
		t.emit(0x6f00e400 | vE4) // MOVI: zeros
	}
	t.zstore(n, from, func(c int) uint32 {
		if c < len(rs) {
			return rs[c]
		}
		return vE4
	})
	if n < 16 {
		t.vmov(n, rs[0])
	}
}

// zstore stores chunks from to 3 of ZMM register n, what chunk says of
// each, two at a time where it can.
func (t *translator) zstore(n uint32, from int, chunk func(int) uint32) {
	base, off := uint32(hT2), zmmAt(n, 0)
	if from == 0 && off+48 > 1008 {
		t.addImm(true, hC, hT2, int64(off), hC)
		base, off = hC, 0
	}
	pairs := off+48 <= 1008
	for c := from; c < 4; {
		if pairs && c < 3 {
			t.emit(0xad000000 | uint32((off+16*c)/16)<<15 | chunk(c+1)<<10 | base<<5 | chunk(c)) // STP Q
			c += 2
			continue
		}
		t.storeq(chunk(c), base, off+16*c)
		c++
	}
}

// memChunks loads or stores the n chunks in rs at the host's address of
// the bytes that lookup found.
func (t *translator) memChunks(load bool, rs []uint32) {
	op := uint32(0xad000000) // STP Q
	if load {
		op = 0xad400000
	}
	switch len(rs) {
	case 1:
		if load {
			t.loadqx(rs[0], t.page, hOff)
		} else {
			t.storeqx(rs[0], t.page, hOff)
		}
	case 2:
		t.rrr(opADD, true, hC, t.page, hOff)
		t.emit(op | rs[1]<<10 | hC<<5 | rs[0])
	default:
		t.rrr(opADD, true, hC, t.page, hOff)
		t.emit(op | rs[1]<<10 | hC<<5 | rs[0])
		t.emit(op | 2<<15 | rs[3]<<10 | hC<<5 | rs[2])
	}
}

// An evexVec is a vector operand of an EVEX instruction: register n, or
// memory that the vectors in mem have, a chunk each, or the element that
// EVEX.b broadcasts in all of them.
type evexVec struct {
	reg bool
	n   uint32
	mem [4]uint32
}

// chunk returns a vector with chunk c of v, loaded into tmp from the frame
// if it is there.
func (t *translator) chunk(v evexVec, c int, tmp uint32) uint32 {
	if v.reg {
		return t.zget(v.n, c, tmp)
	}
	return v.mem[c]
}

// evexSource makes vector operand a of i ready to be read: a register as it
// is, or memory of size bytes looked up and loaded into vectors from base
// on; an element that EVEX.b broadcasts into base alone, in each element.
func (t *translator) evexSource(i *x.Inst, a x.Arg, size int, base uint32, align bool) (evexVec, bool) {
	if n, _, ok := VectorReg(a); ok {
		return evexVec{reg: true, n: uint32(n)}, true
	}
	m, ok := a.(x.Mem)
	if !ok {
		return evexVec{}, false
	}
	va, ok := t.ea(m)
	if !ok {
		return evexVec{}, false
	}
	var v evexVec
	if i.Broadcast {
		t.lookup(va, i.MemBytes, false, false)
		t.rrr(opADD, true, hC, t.page, hOff)
		t.emit(0x4d40c000 | uint32(bits.TrailingZeros(uint(i.MemBytes)))<<10 | hC<<5 | base) // LD1R
		v.mem = [4]uint32{base, base, base, base}
	} else {
		t.lookup(va, size, false, align)
		for c := range v.mem {
			v.mem[c] = base + uint32(c)
		}
		if size >= 16 {
			t.memChunks(true, v.mem[:size/16])
		} else {
			t.loadfx(size, base, t.page, hOff)
		}
	}
	// The instruction may start again after a look at the table, from Go,
	// whose control of floating point is not the guest's.
	t.fpOn = false
	return v, true
}

// loadMask puts the opmask of i in hT1, and in vE3 and vE4 the constants
// that maskChunk needs for elements of e bytes, and reports whether i has
// one. hT2 has the frame.
func (t *translator) loadMask(i *x.Inst, e int) bool {
	m := evexMask(i)
	if m == 0 || e == 0 {
		return false
	}
	t.load(8, hT1, hT2, kAt(uint32(m)))
	t.maskConsts(e)
	return true
}

// maskConsts loads the constants of maskChunk for elements of e bytes.
func (t *translator) maskConsts(e int) {
	switch e {
	case 8:
		t.loadq(vE3, hSt, evexBit64)
	case 4:
		t.loadq(vE3, hSt, evexBit32)
	case 2:
		t.loadq(vE3, hSt, strBit16)
	default:
		t.loadq(vE3, hSt, strBit8)
		t.loadq(vE4, hSt, evexIdx8)
	}
}

// maskChunk makes each element of e bytes of vector v all ones where the
// opmask in hT1 selects the same element of chunk c, zeros elsewhere: its
// bits in each element, tested against that element's own. It uses hC.
func (t *translator) maskChunk(v uint32, e, c int) {
	src := uint32(hT1)
	if c > 0 {
		t.lsr(true, hC, hT1, uint32(c*16/e))
		src = hC
	}
	switch e {
	case 8:
		t.emit(0x4e080c00 | src<<5 | v) // DUP .2D
		t.v3(0x4ee08c00, v, v, vE3)     // CMTST .2D
	case 4:
		t.emit(0x4e040c00 | src<<5 | v) // DUP .4S
		t.v3(0x4ea08c00, v, v, vE3)
	case 2:
		t.emit(0x4e020c00 | src<<5 | v) // DUP .8H
		t.v3(0x4e608c00, v, v, vE3)
	default:
		t.emit(0x1e270000 | src<<5 | v) // FMOV S from a general register
		t.v3(0x4e000000, v, v, vE4)     // TBL: the low byte to the first eight
		t.v3(0x4e208c00, v, v, vE3)
	}
}

// evexCommit writes the chunks rs of the result of i to its destination,
// ZMM register d: all of it where i has no opmask, else the elements of e
// bytes that it selects, the others as they were or, with EVEX.z, zeros;
// and zeros above them. hT2 has the frame. The chunks rs may be any vector
// registers but vE2 to vE4: the XMM register of d, which is written last,
// too.
func (t *translator) evexCommit(i *x.Inst, d uint32, rs []uint32, e int) {
	if !t.loadMask(i, e) {
		t.zwrite(d, rs)
		return
	}
	if len(rs) < 4 {
		t.emit(0x6f00e400 | vE2) // MOVI: zeros, before the masks
		t.zstore(d, len(rs), func(int) uint32 { return vE2 })
	}
	for c := len(rs) - 1; c >= 0; c-- {
		r := rs[c]
		t.maskChunk(vE2, e, c)
		switch {
		case i.Zeroing:
			t.v3(vAND, vE0, r, vE2)
			t.zput(d, c, vE0)
		case d < 16 && c == 0:
			t.v3(0x6ea01c00, d, r, vE2) // BIT
		default:
			t.loadq(vE0, hT2, zmmAt(d, c))
			t.v3(0x6ea01c00, vE0, r, vE2)
			t.storeq(vE0, hT2, zmmAt(d, c))
		}
	}
}

// evexStore writes the chunks rs to memory operand m of i, of len(rs)
// chunks: where it has an opmask, the elements of e bytes that it
// selects, by writing back what memory has in the others. Among several
// CPUs that is not one step, and the interpreter does it. hT2 has the
// frame.
func (t *translator) evexStore(i *x.Inst, m x.Mem, rs []uint32, e int, align bool) bool {
	masked := evexMask(i) != 0 && e != 0
	if masked && t.e.c.shared {
		return false
	}
	va, ok := t.ea(m)
	if !ok {
		return false
	}
	t.lookup(va, 16*len(rs), true, align)
	if !masked {
		t.memChunks(false, rs)
		return true
	}
	old := []uint32{vMem, vMem + 1, vMem + 2, vMem + 3}[:len(rs)]
	t.memChunks(true, old)
	t.loadMask(i, e)
	for c, r := range rs {
		t.maskChunk(vE2, e, c)
		t.v3(0x6ea01c00, old[c], r, vE2) // BIT
	}
	t.memChunks(false, old)
	return true
}

// alignedMove reports whether i is a move of AVX or AVX-512 with memory
// that has to be aligned to its size, which faults where it is not: as an
// access of a group too (lookup), which keeps the flags for that.
func alignedMove(i *x.Inst) bool {
	switch {
	case IsEVEX(i):
		if evexOf(i).flags&efAligned == 0 {
			return false
		}
	case IsVEX(i):
		switch i.Op {
		case x.VMOVDQA, x.VMOVAPS, x.VMOVAPD, x.VMOVNTDQ, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQA:
		default:
			return false
		}
	default:
		return false
	}
	for _, a := range i.Args {
		if _, ok := a.(x.Mem); ok {
			return true
		}
	}
	return false
}

// evexOffered reports whether the guest CPU that translated code runs for,
// which is offered SupportedISA, has the EVEX instruction i: as
// CPU.evexEnabled, whose test of XCR0 hostUsable makes.
func evexOffered(i *x.Inst) bool {
	f := evexOf(i)
	need := isaAVX512F | [...]uint64{evexDQ: isaAVX512DQ, evexBW: isaAVX512BW, evexCD: isaAVX512CD}[f.feat]
	if f.vl&4 != 0 && evexVL(i) < 64 {
		need |= isaAVX512VL
	}
	return SupportedISA&need == need
}

// Kinds of EVEX instructions, by how evex translates them.
const (
	ekMove = iota + 1
	ekWord
	ekCompare
	ekTernary
	ekBroadcast
	ekExtract
	ekInsert
	ekAlign
	ekShuffle
	ekWiden
	ekShift
	ekFloat
	ekFMA
	ekLanes
	ekScalar
	ekMinMax
	ekAbs
	ekPermute
	ekConvert
	ekFCompare
	ekBlend
	ekMaskVector
	ekNarrow
	ekVarShift
)

// evexWords is the host's instruction on each chunk for the EVEX
// instructions of V H W that have one: with the first source as its first
// operand, or as its second if swap says so. evexKinds says how evex
// translates each EVEX instruction that it does. Both are made from
// evexTable, which evex.go's init function makes before this file's runs.
var (
	evexWords map[x.Op]packedOp
	evexKinds map[x.Op]int
)

func init() {
	evexWords = evexWordsOf()
	evexKinds = evexKindsOf()
}

func evexWordsOf() map[x.Op]packedOp {
	m := map[x.Op]packedOp{
		x.VPANDD: {word: vAND}, x.VPANDQ: {word: vAND}, x.VPORD: {word: vORR}, x.VPORQ: {word: vORR},
		x.VPXORD: {word: vEOR}, x.VPXORQ: {word: vEOR},
		x.VPANDND: {word: vBIC, swap: true}, x.VPANDNQ: {word: vBIC, swap: true},
	}
	for _, f := range evexTable {
		s, ok := VEXSSE[f.op]
		if !ok || f.args[0]&15 != eV || f.args[1]&15 != eH || f.args[2]&15 != eW || f.n != 3 {
			continue
		}
		if p, ok := packedOps[s.Op]; ok {
			m[f.op] = p
		}
	}
	return m
}

func evexKindsOf() map[x.Op]int {
	m := map[x.Op]int{}
	for op := range evexWords {
		m[op] = ekWord
	}
	set := func(kind int, ops ...x.Op) {
		for _, op := range ops {
			m[op] = kind
		}
	}
	set(ekMove, x.VMOVDQU8, x.VMOVDQU16, x.VMOVDQU32, x.VMOVDQU64, x.VMOVDQA32, x.VMOVDQA64,
		x.VMOVUPS, x.VMOVUPD, x.VMOVAPS, x.VMOVAPD, x.VMOVNTDQ, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQA)
	set(ekCompare, x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ, x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ,
		x.VPCMPEQB, x.VPCMPEQW, x.VPCMPEQD, x.VPCMPEQQ, x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ,
		x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ, x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ)
	set(ekTernary, x.VPTERNLOGD, x.VPTERNLOGQ)
	set(ekBroadcast, x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ, x.VBROADCASTSS, x.VBROADCASTSD,
		x.VBROADCASTF32X2, x.VBROADCASTI32X2, x.VBROADCASTF32X4, x.VBROADCASTI32X4, x.VBROADCASTF64X2, x.VBROADCASTI64X2,
		x.VBROADCASTF32X8, x.VBROADCASTI32X8, x.VBROADCASTF64X4, x.VBROADCASTI64X4)
	set(ekExtract, x.VEXTRACTF32X4, x.VEXTRACTI32X4, x.VEXTRACTF64X2, x.VEXTRACTI64X2,
		x.VEXTRACTF32X8, x.VEXTRACTI32X8, x.VEXTRACTF64X4, x.VEXTRACTI64X4)
	set(ekInsert, x.VINSERTF32X4, x.VINSERTI32X4, x.VINSERTF64X2, x.VINSERTI64X2,
		x.VINSERTF32X8, x.VINSERTI32X8, x.VINSERTF64X4, x.VINSERTI64X4)
	set(ekAlign, x.VALIGND, x.VALIGNQ)
	set(ekShuffle, x.VSHUFF32X4, x.VSHUFF64X2, x.VSHUFI32X4, x.VSHUFI64X2)
	set(ekWiden, x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
		x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ)
	set(ekShift, x.VPSLLW, x.VPSLLD, x.VPSLLQ, x.VPSRLW, x.VPSRLD, x.VPSRLQ, x.VPSRAW, x.VPSRAD, x.VPSRAQ,
		x.VPROLD, x.VPROLQ, x.VPRORD, x.VPRORQ)
	set(ekFloat, x.VADDPS, x.VADDPD, x.VSUBPS, x.VSUBPD, x.VMULPS, x.VMULPD, x.VDIVPS, x.VDIVPD,
		x.VMINPS, x.VMINPD, x.VMAXPS, x.VMAXPD, x.VSQRTPS, x.VSQRTPD)
	for op, sh := range FMAShapes {
		if !sh.Scalar {
			m[op] = ekFMA
		}
	}
	set(ekLanes, x.VPSHUFD, x.VPSHUFHW, x.VPSHUFLW, x.VPSHUFB, x.VPALIGNR, x.VSHUFPS, x.VSHUFPD,
		x.VPACKSSWB, x.VPACKSSDW, x.VPACKUSWB, x.VPACKUSDW, x.VPMULUDQ, x.VPMULDQ, x.VPMULHW, x.VPMULHUW,
		x.VPMADDWD, x.VPSADBW, x.VMOVSLDUP, x.VMOVSHDUP, x.VMOVDDUP, x.VPSLLDQ, x.VPSRLDQ,
		x.VADDSS, x.VADDSD, x.VSUBSS, x.VSUBSD, x.VMULSS, x.VMULSD, x.VDIVSS, x.VDIVSD,
		x.VMINSS, x.VMINSD, x.VMAXSS, x.VMAXSD, x.VSQRTSS, x.VSQRTSD)
	set(ekScalar, x.VMOVD, x.VMOVQ)
	set(ekMinMax, x.VPMINSQ, x.VPMINUQ, x.VPMAXSQ, x.VPMAXUQ)
	set(ekAbs, x.VPABSB, x.VPABSW, x.VPABSD, x.VPABSQ)
	set(ekPermute, x.VPERMD, x.VPERMPS, x.VPERMQ, x.VPERMPD, x.VPERMW,
		x.VPERMI2W, x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD,
		x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD)
	set(ekConvert, x.VCVTDQ2PS, x.VCVTUDQ2PS, x.VCVTQQ2PD, x.VCVTUQQ2PD,
		x.VCVTPS2DQ, x.VCVTTPS2DQ, x.VCVTPD2QQ, x.VCVTTPD2QQ)
	set(ekFCompare, x.VCMPPS, x.VCMPPD)
	set(ekBlend, x.VPBLENDMB, x.VPBLENDMW, x.VPBLENDMD, x.VPBLENDMQ, x.VBLENDMPS, x.VBLENDMPD)
	set(ekMaskVector, x.VPMOVM2B, x.VPMOVM2W, x.VPMOVM2D, x.VPMOVM2Q, x.VPMOVB2M, x.VPMOVW2M, x.VPMOVD2M, x.VPMOVQ2M)
	for op := range evexNarrowing {
		m[op] = ekNarrow
	}
	set(ekVarShift, x.VPSLLVW, x.VPSLLVD, x.VPSLLVQ, x.VPSRLVW, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVW, x.VPSRAVD, x.VPSRAVQ,
		x.VPROLVD, x.VPROLVQ, x.VPRORVD, x.VPRORVQ)
	return m
}

// evexArm64 reports whether the translator has a translation of the EVEX
// instruction i: what it says in translatable. With registers and EVEX.b,
// which control the floating point, it is the interpreter's.
func evexArm64(i *x.Inst) bool {
	if !evexOffered(i) || i.SAE {
		return false
	}
	kind := evexKinds[i.Op]
	switch kind {
	case 0:
		return false
	case ekShift:
		// By a constant; by the count in a vector register it is the
		// interpreter's.
		_, constant := i.Args[2].(x.Imm)
		return constant
	case ekNarrow:
		// With an opmask, a result of less than a chunk is the
		// interpreter's: evexCommit and evexStore select in whole chunks.
		if evexMask(i) != 0 && evexVL(i)*evexElem(i)/evexNarrowing[i.Op].from < 16 {
			return false
		}
	case ekLanes:
		if evexOf(i).flags&efScalar != 0 && evexMask(i) != 0 {
			// An opmask that leaves out the one element of a scalar
			// instruction keeps it from raising anything.
			return false
		}
	}
	return true
}

// evex translates the EVEX instruction i, if it can.
func (t *translator) evex(i *x.Inst) bool {
	if !evexArm64(i) {
		return false
	}
	switch evexKinds[i.Op] {
	case ekMove:
		return t.evexMove(i)
	case ekWord:
		p := evexWords[i.Op]
		return t.evexWord(i, p.word, p.swap)
	case ekCompare:
		return t.evexCompare(i)
	case ekTernary:
		return t.evexTernary(i)
	case ekBroadcast:
		return t.evexBroadcast(i)
	case ekExtract:
		return t.evexExtract(i)
	case ekInsert:
		return t.evexInsert(i)
	case ekAlign:
		return t.evexAlign(i)
	case ekShuffle:
		return t.evexShuffle(i)
	case ekWiden:
		return t.evexWiden(i)
	case ekShift:
		return t.evexShift(i)
	case ekFloat:
		return t.evexFloat(i)
	case ekFMA:
		return t.evexFMA(i)
	case ekLanes:
		return t.evexLanes(i, VEXSSE[i.Op])
	case ekScalar:
		return t.evexScalar(i)
	case ekMinMax, ekAbs:
		return t.evexInteger(i)
	case ekPermute:
		return t.evexPermute(i)
	case ekConvert:
		return t.evexConvert(i)
	case ekFCompare:
		return t.evexFCompare(i)
	case ekBlend:
		return t.evexBlend(i)
	case ekMaskVector:
		return t.evexMaskVector(i)
	case ekNarrow:
		return t.evexNarrow(i)
	case ekVarShift:
		return t.evexVarShift(i)
	}
	return false
}

// evexDest returns the destination of i, a ZMM register, and the chunks
// that its vector length has.
func evexDest(i *x.Inst) (d uint32, nc int, ok bool) {
	n, size, ok := VectorReg(i.Args[0])
	return uint32(n), size / 16, ok
}

// evexElem is the bytes of an element of i that its opmask selects.
func evexElem(i *x.Inst) int { return int(evexOf(i).elem) }

// evexMove translates the moves of whole vectors, between registers or
// with memory, with an opmask or without.
func (t *translator) evexMove(i *x.Inst) bool {
	a := i.Args
	e := evexElem(i)
	align := evexOf(i).flags&efAligned != 0
	nc := evexVL(i) / 16
	var rs [4]uint32
	if d, _, ok := VectorReg(a[0]); ok {
		src, ok := t.evexSource(i, a[1], 16*nc, vMem, align)
		if !ok {
			return false
		}
		t.frame()
		for c := range nc {
			rs[c] = t.chunk(src, c, vRes+uint32(c))
		}
		t.evexCommit(i, uint32(d), rs[:nc], e)
		return true
	}
	m, ok := a[0].(x.Mem)
	s, _, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	t.frame()
	for c := range nc {
		rs[c] = t.zget(uint32(s), c, vRes+uint32(c))
	}
	return t.evexStore(i, m, rs[:nc], e, align)
}

// evexWord translates an instruction of V H W with the host's instruction
// word on each chunk: with the first source as its first operand, or as
// its second if swap says so.
func (t *translator) evexWord(i *x.Inst, word uint32, swap bool) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	direct := evexMask(i) == 0 || evexElem(i) == 0
	var rs [4]uint32
	for c := range nc {
		r := vRes + uint32(c)
		if direct && d < 16 && c == 0 {
			// Nothing reads the chunk after this.
			r = d
		}
		rs[c] = r
		if w.reg && w.n == uint32(h) && word == vEOR {
			t.emit(0x6f00e400 | r) // MOVI: zeros, of a register with itself
			continue
		}
		first, second := t.zget(uint32(h), c, vE0), uint32(0)
		if w.reg && w.n == uint32(h) {
			second = first
		} else {
			second = t.chunk(w, c, vE1)
		}
		if swap {
			first, second = second, first
		}
		t.v3(word, r, first, second)
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexInteger translates the instructions on integers of one or two
// sources that take the host a few instructions on each chunk: the least
// and the most of quadwords, with a comparison and BSL, and the absolute
// values.
func (t *translator) evexInteger(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	if !ok {
		return false
	}
	unary := a[2] == nil
	var hv evexVec
	if !unary {
		h, _, ok := VectorReg(a[1])
		if !ok {
			return false
		}
		hv = evexVec{reg: true, n: uint32(h)}
	}
	src := a[2]
	if unary {
		src = a[1]
	}
	w, ok := t.evexSource(i, src, evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	var rs [4]uint32
	for c := range nc {
		r := vRes + uint32(c)
		wc := t.chunk(w, c, vE1)
		switch i.Op {
		case x.VPABSB, x.VPABSW, x.VPABSD, x.VPABSQ:
			size := map[x.Op]uint32{x.VPABSB: 0, x.VPABSW: 1, x.VPABSD: 2, x.VPABSQ: 3}[i.Op]
			t.emit(0x4e20b800 | size<<22 | wc<<5 | r) // ABS
		default:
			hc := t.chunk(hv, c, vE0)
			cmp := uint32(0x4ee03400) // CMGT .2D
			if i.Op == x.VPMINUQ || i.Op == x.VPMAXUQ {
				cmp = 0x6ee03400 // CMHI .2D
			}
			t.v3(cmp, r, hc, wc)
			if i.Op == x.VPMINSQ || i.Op == x.VPMINUQ {
				t.v3(0x6e601c00, r, wc, hc) // BSL: the second where the first is more
			} else {
				t.v3(0x6e601c00, r, hc, wc)
			}
		}
		rs[c] = r
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexTernary translates VPTERNLOGD and VPTERNLOGQ.
func (t *translator) evexTernary(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	imm, ok3 := a[3].(x.Imm)
	if !ok || !ok2 || !ok3 {
		return false
	}
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	var rs [4]uint32
	for c := range nc {
		r := vRes + uint32(c)
		t.ternary(r, t.zget(d, c, vE2), t.zget(uint32(h), c, vE0), t.chunk(w, c, vE1), vE3, uint8(imm))
		rs[c] = r
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// ternary computes into r, which is none of a, b and c, the function of
// three bits that imm tabulates at a<<2 | b<<1 | c, of each bit of a, b
// and c: as the function of b and c where a is set and the one where it is
// clear, put together by one more instruction. It may use tmp.
func (t *translator) ternary(r, a, b, c, tmp uint32, imm uint8) {
	f1, f0 := imm>>4, imm&15
	switch {
	case f1 == f0:
		t.vmov(r, t.ternary2(r, b, c, f0))
	case f0 == 0:
		t.v3(vAND, r, t.ternary2(r, b, c, f1), a)
	case f1 == 0:
		t.v3(vBIC, r, t.ternary2(r, b, c, f0), a)
	case f1 == 15:
		t.v3(vORR, r, a, t.ternary2(r, b, c, f0))
	case f0 == 15:
		t.v3(0x4ee01c00, r, t.ternary2(r, b, c, f1), a) // ORN
	case f1 == 15^f0:
		t.v3(vEOR, r, a, t.ternary2(r, b, c, f0))
	default:
		t.vmov(r, t.ternary2(r, b, c, f0))
		t.v3(0x6ea01c00, r, t.ternary2(tmp, b, c, f1), a) // BIT
	}
}

// ternary2 returns a vector with the function of two bits that f tabulates
// at b<<1 | c, of each bit of b and c: one of them, or r computed.
func (t *translator) ternary2(r, b, c uint32, f uint8) uint32 {
	not := func() { t.emit(0x6e205800 | r<<5 | r) }
	switch f {
	case 0:
		t.emit(0x6f00e400 | r) // MOVI: zeros
	case 15:
		t.emit(0x6f07e7e0 | r) // MOVI: ones
	case 0xc:
		return b
	case 0xa:
		return c
	case 0x3:
		t.emit(0x6e205800 | b<<5 | r)
	case 0x5:
		t.emit(0x6e205800 | c<<5 | r)
	case 0x8:
		t.v3(vAND, r, b, c)
	case 0xe:
		t.v3(vORR, r, b, c)
	case 0x6:
		t.v3(vEOR, r, b, c)
	case 0x9:
		t.v3(vEOR, r, b, c)
		not()
	case 0x4:
		t.v3(vBIC, r, b, c)
	case 0x2:
		t.v3(vBIC, r, c, b)
	case 0xd:
		t.v3(0x4ee01c00, r, b, c) // ORN
	case 0xb:
		t.v3(0x4ee01c00, r, c, b)
	case 0x7:
		t.v3(vAND, r, b, c)
		not()
	case 0x1:
		t.v3(vORR, r, b, c)
		not()
	}
	return r
}

// evexCompare translates the comparisons of integers into an opmask
// register: each chunk's with the host's, the elements of all ones or
// zeros that it makes then the bits of a general register. The opposites
// of the host's comparisons are their bits inverted.
func (t *translator) evexCompare(i *x.Inst) bool {
	a := i.Args
	kr, ok := a[0].(x.Reg)
	h, size, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	k := uint32(kr - x.K0)
	e := evexElem(i)
	nc := size / 16
	n := nc * 16 / e // elements
	esz := uint32(bits.TrailingZeros(uint(e)))
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	// The predicate: EQ, LT, LE, FALSE, NE, NLT, NLE and TRUE.
	p, signed := 0, true
	switch i.Op {
	case x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ:
		p = 6
	case x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ, x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ:
		imm, ok := a[3].(x.Imm)
		if !ok {
			return false
		}
		p = int(imm) & 7
		signed = i.Op == x.VPCMPB || i.Op == x.VPCMPW || i.Op == x.VPCMPD || i.Op == x.VPCMPQ
	}
	gt, ge := uint32(0x4e203400), uint32(0x4e203c00) // CMGT, CMGE
	if !signed {
		gt, ge = 0x6e203400, 0x6e203c00 // CMHI, CMHS
	}
	// The host's comparison, its operands swapped, and whether its bits
	// are the opposite of the predicate's.
	var word uint32
	swap, invert := false, false
	switch i.Op {
	case x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ:
		word = 0x4e208c00 // CMTST
	case x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ:
		word, invert = 0x4e208c00, true
	default:
		switch p {
		case 0, 4:
			word, invert = 0x6e208c00, p == 4 // CMEQ
		case 1:
			word, swap = gt, true
		case 2:
			word, swap = ge, true
		case 5:
			word = ge
		case 6:
			word = gt
		}
	}
	r := uint32(hT0)
	t.frame()
	if p == 3 || p == 7 {
		t.movImm(r, 0)
		if p == 7 {
			t.movImm(r, 1<<n-1)
		}
	} else {
		var rs [4]uint32
		for c := range nc {
			first, second := t.zget(uint32(h), c, vE0), uint32(0)
			if w.reg && w.n == uint32(h) {
				second = first
			} else {
				second = t.chunk(w, c, vE1)
			}
			if swap {
				first, second = second, first
			}
			rs[c] = vRes + uint32(c)
			t.v3(word|esz<<22, rs[c], first, second)
		}
		t.movemask(r, rs[:nc], e)
		if invert {
			t.invertBits(r, n)
		}
	}
	if m := evexMask(i); m != 0 {
		t.load(8, hT1, hT2, kAt(uint32(m)))
		t.rrr(opAND, true, r, r, hT1)
	}
	t.store(8, r, hT2, kAt(k))
	t.kOut = kHold{ok: true, at: t.n + 1, k: k, reg: r}
	return true
}

// invertBits inverts the low n bits of r, and leaves zeros above them.
func (t *translator) invertBits(r uint32, n int) {
	switch n {
	case 64:
		t.rrr(opORN, true, r, zr, r)
	case 32:
		t.rrr(opORN, false, r, zr, r)
	default:
		t.logic(opEORi, opEOR, false, r, r, 1<<n-1, hC)
	}
}

// movemask puts in general register g one bit for each element of e bytes
// of the chunks rs, each all ones or zeros: the lowest element's in the
// lowest bit. It narrows the elements to bytes, then adds up the bytes,
// each with the bit of its place. It uses vT0 to vT2 and may change rs.
func (t *translator) movemask(g uint32, rs []uint32, e int) {
	const (
		xtn8  = 0x0e212800 // XTN .8B, of halfwords
		xtn16 = 0x0e612800 // of words
		xtn32 = 0x0ea12800 // of doublewords
		uzp16 = 0x4e401800 // UZP1 .8H
		uzp32 = 0x4e801800 // UZP1 .4S
		uzp8  = 0x4e001800 // UZP1 .16B
	)
	un := func(op, d, s uint32) { t.emit(op | s<<5 | d) }
	nc := len(rs)
	bytes := []uint32{vT0}
	switch {
	case e == 1:
		bytes = rs
	case e == 2 && nc == 1:
		un(xtn8, vT0, rs[0])
	case e == 2 && nc == 2:
		t.v3(uzp8, vT0, rs[0], rs[1])
	case e == 2:
		t.v3(uzp8, vT0, rs[0], rs[1])
		t.v3(uzp8, vT1, rs[2], rs[3])
		bytes = []uint32{vT0, vT1}
	case e == 4 && nc == 1:
		un(xtn16, vT0, rs[0])
		un(xtn8, vT0, vT0)
	case e == 4 && nc == 2:
		t.v3(uzp16, vT0, rs[0], rs[1])
		un(xtn8, vT0, vT0)
	case e == 4:
		t.v3(uzp16, vT0, rs[0], rs[1])
		t.v3(uzp16, vT1, rs[2], rs[3])
		t.v3(uzp8, vT0, vT0, vT1)
	case nc == 1: // quadwords
		un(xtn32, vT0, rs[0])
		un(xtn16, vT0, vT0)
		un(xtn8, vT0, vT0)
	case nc == 2:
		t.v3(uzp32, vT0, rs[0], rs[1])
		un(xtn16, vT0, vT0)
		un(xtn8, vT0, vT0)
	default:
		t.v3(uzp32, vT0, rs[0], rs[1])
		t.v3(uzp32, vT1, rs[2], rs[3])
		t.v3(uzp16, vT0, vT0, vT1)
		un(xtn8, vT0, vT0)
	}
	n := nc * 16 / e
	t.loadq(vT2, hSt, strBit8)
	const addp = 0x4e20bc00 // ADDP .16B
	switch {
	case n <= 8:
		// One byte of sums: the bytes above the elements are zeros.
		t.v3(vAND, vT0, vT0, vT2)
		t.emit(0x0e31b800 | vT0<<5 | vT0) // ADDV .8B
		t.emit(0x1e260000 | vT0<<5 | g)   // FMOV W from S
	case n == 16:
		t.v3(vAND, vT0, bytes[0], vT2)
		t.v3(addp, vT0, vT0, vT0)
		t.v3(addp, vT0, vT0, vT0)
		t.v3(addp, vT0, vT0, vT0)
		t.emit(0x0e023c00 | vT0<<5 | g) // UMOV W from H
	case n == 32:
		t.v3(vAND, vT0, bytes[0], vT2)
		t.v3(vAND, vT1, bytes[1], vT2)
		t.v3(addp, vT0, vT0, vT1)
		t.v3(addp, vT0, vT0, vT0)
		t.v3(addp, vT0, vT0, vT0)
		t.emit(0x1e260000 | vT0<<5 | g)
	default:
		for _, r := range bytes {
			t.v3(vAND, r, r, vT2)
		}
		t.v3(addp, vT0, bytes[0], bytes[1])
		t.v3(addp, vT1, bytes[2], bytes[3])
		t.v3(addp, vT0, vT0, vT1)
		t.v3(addp, vT0, vT0, vT0)
		t.emit(0x9e660000 | vT0<<5 | g) // FMOV X from D
	}
}

// evexBroadcast translates the broadcasts of an element, or of 8, 16 or 32
// bytes, from a general register, an XMM register or memory.
func (t *translator) evexBroadcast(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	if !ok {
		return false
	}
	// The bytes that are repeated, as the power of two.
	size := map[x.Op]uint32{x.VPBROADCASTB: 0, x.VPBROADCASTW: 1, x.VPBROADCASTD: 2, x.VPBROADCASTQ: 3,
		x.VBROADCASTSS: 2, x.VBROADCASTSD: 3, x.VBROADCASTF32X2: 3, x.VBROADCASTI32X2: 3,
		x.VBROADCASTF32X4: 4, x.VBROADCASTI32X4: 4, x.VBROADCASTF64X2: 4, x.VBROADCASTI64X2: 4,
		x.VBROADCASTF32X8: 5, x.VBROADCASTI32X8: 5, x.VBROADCASTF64X4: 5, x.VBROADCASTI64X4: 5}[i.Op]
	r := uint32(vRes)
	rs := [4]uint32{r, r, r, r}
	switch s := a[1].(type) {
	case x.Reg:
		if g, _, _, ok := gpr(s); ok {
			t.emit(0x4e000c00 | (1<<size)<<16 | g<<5 | r) // DUP from a general register
			break
		}
		n, _, ok := VectorReg(s)
		if !ok || size > 3 {
			return false
		}
		t.frame()
		v := t.zget(uint32(n), 0, vE0)
		t.emit(0x4e000400 | (1<<size)<<16 | v<<5 | r) // DUP of element 0
	case x.Mem:
		va, ok := t.ea(s)
		if !ok {
			return false
		}
		t.lookup(va, 1<<size, false, false)
		switch size {
		case 4:
			t.loadqx(r, t.page, hOff)
		case 5:
			t.memChunks(true, []uint32{r, r + 1})
			rs = [4]uint32{r, r + 1, r, r + 1}
		default:
			t.rrr(opADD, true, hC, t.page, hOff)
			t.emit(0x4d40c000 | size<<10 | hC<<5 | r) // LD1R
		}
	default:
		return false
	}
	t.frame()
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexLaneBytes, of an instruction that moves parts of 16 or 32 bytes: the
// chunks of a part.
func evexLaneChunks(op x.Op) int { return evexLaneBytes(op) / 16 }

// evexExtract translates the extracts of 16 or 32 bytes, to a register or
// to memory.
func (t *translator) evexExtract(i *x.Inst) bool {
	a := i.Args
	s, size, ok := VectorReg(a[1])
	imm, ok2 := a[2].(x.Imm)
	if !ok || !ok2 {
		return false
	}
	lc := evexLaneChunks(i.Op)
	k := int(imm) & (size/16/lc - 1)
	t.frame()
	var rs [2]uint32
	for c := range lc {
		rs[c] = t.zget(uint32(s), k*lc+c, vRes+uint32(c))
	}
	if m, ok := a[0].(x.Mem); ok {
		return t.evexStore(i, m, rs[:lc], evexElem(i), false)
	}
	d, _, ok := VectorReg(a[0])
	if !ok {
		return false
	}
	t.evexCommit(i, uint32(d), rs[:lc], evexElem(i))
	return true
}

// evexInsert translates the inserts of 16 or 32 bytes: the first source
// with the part that the constant says from the second.
func (t *translator) evexInsert(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	imm, ok3 := a[3].(x.Imm)
	if !ok || !ok2 || !ok3 {
		return false
	}
	lc := evexLaneChunks(i.Op)
	k := int(imm) & (nc/lc - 1)
	w, ok := t.evexSource(i, a[2], 16*lc, vMem, false)
	if !ok {
		return false
	}
	t.frame()
	var rs [4]uint32
	for c := range nc {
		if c/lc == k {
			rs[c] = t.chunk(w, c-k*lc, vMem+uint32(c-k*lc))
		} else {
			rs[c] = t.zget(uint32(h), c, vRes+uint32(c))
		}
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexAlign translates VALIGND and VALIGNQ: the second source with the
// first above it, shifted right by as many elements as the constant says,
// each chunk of the result with EXT from two chunks of the two.
func (t *translator) evexAlign(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	imm, ok3 := a[3].(x.Imm)
	if !ok || !ok2 || !ok3 {
		return false
	}
	e := evexElem(i)
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	s := (int(imm) & (nc*16/e - 1)) * e
	q, b := s/16, uint32(s%16)
	var got [8]uint32
	var have [8]bool
	both := func(j int) uint32 {
		if !have[j] {
			if j < nc {
				got[j] = t.chunk(w, j, vMem+uint32(j))
			} else {
				got[j] = t.zget(uint32(h), j-nc, [...]uint32{vE1, vT0, vT1, vT2}[j-nc])
			}
			have[j] = true
		}
		return got[j]
	}
	var rs [4]uint32
	for c := range nc {
		rs[c] = vRes + uint32(c)
		if b == 0 {
			t.vmov(rs[c], both(c+q))
			continue
		}
		lo, hi := both(c+q), both(c+q+1)
		t.emit(0x6e000000 | hi<<16 | b<<11 | lo<<5 | rs[c]) // EXT
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexShuffle translates VSHUFF32X4 and its kin: the lower half of the
// chunks from the first source and the upper from the second, each that
// a field of the constant says.
func (t *translator) evexShuffle(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	imm, ok3 := a[3].(x.Imm)
	if !ok || !ok2 || !ok3 {
		return false
	}
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	field := bits.Len(uint(nc - 1))
	var rs [4]uint32
	for c := range nc {
		k := int(imm) >> (c * field) & (nc - 1)
		if c < nc/2 {
			rs[c] = t.zget(uint32(h), k, vRes+uint32(c))
		} else {
			// A broadcast's element is in one register for all.
			if w.reg {
				rs[c] = t.zget(w.n, k, vRes+uint32(c))
			} else {
				rs[c] = w.mem[k]
			}
		}
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexWiden translates VPMOVZX and VPMOVSX: each chunk of the result from
// a half, a quarter or an eighth of a chunk of the source, with UXTL or
// SXTL, or their second forms for the upper half, once for each doubling.
func (t *translator) evexWiden(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	if !ok {
		return false
	}
	name := i.Op.String()
	from := map[byte]uint32{'B': 0, 'W': 1, 'D': 2}[name[len(name)-2]]
	to := map[byte]uint32{'W': 1, 'D': 2, 'Q': 3}[name[len(name)-1]]
	steps := int(to - from)
	ratio := 1 << steps
	word := uint32(0x2f00a400) // USHLL #0
	if name[5] == 'S' {
		word = 0x0f00a400 // SSHLL #0
	}
	size := 16 * nc / ratio // of the source
	w, ok := t.evexSource(i, a[1], size, vMem, false)
	if !ok {
		return false
	}
	t.frame()
	var rs [4]uint32
	for c := range nc {
		src := t.chunk(w, c/ratio, vE0)
		part := c % ratio
		r := vRes + uint32(c)
		for step := range steps {
			// The half of what is there that the part is in.
			upper := uint32(part>>(steps-1-step)) & 1
			t.emit(word | upper<<30 | (8<<(from+uint32(step)))<<16 | src<<5 | r)
			src = r
		}
		rs[c] = r
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexShift translates the shifts and rotates of each element by a
// constant (H W I): SHL, USHR or SSHR, and a rotate with SHL and USRA. A
// shift by as many bits as the element has or more makes zeros, or copies
// of the sign.
func (t *translator) evexShift(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	imm, ok2 := a[2].(x.Imm)
	if !ok || !ok2 {
		return false
	}
	e := evexElem(i)
	esize := uint32(8 * e)
	w, ok := t.evexSource(i, a[1], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	count := uint32(uint8(imm))
	shl := func(r, s, k uint32) { t.emit(0x4f005400 | (esize+k)<<16 | s<<5 | r) }
	right := func(word, r, s, k uint32) { t.emit(word | (2*esize-k)<<16 | s<<5 | r) }
	const ushr, sshr, usra = 0x6f000400, 0x4f000400, 0x6f001400
	var rs [4]uint32
	for c := range nc {
		s := t.chunk(w, c, vE0)
		r := vRes + uint32(c)
		rs[c] = r
		switch i.Op {
		case x.VPSLLW, x.VPSLLD, x.VPSLLQ:
			if count >= esize {
				t.emit(0x6f00e400 | r)
			} else {
				shl(r, s, count)
			}
		case x.VPSRLW, x.VPSRLD, x.VPSRLQ:
			switch {
			case count >= esize:
				t.emit(0x6f00e400 | r)
			case count == 0:
				t.vmov(r, s)
			default:
				right(ushr, r, s, count)
			}
		case x.VPSRAW, x.VPSRAD, x.VPSRAQ:
			if count == 0 {
				t.vmov(r, s)
			} else {
				right(sshr, r, s, min(count, esize))
			}
		default: // rotates
			k := count % esize
			if i.Op == x.VPRORD || i.Op == x.VPRORQ {
				k = (esize - k) % esize
			}
			if k == 0 {
				t.vmov(r, s)
				break
			}
			shl(r, s, k)
			right(usra, r, s, esize-k)
		}
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexOnes makes each number of e bytes of vector v one where the opmask
// in hT1 leaves it out of chunk c, a number that raises no exception in
// any operation. It uses vE2 and vE4.
func (t *translator) evexOnes(v uint32, e, c int) {
	t.maskChunk(vE2, e, c)
	t.emit(0x4f03f600 | uint32(e/8)<<29 | vE4) // FMOV of 1.0 to each
	t.v3(0x6ee01c00, v, vE4, vE2)              // BIF: one where the mask is clear
}

// evexFloat translates the arithmetic of packed floating point with the
// host's instruction on each chunk, as vexPacked and SSE's float do: with
// the processor's alternate handling the host's instruction is the
// guest's; without it a result that is a NaN starts the instruction again
// on the interpreter, and the least and the most are a comparison and BSL.
func (t *translator) evexFloat(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	if !ok {
		return false
	}
	f := floatOps[VEXSSE[i.Op].Op]
	e := f.n
	one := f.kind == fRoot
	var hv evexVec
	src := a[2]
	if one {
		src = a[1]
	} else {
		h, _, ok := VectorReg(a[1])
		if !ok {
			return false
		}
		hv = evexVec{reg: true, n: uint32(h)}
	}
	w, ok := t.evexSource(i, src, evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	masked := evexMask(i) != 0
	if masked {
		t.load(8, hT1, hT2, kAt(uint32(evexMask(i))))
		t.maskConsts(e)
	}
	t.fp()
	double := uint32(0)
	if e == 8 {
		double = 1 << 22
	}
	var rs [4]uint32
	for c := range nc {
		r := vRes + uint32(c)
		rs[c] = r
		wc := t.chunk(w, c, vE1)
		if masked {
			t.vmov(vE1, wc)
			t.evexOnes(vE1, e, c)
			wc = vE1
		}
		if one {
			t.emit(f.word | wc<<5 | r)
			continue
		}
		hc := t.chunk(hv, c, vE0)
		if masked {
			t.vmov(vE0, hc)
			t.evexOnes(vE0, e, c)
			hc = vE0
		}
		if f.kind == fSelect && !hostAFP {
			// The first if it is less (or more), else the second: also
			// for a NaN and for two zeros.
			greater := 0x6ea0e400 | double // FCMGT
			if i.Op == x.VMINPS || i.Op == x.VMINPD {
				t.v3(greater, r, wc, hc)
			} else {
				t.v3(greater, r, hc, wc)
			}
			t.v3(0x6e601c00, r, hc, wc) // BSL
			continue
		}
		t.v3(f.word, r, hc, wc)
	}
	if !hostAFP && f.kind != fSelect {
		t.vexNaNs(rs[:nc], e, false)
		t.vexStep()
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexFMA translates the packed fused multiply-adds, as vexFMA does on
// each half.
func (t *translator) evexFMA(i *x.Inst) bool {
	sh := FMAShapes[i.Op]
	a := i.Args
	d, nc, ok := evexDest(i)
	s2, _, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	check := !hostAFP || sh.Alternate != 0 || sh.NegAdd
	e := sh.N
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	masked := evexMask(i) != 0
	if masked {
		t.load(8, hT1, hT2, kAt(uint32(evexMask(i))))
		t.maskConsts(e)
	}
	t.fp()
	double := uint32(0)
	if e == 8 {
		double = 1 << 22
	}
	if sh.Alternate != 0 {
		// The signs of the elements whose addend is subtracted, in vE3
		// unless the opmask's constants are there.
		switch {
		case sh.N == 4 && sh.Alternate == 1:
			t.dupConst(vT2, 1<<31, 3)
		case sh.N == 4:
			t.dupConst(vT2, 1<<63, 3)
		default:
			t.emit(0x6f00e400 | vT2)
			t.movImm(hA, 1<<63)
			t.emit(0x4e001c00 | uint32(8+16*(sh.Alternate-1))<<16 | hA<<5 | vT2)
		}
	}
	var rs [4]uint32
	for c := range nc {
		// The first source (the destination), the second and the third.
		// None of them is the result's register.
		v1 := t.zget(d, c, vE0)
		v2 := t.zget(uint32(s2), c, vE1)
		v3 := t.chunk(w, c, vMem+uint32(c))
		if masked {
			for k, v := range []*uint32{&v1, &v2, &v3} {
				tmp := []uint32{vE0, vE1, vT1}[k]
				t.vmov(tmp, *v)
				t.evexOnes(tmp, e, c)
				*v = tmp
			}
		}
		ma, mb, add := v2, v1, v3 // 213
		switch sh.Order {
		case 132:
			ma, mb, add = v1, v3, v2
		case 231:
			ma, mb, add = v2, v3, v1
		}
		r := vRes + uint32(c)
		switch {
		case sh.Alternate != 0:
			t.v3(vEOR, r, add, vT2)
		case sh.NegAdd:
			t.emit(0x6ea0f800 | double | add<<5 | r) // FNEG
		default:
			t.vmov(r, add)
		}
		op := uint32(0x4e20cc00) // FMLA
		if sh.NegMul {
			op = 0x4ea0cc00 // FMLS
		}
		t.v3(op|double, r, ma, mb)
		rs[c] = r
	}
	if check {
		t.vexNaNs(rs[:nc], e, false)
		t.vexStep()
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexLanes translates an instruction of VEXSSE with the translation of
// its instruction of SSE on each chunk, as vexLanes does on each half: X24
// has the first source and gets the result, X25 has the second, and the
// constant of each chunk is its own part of the instruction's. A scalar
// one computes the lowest chunk alone.
func (t *translator) evexLanes(i *x.Inst, f SSEForm) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	if !ok {
		return false
	}
	scalar := evexOf(i).flags&efScalar != 0
	if scalar {
		nc = 1
	}
	legacy := x.Inst{Op: f.Op, Mode: 64, AddrSize: 64, DataSize: 32, Len: i.Len}
	shift := f.Op == x.PSLLDQ || f.Op == x.PSRLDQ
	var hv, w evexVec
	var imm x.Arg
	switch {
	case shift:
		// What the instruction shifts is its source (H W I).
		imm = a[2]
		w, ok = t.evexSource(i, a[1], evexMemBytes(i), vE0, false)
	case a[2] == nil:
		w, ok = t.evexSource(i, a[1], evexMemBytes(i), vE0, false)
	default:
		if _, constant := a[2].(x.Imm); constant {
			imm = a[2]
			w, ok = t.evexSource(i, a[1], evexMemBytes(i), vE0, false)
			break
		}
		h, _, ok2 := VectorReg(a[1])
		if !ok2 {
			return false
		}
		hv = evexVec{reg: true, n: uint32(h)}
		imm = a[3]
		size := evexMemBytes(i)
		if scalar && !i.Broadcast {
			size = i.MemBytes
		}
		w, ok = t.evexSource(i, a[2], size, vE0, false)
	}
	if !ok {
		return false
	}
	if imm != nil {
		if _, constant := imm.(x.Imm); !constant {
			return false
		}
	}
	var rs [4]uint32
	for c := range nc {
		t.frame()
		if shift {
			t.vmov(vY0, t.chunk(w, c, vY0))
			legacy.Args = x.Args{x.X24, imm}
		} else {
			if hv.reg {
				t.vmov(vY0, t.chunk(hv, c, vY0))
			}
			t.vmov(vY1, t.chunk(w, c, vY1))
			legacy.Args = x.Args{x.X24, x.X25, imm}
			if k, ok := imm.(x.Imm); ok {
				legacy.Args[2] = x.Imm(byte(k) >> (int(f.Shift) * c))
			}
		}
		if !t.vector(&legacy) {
			return false
		}
		rs[c] = vRes + uint32(c)
		t.vmov(rs[c], vY0)
	}
	// The translations of SSE may have used hT2.
	t.frame()
	e := evexElem(i)
	if scalar {
		e = 0 // no opmask here (evexArm64)
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexScalar translates VMOVD and VMOVQ: between the lowest element of a
// vector register and a general register or memory, or VMOVQ between
// vector registers. What they write of a vector register is that element
// with zeros above it.
func (t *translator) evexScalar(i *x.Inst) bool {
	a := i.Args
	n := 4
	if i.Op == x.VMOVQ {
		n = 8
	}
	fmovTo, fmovFrom := uint32(0x1e270000), uint32(0x1e260000) // FMOV S from W, W from S
	if n == 8 {
		fmovTo, fmovFrom = 0x9e670000, 0x9e660000
	}
	if d, _, ok := VectorReg(a[0]); ok {
		r := uint32(vRes)
		switch s := a[1].(type) {
		case x.Reg:
			if g, _, _, ok := gpr(s); ok {
				t.emit(fmovTo | g<<5 | r)
				break
			}
			v, _, ok := VectorReg(s)
			if !ok {
				return false
			}
			t.frame()
			t.emit(0x1e604000 | t.zget(uint32(v), 0, vE0)<<5 | r) // FMOV D: the low quadword alone
		case x.Mem:
			va, ok := t.ea(s)
			if !ok {
				return false
			}
			t.lookup(va, n, false, false)
			t.loadfx(n, r, t.page, hOff)
		default:
			return false
		}
		t.frame()
		t.zwrite(uint32(d), []uint32{r})
		return true
	}
	s, _, ok := VectorReg(a[1])
	if !ok {
		return false
	}
	t.frame()
	v := t.zget(uint32(s), 0, vE0)
	switch dst := a[0].(type) {
	case x.Reg:
		g, w, _, ok := gpr(dst)
		if !ok || w != n {
			return false
		}
		t.emit(fmovFrom | v<<5 | g)
	case x.Mem:
		va, ok := t.ea(dst)
		if !ok {
			return false
		}
		t.lookup(va, n, true, false)
		t.storefx(n, v, t.page, hOff)
	default:
		return false
	}
	return true
}

// opmaskArm64 reports whether i is an instruction of the opmask registers
// that the guest CPU has and kInst translates.
func opmaskArm64(i *x.Inst) bool {
	need := map[int]uint64{vexAVX512F: isaAVX512F, vexAVX512DQ: isaAVX512DQ, vexAVX512BW: isaAVX512BW}[vexFeature(i)]
	return need != 0 && SupportedISA&need == need
}

// kInst translates an instruction of the opmask registers with general
// registers: each register of B, W, D or Q loaded with as many bits, and
// those stored with zeros above them. A register that the instruction
// before wrote comes from where it has it.
func (t *translator) kInst(i *x.Inst) bool {
	a := i.Args
	name := i.Op.String()
	width := map[byte]int{'B': 8, 'W': 16, 'D': 32, 'Q': 64}[name[len(name)-1]]
	if width == 0 {
		return false
	}
	bytes := width / 8
	held := t.kIn
	if _, ok := a[0].(x.Mem); ok {
		// Its look at the table may leave for Go, and start it again
		// without the general register.
		held = kHold{}
	}
	if _, ok := a[1].(x.Mem); ok {
		held = kHold{}
	}
	// mask leaves the low bits of r that the width has, in d.
	mask := func(d, r uint32, width int) {
		switch width {
		case 64:
			if d != r {
				t.mov(true, d, r)
			}
		case 32:
			t.mov(false, d, r)
		default:
			t.ubfx(true, d, r, 0, uint32(width))
		}
	}
	// kreg puts in general register tmp the low bits of opmask register
	// arg, and zeros above them. The operand that the instruction before
	// left in tmp's register is taken first.
	kreg := func(arg x.Arg, tmp uint32) bool {
		r, ok := arg.(x.Reg)
		if !ok || r < x.K0 || r > x.K7 {
			return false
		}
		k := uint32(r - x.K0)
		if held.ok && held.k == k {
			mask(tmp, held.reg, width)
			return true
		}
		t.frame()
		t.load(bytes, tmp, hT2, kAt(k))
		return true
	}
	kdst := func() (uint32, bool) {
		r, ok := a[0].(x.Reg)
		if !ok || r < x.K0 || r > x.K7 {
			return 0, false
		}
		return uint32(r - x.K0), true
	}
	set := func(v uint32) bool {
		k, ok := kdst()
		if !ok {
			return false
		}
		t.frame()
		t.store(8, v, hT2, kAt(k))
		return true
	}
	switch i.Op {
	case x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ:
		switch dst := a[0].(type) {
		case x.Mem:
			va, ok := t.ea(dst)
			if !ok || !kreg(a[1], hT0) {
				return false
			}
			t.lookup(va, bytes, true, false)
			t.storex(bytes, hT0, t.page, hOff)
			return true
		case x.Reg:
			if dst >= x.K0 && dst <= x.K7 {
				switch src := a[1].(type) {
				case x.Mem:
					va, ok := t.ea(src)
					if !ok {
						return false
					}
					t.lookup(va, bytes, false, false)
					t.loadx(bytes, hT0, t.page, hOff)
				case x.Reg:
					if g, _, _, ok := gpr(src); ok {
						mask(hT0, g, width)
						break
					}
					if !kreg(src, hT0) {
						return false
					}
				default:
					return false
				}
				return set(hT0)
			}
			g, _, _, ok := gpr(dst)
			if !ok {
				return false
			}
			r, ok := a[1].(x.Reg)
			if !ok || r < x.K0 || r > x.K7 {
				return false
			}
			k := uint32(r - x.K0)
			if held.ok && held.k == k {
				mask(g, held.reg, width)
				return true
			}
			t.frame()
			t.load(bytes, g, hT2, kAt(k))
			return true
		}
		return false
	case x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ:
		if t.need == 0 {
			return true
		}
		// The second into hT1 first: the held one may be in hT0.
		if !kreg(a[1], hT1) || !kreg(a[0], hT0) {
			return false
		}
		l, r := uint32(hT0), uint32(hT1)
		wide := width == 64
		z, c := uint32(hT2), uint32(hC)
		if i.Op == x.KTESTB || i.Op == x.KTESTW || i.Op == x.KTESTD || i.Op == x.KTESTQ {
			t.rrr(opAND, wide, z, l, r)
			t.rrr(opBIC, wide, c, r, l)
		} else {
			t.rrr(opORR, wide, z, l, r)
			// Zero where all bits are set.
			if width >= 32 {
				t.rrr(opORN, wide, c, zr, z)
			} else {
				t.logic(opEORi, opEOR, false, c, z, 1<<width-1, hC)
			}
		}
		t.kFlags(z, c, wide)
		return true
	}
	// The rest compute an opmask register from one or two: the second
	// into hT1 first.
	v := uint32(hT0)
	switch i.Op {
	case x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ, x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ,
		x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ:
	default:
		if !kreg(a[2], hT1) {
			return false
		}
	}
	if !kreg(a[1], hT0) {
		return false
	}
	switch i.Op {
	case x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ:
		t.rrr(opORN, true, v, zr, hT0)
	case x.KSHIFTLB, x.KSHIFTLW, x.KSHIFTLD, x.KSHIFTLQ, x.KSHIFTRB, x.KSHIFTRW, x.KSHIFTRD, x.KSHIFTRQ:
		imm, ok := a[2].(x.Imm)
		if !ok {
			return false
		}
		count := uint32(uint8(imm))
		switch {
		case count >= uint32(width):
			t.movImm(v, 0)
		case name[6] == 'L':
			t.lsl(true, v, hT0, count)
		default:
			t.lsr(true, v, hT0, count)
		}
	case x.KUNPCKBW, x.KUNPCKWD, x.KUNPCKDQ:
		// The low halves of both, the first's above the second's.
		half := width / 2
		mask(hT0, hT0, half)
		mask(hT1, hT1, half)
		t.rrs(opORR, true, v, hT1, hT0, uint32(half))
	case x.KANDB, x.KANDW, x.KANDD, x.KANDQ:
		t.rrr(opAND, true, v, hT0, hT1)
	case x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ:
		t.rrr(opBIC, true, v, hT1, hT0)
	case x.KORB, x.KORW, x.KORD, x.KORQ:
		t.rrr(opORR, true, v, hT0, hT1)
	case x.KXORB, x.KXORW, x.KXORD, x.KXORQ:
		t.rrr(opEOR, true, v, hT0, hT1)
	case x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ:
		t.rrr(opEOR, true, v, hT0, hT1)
		t.rrr(opORN, true, v, zr, v)
	case x.KADDB, x.KADDW, x.KADDD, x.KADDQ:
		t.rrr(opADD, true, v, hT0, hT1)
	default:
		return false
	}
	mask(v, v, width)
	return set(v)
}

// kFlags sets the guest's flags as KORTEST and KTEST do: zero where
// general register z is zero, the carry where c is, every other flag
// clear. Of two values that it adds, the first is -1 where the carry is
// clear and the second one more where the zero flag is clear: their sum
// is zero where the zero flag is set and carries where the guest's carry
// is clear, as the host's is with the guest's inverted. It uses hA and hB.
func (t *translator) kFlags(z, c uint32, wide bool) {
	if t.parity {
		t.movImm(hPF, 1)
		t.movImm(hAF, 1)
	}
	t.carry = false
	if t.need&^fZ == 0 {
		t.rrr(opSUBS, wide, zr, z, zr)
		return
	}
	t.rrr(opSUBS, wide, zr, c, zr)
	t.csetm(hA, cNE)
	t.cset(hB, cNE)
	t.rrr(opSUBS, wide, zr, z, zr)
	t.emit(0x1a800400 | hB<<16 | cEQ<<12 | hB<<5 | hB) // CSINC: one more if not zero
	t.rrr(opADDS, false, zr, hA, hB)
}

// evexPermute translates the permutes by a vector of indexes: VPERMD and
// its kin with one table, VPERMI2 and VPERMT2 with two, one after the
// other. Each index becomes the numbers of its element's bytes in the
// table, which TBL looks up: in the 64 bytes of four registers at most,
// and TBX in a second 64. The tables are in V24 on, the indexes and then
// the result in vT0 to vT2 and vE1, which evexCommit leaves alone.
func (t *translator) evexPermute(i *x.Inst) bool {
	a := i.Args
	if _, constant := a[2].(x.Imm); constant {
		return t.evexPermQ(i)
	}
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	e := evexElem(i)
	two := true
	idx, first := d, uint32(h)
	switch i.Op {
	case x.VPERMT2W, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD:
		idx, first = uint32(h), d
	case x.VPERMI2W, x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD:
	default:
		two, idx = false, uint32(h)
	}
	tables := 1
	if two {
		tables = 2
	}
	// The last table is the second source, in its place.
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem+uint32((tables-1)*nc), false)
	if !ok {
		return false
	}
	t.frame()
	rs := [4]uint32{vT0, vT1, vT2, vE1}
	esize := uint32(8 * e)
	log := uint32(bits.TrailingZeros(uint(e)))
	// The bits of an index that count: the element's, and the table's.
	j := uint32(bits.TrailingZeros(uint(tables * nc * 16 / e)))
	if e > 2 {
		t.dupConst(vE0, [...]uint64{4: 0x0302010003020100, 8: 0x0706050403020100}[e], 3)
	}
	for c := range nc {
		r := rs[c]
		s := t.zget(idx, c, r)
		t.emit(0x4f005400 | (esize+esize-j)<<16 | s<<5 | r)         // SHL: the bits above off
		t.emit(0x6f000400 | (2*esize-(esize-j-log))<<16 | r<<5 | r) // USHR: the bytes' number
		// The number in each byte of the element (SLI), plus the byte's
		// place in it.
		for k := uint32(8); k < esize; k *= 2 {
			t.emit(0x6f005400 | (esize+k)<<16 | r<<5 | r)
		}
		if e == 2 {
			t.emit(0x4f00b420 | r) // ORR .8H of 0x100
		} else {
			t.v3(vORR, r, r, vE0)
		}
	}
	// The tables.
	put := func(n uint32, at uint32) {
		for c := range nc {
			if n < 16 && c == 0 {
				t.vmov(at, n)
			} else {
				t.loadq(at+uint32(c), hT2, zmmAt(n, c))
			}
		}
	}
	if two {
		put(first, vMem)
	}
	last := vMem + uint32((tables-1)*nc)
	switch {
	case w.reg:
		put(w.n, last)
	case i.Broadcast:
		for c := 1; c < nc; c++ {
			t.vmov(last+uint32(c), last)
		}
	}
	bytes := tables * nc * 16
	for c := range nc {
		r := rs[c]
		if bytes <= 64 {
			t.emit(0x4e000000 | r<<16 | uint32(bytes/16-1)<<13 | vMem<<5 | r) // TBL
			continue
		}
		t.emit(0x4f02e400 | vE2)                           // MOVI .16B of 64
		t.v3(0x6e208400, vE0, r, vE2)                      // SUB: the numbers in the second 64
		t.emit(0x4e000000 | r<<16 | 3<<13 | vMem<<5 | r)   // TBL
		t.emit(0x4e001000 | vE0<<16 | 3<<13 | vRes<<5 | r) // TBX
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexPermQ translates VPERMQ and VPERMPD by a constant: in each half of
// 256 bits, each quadword the one of the half that the constant says.
func (t *translator) evexPermQ(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	imm, ok2 := a[2].(x.Imm)
	if !ok || !ok2 {
		return false
	}
	w, ok := t.evexSource(i, a[1], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	var src [4]uint32
	for c := range nc {
		src[c] = t.chunk(w, c, vMem+uint32(c))
	}
	var rs [4]uint32
	for c := range nc {
		rs[c] = vRes + uint32(c)
		for q := range 2 {
			j := 2*c + q
			s := j&^3 | int(imm)>>(2*(j&3))&3
			t.ins(3, rs[c], uint32(q), src[s/2], uint32(s%2))
		}
	}
	t.evexCommit(i, d, rs[:nc], evexElem(i))
	return true
}

// evexConvert translates the conversions between integers and floating
// point of the same width: SCVTF or UCVTF, FCVTZS, and FRINTX before it
// where MXCSR rounds. A number that may not fit an integer, or a NaN,
// starts the instruction again on the interpreter before the host
// computes anything, as for VCVTPS2DQ (vexSingles). The elements that an
// opmask leaves out are zeros, which raise nothing.
func (t *translator) evexConvert(i *x.Inst) bool {
	d, nc, ok := evexDest(i)
	if !ok {
		return false
	}
	e := evexElem(i)
	w, ok := t.evexSource(i, i.Args[1], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	masked := t.loadMask(i, e)
	t.fp()
	double := uint32(0)
	bound := uint64(0x4effffff) // the largest below 2^31
	if e == 8 {
		double, bound = 1<<22, 0x43dfffffffffffff
	}
	var regs, rs [4]uint32
	for c := range nc {
		rs[c] = vRes + uint32(c)
		regs[c] = t.chunk(w, c, rs[c])
		if masked {
			t.maskChunk(vE2, e, c)
			t.v3(vAND, rs[c], regs[c], vE2)
			regs[c] = rs[c]
		}
	}
	switch i.Op {
	case x.VCVTDQ2PS, x.VCVTQQ2PD, x.VCVTUDQ2PS, x.VCVTUQQ2PD:
	default:
		t.vexBeyond(regs[:nc], e, false, bound)
		t.vexStep()
	}
	for c := range nc {
		r, s := rs[c], regs[c]
		switch i.Op {
		case x.VCVTDQ2PS, x.VCVTQQ2PD:
			t.emit(0x4e21d800 | double | s<<5 | r) // SCVTF
		case x.VCVTUDQ2PS, x.VCVTUQQ2PD:
			t.emit(0x6e21d800 | double | s<<5 | r) // UCVTF
		case x.VCVTPS2DQ, x.VCVTPD2QQ:
			t.emit(0x6e219800 | double | s<<5 | r) // FRINTX
			t.emit(0x4ea1b800 | double | r<<5 | r) // FCVTZS
		default:
			t.emit(0x4ea1b800 | double | s<<5 | r)
		}
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}

// evexFCompare translates VCMPPS and VCMPPD into an opmask register, as
// vexCompare does on each chunk: a NaN starts the instruction again on the
// interpreter. The elements that an opmask leaves out are ones, which
// raise nothing.
func (t *translator) evexFCompare(i *x.Inst) bool {
	a := i.Args
	kr, ok := a[0].(x.Reg)
	h, size, ok2 := VectorReg(a[1])
	imm, ok3 := a[3].(x.Imm)
	if !ok || !ok2 || !ok3 {
		return false
	}
	k := uint32(kr - x.K0)
	e := evexElem(i)
	nc := size / 16
	n := nc * 16 / e
	double := uint32(0)
	if e == 8 {
		double = 1 << 22
	}
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	m := evexMask(i)
	if m != 0 {
		t.load(8, hT1, hT2, kAt(uint32(m)))
		t.maskConsts(e)
	}
	t.fp()
	// Each chunk of the first source in one of htmp, of the second in
	// vMem on.
	htmp := [...]uint32{vE0, vE1, vRes, vRes + 1}
	var hs, ws [4]uint32
	for c := range nc {
		hs[c] = t.zget(uint32(h), c, htmp[c])
		ws[c] = t.chunk(w, c, vMem+uint32(c))
	}
	if m != 0 {
		if i.Broadcast {
			// A chunk each, before the first gets its ones.
			for c := 1; c < nc; c++ {
				t.vmov(vMem+uint32(c), vMem)
				ws[c] = vMem + uint32(c)
			}
		}
		for c := range nc {
			t.vmov(htmp[c], hs[c])
			t.evexOnes(htmp[c], e, c)
			t.vmov(vMem+uint32(c), ws[c])
			t.evexOnes(vMem+uint32(c), e, c)
			hs[c], ws[c] = htmp[c], vMem+uint32(c)
		}
	}
	regs := append(hs[:nc:nc], ws[:nc]...)
	t.vexNaNs(regs, e, false)
	t.vexStep()
	p := uint8(imm) & 15
	eq, ge, gt := 0x4e20e400|double, 0x6e20e400|double, 0x6ea0e400|double
	r := uint32(hT0)
	var rs [4]uint32
	for c := range nc {
		v, l, s := [...]uint32{vT0, vT1, vT2, vE2}[c], hs[c], ws[c]
		rs[c] = v
		switch p {
		case 1, 5:
			t.v3(gt, v, s, l) // less
		case 2, 6:
			t.v3(ge, v, s, l)
		case 9, 13:
			t.v3(ge, v, l, s)
		case 10, 14:
			t.v3(gt, v, l, s)
		default:
			t.v3(eq, v, l, s)
		}
	}
	switch p {
	case 3, 11:
		t.movImm(r, 0)
	case 7, 15:
		t.movImm(r, 1<<n-1)
	default:
		// movemask uses vT0 to vT2: the chunks there are its first.
		t.movemask(r, rs[:nc], e)
		switch p {
		case 4, 5, 6, 9, 10, 12:
			t.invertBits(r, n)
		}
	}
	if m != 0 {
		t.rrr(opAND, true, r, r, hT1)
	}
	t.frame()
	t.store(8, r, hT2, kAt(k))
	t.kOut = kHold{ok: true, at: t.n + 1, k: k, reg: r}
	return true
}

// evexBlend translates VPBLENDM and VBLENDMP: the elements of the second
// source that the opmask selects, and of the first or zeros elsewhere.
func (t *translator) evexBlend(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	e := evexElem(i)
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	masked := t.loadMask(i, e)
	var rs [4]uint32
	for c := range nc {
		r := vRes + uint32(c)
		rs[c] = r
		wc := t.chunk(w, c, vE1)
		switch {
		case !masked:
			t.vmov(r, wc)
		case i.Zeroing:
			t.maskChunk(vE2, e, c)
			t.v3(vAND, r, wc, vE2)
		default:
			t.maskChunk(vE2, e, c)
			t.vmov(r, t.zget(uint32(h), c, vE0))
			t.v3(0x6ea01c00, r, wc, vE2) // BIT
		}
	}
	t.zwrite(d, rs[:nc])
	return true
}

// evexMaskVector translates VPMOVM2B and its kin, an element of all ones
// for each bit of an opmask register that is set, and VPMOVB2M and its
// kin, a bit for the sign of each element.
func (t *translator) evexMaskVector(i *x.Inst) bool {
	a := i.Args
	name := i.Op.String()
	sizes := map[byte]int{'B': 1, 'W': 2, 'D': 4, 'Q': 8}
	e := sizes[name[5]]
	if name[5] == 'M' { // VPMOVM2B and its kin
		e = sizes[name[7]]
		d, nc, ok := evexDest(i)
		kr, ok2 := a[1].(x.Reg)
		if !ok || !ok2 || e == 0 {
			return false
		}
		t.frame()
		if held := t.kIn; held.ok && held.k == uint32(kr-x.K0) {
			t.mov(true, hT1, held.reg)
		} else {
			t.load(8, hT1, hT2, kAt(uint32(kr-x.K0)))
		}
		t.maskConsts(e)
		var rs [4]uint32
		for c := range nc {
			rs[c] = vRes + uint32(c)
			t.maskChunk(rs[c], e, c)
		}
		t.zwrite(d, rs[:nc])
		return true
	}
	kr, ok := a[0].(x.Reg)
	s, size, ok2 := VectorReg(a[1])
	if !ok || !ok2 || e == 0 {
		return false
	}
	t.frame()
	nc := size / 16
	var rs [4]uint32
	for c := range nc {
		rs[c] = vRes + uint32(c)
		v := t.zget(uint32(s), c, rs[c])
		t.emit(0x4e20a800 | uint32(bits.TrailingZeros(uint(e)))<<22 | v<<5 | rs[c]) // CMLT #0
	}
	r := uint32(hT0)
	t.movemask(r, rs[:nc], e)
	t.frame()
	k := uint32(kr - x.K0)
	t.store(8, r, hT2, kAt(k))
	t.kOut = kHold{ok: true, at: t.n + 1, k: k, reg: r}
	return true
}

// evexNarrow translates the narrowing VPMOVs, which keep the low half,
// quarter or eighth of each element (VPMOVQD and its kin) or saturate it
// as a signed number (VPMOVS) or an unsigned one (VPMOVUS): XTN, SQXTN or
// UQXTN once for each halving, and their second forms, which put a second
// vector's narrowed elements in the upper half. Saturating each time is
// saturating once. With an opmask, the result is a chunk or more
// (evexArm64).
func (t *translator) evexNarrow(i *x.Inst) bool {
	a := i.Args
	s, size, ok := VectorReg(a[1])
	if !ok {
		return false
	}
	n := evexNarrowing[i.Op]
	to := evexElem(i)
	word := map[byte]uint32{0: 0x0e212800, 's': 0x0e214800, 'u': 0x2e214800}[n.sat] // XTN, SQXTN, UQXTN
	out := size * to / n.from
	t.frame()
	var rs []uint32
	for c := range size / 16 {
		rs = append(rs, t.zget(uint32(s), c, vMem+uint32(c)))
	}
	for e := n.from; e > to; e /= 2 {
		sz := uint32(bits.TrailingZeros(uint(e/2))) << 22
		var next []uint32
		for j := 0; j < len(rs); j += 2 {
			r := vRes + uint32(j/2)
			t.emit(word | sz | rs[j]<<5 | r)
			if j+1 < len(rs) {
				t.emit(word | 1<<30 | sz | rs[j+1]<<5 | r)
			}
			next = append(next, r)
		}
		rs = next
	}
	if m, ok := a[0].(x.Mem); ok {
		if out >= 16 {
			return t.evexStore(i, m, rs, to, false)
		}
		va, ok := t.ea(m)
		if !ok {
			return false
		}
		t.lookup(va, out, true, false)
		t.storefx(out, rs[0], t.page, hOff)
		return true
	}
	d, _, ok := VectorReg(a[0])
	if !ok {
		return false
	}
	t.evexCommit(i, uint32(d), rs, to)
	return true
}

// evexVarShift translates the shifts and rotates of each element by the
// count in the same element of the second source: USHL, or SSHL for
// VPSRAV, which shift left by a count of the low byte of each element and
// right by its negation. Counts of all the element's bits or more become
// that many first, which leave zeros or the sign; a rotate's count is the
// rest modulo that many, and the bits that go out at one end come in at
// the other by a second shift, right by the count less the bits.
func (t *translator) evexVarShift(i *x.Inst) bool {
	a := i.Args
	d, nc, ok := evexDest(i)
	h, _, ok2 := VectorReg(a[1])
	if !ok || !ok2 {
		return false
	}
	e := evexElem(i)
	w, ok := t.evexSource(i, a[2], evexMemBytes(i), vMem, false)
	if !ok {
		return false
	}
	t.frame()
	var right, arithmetic, rotate bool
	switch i.Op {
	case x.VPSRLVW, x.VPSRLVD, x.VPSRLVQ:
		right = true
	case x.VPSRAVW, x.VPSRAVD, x.VPSRAVQ:
		right, arithmetic = true, true
	case x.VPROLVD, x.VPROLVQ:
		rotate = true
	case x.VPRORVD, x.VPRORVQ:
		rotate, right = true, true
	}
	size := uint32(bits.TrailingZeros(uint(e)))
	esize := uint64(8 * e)
	shl := 0x6e204400 | size<<22 // USHL
	if arithmetic {
		shl = 0x4e204400 | size<<22 // SSHL
	}
	neg := func(d, n uint32) { t.emit(0x6e20b800 | size<<22 | n<<5 | d) }
	if rotate {
		t.dupConst(vE3, esize-1, size)
		t.dupConst(vT0, esize, size)
	} else {
		t.dupConst(vE3, esize, size)
	}
	var rs [4]uint32
	for c := range nc {
		k := t.chunk(w, c, vE1)
		switch {
		case rotate:
			if right {
				neg(vE0, k) // left by the rest
				k = vE0
			}
			t.v3(vAND, vE0, k, vE3)
		case e == 8:
			t.v3(0x6ee03400, vE0, k, vE3) // CMHI: more than the bits
			t.v3(0x6e601c00, vE0, vE3, k) // BSL: those, or the count
		default:
			t.v3(0x6e206c00|size<<22, vE0, k, vE3) // UMIN
		}
		src := t.zget(uint32(h), c, vE2)
		r := vRes + uint32(c)
		rs[c] = r
		if rotate {
			t.v3(0x6e208400|size<<22, vE4, vE0, vT0) // SUB: the count less the bits
			t.v3(shl, r, src, vE0)
			t.v3(shl, vE4, src, vE4)
			t.v3(vORR, r, r, vE4)
			continue
		}
		if right {
			neg(vE0, vE0)
		}
		t.v3(shl, r, src, vE0)
	}
	t.evexCommit(i, d, rs[:nc], e)
	return true
}
