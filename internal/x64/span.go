//go:build amd64 || arm64

package x64

import (
	"math/bits"

	"github.com/adrianliechti/roomette/internal/mmu"
	x "golang.org/x/arch/x86/x86asm"
)

// span makes the access of exit d that reaches into a second page, which
// translated code cannot (its table translates one page at a time), for
// the moves between a register and memory: MOV, MOVZX, MOVSX and MOVSXD of
// the general registers, and the unaligned moves of SSE, AVX and AVX-512
// (without an opmask) of a whole vector or of its low element. It makes it
// as translated code would through an entry of each page (fillPage): only
// where both pages allow the access, and not into code that runs or where
// someone else has to hear of a store first. It returns the pc of the next
// instruction, the access done; or false if the access is the
// interpreter's, which faults exactly where one does.
//
// The interpreter would make the access too, but leaving translated code
// for it and coming back costs far more than the access: glibc's memcpy,
// which aligns its stores and not its loads, has a vector load into two
// pages for each few KiB that it copies.
func (e *engine) span(d *exitDesc) (next uint64, ok bool) {
	_, va, ok := e.missAt(d)
	n := int(d.size)
	if !ok || d.align || d.refund == 0 || va>>12 == (va+uint64(n)-1)>>12 || d.span&3 == spanNone {
		return 0, false
	}
	r := e.c.r
	e.save(r, d)
	f, imm := d.span, uint64(0)
	if f == 0 {
		var keep bool
		f, imm, keep = e.spanForm(d, va)
		if keep {
			d.span = f
		}
		if f&3 == spanNone {
			return 0, false
		}
	}
	first := e.fillPage(va, d.write)
	if first == nil {
		return 0, false
	}
	second := e.fillPage(va+uint64(n-1), d.write)
	if second == nil {
		return 0, false
	}
	first = first[va&0xfff:]
	// One access as translated code would make it (order.go): after those
	// before it and before those after it.
	e.c.fence()
	defer e.c.fence()
	var buf [64]byte
	b := buf[:n]
	reg := int(f >> 8 & 31)
	if !d.write {
		mmu.Copy(b[mmu.Copy(b, first):], second)
	}
	switch {
	case f&3 == spanVector && d.write:
		copy(b, r.zmm[reg][:])
	case f&3 == spanVector:
		z := &r.zmm[reg]
		copy(z[:], b)
		if f&spanAll != 0 {
			clear(z[n:])
		} else {
			clear(z[n:16])
		}
	case d.write:
		if f&spanImm != 0 {
			le.PutUint64(buf[:], imm)
		} else {
			le.PutUint64(buf[:], r.gpr[reg])
		}
	default:
		v := le.Uint64(buf[:])
		if f&spanSigned != 0 {
			v = uint64(signed(v, n))
		}
		g := &r.gpr[reg]
		switch w := 1 << (f >> 16 & 3); w {
		case 2:
			*g = *g&^0xffff | v&0xffff
		default:
			*g = v & Mask(w)
		}
	}
	if d.write {
		mmu.Copy(second, b[mmu.Copy(first, b):])
	}
	e.load(r)
	return e.pcOf(d) + uint64(f>>2&15), true
}

// What span finds of the instruction of an exit (exitDesc.span), in bits 0
// and 1: nothing yet, that its access is the interpreter's, or that it
// moves the bytes between memory and a vector register or a general one.
// Bits 2 to 5 are the instruction's length, bits 8 to 12 the register's
// number, and bits 16 and 17 how many bytes of a general register a load
// writes, 2, 4 or 8, as a power of two. A load into a vector register
// clears it above the bytes, up to the end of its XMM register (SSE) or
// with spanAll of its ZMM register (VEX and EVEX); one into a general
// register extends their sign with spanSigned. A store of a constant is
// spanImm, which spanForm says each time.
const (
	spanNone    = 1
	spanVector  = 2
	spanGeneral = 3
	spanAll     = 1 << 13
	spanSigned  = 1 << 14
	spanImm     = 1 << 15
)

// spanForm looks at the instruction of exit d, with the registers in the
// frame, and says what span is to make of it, and whether it may keep that
// in d: of a constant that it stores, also the constant.
func (e *engine) spanForm(d *exitDesc, va uint64) (f uint32, imm uint64, keep bool) {
	c := e.c
	pc := e.pcOf(d)
	code := c.mem.UserPage(pc, 2)
	if code == nil {
		return spanNone, 0, false
	}
	inst, ok := e.decodeAt(code[pc&0xfff:])
	if !ok || inst.MemBytes != int(d.size) || inst.Args[2] != nil {
		return spanNone, 0, ok
	}
	// The memory, and the register or constant: memory first is a store.
	m, store := inst.Args[0].(x.Mem)
	arg := inst.Args[1]
	if !store {
		if m, ok = inst.Args[1].(x.Mem); !ok {
			return spanNone, 0, true
		}
		arg = inst.Args[0]
	}
	// d's access has to be the instruction's.
	c.inst, c.next = inst, pc+uint64(inst.Len)
	if store != d.write || c.address(m, true) != va {
		return spanNone, 0, true
	}
	f = uint32(inst.Len) << 2
	vector := false
	switch {
	case IsEVEX(inst):
		if evexMask(inst) != 0 || inst.Broadcast {
			return spanNone, 0, true
		}
		fallthrough
	case IsVEX(inst):
		switch inst.Op {
		case x.VMOVUPS, x.VMOVUPD, x.VMOVDQU, x.VLDDQU, x.VMOVDQU8, x.VMOVDQU16, x.VMOVDQU32, x.VMOVDQU64,
			x.VMOVSS, x.VMOVSD, x.VMOVD, x.VMOVQ:
			vector, f = true, f|spanAll
		default:
			return spanNone, 0, true
		}
	default:
		switch inst.Op {
		case x.MOVUPS, x.MOVUPD, x.MOVDQU, x.LDDQU, x.MOVSS, x.MOVSD_XMM, x.MOVD, x.MOVQ:
			vector = true
		case x.MOVSX, x.MOVSXD:
			f |= spanSigned
		case x.MOV, x.MOVNTI, x.MOVZX:
		default:
			return spanNone, 0, true
		}
	}
	if vector {
		v, size, ok := VectorReg(arg)
		if !ok || size < int(d.size) {
			return spanNone, 0, true
		}
		return f | spanVector | uint32(v)<<8, 0, true
	}
	switch a := arg.(type) {
	case x.Reg:
		i, w, _ := RegInfo(a)
		if i < 0 || w < 2 {
			return spanNone, 0, true
		}
		return f | spanGeneral | uint32(i)<<8 | uint32(bits.Len(uint(w))-1)<<16, 0, true
	case x.Imm:
		if store {
			return f | spanGeneral | spanImm, uint64(a), false
		}
	}
	return spanNone, 0, true
}
