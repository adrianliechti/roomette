//go:build arm64

package kernel

// Vectors on AArch64 (vector.go): NEON, 128 bits. V17 to V19 are the
// temporaries of these instructions, which nothing else uses; a TBL of two
// vectors takes two that follow each other, V18 and V19.

const (
	vt0 = reg(32 + 17)
	vt1 = reg(32 + 18)
	vt2 = reg(32 + 19)
)

func (m *machine) vectorProblem() string { return "" }

// orrV copies a whole vector: mov d.16b, s.16b.
func (m *machine) orrV(d, s reg) {
	if d != s {
		m.emit(0x4ea01c00 | f(s)<<16 | f(s)<<5 | f(d))
	}
}

// frameQ loads or stores a vector at off from the frame pointer.
func (m *machine) frameQ(load bool, r reg, off int32) {
	l := uint32(0)
	if load {
		l = 1 << 22
	}
	if off >= -256 && off <= 255 {
		m.emit(0x3c800000 | l | uint32(off&0x1ff)<<12 | 29<<5 | f(r)) // stur/ldur q
		return
	}
	if off < 0 {
		m.emit(0xd1000000 | uint32(-off)&0xfff<<10 | 29<<5 | uint32(tmpReg2)) // sub x17, x29, #lo
		if hi := uint32(-off) >> 12; hi != 0 {
			m.emit(0xd1400000 | hi<<10 | uint32(tmpReg2)<<5 | uint32(tmpReg2))
		}
	} else {
		m.emit(0x91000000 | uint32(off)&0xfff<<10 | 29<<5 | uint32(tmpReg2)) // add x17, x29, #lo
		if hi := uint32(off) >> 12; hi != 0 {
			m.emit(0x91400000 | hi<<10 | uint32(tmpReg2)<<5 | uint32(tmpReg2))
		}
	}
	m.emit(0x3d800000 | l | uint32(tmpReg2)<<5 | f(r)) // str/ldr q, [x17]
}

// access emits a load or a store of the memory, of a register of the
// floating-point file: kind has its size, opc and V bits.
func (m *machine) access(kind uint32, r, a reg, off uint64) {
	base := m.address(off)
	m.emit(0x38200800 | 1<<26 | kind | m.index(a) | base<<5 | f(r))
}

// The kinds of access: a scalar of 1 << s bytes, loaded or stored, and the
// whole vector.
func ldrS(s int) uint32 { return uint32(s)<<30 | 1<<22 }
func strS(s int) uint32 { return uint32(s) << 30 }

const (
	ldrQ = 3 << 22
	strQ = 2 << 22
)

func (m *machine) vload(sub uint32, d, a reg, off uint64) bool {
	switch {
	case sub == simdLoad:
		m.access(ldrQ, d, a, off)
	case sub <= 0x06: // 8x8, 16x4, 32x2: 64 bits, each lane widened
		m.access(ldrS(3), d, a, off)
		imm := uint32(8) << ((sub - 1) / 2)
		op := uint32(0x0f00a400) // sshll
		if sub%2 == 0 {
			op = 0x2f00a400 // ushll
		}
		m.emit(op | imm<<16 | f(d)<<5 | f(d))
	case sub <= 0x0a: // splat
		s := int(sub - 0x07)
		m.access(ldrS(s), d, a, off)
		m.emit(0x4e000400 | uint32(1)<<s<<16 | f(d)<<5 | f(d)) // dup d.T, d.T[0]
	case sub == simdLoadZero32:
		m.access(ldrS(2), d, a, off)
	case sub == simdLoadZero64:
		m.access(ldrS(3), d, a, off)
	default:
		return false
	}
	return true
}

func (m *machine) vstore(x, a reg, off uint64) { m.access(strQ, x, a, off) }

// imm5 is the field of an element of 1 << s bytes, at lane l, in DUP, INS,
// UMOV and SMOV.
func imm5(s, l int) uint32 { return uint32(l<<(s+1)|1<<s) << 16 }

func (m *machine) vloadLane(s int, d, a reg, off uint64, l int) {
	m.access(ldrS(s), vt0, a, off)
	m.emit(0x6e000400 | imm5(s, l) | f(vt0)<<5 | f(d)) // ins d.T[l], vt0.T[0]
}

func (m *machine) vstoreLane(s int, x, a reg, off uint64, l int) {
	m.emit(0x5e000400 | imm5(s, l) | f(x)<<5 | f(vt0)) // dup vt0, x.T[l]
	m.access(strS(s), vt0, a, off)
}

func (m *machine) vconst(d reg, lo, hi uint64) {
	switch {
	case lo == 0 && hi == 0:
		m.emit(0x6f00e400 | f(d)) // movi d.2d, #0
	case lo == ^uint64(0) && hi == lo:
		m.emit(0x6f07e7e0 | f(d)) // movi d.2d, #-1
	case lo == hi:
		m.movImm(tmpReg, lo)
		m.emit(0x4e080c00 | uint32(tmpReg)<<5 | f(d)) // dup d.2d, x16
	default:
		m.movImm(tmpReg, lo)
		m.emit(0x9e670000 | uint32(tmpReg)<<5 | f(d)) // fmov d, x16
		if hi != 0 {
			m.movImm(tmpReg, hi)
			m.emit(0x4e001c00 | imm5(3, 1) | uint32(tmpReg)<<5 | f(d)) // ins d.d[1], x16
		}
	}
}

func (m *machine) vshuffle(d, x, y reg, idx [16]byte) {
	lo, hi, below, above := uint64(0), uint64(0), true, true
	for i, v := range idx {
		below, above = below && v < 16, above && v >= 16
		if i < 8 {
			lo |= uint64(v) << (8 * i)
		} else {
			hi |= uint64(v) << (8 * (i - 8))
		}
	}
	switch {
	case below, above: // from one of them: TBL of one vector
		from := x
		if above {
			from = y
			lo, hi = lo-0x1010101010101010, hi-0x1010101010101010
		}
		m.vconst(vt0, lo, hi)
		m.emit(0x4e000000 | f(vt0)<<16 | f(from)<<5 | f(d))
	default:
		m.orrV(vt1, x)
		m.orrV(vt2, y)
		m.vconst(vt0, lo, hi)
		m.emit(0x4e002000 | f(vt0)<<16 | f(vt1)<<5 | f(d)) // tbl d, {vt1, vt2}, vt0
	}
}

func (m *machine) vsplat(sub uint32, d, x reg) bool {
	switch s := int(sub - simdSplat); {
	case s <= 3:
		m.emit(0x4e000c00 | imm5(s, 0) | uint32(x)<<5 | f(d)) // dup d.T, w/x
	default: // f32x4, f64x2
		m.emit(0x4e000400 | imm5(s-2, 0) | f(x)<<5 | f(d)) // dup d.T, x.T[0]
	}
	return true
}

func (m *machine) vextract(sub uint32, d, x reg, l int) bool {
	switch sub {
	case 0x15, 0x18: // i8x16, i16x8 signed: smov w
		m.emit(0x0e002c00 | imm5(int(sub-0x15)/3, l) | f(x)<<5 | uint32(d))
	case 0x16, 0x19, 0x1b: // umov w
		s := [...]int{0x16: 0, 0x19: 1, 0x1b: 2}[sub]
		m.emit(0x0e003c00 | imm5(s, l) | f(x)<<5 | uint32(d))
	case 0x1d: // umov x
		m.emit(0x4e003c00 | imm5(3, l) | f(x)<<5 | uint32(d))
	case 0x1f, 0x21: // f32x4, f64x2: dup to a scalar
		m.emit(0x5e000400 | imm5(2+int(sub-0x1f)/2, l) | f(x)<<5 | f(d))
	default:
		return false
	}
	return true
}

func (m *machine) vreplace(sub uint32, d, y reg, l int) bool {
	switch sub {
	case 0x17, 0x1a, 0x1c, 0x1e: // ins d.T[l], w/x
		s := [...]int{0x17: 0, 0x1a: 1, 0x1c: 2, 0x1e: 3}[sub]
		m.emit(0x4e001c00 | imm5(s, l) | uint32(y)<<5 | f(d))
	case 0x20, 0x22: // ins d.T[l], y.T[0]
		m.emit(0x6e000400 | imm5(2+int(sub-0x20)/2, l) | f(y)<<5 | f(d))
	default:
		return false
	}
	return true
}

// same emits an instruction of three registers of the same arrangement:
// U, size and opcode in op.
func (m *machine) same(op uint32, d, x, y reg) {
	m.emit(0x4e200400 | op | f(y)<<16 | f(x)<<5 | f(d))
}

// The opcodes of same, with U, for an arrangement of size << 22.
const (
	nADD  = 0x10 << 11
	nSUB  = 1<<29 | 0x10<<11
	nCMEQ = 1<<29 | 0x11<<11
	nCMGT = 0x06 << 11
	nCMHI = 1<<29 | 0x06<<11
	nCMGE = 0x07 << 11
	nCMHS = 1<<29 | 0x07<<11
	nMUL  = 0x13 << 11
	nSMAX = 0x0c << 11
	nUMAX = 1<<29 | 0x0c<<11
	nSMIN = 0x0d << 11
	nUMIN = 1<<29 | 0x0d<<11
	nUSHL = 1<<29 | 0x08<<11
	nSSHL = 0x08 << 11
)

func (m *machine) not(d, x reg) { m.emit(0x6e205800 | f(x)<<5 | f(d)) }

func (m *machine) vbin(sub uint32, d, x, y reg) bool {
	// Comparisons of integers: eq, ne, lt_s, lt_u, gt_s, gt_u, le_s,
	// le_u, ge_s, ge_u, of i8x16, i16x8 and i32x4, and those of i64x2
	// that are signed.
	cmp := func(size uint32, k int) {
		ops := [...]uint32{nCMEQ, nCMEQ, nCMGT, nCMHI, nCMGT, nCMHI, nCMGE, nCMHS, nCMGE, nCMHS}
		a, b := x, y
		if k == 2 || k == 3 || k == 6 || k == 7 { // lt and le: gt and ge the other way
			a, b = y, x
		}
		m.same(ops[k]|size<<22, d, a, b)
		if k == 1 {
			m.not(d, d)
		}
	}
	switch {
	case sub >= 0x23 && sub <= 0x40:
		cmp((sub-0x23)/10, int(sub-0x23)%10)
	case sub >= 0xd6 && sub <= 0xdb:
		cmp(3, [...]int{0, 1, 2, 4, 6, 8}[sub-0xd6])
	case sub == 0x4e: // and
		m.emit(0x4e201c00 | f(y)<<16 | f(x)<<5 | f(d))
	case sub == 0x4f: // andnot: bic
		m.emit(0x4e601c00 | f(y)<<16 | f(x)<<5 | f(d))
	case sub == 0x50: // or
		m.emit(0x4ea01c00 | f(y)<<16 | f(x)<<5 | f(d))
	case sub == 0x51: // xor
		m.emit(0x6e201c00 | f(y)<<16 | f(x)<<5 | f(d))
	case sub == 0x65, sub == 0x66, sub == 0x85, sub == 0x86: // narrow, signed or unsigned
		size := uint32(sub-0x65) / 0x20 // of the narrow lanes
		op := uint32(0x0e214800)        // sqxtn
		if sub%2 == 0 {
			op = 0x2e212800 // sqxtun
		}
		m.emit(op | size<<22 | f(x)<<5 | f(vt0))
		m.emit(op | 1<<30 | size<<22 | f(y)<<5 | f(vt0)) // the "2" form, into the high half
		m.orrV(d, vt0)
	case sub == 0x6e, sub == 0x8e, sub == 0xae, sub == 0xce: // add
		m.same(nADD|(sub-0x6e)/0x20<<22, d, x, y)
	case sub == 0x71, sub == 0x91, sub == 0xb1, sub == 0xd1: // sub
		m.same(nSUB|(sub-0x71)/0x20<<22, d, x, y)
	case sub == 0x95, sub == 0xb5: // mul of i16x8 and i32x4
		m.same(nMUL|(sub-0x75)/0x20<<22, d, x, y)
	case sub == 0xd5: // i64x2.mul: NEON has none; a lane at a time
		for l := range 2 {
			m.emit(0x4e003c00 | imm5(3, l) | f(x)<<5 | uint32(tmpReg))   // umov x16, x.d[l]
			m.emit(0x4e003c00 | imm5(3, l) | f(y)<<5 | uint32(tmpReg2))  // umov x17, y.d[l]
			m.emit(0x9b117e10)                                           // mul x16, x16, x17
			m.emit(0x4e001c00 | imm5(3, l) | uint32(tmpReg)<<5 | f(vt0)) // ins vt0.d[l], x16
		}
		m.orrV(d, vt0)
	case sub >= 0x76 && sub <= 0x79, sub >= 0x96 && sub <= 0x99, sub >= 0xb6 && sub <= 0xb9: // min, max
		op := [...]uint32{nSMIN, nUMIN, nSMAX, nUMAX}[(sub-0x76)%0x20]
		m.same(op|(sub-0x76)/0x20<<22, d, x, y)
	default:
		return false
	}
	return true
}

func (m *machine) vun(sub uint32, d, x reg) bool {
	switch {
	case sub == 0x4d:
		m.not(d, x)
	case sub >= 0x87 && sub <= 0x8a, sub >= 0xa7 && sub <= 0xaa, sub >= 0xc7 && sub <= 0xca:
		// extend: low or high half, signed or unsigned: sshll, sshll2,
		// ushll, ushll2 by 0
		k := (sub - 0x87) % 0x20
		imm := uint32(8) << ((sub - 0x87) / 0x20)
		op := [...]uint32{0x0f00a400, 0x4f00a400, 0x2f00a400, 0x6f00a400}[k]
		m.emit(op | imm<<16 | f(x)<<5 | f(d))
	default:
		return false
	}
	return true
}

func (m *machine) vshift(sub uint32, d, x, n reg) bool {
	s := (sub - 0x6b) / 0x20
	kind := (sub - 0x6b) % 0x20
	// The count modulo the bits of a lane, negated to shift right, in
	// every lane of vt0.
	m.emit(0x53000000 | (2+s)<<10 | uint32(n)<<5 | uint32(tmpReg)) // ubfx w16, wn, #0, #3+s
	if kind != 0 {
		m.emit(0x4b1003f0) // neg w16, w16
	}
	m.emit(0x4e000c00 | imm5(int(s), 0) | uint32(tmpReg)<<5 | f(vt0)) // dup vt0.T, w16
	op := uint32(nUSHL)
	if kind == 1 {
		op = nSSHL
	}
	m.same(op|s<<22, d, x, vt0)
	return true
}

func (m *machine) vbitselect(d, x, y, mask reg) {
	m.orrV(d, mask)
	m.emit(0x6e601c00 | f(y)<<16 | f(x)<<5 | f(d)) // bsl d, x, y
}

func (m *machine) vtest(sub uint32, x reg) (cond, bool) {
	cc := ccNE
	switch sub {
	case 0x53: // any_true: the greatest byte
		m.emit(0x6e30a800 | f(x)<<5 | f(vt0)) // umaxv b
	case 0x63, 0x83, 0xa3: // all_true: the least lane
		m.emit(0x6e31a800 | (sub-0x63)/0x20<<22 | f(x)<<5 | f(vt0)) // uminv
	case 0xc3: // i64x2.all_true: no lane is zero
		m.emit(0x4ee09800 | f(x)<<5 | f(vt0))   // cmeq vt0.2d, x.2d, #0
		m.emit(0x6eb0a800 | f(vt0)<<5 | f(vt0)) // umaxv s
		cc = ccEQ
	default:
		return 0, false
	}
	m.emit(0x1e260000 | f(vt0)<<5 | uint32(tmpReg)) // fmov w16, s
	m.emit(0x7100001f | uint32(tmpReg)<<5)          // cmp w16, #0
	return cc, true
}

func (m *machine) vbitmask(sub uint32, d, x reg) bool {
	s := int(sub-0x64) / 0x20
	m.emit(0x2a1f03e0 | uint32(d)) // mov wd, wzr
	bits := uint32(8) << s
	for l := range 16 >> s {
		if s == 3 {
			m.emit(0x4e003c00 | imm5(3, l) | f(x)<<5 | uint32(tmpReg)) // umov x16
			m.emit(0xd37ffe10)                                         // lsr x16, x16, #63
		} else {
			m.emit(0x0e003c00 | imm5(s, l) | f(x)<<5 | uint32(tmpReg))                            // umov w16
			m.emit(0x53000000 | (bits-1)<<16 | (bits-1)<<10 | uint32(tmpReg)<<5 | uint32(tmpReg)) // ubfx w16, w16, #bits-1, #1
		}
		m.emit(0x2a000000 | uint32(tmpReg)<<16 | uint32(l)<<10 | uint32(d)<<5 | uint32(d)) // orr wd, wd, w16, lsl #l
	}
	return true
}

func (m *machine) vsel(d, cnd, x, y reg) {
	m.emit(0x7100001f | uint32(cnd)<<5) // cmp w, #0
	switch {
	case d == x:
		m.emit(0x54000040 | uint32(ccNE)) // b.ne over the move
		m.orrV(d, y)
	case d == y:
		m.emit(0x54000040 | uint32(ccEQ))
		m.orrV(d, x)
	default:
		m.orrV(d, y)
		m.emit(0x54000040 | uint32(ccEQ))
		m.orrV(d, x)
	}
}
