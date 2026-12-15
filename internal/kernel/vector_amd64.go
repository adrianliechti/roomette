//go:build amd64

package kernel

import "golang.org/x/sys/cpu"

// Vectors on x86-64 (vector.go): SSE to SSE4.2, 128 bits. XMM8 to XMM10 are
// the temporaries of these instructions, which nothing else uses. x86 has
// no shift of bytes, no arithmetic shift right of 64-bit lanes, no
// multiplication of them and no comparison of unsigned lanes: those take a
// few instructions each.

const (
	vt0 = reg(32 + 8)
	vt1 = reg(32 + 9)
	vt2 = reg(32 + 10)
)

func (m *machine) vectorProblem() string {
	if !cpu.X86.HasSSSE3 || !cpu.X86.HasSSE41 || !cpu.X86.HasSSE42 {
		return "a processor without SSE4.2"
	}
	return ""
}

// An sop is an SSE instruction of two vector registers, of the 66 0F map,
// or of the 66 0F 38 map if it has 0x3800 too.
type sop uint16

func (m *machine) op(o sop, d, s reg) {
	if o>>8 == 0x38 {
		m.ins(0x66, false, f(d), xr(s), false, 0x0f, 0x38, byte(o))
	} else {
		m.sse(0x66, false, f(d), xr(s), byte(o))
	}
}

// opImm emits an instruction of the 66 0F map with an immediate.
func (m *machine) opImm(o byte, d, s reg, imm byte) {
	m.sse(0x66, false, f(d), xr(s), o)
	m.raw(imm)
}

// op3a emits an instruction of the 66 0F 3A map: r is its ModRM register.
func (m *machine) op3a(o byte, w bool, r uint8, rm opnd, imm byte) {
	m.ins(0x66, w, r&15, rm, false, 0x0f, 0x3a, o)
	m.raw(imm)
}

const (
	sPAND      sop = 0xdb
	sPANDN     sop = 0xdf
	sPOR       sop = 0xeb
	sPXOR      sop = 0xef
	sPSHUFB    sop = 0x3800
	sPCMPEQD   sop = 0x76
	sPUNPCKLQD sop = 0x6c
	sPACKSSWB  sop = 0x63
)

func (m *machine) movV(d, s reg) {
	if d != s {
		m.sse(0, false, f(d), xr(s), 0x28) // movaps
	}
}

// two sets d to x op y, where SSE has the destination as the first operand.
func (m *machine) two(o sop, d, x, y reg) {
	switch {
	case d == x:
	case d == y:
		m.movV(vt2, y)
		m.movV(d, x)
		y = vt2
	default:
		m.movV(d, x)
	}
	m.op(o, d, y)
}

// notV inverts d, with vt1.
func (m *machine) notV(d reg) {
	m.op(sPCMPEQD, vt1, vt1)
	m.op(sPXOR, d, vt1)
}

// frameV loads or stores a vector in the frame.
func (m *machine) frameV(load bool, r reg, off int32) {
	if load {
		m.sse(0xf3, false, f(r), frame(off), 0x6f) // movdqu
	} else {
		m.sse(0xf3, false, f(r), frame(off), 0x7f)
	}
}

func (m *machine) vload(sub uint32, d, a reg, off uint64) bool {
	at := m.address(a, off)
	switch {
	case sub == simdLoad:
		m.sse(0xf3, false, f(d), at, 0x6f) // movdqu
	case sub <= 0x06: // 8x8, 16x4, 32x2: pmovsx and pmovzx of 64 bits
		o := [...]byte{0x20, 0x30, 0x23, 0x33, 0x25, 0x35}[sub-1]
		m.ins(0x66, false, f(d), at, false, 0x0f, 0x38, o)
	case sub == 0x07: // splat of 8 bits: movzx, movd, pshufb by zeros
		m.ins(0, false, uint8(tmpReg), at, false, 0x0f, 0xb6)
		m.sse(0x66, false, f(d), xr(tmpReg), 0x6e)
		m.op(sPXOR, vt0, vt0)
		m.op(sPSHUFB, d, vt0)
	case sub == 0x08: // of 16: movzx, movd, pshuflw, pshufd
		m.ins(0, false, uint8(tmpReg), at, false, 0x0f, 0xb7)
		m.sse(0x66, false, f(d), xr(tmpReg), 0x6e)
		m.sse(0xf2, false, f(d), xr(d), 0x70)
		m.raw(0)
		m.opImm(0x70, d, d, 0)
	case sub == 0x09: // of 32: movd, pshufd
		m.sse(0x66, false, f(d), at, 0x6e)
		m.opImm(0x70, d, d, 0)
	case sub == 0x0a: // of 64: movq, punpcklqdq
		m.sse(0xf3, false, f(d), at, 0x7e)
		m.op(sPUNPCKLQD, d, d)
	case sub == simdLoadZero32:
		m.sse(0x66, false, f(d), at, 0x6e) // movd
	case sub == simdLoadZero64:
		m.sse(0xf3, false, f(d), at, 0x7e) // movq
	default:
		return false
	}
	return true
}

func (m *machine) vstore(x, a reg, off uint64) {
	m.sse(0xf3, false, f(x), m.address(a, off), 0x7f) // movdqu
}

func (m *machine) vloadLane(s int, d, a reg, off uint64, l int) {
	at := m.address(a, off)
	switch s {
	case 0:
		m.op3a(0x20, false, f(d), at, byte(l)) // pinsrb
	case 1:
		m.sse(0x66, false, f(d), at, 0xc4) // pinsrw
		m.raw(byte(l))
	default:
		m.op3a(0x22, s == 3, f(d), at, byte(l)) // pinsrd, pinsrq
	}
}

func (m *machine) vstoreLane(s int, x, a reg, off uint64, l int) {
	at := m.address(a, off)
	// pextrb, pextrw, pextrd and pextrq to memory
	m.op3a([...]byte{0x14, 0x15, 0x16, 0x16}[s], s == 3, f(x), at, byte(l))
}

func (m *machine) vconst(d reg, lo, hi uint64) {
	switch {
	case lo == 0 && hi == 0:
		m.op(sPXOR, d, d)
	case lo == ^uint64(0) && hi == lo:
		m.op(sPCMPEQD, d, d)
	default:
		m.movImm(tmpReg, lo)
		m.sse(0x66, true, f(d), xr(tmpReg), 0x6e) // movq d, r11
		switch {
		case hi == lo:
			m.op(sPUNPCKLQD, d, d)
		case hi != 0:
			m.movImm(tmpReg, hi)
			m.op3a(0x22, true, f(d), xr(tmpReg), 1) // pinsrq d, r11, 1
		}
	}
}

func (m *machine) vshuffle(d, x, y reg, idx [16]byte) {
	// pshufb takes the lanes of one vector, and zeroes those whose index
	// has its top bit set: one of x and one of y, or'ed, where each has
	// lanes.
	var masks [2][2]uint64
	used := [2]bool{}
	for i, v := range idx {
		for k := range 2 {
			b := uint64(0x80)
			if int(v)/16 == k {
				b, used[k] = uint64(v%16), true
			}
			masks[k][i/8] |= b << (8 * (i % 8))
		}
	}
	first := true
	for k, from := range [2]reg{x, y} {
		if !used[k] {
			continue
		}
		to := d
		if !first {
			to = vt1
		}
		m.vconst(vt0, masks[k][0], masks[k][1])
		m.movV(to, from)
		m.op(sPSHUFB, to, vt0)
		if !first {
			m.op(sPOR, d, vt1)
		}
		first = false
	}
}

func (m *machine) vsplat(sub uint32, d, x reg) bool {
	switch sub - simdSplat {
	case 0: // i8x16: movd, pshufb by zeros
		m.sse(0x66, false, f(d), xr(x), 0x6e)
		m.op(sPXOR, vt0, vt0)
		m.op(sPSHUFB, d, vt0)
	case 1: // i16x8: movd, pshuflw, pshufd
		m.sse(0x66, false, f(d), xr(x), 0x6e)
		m.sse(0xf2, false, f(d), xr(d), 0x70)
		m.raw(0)
		m.opImm(0x70, d, d, 0)
	case 2: // i32x4: movd, pshufd
		m.sse(0x66, false, f(d), xr(x), 0x6e)
		m.opImm(0x70, d, d, 0)
	case 3: // i64x2: movq, punpcklqdq
		m.sse(0x66, true, f(d), xr(x), 0x6e)
		m.op(sPUNPCKLQD, d, d)
	case 4: // f32x4
		m.opImm(0x70, d, x, 0)
	case 5: // f64x2
		m.opImm(0x70, d, x, 0x44)
	default:
		return false
	}
	return true
}

func (m *machine) vextract(sub uint32, d, x reg, l int) bool {
	switch sub {
	case 0x15, 0x16: // pextrb, which zero-extends
		m.op3a(0x14, false, f(x), xr(d), byte(l))
		if sub == 0x15 {
			m.ins(0, false, uint8(d), xr(d), true, 0x0f, 0xbe) // movsx
		}
	case 0x18, 0x19: // pextrw
		m.sse(0x66, false, uint8(d), xr(x), 0xc5)
		m.raw(byte(l))
		if sub == 0x18 {
			m.ins(0, false, uint8(d), xr(d), false, 0x0f, 0xbf)
		}
	case 0x1b, 0x1d: // pextrd, pextrq
		m.op3a(0x16, sub == 0x1d, f(x), xr(d), byte(l))
	case 0x1f: // f32x4: the lane to lane 0
		m.opImm(0x70, d, x, byte(l))
	case 0x21: // f64x2
		if l == 0 {
			m.movV(d, x)
		} else {
			m.opImm(0x70, d, x, 0xee)
		}
	default:
		return false
	}
	return true
}

func (m *machine) vreplace(sub uint32, d, y reg, l int) bool {
	switch sub {
	case 0x17: // pinsrb
		m.op3a(0x20, false, f(d), xr(y), byte(l))
	case 0x1a: // pinsrw
		m.sse(0x66, false, f(d), xr(y), 0xc4)
		m.raw(byte(l))
	case 0x1c, 0x1e: // pinsrd, pinsrq
		m.op3a(0x22, sub == 0x1e, f(d), xr(y), byte(l))
	case 0x20: // insertps, from lane 0 of y
		m.op3a(0x21, false, f(d), xr(y), byte(l)<<4)
	case 0x22:
		if l == 0 {
			m.sse(0xf2, false, f(d), xr(y), 0x10) // movsd, which keeps the high half
		} else {
			m.sse(0, false, f(d), xr(y), 0x16) // movlhps
		}
	default:
		return false
	}
	return true
}

// The instructions of the lanes of 1, 2, 4 and 8 bytes.
var (
	vEQ   = [4]sop{0x74, 0x75, 0x76, 0x3829}
	vGT   = [4]sop{0x64, 0x65, 0x66, 0x3837}
	vMINU = [3]sop{0xda, 0x383a, 0x383b}
	vMAXU = [3]sop{0xde, 0x383e, 0x383f}
	vADD  = [4]sop{0xfc, 0xfd, 0xfe, 0xd4}
	vSUB  = [4]sop{0xf8, 0xf9, 0xfa, 0xfb}
)

func (m *machine) vbin(sub uint32, d, x, y reg) bool {
	// Comparisons: eq, ne, lt_s, lt_u, gt_s, gt_u, le_s, le_u, ge_s,
	// ge_u. Of unsigned lanes, x <= y where min(x, y) is x, and x >= y
	// where max(x, y) is; the others are the opposites.
	cmp := func(s, k int) {
		switch k {
		case 0, 1:
			m.two(vEQ[s], d, x, y)
		case 2, 8:
			m.two(vGT[s], d, y, x)
		case 4, 6:
			m.two(vGT[s], d, x, y)
		case 7, 5:
			m.movV(vt0, x)
			m.op(vMINU[s], vt0, y)
			m.op(vEQ[s], vt0, x)
			m.movV(d, vt0)
		case 9, 3:
			m.movV(vt0, x)
			m.op(vMAXU[s], vt0, y)
			m.op(vEQ[s], vt0, x)
			m.movV(d, vt0)
		}
		if k == 1 || k == 3 || k == 5 || k == 6 || k == 8 {
			m.notV(d)
		}
	}
	switch {
	case sub >= 0x23 && sub <= 0x40:
		cmp(int(sub-0x23)/10, int(sub-0x23)%10)
	case sub >= 0xd6 && sub <= 0xdb:
		cmp(3, [...]int{0, 1, 2, 4, 6, 8}[sub-0xd6])
	case sub == 0x4e:
		m.two(sPAND, d, x, y)
	case sub == 0x4f: // andnot: x and not y
		m.movV(vt0, y)
		m.op(sPANDN, vt0, x)
		m.movV(d, vt0)
	case sub == 0x50:
		m.two(sPOR, d, x, y)
	case sub == 0x51:
		m.two(sPXOR, d, x, y)
	case sub == 0x65, sub == 0x66, sub == 0x85, sub == 0x86: // packsswb, packuswb, packssdw, packusdw
		m.two([...]sop{0x63, 0x67, 0x6b, 0x382b}[(sub-0x65)/0x20*2+(sub-0x65)%2], d, x, y)
	case sub == 0x6e, sub == 0x8e, sub == 0xae, sub == 0xce:
		m.two(vADD[(sub-0x6e)/0x20], d, x, y)
	case sub == 0x71, sub == 0x91, sub == 0xb1, sub == 0xd1:
		m.two(vSUB[(sub-0x71)/0x20], d, x, y)
	case sub == 0x95: // pmullw
		m.two(0xd5, d, x, y)
	case sub == 0xb5: // pmulld
		m.two(0x3840, d, x, y)
	case sub == 0xd5: // i64x2.mul: a lane at a time
		for l := range 2 {
			if l == 0 {
				m.sse(0x66, true, f(x), xr(tmpReg), 0x7e)  // movq r11, x
				m.sse(0x66, true, f(y), xr(tmpReg2), 0x7e) // movq r10, y
			} else {
				m.op3a(0x16, true, f(x), xr(tmpReg), 1)  // pextrq r11, x, 1
				m.op3a(0x16, true, f(y), xr(tmpReg2), 1) // pextrq r10, y, 1
			}
			m.ins(0, true, uint8(tmpReg), xr(tmpReg2), false, 0x0f, 0xaf) // imul r11, r10
			if l == 0 {
				m.sse(0x66, true, f(vt0), xr(tmpReg), 0x6e) // movq vt0, r11
			} else {
				m.op3a(0x22, true, f(vt0), xr(tmpReg), 1) // pinsrq vt0, r11, 1
			}
		}
		m.movV(d, vt0)
	case sub >= 0x76 && sub <= 0x79, sub >= 0x96 && sub <= 0x99, sub >= 0xb6 && sub <= 0xb9:
		// min_s, min_u, max_s, max_u
		ops := [3][4]sop{
			{0x3838, 0xda, 0x383c, 0xde},
			{0xea, 0x383a, 0xee, 0x383e},
			{0x3839, 0x383b, 0x383d, 0x383f},
		}
		m.two(ops[(sub-0x76)/0x20][(sub-0x76)%0x20], d, x, y)
	default:
		return false
	}
	return true
}

func (m *machine) vun(sub uint32, d, x reg) bool {
	switch {
	case sub == 0x4d:
		m.movV(d, x)
		m.notV(d)
	case sub >= 0x87 && sub <= 0x8a, sub >= 0xa7 && sub <= 0xaa, sub >= 0xc7 && sub <= 0xca:
		// extend the low or the high half, signed or unsigned: pmovsx
		// and pmovzx, of the high half once pshufd has it low
		s, k := (sub-0x87)/0x20, (sub-0x87)%0x20
		o := [2][3]sop{{0x3820, 0x3823, 0x3825}, {0x3830, 0x3833, 0x3835}}[k/2][s]
		if k%2 == 1 {
			m.opImm(0x70, vt0, x, 0xee)
			x = vt0
		}
		m.op(o, d, x)
	default:
		return false
	}
	return true
}

func (m *machine) vshift(sub uint32, d, x, n reg) bool {
	s := (sub - 0x6b) / 0x20
	kind := (sub - 0x6b) % 0x20 // shl, shr_s, shr_u
	// The count modulo the bits of a lane, in vt0; an arithmetic shift of
	// bytes is one of words that have the byte high, by 8 more.
	m.mov(false, tmpReg, xr(n))
	m.aluImm(xAnd, false, xr(tmpReg), int32(8<<s-1))
	if s == 0 && kind == 1 {
		m.aluImm(xAdd, false, xr(tmpReg), 8)
	}
	m.sse(0x66, false, f(vt0), xr(tmpReg), 0x6e) // movd
	switch {
	case s == 0 && kind == 1:
		m.movV(vt1, x)
		m.op(0x60, vt1, x) // punpcklbw
		m.movV(vt2, x)
		m.op(0x68, vt2, x) // punpckhbw
		m.op(0xe1, vt1, vt0)
		m.op(0xe1, vt2, vt0) // psraw
		m.op(sPACKSSWB, vt1, vt2)
		m.movV(d, vt1)
	case s == 0:
		// Of words, and then the bits that came from the other byte of
		// each away: a mask of the shifted ones of a word, low byte for a
		// left shift and high for a right one, in every byte.
		m.movV(d, x)
		o, pick := sop(0xf1), uint64(0x0e0e0c0c0a0a0808) // psllw
		if kind == 2 {
			o, pick = 0xd1, 0x0f0f0d0d0b0b0909 // psrlw
		}
		m.op(o, d, vt0)
		m.op(sPCMPEQD, vt1, vt1)
		m.op(o, vt1, vt0)
		m.vconst(vt2, pick-0x0808080808080808, pick)
		m.op(sPSHUFB, vt1, vt2)
		m.op(sPAND, d, vt1)
	case s == 3 && kind == 1:
		// x ^ m >> n ^ m, with m all ones in the lanes that are negative
		m.movV(d, x)
		m.opImm(0x70, vt1, x, 0xf5)          // pshufd: the high half of each lane in both
		m.sse(0x66, false, 4, xr(vt1), 0x72) // psrad vt1, 31
		m.raw(31)
		m.op(sPXOR, d, vt1)
		m.op(0xd3, d, vt0) // psrlq
		m.op(sPXOR, d, vt1)
	default:
		m.movV(d, x)
		// psllw, pslld, psllq; psraw, psrad; psrlw, psrld, psrlq
		m.op([3][4]sop{{0, 0xf1, 0xf2, 0xf3}, {0, 0xe1, 0xe2, 0}, {0, 0xd1, 0xd2, 0xd3}}[kind][s], d, vt0)
	}
	return true
}

func (m *machine) vbitselect(d, x, y, mask reg) {
	m.movV(d, x)
	m.op(sPAND, d, mask)
	m.movV(vt0, mask)
	m.op(sPANDN, vt0, y)
	m.op(sPOR, d, vt0)
}

func (m *machine) vtest(sub uint32, x reg) (cond, bool) {
	switch sub {
	case 0x53: // any_true: not all zero
		m.op(0x3817, x, x) // ptest
		return ccNE, true
	case 0x63, 0x83, 0xa3, 0xc3: // all_true: no lane equal to zero
		m.op(sPXOR, vt0, vt0)
		m.op(vEQ[(sub-0x63)/0x20], vt0, x)
		m.op(0x3817, vt0, vt0)
		return ccE, true
	}
	return 0, false
}

func (m *machine) vbitmask(sub uint32, d, x reg) bool {
	switch sub {
	case 0x64:
		m.sse(0x66, false, uint8(d), xr(x), 0xd7) // pmovmskb
	case 0x84: // of words: packed to bytes with their signs first
		m.movV(vt0, x)
		m.op(sPACKSSWB, vt0, vt0)
		m.sse(0x66, false, uint8(d), xr(vt0), 0xd7)
		m.aluImm(xAnd, false, xr(d), 0xff)
	case 0xa4:
		m.sse(0, false, uint8(d), xr(x), 0x50) // movmskps
	case 0xc4:
		m.sse(0x66, false, uint8(d), xr(x), 0x50) // movmskpd
	default:
		return false
	}
	return true
}

func (m *machine) vsel(d, cnd, x, y reg) { m.sel(d, cnd, x, y, V128) }
