package x64

import "math/bits"

// The host's registers. Translated code keeps each general register of the
// guest in the host register of the same number, X0 to X15, and each XMM
// register in the vector register of the same number.
const (
	hA   = 16 // scratch: a guest address, and the guest pc on the way to a block
	hB   = 17 // scratch: the host address of a page
	hSt  = 19 // the engine's state: the address of state.slot
	hBud = 20 // instructions left, signed
	hPF  = 21 // the low byte has the parity that the guest's PF says
	hAF  = 22 // bit 4, xored with bit 4 of hPF, is the guest's AF
	hPg  = 23 // the guest address of the page whose code is running
	hT0  = 24 // scratch of an instruction
	hT1  = 25
	hT2  = 26
	hG   = 27 // group 0's host address of its bytes less the guest's (groups.go)
	hC   = 29 // scratch of a look at the table
	hOff = 30 // where in its page a guest address is
	zr   = 31

	vT0 = 16 // scratch vectors
	vT1 = 17
	vT2 = 18
)

// AArch64 conditions.
const (
	cEQ, cNE, cHS, cLO, cMI, cPL, cVS, cVC = 0, 1, 2, 3, 4, 5, 6, 7
	cHI, cLS, cGE, cLT, cGT, cLE           = 8, 9, 10, 11, 12, 13
)

// asm collects the words of one piece of host code. far says that a branch
// in it has a target that it does not reach.
type asm struct {
	w   []uint32
	far bool
}

func (a *asm) emit(w uint32) { a.w = append(a.w, w) }
func (a *asm) pos() int      { return len(a.w) }

func sfBit(wide bool) uint32 {
	if wide {
		return 1 << 31
	}
	return 0
}

// movImm loads a constant with as few instructions as MOVZ, MOVN and MOVK
// take for it.
func (a *asm) movImm(d uint32, v uint64) {
	if v == 0 {
		a.emit(0xd2800000 | d)
		return
	}
	zeros, ones := 0, 0
	for s := 0; s < 64; s += 16 {
		switch uint16(v >> s) {
		case 0:
			zeros++
		case 0xffff:
			ones++
		}
	}
	if ones > zeros {
		first := true
		for s := uint32(0); s < 64; s += 16 {
			part := uint32(uint16(v >> s))
			if part == 0xffff {
				continue
			}
			if first {
				a.emit(0x92800000 | s/16<<21 | (part^0xffff)<<5 | d) // MOVN
				first = false
			} else {
				a.emit(0xf2800000 | s/16<<21 | part<<5 | d)
			}
		}
		if first {
			a.emit(0x92800000 | d) // all ones
		}
		return
	}
	first := true
	for s := uint32(0); s < 64; s += 16 {
		part := uint32(uint16(v >> s))
		if part == 0 {
			continue
		}
		if first {
			a.emit(0xd2800000 | s/16<<21 | part<<5 | d) // MOVZ
			first = false
		} else {
			a.emit(0xf2800000 | s/16<<21 | part<<5 | d) // MOVK
		}
	}
}

// Three-register arithmetic and logic: d = n op m<<shift. The S forms set
// the flags.
const (
	opADD  = 0x0b000000
	opADDS = 0x2b000000
	opSUB  = 0x4b000000
	opSUBS = 0x6b000000
	opAND  = 0x0a000000
	opORR  = 0x2a000000
	opEOR  = 0x4a000000
	opANDS = 0x6a000000
	opBIC  = 0x0a200000
	opORN  = 0x2a200000
	opADC  = 0x1a000000
	opADCS = 0x3a000000
	opSBC  = 0x5a000000
	opSBCS = 0x7a000000
)

func (a *asm) rrr(op uint32, wide bool, d, n, m uint32) { a.emit(sfBit(wide) | op | m<<16 | n<<5 | d) }

// rrs is rrr with the second operand shifted left.
func (a *asm) rrs(op uint32, wide bool, d, n, m, shift uint32) {
	a.emit(sfBit(wide) | op | m<<16 | shift<<10 | n<<5 | d)
}

// rrsr is rrr with the second operand shifted right, as a number without
// sign (kind 1), with it (2), or rotated (3, logic only).
func (a *asm) rrsr(op uint32, wide bool, d, n, m, kind, shift uint32) {
	a.emit(sfBit(wide) | op | kind<<22 | m<<16 | shift<<10 | n<<5 | d)
}

func (a *asm) mov(wide bool, d, s uint32) {
	if d != s || !wide {
		a.rrr(opORR, wide, d, zr, s)
	}
}

// addImm emits d = n + v or, with flags, the S form. It takes one
// instruction for |v| < 4096, two up to 2^24 without flags, and otherwise
// goes through scratch.
func (a *asm) addImm(wide bool, d, n uint32, v int64, scratch uint32) {
	if v == 0 {
		if d != n {
			// Not ORR: either register may be the stack pointer's number.
			a.emit(sfBit(wide) | 0x11000000 | n<<5 | d)
		}
		return
	}
	op := uint32(0x11000000)
	u := uint64(v)
	if v < 0 {
		op, u = 0x51000000, uint64(-v)
	}
	switch {
	case u < 1<<12:
		a.emit(sfBit(wide) | op | uint32(u)<<10 | n<<5 | d)
	case u < 1<<24:
		a.emit(sfBit(wide) | op | 1<<22 | uint32(u>>12)<<10 | n<<5 | d)
		if low := uint32(u & 0xfff); low != 0 {
			a.emit(sfBit(wide) | op | low<<10 | d<<5 | d)
		}
	default:
		a.movImm(scratch, uint64(v))
		a.rrr(opADD, wide, d, n, scratch)
	}
}

// addsImm emits the flag-setting d = n + v (or n - v with sub) for an
// immediate below 4096.
func (a *asm) addsImm(wide, sub bool, d, n uint32, v uint32) {
	op := uint32(0x31000000)
	if sub {
		op = 0x71000000
	}
	a.emit(sfBit(wide) | op | v<<10 | n<<5 | d)
}

// logicalImm encodes v as the immediate of AND, ORR, EOR and ANDS, if it
// is a run of ones, rotated and repeated.
func logicalImm(v uint64, wide bool) (uint32, bool) {
	if !wide {
		v = v&0xffffffff | v<<32
	}
	if v == 0 || v == ^uint64(0) {
		return 0, false
	}
	size := uint(64)
	for size > 2 {
		half := size / 2
		m := uint64(1)<<half - 1
		if v&m != v>>half&m {
			break
		}
		size = half
	}
	m := ^uint64(0) >> (64 - size)
	e := v & m
	// A run of ones, somewhere in the element.
	rot := uint(0)
	if e&1 != 0 && e>>(size-1)&1 != 0 {
		// The run wraps: start after its upper part.
		rot = uint(bits.LeadingZeros64(^(e << (64 - size))))
		e = (e<<rot | e>>(size-rot)) & m
	} else {
		tz := uint(bits.TrailingZeros64(e))
		rot = (size - tz) % size
		e >>= tz
	}
	ones := uint(bits.TrailingZeros64(^e))
	if e != uint64(1)<<ones-1 {
		return 0, false
	}
	n := uint32(0)
	if size == 64 {
		n = 1
	}
	imms := uint32(^(size*2-1)&0x3f) | uint32(ones-1)
	return n<<22 | uint32(rot)<<16 | imms<<10, true
}

// Logic with an immediate.
const (
	opANDi  = 0x12000000
	opORRi  = 0x32000000
	opEORi  = 0x52000000
	opANDSi = 0x72000000
)

// logic emits d = n op v, with the immediate form if v has one and through
// scratch if not. reg is the three-register form of the same operation.
func (a *asm) logic(imm, reg uint32, wide bool, d, n uint32, v uint64, scratch uint32) {
	if !wide {
		v &= 0xffffffff
	}
	if enc, ok := logicalImm(v, wide); ok {
		a.emit(sfBit(wide) | imm | enc | n<<5 | d)
		return
	}
	a.movImm(scratch, v)
	a.rrr(reg, wide, d, n, scratch)
}

// Bit fields: UBFM, SBFM and BFM in the forms that read best.
func (a *asm) bitfield(op uint32, wide bool, d, n, immr, imms uint32) {
	w := sfBit(wide)
	a.emit(w | w>>9 | op | immr<<16 | imms<<10 | n<<5 | d)
}

func width(wide bool) uint32 {
	if wide {
		return 64
	}
	return 32
}

func (a *asm) lsl(wide bool, d, n, k uint32) {
	w := width(wide)
	a.bitfield(0x53000000, wide, d, n, (w-k)%w, w-1-k)
}
func (a *asm) lsr(wide bool, d, n, k uint32) { a.bitfield(0x53000000, wide, d, n, k, width(wide)-1) }
func (a *asm) asr(wide bool, d, n, k uint32) { a.bitfield(0x13000000, wide, d, n, k, width(wide)-1) }

// ror rotates right by a constant.
func (a *asm) ror(wide bool, d, n, k uint32) {
	w := sfBit(wide)
	a.emit(w | w>>9 | 0x13800000 | n<<16 | k<<10 | n<<5 | d)
}

// ubfx extracts count bits from bit pos, sbfx the same with their sign.
func (a *asm) ubfx(wide bool, d, n, pos, count uint32) {
	a.bitfield(0x53000000, wide, d, n, pos, pos+count-1)
}
func (a *asm) sbfx(wide bool, d, n, pos, count uint32) {
	a.bitfield(0x13000000, wide, d, n, pos, pos+count-1)
}

// bfi puts the low count bits of n at bit pos of d and leaves the rest.
func (a *asm) bfi(d, n, pos, count uint32) {
	a.bitfield(0x33000000, true, d, n, (64-pos)%64, count-1)
}

// Shifts by a register: 0 LSL, 1 LSR, 2 ASR, 3 ROR.
func (a *asm) shiftv(kind uint32, wide bool, d, n, m uint32) {
	a.emit(sfBit(wide) | 0x1ac02000 | kind<<10 | m<<16 | n<<5 | d)
}

// csel emits d = cond ? n : m. With inc the other value is m+1, with inv
// its complement, with neg its negation.
func (a *asm) csel(wide bool, d, n, m, cond uint32) {
	a.emit(sfBit(wide) | 0x1a800000 | m<<16 | cond<<12 | n<<5 | d)
}
func (a *asm) cset(d, cond uint32) { a.emit(0x1a9f07e0 | (cond^1)<<12 | d) }
func (a *asm) csetm(d, cond uint32) {
	a.emit(0xda9f03e0 | (cond^1)<<12 | d)
}

// Loads and stores of 1, 2, 4 or 8 bytes at base + off, a multiple of the
// size below 4096 times it, or at base + index.
func sizeBits(size int) uint32 { return uint32(bits.TrailingZeros(uint(size))) << 30 }

func (a *asm) load(size int, d, base uint32, off int) {
	a.emit(0x39400000 | sizeBits(size) | uint32(off/size)<<10 | base<<5 | d)
}
func (a *asm) store(size int, s, base uint32, off int) {
	a.emit(0x39000000 | sizeBits(size) | uint32(off/size)<<10 | base<<5 | s)
}
func (a *asm) loadx(size int, d, base, index uint32) {
	a.emit(0x38606800 | sizeBits(size) | index<<16 | base<<5 | d)
}
func (a *asm) storex(size int, s, base, index uint32) {
	a.emit(0x38206800 | sizeBits(size) | index<<16 | base<<5 | s)
}

// loadsx loads size bytes with their sign into all of d.
func (a *asm) loadsx(size int, d, base, index uint32) {
	a.emit(0x38a06800 | sizeBits(size) | index<<16 | base<<5 | d)
}

// pair loads or stores two 64-bit registers at base + off.
func (a *asm) pair(load bool, r1, r2, base uint32, off int) {
	op := uint32(0xa9000000)
	if load {
		op = 0xa9400000
	}
	a.emit(op | uint32(off/8)&0x7f<<15 | r2<<10 | base<<5 | r1)
}

// Vectors of 16 bytes at base + off, a multiple of 16, or at base + index;
// and of 4 or 8 bytes, which clear the rest of the register when loaded.
func (a *asm) loadq(v, base uint32, off int) {
	a.emit(0x3dc00000 | uint32(off/16)<<10 | base<<5 | v)
}
func (a *asm) storeq(v, base uint32, off int) {
	a.emit(0x3d800000 | uint32(off/16)<<10 | base<<5 | v)
}
func (a *asm) loadqx(v, base, index uint32)  { a.emit(0x3ce06800 | index<<16 | base<<5 | v) }
func (a *asm) storeqx(v, base, index uint32) { a.emit(0x3ca06800 | index<<16 | base<<5 | v) }

// loadfx and storefx move the low 4 or 8 bytes of a vector register.
func (a *asm) loadfx(size int, v, base, index uint32) {
	a.emit(0x3c606800 | sizeBits(size) | index<<16 | base<<5 | v)
}
func (a *asm) storefx(size int, v, base, index uint32) {
	a.emit(0x3c206800 | sizeBits(size) | index<<16 | base<<5 | v)
}

// Branches. Each returns where it is, for bind to make it go to what is
// emitted next, or for a later jump to it.
func (a *asm) b() int {
	a.emit(0x14000000)
	return len(a.w) - 1
}
func (a *asm) bcond(cond uint32) int {
	a.emit(0x54000000 | cond)
	return len(a.w) - 1
}
func (a *asm) cbz(wide bool, r uint32) int {
	a.emit(sfBit(wide) | 0x34000000 | r)
	return len(a.w) - 1
}
func (a *asm) cbnz(wide bool, r uint32) int {
	a.emit(sfBit(wide) | 0x35000000 | r)
	return len(a.w) - 1
}
func (a *asm) tbz(r, bit uint32) int {
	a.emit(0x36000000 | bit>>5<<31 | bit&31<<19 | r)
	return len(a.w) - 1
}
func (a *asm) tbnz(r, bit uint32) int {
	a.emit(0x37000000 | bit>>5<<31 | bit&31<<19 | r)
	return len(a.w) - 1
}
func (a *asm) br(r uint32) { a.emit(0xd61f0000 | r<<5) }

// bind makes the branch at site go to the next instruction; to makes it go
// to word target.
func (a *asm) bind(site int) { a.to(site, len(a.w)) }
func (a *asm) to(site, target int) {
	d := uint32(target - site)
	reach := func(words int) {
		if target-site >= words || site-target > words {
			a.far = true
		}
	}
	switch w := a.w[site]; {
	case w&0x7c000000 == 0x14000000: // B, BL
		a.w[site] = w&0xfc000000 | d&0x03ffffff
	case w&0x7e000000 == 0x36000000:
		// A test of one bit reaches 32 KiB.
		reach(1 << 13)
		a.w[site] = w&^(0x3fff<<5) | d&0x3fff<<5
	default:
		reach(1 << 18)
		a.w[site] = w&^(0x7ffff<<5) | d&0x7ffff<<5
	}
}

// The flags as a register.
func (a *asm) mrsNZCV(r uint32) { a.emit(0xd53b4200 | r) }
func (a *asm) msrNZCV(r uint32) { a.emit(0xd51b4200 | r) }
func (a *asm) mrsFPCR(r uint32) { a.emit(0xd53b4400 | r) }
func (a *asm) msrFPCR(r uint32) { a.emit(0xd51b4400 | r) }

// bytes appends the words to b, as the processor reads them.
func (a *asm) bytes(b []byte) []byte {
	for _, w := range a.w {
		b = le.AppendUint32(b, w)
	}
	return b
}
