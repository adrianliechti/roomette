package x64

import (
	"math/bits"

	x "golang.org/x/arch/x86/x86asm"
)

// Halves in registers from block to block, on a host without AVX-512
// (translate_evex_amd64.go): a block that has them goes with them to a
// block that takes them as they are, instead of taking them out of the
// registers for the other to put them back.
//
// Each block starts with two MOVs into hC that change nothing but say what
// it takes (header): the negated signature of its plan (zplan.sig), where
// it maps its halves at its start, else zero; and where it takes them,
// past mapIn. A block that has halves in registers and goes to another
// looks at that one's header (carry): where it has the same signature, the
// block goes there with them. A block that the engine makes for where one
// went without them (slotCarry) plans for the same halves in the same
// registers, where its instructions allow, and ends before one that does
// not: so a loop that crosses a page keeps them all the way around.

// sig identifies the registers of a plan: its halves, which are of bits 16
// on, and in its low 16 bits the host registers that it borrows, whose
// first ones have the halves in order.
func (z *zplan) sig() uint64 { return z.halves | uint64(z.borrow) }

// Where a block's header has its signature and the address of where it
// takes halves in registers.
const headSig, headAccept = 2, 12

// header is a block's, with where it takes them yet to come.
func (t *translator) header(sig uint64) {
	t.movImm64(hC, -sig)
	t.movImm64(hC, 0)
}

// movImm64 loads a constant of 64 bits into a register.
func (a *asm) movImm64(r uint8, v uint64) {
	a.raw(0x48|r>>3, 0xb8|r&7)
	a.b = le.AppendUint64(a.b, v)
}

// accepts returns where block b takes halves in registers of signature sig,
// or 0.
func (t *translator) accepts(b *block, sig uint64) uintptr {
	at := int(b.entry - t.e.codeBase)
	if le.Uint64(t.e.code[at+headSig:]) != -sig {
		return 0
	}
	return uintptr(le.Uint64(t.e.code[at+headAccept:]))
}

// carried is the signature of the halves that a block had on its way to
// this one, where the engine makes this one for that (slotCarry).
func (t *translator) carried() uint64 {
	if st := t.e.st; st.slot[slotA]&0xfff == uint64(t.start) {
		return st.slot[slotCarry]
	}
	return 0
}

// adopt makes the block's plan the one of signature sig.
func (z *zplan) adopt(sig uint64) {
	z.halves, z.borrow, z.written, z.first = sig&^0xffff, uint16(sig), sig&^0xffff, 0
	regs := z.borrow
	take := func() uint8 {
		r := uint8(bits.TrailingZeros16(regs))
		regs &= regs - 1
		return r
	}
	for h := z.halves; h != 0; h &= h - 1 {
		z.host[bits.TrailingZeros64(h)] = take()
	}
	for z.nTemps = 0; regs != 0; z.nTemps++ {
		z.temps[z.nTemps] = take()
	}
}

// leaves reports whether the translation of ti may leave the block: all
// but those of registers alone that the host has.
func leaves(ti tinst) bool {
	switch ti.info.kind {
	case kInt, kSSE, kXG, kXGw, kGX, kSame, kVex, kAVX, kEVEX:
		for _, a := range ti.inst.Args {
			if _, ok := a.(x.Mem); ok {
				return true
			}
		}
		return false
	case kLea, kNop:
		return false
	}
	return true
}

// fits reports whether instructions that need halves and temporaries and
// name the host registers uses fit the plan of signature sig.
func fits(sig, halves uint64, temps int, uses uint16) bool {
	free := bits.OnesCount16(uint16(sig)) - bits.OnesCount64(sig&^0xffff)
	return halves&^sig == 0 && uses&uint16(sig) == 0 && temps <= free
}

// carry is probe for a block that has halves in registers: to a block
// that takes them as they are, with them; else without them. Where the
// jump cache does not have the block, the engine has the signature.
func (t *translator) carry() {
	sig := t.z.sig()
	t.movTo(true, slot(slotRCX), hRCX)
	t.jcFind()
	hit := t.jrcxz()
	miss := t.jmp()
	t.bind8(hit)
	t.mov(true, hB, xmi(hSt, hB, 0, jcOff+8))
	// The block's header has the negated signature where it takes the
	// same.
	t.mov(true, hRCX, xm(hB, headSig))
	t.movImm64(hC, sig)
	t.lea(true, hRCX, xmi(hRCX, hC, 0, 0))
	same := t.jrcxz()
	other := t.jmp()
	t.bind8(same)
	t.mov(true, hB, xm(hB, headAccept))
	t.mov(true, hRCX, slot(slotRCX))
	t.jmpReg(hB)
	t.bind(other)
	t.mov(true, hRCX, slot(slotRCX))
	t.unmap()
	t.jmpReg(hB)
	t.bind(miss)
	t.mov(true, hRCX, slot(slotRCX))
	t.unmap()
	t.movImm64(hC, sig)
	t.movTo(true, slot(slotCarry), hC)
	t.mapped = false
	t.exit(exitDesc{kind: xJump, k: t.n})
}

// carryTo is jump for a block that has halves in registers. To a block of
// the page that may be linked to, it goes with them if that one takes
// them, and else reports that it does not; to any other, by way of the
// jump cache (carry).
func (t *translator) carryTo(target int64) bool {
	if target >= 0 && target < 1<<12 && t.e.linking {
		if b := t.pg.block(uint16(target)); b != nil && b.entry != 0 && b.tail == nil {
			at := t.accepts(b, t.z.sig())
			if at == 0 {
				return false
			}
			t.pcConst(hA, target)
			j := t.chain()
			le.PutUint32(t.b[j:], uint32(int64(at)-int64(t.base)-int64(j)-4))
			t.addLate(late{kind: lateSelf, at: j, target: target, linked: true})
			t.mapped = false
			return true
		}
	}
	t.pcConst(hA, target)
	t.carry()
	return true
}
