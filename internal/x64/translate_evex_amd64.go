package x64

import (
	"math/bits"
	"slices"
	"sync"

	x "golang.org/x/arch/x86/x86asm"
)

// AVX-512 on a host without it (lowZMM): the guest's EVEX instructions and
// opmask instructions become instructions of AVX2, two of 256 bits for one
// of 512.
//
// The host's YMM registers are the low halves of the guest's ZMM0 to ZMM15,
// as they are where the host has AVX-512 too. The rest of each ZMM register
// is in the task's frame, and the opmask registers are in the state
// (slotK), which engine.load and engine.save fill and empty. A block finds
// what it needs of those halves before it runs (plan) and has them in host
// registers that none of its instructions names: before the first
// instruction that needs them, mapIn puts the guest's values of those
// registers in the frame and loads the halves, and every way out of the
// block after it (unmap) stores the halves that the block writes and loads
// the guest's registers again; where the budget does not cover the block it
// leaves by a fault, and the engine does so (giveBack). A branch to the
// block's own start keeps them as they are (lateSelf), and a block that
// would end where another starts goes on past it (emitPast), as loops are
// made of one block where they can be; else a block that takes the same
// halves in the same registers gets them as they are
// (translate_carry_amd64.go). The same registers are the temporaries of the
// instructions that need some.
//
// An EVEX instruction of 128 or 256 bits clears the upper half of its
// destination, and so does a VEX instruction: slotUpper has a byte for each
// ZMM register that is not zero where its upper half may not be zeros. The
// engine computes them when translated code starts to run, and translated
// code keeps them: it sets the byte where it writes all 512 bits, and
// clears the half and the byte where it then writes fewer. A block tells
// what it knows of each upper half (zs) as it goes: unknown until it
// writes the register; zeros where it wrote 128 or 256 bits; or not zero.
// Where an instruction that writes fewer bits finds it unknown, the block
// requires the byte to be zero when it starts (upperCheck), and leaves it
// to the interpreter otherwise.
//
// An opmask selects elements by way of a vector of all ones in each
// element that it selects (expand), and VPBLENDVB or VPAND. A load with an
// opmask loads all of its operand, and a store stores the elements that it
// selects with VPMASKMOVD or VPMASKMOVQ, or of bytes and words, where no
// other CPU shares the guest's memory, all of the operand again: the
// translator checks that all of the operand may be read or written, as
// where the host has AVX-512, and the interpreter has the access where it
// may not. Floating point with an opmask computes with 1.0 in the elements
// that it does not select, which raises no exception (sanitized). EVEX.b
// with registers (no exception, a rounding) and the instructions that AVX2
// has nothing close to are the interpreter's.

// A zplan is what a block needs of the host's registers for the halves of
// the guest's ZMM registers that the host does not have: of halves, 0 to 31
// is the low half of ZMM16 to ZMM31 (of 0 to 15 none), 32 to 63 the upper
// half of ZMM0 to ZMM31.
type zplan struct {
	host    [64]uint8 // the host register that has the half
	halves  uint64    // the halves in host registers
	written uint64    // those that the block may write
	borrow  uint16    // host registers whose guest's values are in the frame meanwhile
	temps   [16]uint8
	nTemps  int
	uses    uint16 // the host's YMM registers that the instructions name
	// The bytes of each word of slotUpper that must be zero when the block
	// starts, and how many of its instructions the interpreter runs where
	// one is not.
	clean [4]uint64
	steps int
	state []uint64 // zs before each instruction
	// The first instruction that needs the registers, before which they
	// get them (mapIn): the block's start where a branch goes back to it,
	// or where none before it may leave the block.
	first int
}

func (z *zplan) on() bool { return z.borrow != 0 }

// halfOff is where the frame has half n.
func halfOff(n uint8) int32 { return frameXMM + 64*int32(n&31) + 32*int32(n>>5) }

// kslot is where the state has opmask register k.
func kslot(k int) opnd { return slot(slotK + k) }

// upperByte is the byte of slotUpper of ZMM register r.
func upperByte(r uint8) opnd { return xm(hSt, 8*slotUpper+int32(r)) }

// What a block knows of the upper half of a ZMM register (translator.zs,
// two bits each).
const (
	upUnknown = 0
	upZero    = 1
	upDirty   = 2
)

// plan finds what the block's instructions need of the host's registers,
// and which those are. Where the host has too few for the instructions
// that come first, the block ends before the next one, which starts
// another (split); where an instruction has no translation after all, it
// says so with its number in n.
func (t *translator) plan(insts []tinst) bool {
	for i := range insts {
		insts[i].idx = i
	}
	if !lowZMM() {
		return true
	}
	z := &t.z
	t.planning = true
	ok := true
	var zs uint64
	z.first = -1
	carry := t.carried()
	for i := range insts {
		ti := &insts[i]
		z.state = append(z.state, zs)
		t.zs, t.zi, t.ztemp = zs, i, 0
		uses, halves := z.uses|vecUses(ti), z.halves
		if !t.planOne(ti) {
			t.n, ok = i, false
			break
		}
		t.b = t.b[:0]
		if carry != 0 && !fits(carry, z.halves, t.ztemp, uses) {
			if i > 0 {
				// The rest in another block.
				t.n, t.split, ok = i, ti.off, false
				break
			}
			carry = 0
		}
		temps := max(z.nTemps, t.ztemp)
		if bits.OnesCount64(z.halves)+temps > 15-bits.OnesCount16(uses&^1) {
			t.n, t.split, ok = i, ti.off, false
			break
		}
		if z.first < 0 && (z.halves != halves || t.ztemp > 0) {
			z.first = i
		}
		z.uses, z.nTemps, zs = uses, temps, t.zs
	}
	t.b = t.b[:0]
	t.planning = false
	if !ok {
		return false
	}
	if carry != 0 {
		z.adopt(carry)
		return true
	}
	if z.first > 0 && (t.selfLoop(insts) || !slices.ContainsFunc(insts[:z.first], leaves)) {
		z.first = 0
	}
	// XMM0 is what some instructions name without saying so.
	free := ^z.uses &^ 1
	take := func() uint8 {
		r := uint8(bits.TrailingZeros16(free))
		free &^= 1 << r
		z.borrow |= 1 << r
		return r
	}
	for h := z.halves; h != 0; h &= h - 1 {
		z.host[bits.TrailingZeros64(h)] = take()
	}
	for k := range z.nTemps {
		z.temps[k] = take()
	}
	if z.first == 0 {
		// Whatever wrote them before it, where it takes them in
		// registers (carry).
		z.written = z.halves
	}
	return true
}

// selfLoop reports whether one of the block's instructions branches to its
// start.
func (t *translator) selfLoop(insts []tinst) bool {
	for i := range insts {
		ti := &insts[i]
		if r, ok := ti.inst.Args[0].(x.Rel); ok && ti.off+ti.inst.Len+int(r) == t.start {
			return true
		}
	}
	return false
}

// emitPast is emit for a block that ends where another starts. A block
// that has halves in host registers takes them out on its way to the other,
// and that one puts them back: where the two make a loop, each time around.
// Such a block goes on past the other's start instead, as far as one that
// starts there would, but for an instruction that the next page has the end
// of: it ends at the last start of another before that one.
func (e *engine) emitPast(b *block, insts []tinst, mem []byte) (*translator, bool) {
	n := len(insts)
	if !slices.ContainsFunc(insts, mapsHalves) {
		return e.emitBlock(b, insts, mem, true)
	}
	more, joined := insts, false
	for off, at := insts[n-1].off+insts[n-1].inst.Len, n; len(more) < maxBlock && off < 1<<12; {
		if b := b.page.block(uint16(off)); b != nil && b.entry != 0 {
			at = len(more)
		}
		ti, ok := e.decodeOne(mem[off:], off)
		if !ok {
			more, joined = more[:at], true
			break
		}
		if !ti.translatable() {
			break
		}
		more = append(more, ti)
		off += ti.inst.Len
		if op := ti.inst.Op; op == x.CALL || op == x.RET || op == x.JMP {
			break
		}
	}
	for len(more) > n {
		t, ok := e.emitBlock(b, more, mem, joined)
		if ok || t.n < n {
			return t, ok
		}
		more, joined = more[:t.n], false
	}
	return e.emitBlock(b, insts, mem, true)
}

// mapsHalves says whether an instruction may need halves in host
// registers.
func mapsHalves(ti tinst) bool {
	return ti.info.kind == kEVEX || ti.info.kind == kAVX && opmaskOp(ti.inst.Op)
}

// planOne goes through what instruction ti needs.
func (t *translator) planOne(ti *tinst) bool {
	switch ti.info.kind {
	case kEVEX:
		return t.lowerEVEX(ti)
	case kAVX:
		if opmaskOp(ti.inst.Op) {
			return t.lowerK(ti)
		}
		if !ti.p.modrm {
			t.vzeroLow(ti)
		} else {
			t.vexUpper(ti)
		}
	}
	return true
}

// vecUses is the host's YMM registers that an instruction names: of the
// guest's ZMM0 to ZMM15, the low halves.
func vecUses(ti *tinst) uint16 {
	if ti.p.vex && !ti.p.modrm {
		return 0xffff // VZEROUPPER and VZEROALL
	}
	var u uint16
	for _, a := range ti.inst.Args {
		if a == nil {
			break
		}
		if n, _, ok := VectorReg(a); ok && n < 16 {
			u |= 1 << n
		}
	}
	return u
}

// mapIn puts the guest's values of the borrowed registers in the frame and
// loads the halves, with the frame's address in f.
func (t *translator) mapIn(f uint8) {
	z := &t.z
	t.mov(true, f, slot(slotRegs))
	for h := z.borrow; h != 0; h &= h - 1 {
		r := uint8(bits.TrailingZeros16(h))
		t.vstore(1, xm(f, frameXMM+64*int32(r)), r)
	}
	for h := z.halves; h != 0; h &= h - 1 {
		n := uint8(bits.TrailingZeros64(h))
		t.vload(1, z.host[n], xm(f, halfOff(n)))
	}
	t.mapped = true
}

// unmap is the way back: on the way out of the block. It uses hC.
func (t *translator) unmap() {
	z := &t.z
	t.mov(true, hC, slot(slotRegs))
	for h := z.halves & z.written; h != 0; h &= h - 1 {
		n := uint8(bits.TrailingZeros64(h))
		t.vstore(1, xm(hC, halfOff(n)), z.host[n])
	}
	for h := z.borrow; h != 0; h &= h - 1 {
		r := uint8(bits.TrailingZeros16(h))
		t.vload(1, r, xm(hC, frameXMM+64*int32(r)))
	}
}

// upperCheck leaves the block for the interpreter if an upper half that
// the block needs to be zeros may not be: at the block's start, where the
// flags are the translator's.
func (t *translator) upperCheck(off int, wrap bool) {
	for q, m := range t.z.clean {
		if m == 0 {
			continue
		}
		t.movImm64(hB, m)
		t.ins(0, true, hB, slot(slotUpper+q), 0x85) // test
		t.addLate(late{kind: lateUpper, at: t.jcc(ccNE), off: off, wrapped: wrap})
	}
}

func (t *translator) upper(r uint8) uint64       { return t.zs >> (2 * r) & 3 }
func (t *translator) setUpper(r uint8, s uint64) { t.zs = t.zs&^(3<<(2*r)) | s<<(2*r) }

// upperZero is for an instruction that wrote 128 or 256 bits of register r,
// and upperFull for one that wrote 512.
func (t *translator) upperZero(r uint8) {
	switch t.upper(r) {
	case upUnknown:
		if !zeroUnknown {
			if t.planning {
				t.z.clean[r/8] |= 0xff << (8 * (r % 8))
				t.z.steps = t.zi + 1
			}
			break
		}
		fallthrough
	case upDirty:
		t.vzero(t.dstHi(r))
		t.movByte(upperByte(r), 0)
	}
	t.setUpper(r, upZero)
}

func (t *translator) upperFull(r uint8) {
	if t.upper(r) != upDirty {
		t.movByte(upperByte(r), 1)
	}
	t.setUpper(r, upDirty)
}

// zeroUnknown makes a block clear an upper half that it knows nothing of
// where it writes fewer bits of the register, as it does one that it has
// written, rather than require it to be zeros: tests set it to run those
// instructions' translations whatever the upper halves are.
var zeroUnknown = false

// The host registers of the halves of the guest's vector registers: lo and
// hi of register r, part of r for half h, and those that the instruction
// writes. While planning they are any.
func (t *translator) half(n uint8, write bool) uint8 {
	if t.planning {
		t.z.halves |= 1 << n
		if write {
			t.z.written |= 1 << n
		}
		return 1
	}
	return t.z.host[n]
}

func (t *translator) lo(r uint8) uint8 {
	if r < 16 {
		return r
	}
	return t.half(r, false)
}

func (t *translator) dstLo(r uint8) uint8 {
	if r < 16 {
		return r
	}
	return t.half(r, true)
}

func (t *translator) hi(r uint8) uint8    { return t.half(32+r, false) }
func (t *translator) dstHi(r uint8) uint8 { return t.half(32+r, true) }

func (t *translator) part(r uint8, h int) uint8 {
	if h == 0 {
		return t.lo(r)
	}
	return t.hi(r)
}

func (t *translator) dstPart(r uint8, h int) uint8 {
	if h == 0 {
		return t.dstLo(r)
	}
	return t.dstHi(r)
}

// temp is a register of the instruction's own.
func (t *translator) temp() uint8 {
	t.ztemp++
	if t.planning {
		return 1
	}
	return t.z.temps[t.ztemp-1]
}

// vc emits an instruction of AVX whose rm is the constant at off of
// zmmConsts, and which has no constant byte.
func (t *translator) vc(m, pp, l byte, w bool, vvvv, reg uint8, off int, op byte) {
	t.vx(m, pp, l, w, vvvv, reg, opnd{mem: true, reg: noReg, index: noReg, rip: true}, op)
	le.PutUint32(t.b[len(t.b)-4:], uint32(int64(t.consts)+int64(off)-int64(t.base)-int64(len(t.b))))
}

// expand makes v the vector of opmask register k for the elements of half
// h of an instruction with elements of elem bytes: all ones in those that
// k selects, else zeros. A scalar instruction's has element 0 as k says
// and all ones in the others.
func (t *translator) expand(v uint8, k, elem int, l byte, h int, scalar bool) {
	ks := kslot(k)
	switch {
	case scalar && elem == 8:
		t.vbroadcast(0x59, l, v, ks)
		t.vc(1, pp66, l, false, v, v, cOne8, vAnd)
		t.vc(2, pp66, l, false, v, v, cOne8, 0x29) // vpcmpeqq
	case scalar:
		t.vbroadcast(0x58, l, v, ks)
		t.vc(1, pp66, l, false, v, v, cOne4, vAnd)
		t.vc(1, pp66, l, false, v, v, cOne4, 0x76) // vpcmpeqd
	case elem == 8:
		t.vbroadcast(0x59, l, v, ks)
		t.vc(1, pp66, l, false, v, v, cBits8+32*h, vAnd)
		t.vc(2, pp66, l, false, v, v, cBits8+32*h, 0x29)
	case elem == 4:
		t.vbroadcast(0x58, l, v, ks)
		t.vc(1, pp66, l, false, v, v, cBits4+32*h, vAnd)
		t.vc(1, pp66, l, false, v, v, cBits4+32*h, 0x76)
	case elem == 2:
		t.vbroadcast(0x79, l, v, xm(hSt, 8*int32(slotK+k)+2*int32(h)))
		t.vc(1, pp66, l, false, v, v, cBits2, vAnd)
		t.vc(1, pp66, l, false, v, v, cBits2, 0x75) // vpcmpeqw
	default:
		t.vbroadcast(0x58, l, v, xm(hSt, 8*int32(slotK+k)+4*int32(h)))
		t.vc(2, pp66, l, false, v, v, cShuf1, 0x00) // vpshufb
		t.vc(1, pp66, l, false, v, v, cBits1, vAnd)
		t.vc(1, pp66, l, false, v, v, cBits1, 0x74) // vpcmpeqb
	}
}

// merge writes res to dst where mask v selects, and keeps dst or clears
// it elsewhere.
func (t *translator) merge(l byte, dst, res, v uint8, zeroing bool) {
	if zeroing {
		t.vlogic(vAnd, l, dst, res, xr(v))
	} else {
		t.vblend(l, dst, dst, xr(res), v)
	}
}

// evexMem puts the host's address of the memory operand in hA, after
// looking at all of it, or at all of its group (groupAccess).
func (t *translator) evexMem(ti *tinst) {
	if t.planning {
		return
	}
	if g := t.member(); g != nil {
		if m := t.grouped(ti, g); m.disp != 0 {
			t.lea(true, hA, m)
		}
		return
	}
	t.ea(ti)
	t.check(ti, int(ti.info.size), ti.info.store, ti.info.align)
}

// opmaskOp reports whether op is an instruction of opmask registers.
func opmaskOp(op x.Op) bool { return isOpmask[op] }

var isOpmask = func() map[x.Op]bool {
	m := map[x.Op]bool{}
	for _, op := range opmaskOps {
		m[op] = true
	}
	return m
}()

// A twin is the instruction of AVX or AVX2 that computes what an EVEX
// instruction does, on the registers that VEX has.
type twin struct {
	ok     bool
	m, pp  byte
	w      bool
	l      uint8 // lAny, l0, l1 or lIG
	feat   uint8
	op     x.Op
	scalar bool
	regs   bool // of registers only: the memory form has no twin
}

// evexTwins has the twin of each form of evexTable: the VEX form of the
// same map, prefix and opcode with the same name and operands, or of the
// names that VEX has for some. The tables it reads are made by init.
var evexTwins = sync.OnceValue(func() []twin {
	tw := make([]twin, len(evexTable))
	rename := map[x.Op]x.Op{
		x.VMOVDQU8: x.VMOVDQU, x.VMOVDQU16: x.VMOVDQU, x.VMOVDQU32: x.VMOVDQU, x.VMOVDQU64: x.VMOVDQU,
		x.VMOVDQA32: x.VMOVDQA, x.VMOVDQA64: x.VMOVDQA, x.VPANDD: x.VPAND, x.VPANDQ: x.VPAND,
		x.VPANDND: x.VPANDN, x.VPANDNQ: x.VPANDN, x.VPORD: x.VPOR, x.VPORQ: x.VPOR, x.VPXORD: x.VPXOR, x.VPXORQ: x.VPXOR,
		x.VEXTRACTF32X4: x.VEXTRACTF128, x.VEXTRACTF64X2: x.VEXTRACTF128,
		x.VEXTRACTI32X4: x.VEXTRACTI128, x.VEXTRACTI64X2: x.VEXTRACTI128,
		x.VINSERTF32X4: x.VINSERTF128, x.VINSERTF64X2: x.VINSERTF128,
		x.VINSERTI32X4: x.VINSERTI128, x.VINSERTI64X2: x.VINSERTI128,
		x.VBROADCASTF32X4: x.VBROADCASTF128, x.VBROADCASTF64X2: x.VBROADCASTF128,
		x.VBROADCASTI32X4: x.VBROADCASTI128, x.VBROADCASTI64X2: x.VBROADCASTI128,
		x.VRNDSCALEPS: x.VROUNDPS, x.VRNDSCALEPD: x.VROUNDPD, x.VRNDSCALESS: x.VROUNDSS, x.VRNDSCALESD: x.VROUNDSD,
	}
	kinds := map[uint8][]uint8{eV: {oV, oVx}, eH: {oH, oHx}, eW: {oW, oWx, oU, oUx}, eU: {oU, oUx}, eM: {oM},
		eE: {oE}, eEq: {oEq}, eR: {oR}, eRq: {oRq}, eG: {oG}, eGq: {oGq}, eI: {oI}}
	for m := range 3 {
		for pp := range 4 {
			for code := range 256 {
				for _, k := range evexIndex[m][pp][code] {
					f := &evexTable[k]
					want, vpp := f.op, pp
					if r, ok := rename[f.op]; ok {
						want = r
					}
					if pp == ppF2 && code&0xef == 0x6f {
						vpp = ppF3 // VMOVDQU8 and VMOVDQU16
					}
				forms:
					for _, v := range vexForms[m][vpp][code] {
						if v.op != want || v.digit != f.digit || int(v.n) != int(f.n) {
							continue
						}
						regs := false
						for j, a := range f.args[:f.n] {
							found := false
							for _, o := range kinds[a&15] {
								found = found || v.args[j] == o
							}
							if !found {
								continue forms
							}
							regs = regs || a&15 == eW && (v.args[j] == oU || v.args[j] == oUx)
						}
						tw[k] = twin{ok: true, m: byte(m + 1), pp: byte(vpp), w: v.w == w1, l: v.l, feat: v.feat, op: v.op,
							scalar: f.flags&efScalar != 0, regs: regs}
						break
					}
				}
			}
		}
	}
	return tw
})

// twinOf is the twin of instruction i.
func twinOf(i *x.Inst) *twin { return &evexTwins()[i.Opcode&0xffff] }

// usable reports whether the host runs the twin as the interpreter does.
func (w *twin) usable() bool {
	if !w.ok || ops[w.op].kind != kAVX {
		return false
	}
	switch w.feat {
	case vexF16C:
		return hostF16C()
	case vexAVX512F, vexAVX512DQ, vexAVX512BW:
		return false
	}
	return true
}

// An operand of an EVEX instruction, by where its encoding has it.
type eopnd struct {
	kind uint8 // eV and so on, with the size
	reg  uint8 // a vector register, an opmask register or a general register
	mem  bool
}

// evexOperands is the operands of an instruction in its ModRM.reg,
// EVEX.V'vvvv and ModRM.rm: the first the destination where it is
// written.
type evexOperands struct {
	reg, vvvv, rm eopnd
	dst           *eopnd // nil where nothing is written but flags or memory
	imm           int    // the constant byte, or -1
}

func operandsOf(ti *tinst) *evexOperands {
	i, p := &ti.inst, &ti.p
	f := evexOf(i)
	o := &evexOperands{imm: -1}
	for j, k := range f.args[:f.n] {
		var e *eopnd
		switch k & 15 {
		case eV, eK, eG, eGq:
			e = &o.reg
			e.reg = p.evexReg()
			if k&15 != eV {
				e.reg = p.regField()
			}
		case eH:
			e = &o.vvvv
			e.reg = p.vvvv
		case eW, eU, eM, eKU, eE, eEq, eR, eRq:
			e = &o.rm
			e.mem = p.mod != 3
			e.reg = p.evexRM()
			if k&15 != eW && k&15 != eU && k&15 != eM {
				e.reg = p.rmField()
			}
		case eI:
			o.imm = int(i.Args[j].(x.Imm))
			continue
		default:
			continue
		}
		e.kind = k
		if j == 0 {
			o.dst = e
		}
	}
	switch i.Op {
	case x.VUCOMISS, x.VUCOMISD, x.VCOMISS, x.VCOMISD:
		o.dst = nil
	}
	return o
}

func (e *eopnd) vector() bool {
	switch e.kind & 15 {
	case eV, eH, eW, eU, eM:
		return !e.mem
	}
	return false
}

// lowerEVEX translates an EVEX instruction for a host without AVX-512, or
// reports that it has no translation.
func (t *translator) lowerEVEX(ti *tinst) bool {
	i := &ti.inst
	if i.SAE {
		return false
	}
	switch i.Op {
	case x.VMOVDQU8, x.VMOVDQU16, x.VMOVDQU32, x.VMOVDQU64, x.VMOVDQA32, x.VMOVDQA64,
		x.VMOVUPS, x.VMOVUPD, x.VMOVAPS, x.VMOVAPD:
		if evexMask(i) != 0 {
			return t.lowerMove(ti)
		}
	case x.VPCMPEQB, x.VPCMPEQW, x.VPCMPEQD, x.VPCMPEQQ, x.VPCMPGTB, x.VPCMPGTW, x.VPCMPGTD, x.VPCMPGTQ,
		x.VPCMPB, x.VPCMPW, x.VPCMPD, x.VPCMPQ, x.VPCMPUB, x.VPCMPUW, x.VPCMPUD, x.VPCMPUQ,
		x.VPTESTMB, x.VPTESTMW, x.VPTESTMD, x.VPTESTMQ, x.VPTESTNMB, x.VPTESTNMW, x.VPTESTNMD, x.VPTESTNMQ,
		x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD:
		return t.lowerCompare(ti)
	case x.VPTERNLOGD, x.VPTERNLOGQ:
		return t.lowerTernary(ti)
	case x.VALIGND, x.VALIGNQ:
		return t.lowerAlign(ti)
	case x.VPBLENDMB, x.VPBLENDMW, x.VPBLENDMD, x.VPBLENDMQ, x.VBLENDMPS, x.VBLENDMPD:
		return t.lowerBlend(ti)
	case x.VPMOVM2B, x.VPMOVM2W, x.VPMOVM2D, x.VPMOVM2Q:
		return t.lowerFromMask(ti)
	case x.VPMOVB2M, x.VPMOVW2M, x.VPMOVD2M, x.VPMOVQ2M:
		return t.lowerToMask(ti)
	case x.VEXTRACTF32X4, x.VEXTRACTF64X2, x.VEXTRACTI32X4, x.VEXTRACTI64X2,
		x.VEXTRACTF32X8, x.VEXTRACTF64X4, x.VEXTRACTI32X8, x.VEXTRACTI64X4:
		return t.lowerExtract(ti)
	case x.VINSERTF32X4, x.VINSERTF64X2, x.VINSERTI32X4, x.VINSERTI64X2,
		x.VINSERTF32X8, x.VINSERTF64X4, x.VINSERTI32X8, x.VINSERTI64X4:
		return t.lowerInsert(ti)
	case x.VBROADCASTSS, x.VBROADCASTSD, x.VBROADCASTF32X2, x.VBROADCASTI32X2,
		x.VBROADCASTF32X4, x.VBROADCASTF64X2, x.VBROADCASTI32X4, x.VBROADCASTI64X2,
		x.VBROADCASTF32X8, x.VBROADCASTF64X4, x.VBROADCASTI32X8, x.VBROADCASTI64X4,
		x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ:
		return t.lowerBroadcast(ti)
	case x.VCVTUSI2SS, x.VCVTUSI2SD:
		return t.lowerFromUnsigned(ti)
	case x.VCVTSS2USI, x.VCVTTSS2USI, x.VCVTSD2USI, x.VCVTTSD2USI:
		return t.lowerToUnsigned(ti)
	case x.VCVTPS2UDQ, x.VCVTTPS2UDQ:
		return t.lowerToUnsignedPacked(ti)
	case x.VCVTPD2QQ, x.VCVTTPD2QQ:
		return t.lowerToQuads(ti)
	case x.VCVTUDQ2PD:
		return t.lowerFromUnsignedDwords(ti)
	case x.VPCOMPRESSD, x.VPCOMPRESSQ, x.VCOMPRESSPS, x.VCOMPRESSPD,
		x.VPEXPANDD, x.VPEXPANDQ, x.VEXPANDPS, x.VEXPANDPD:
		return t.lowerCompress(ti)
	case x.VPMULLQ, x.VPSRAQ, x.VPSRAVQ, x.VPABSQ, x.VPMAXSQ, x.VPMAXUQ, x.VPMINSQ, x.VPMINUQ,
		x.VPROLD, x.VPROLQ, x.VPRORD, x.VPRORQ, x.VPROLVD, x.VPROLVQ, x.VPRORVD, x.VPRORVQ:
		return t.lowerInts(ti)
	case x.VSHUFF32X4, x.VSHUFF64X2, x.VSHUFI32X4, x.VSHUFI64X2:
		return t.lowerShuffle(ti)
	case x.VPMOVWB, x.VPMOVSWB, x.VPMOVUSWB, x.VPMOVDB, x.VPMOVSDB, x.VPMOVUSDB, x.VPMOVQB, x.VPMOVSQB, x.VPMOVUSQB,
		x.VPMOVDW, x.VPMOVSDW, x.VPMOVUSDW, x.VPMOVQW, x.VPMOVSQW, x.VPMOVUSQW, x.VPMOVQD, x.VPMOVSQD, x.VPMOVUSQD:
		return t.lowerNarrow(ti)
	case x.VCVTQQ2PD, x.VCVTUQQ2PD, x.VCVTUDQ2PS:
		return t.lowerFromInt(ti)
	case x.VPSLLVW, x.VPSRLVW, x.VPSRAVW:
		return t.lowerShiftW(ti)
	case x.VPERMW, x.VPERMT2W, x.VPERMI2W:
		return t.lowerPermW(ti)
	case x.VPLZCNTD, x.VPLZCNTQ:
		return t.lowerLzcnt(ti)
	case x.VPBROADCASTMB2Q, x.VPBROADCASTMW2D:
		return t.lowerBroadcastK(ti)
	case x.VRNDSCALEPS, x.VRNDSCALEPD, x.VRNDSCALESS, x.VRNDSCALESD:
		if operandsOf(ti).imm >= 16 {
			return false // of a scale: VROUND's are the rest
		}
	case x.VPERMD, x.VPERMPS:
		if evexVL(i) == 64 {
			return t.lowerPerm(ti)
		}
	case x.VPERMQ, x.VPERMPD:
		if ti.p.esc == 2 {
			return t.lowerPerm(ti) // by a vector of indexes
		}
	case x.VPERMI2D, x.VPERMI2Q, x.VPERMI2PS, x.VPERMI2PD, x.VPERMT2D, x.VPERMT2Q, x.VPERMT2PS, x.VPERMT2PD:
		return t.lowerPerm(ti)
	case x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ,
		x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ:
		if evexVL(i) == 64 {
			return t.lowerWiden(ti)
		}
	}
	if c, ok := evexConversions[i.Op]; ok && c.from != c.to && evexVL(i) == 64 {
		return t.lowerConvert(ti)
	}
	return t.lowerTwin(ti)
}

// The vector length of an instruction: VEX.L of each operation, and how
// many it takes.
func evexLength(i *x.Inst) (l byte, halves int) {
	switch vl := evexVL(i); {
	case evexOf(i).flags&efScalar != 0, vl == 16:
		return 0, 1
	case vl == 32:
		return 1, 1
	}
	return 1, 2
}

// lowerTwin translates an instruction as its twin: two of 256 bits for one
// of 512 that computes each half of its result from the same half of its
// operands, or from all of an XMM register or memory of 16 bytes.
func (t *translator) lowerTwin(ti *tinst) bool {
	i, p := &ti.inst, &ti.p
	f := evexOf(i)
	tw := twinOf(i)
	if !tw.usable() {
		return false
	}
	l, halves := evexLength(i)
	if tw.l == l0 && l != 0 || tw.l == l1 && l != 1 {
		return false
	}
	o := operandsOf(ti)
	mask := evexMask(i)
	masked := mask != 0 && f.elem != 0
	if masked && (o.dst == nil || !o.dst.vector() || !tw.scalar && o.dst.kind&0xf0 != zFull) {
		return false
	}
	// Floating point with an opmask computes 1.0 in the elements that the
	// opmask leaves out, which raises no exception, and the instructions
	// of FMA start from the destination's elements.
	float := masked && evexFloats[i.Op]
	if float && !sanitized(i.Op) {
		return false
	}
	fma := slices.Contains(fmaOps, i.Op)
	if halves == 2 {
		if i.Op == x.VPERMD || i.Op == x.VPERMPS {
			return false
		}
		for _, k := range f.args[:f.n] {
			if s := k & 0xf0; k&15 != eI && s != zFull && s != z128 {
				return false
			}
		}
	}
	regGPR, rmGPR := evexGPR(i)
	if (regGPR || rmGPR) && halves == 2 {
		return false
	}
	if o.rm.mem {
		t.evexMem(ti)
	}
	var store [2]back
	backs := store[:0]
	var regG, rmG uint8
	if regGPR {
		regG, backs = t.field(ti, p.regField(), hB, backs)
	}
	if rmGPR && !o.rm.mem {
		rmG, backs = t.field(ti, p.rmField(), hA, backs)
	}
	// An element that EVEX.b broadcasts, in a register of its own.
	var bcast uint8
	if i.Broadcast {
		bcast = t.temp()
		t.vbroadcast(broadcastOp[f.bcst], l, bcast, xm(hA, 0))
	}
	// An XMM operand that the first half's result would overwrite.
	var keep uint8
	kept := uint8(0xff)
	if halves == 2 && o.dst != nil {
		for _, e := range []*eopnd{&o.vvvv, &o.rm} {
			if e.kind&0xf0 == z128 && e.vector() && e.reg == o.dst.reg {
				keep, kept = t.temp(), e.reg
				t.vcopy(0, keep, t.lo(e.reg))
			}
		}
	}
	var res, v uint8
	if masked {
		res, v = t.temp(), t.temp()
	}
	// A twin of registers only takes memory in a register, and so does a
	// scalar operand that floating point with an opmask blends.
	var load uint8
	if o.rm.mem && !i.Broadcast && (tw.regs || float && tw.scalar) {
		load = t.temp()
	}
	var one, s1, s2 uint8
	if float {
		one, s1, s2 = t.temp(), t.temp(), t.temp()
		c := cF1
		if f.elem == 8 {
			c = cD1
		}
		t.vc(1, ppNone, l, false, 0, one, c, 0x10) // vmovups
	}
	operand := func(e *eopnd, h int, isDst bool) opnd {
		switch {
		case e.mem && i.Broadcast:
			return xr(bcast)
		case e.mem && e.kind&0xf0 == zFull && halves == 2:
			return xm(hA, 32*int32(h))
		case e.mem:
			return xm(hA, 0)
		case !e.vector():
			return xr(e.reg)
		case isDst && masked:
			return xr(res)
		case isDst:
			return xr(t.dstPart(e.reg, h))
		case e.kind&0xf0 == z128 && e.reg == kept:
			return xr(keep)
		case e.kind&0xf0 == z128 || halves == 1:
			return xr(t.lo(e.reg))
		}
		return xr(t.part(e.reg, h))
	}
	for h := range halves {
		if masked {
			t.expand(v, mask, int(f.elem), l, h, tw.scalar)
		}
		reg := p.reg // a digit of the opcode
		if f.digit < 0 {
			if regGPR {
				reg = regG
			} else {
				reg = operand(&o.reg, h, o.dst == &o.reg).reg
			}
		}
		var vvvv uint8
		if o.vvvv.kind != 0 {
			vvvv = operand(&o.vvvv, h, o.dst == &o.vvvv).reg
		}
		var rm opnd
		switch {
		case rmGPR && !o.rm.mem:
			rm = xr(rmG)
		case o.rm.kind != 0:
			rm = operand(&o.rm, h, o.dst == &o.rm)
		}
		if load != 0 {
			switch {
			case !tw.scalar:
				t.vload(l, load, rm)
			case f.elem == 8:
				t.vx(1, ppF2, 0, false, 0, load, rm, 0x10) // vmovsd
			default:
				t.vx(1, ppF3, 0, false, 0, load, rm, 0x10) // vmovss
			}
			rm = xr(load)
		}
		if float {
			if o.vvvv.kind != 0 && o.dst != &o.vvvv {
				t.vblend(l, s1, one, xr(vvvv), v)
				vvvv = s1
			}
			if o.rm.kind != 0 && o.dst != &o.rm {
				t.vblend(l, s2, one, rm, v)
				rm = xr(s2)
			}
			if fma {
				d := t.lo(o.dst.reg)
				if halves == 2 {
					d = t.part(o.dst.reg, h)
				}
				t.vblend(l, res, one, xr(d), v)
			}
		}
		t.vx(tw.m, tw.pp, l, tw.w, vvvv, reg, rm, p.op)
		if imm := o.imm; imm >= 0 {
			if h == 1 && (i.Op == x.VSHUFPD || i.Op == x.VPERMILPD) {
				imm >>= 4 // a bit for each element
			}
			t.raw(byte(imm))
		}
		if masked {
			t.merge(l, t.dstPart(o.dst.reg, h), res, v, i.Zeroing)
		}
	}
	for _, b := range backs {
		t.movTo(true, b.to, b.from)
	}
	if o.dst != nil && o.dst.vector() {
		if halves == 2 {
			t.upperFull(o.dst.reg)
		} else {
			t.upperZero(o.dst.reg)
		}
	}
	return true
}
