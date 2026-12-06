package x64

// A parsed instruction is the layout of its bytes: which are prefixes, which
// the opcode, and what the operand bytes say. x86asm says what the
// instruction is; this says where its parts are, so that the translator can
// write the same instruction with other registers and another address.
type parsed struct {
	b      []byte // the whole instruction
	opsize bool   // 66
	rep    byte   // f2 or f3, or 0
	lock   bool
	seg    byte // 64 or 65, or 0: the other segments have no base
	addr32 bool // 67
	rex    byte // 0 for none

	op0, opEnd int   // the opcode bytes, with their escape
	esc        uint8 // 0: one byte, 1: 0f, 2: 0f 38, 3: 0f 3a
	op         byte  // the last opcode byte

	modrm        bool
	mod, reg, rm uint8 // as the bytes have them: three bits each
	sib          bool
	scale        uint8
	index, base  uint8 // sixteen registers, or noReg
	ripRel       bool
	disp         int32
	imm          int // where the immediate starts: it ends with the instruction

	// A VEX prefix: rex has what it says of the registers and of the
	// operand size, and esc its opcode map.
	vex   bool
	vvvv  uint8 // the register that the prefix names
	vexLP uint8 // its length bit and the two bits that stand for a prefix

	// An EVEX prefix: rex and esc as for VEX, and the prefix's P1 and P2
	// (EVEX.W, vvvv and the implied prefix; EVEX.z, L'L, EVEX.b, V' and
	// the opmask), which the translator writes again as they are. hi has
	// the registers' fifth bits: of ModRM.reg (R') and of ModRM.rm (X).
	evex   bool
	p1, p2 byte
	hi     uint8
}

// regField and rmField are the register numbers of the two fields, with the
// bits that REX adds.
func (p *parsed) regField() uint8 { return p.reg | p.rex&4<<1 }
func (p *parsed) rmField() uint8  { return p.rm | p.rex&1<<3 }

// evexReg and evexRM are the vector registers of the two fields of an
// instruction with EVEX, 0 to 31.
func (p *parsed) evexReg() uint8 { return p.regField() | p.hi&1<<4 }
func (p *parsed) evexRM() uint8  { return p.rmField() | p.hi&2<<3 }

// Opcodes of the one-byte map and of the 0f map that have no ModRM byte.
// Every opcode of the other two maps has one.
var noModRM = func() (t [2][256]bool) {
	for op := range 256 {
		switch {
		case op < 0x40 && op&7 < 4, op == 0x63, op == 0x69, op == 0x6b,
			op >= 0x80 && op <= 0x8f, op == 0xc0, op == 0xc1, op == 0xc6, op == 0xc7,
			op >= 0xd0 && op <= 0xd3, op >= 0xd8 && op <= 0xdf,
			op == 0xf6, op == 0xf7, op == 0xfe, op == 0xff:
		default:
			t[0][op] = true
		}
		switch {
		case op >= 0x05 && op <= 0x09, op == 0x0b, op == 0x0e, op >= 0x30 && op <= 0x37,
			op == 0x77, op >= 0x80 && op <= 0x8f, op == 0xa0, op == 0xa1, op == 0xa2,
			op == 0xa8, op == 0xa9, op == 0xaa, op >= 0xc8 && op <= 0xcf:
			t[1][op] = true
		}
	}
	return
}()

// parse lays out an instruction that x86asm found to be n bytes long. It
// refuses what the translator never writes again: a REX prefix that is not
// the last one, and prefixes in numbers that make an instruction
// ambiguous.
func parse(b []byte, n int) (p parsed, ok bool) {
	p.b = b[:n]
	i := 0
prefixes:
	for ; i < n; i++ {
		switch c := b[i]; c {
		case 0x66:
			p.opsize = true
		case 0x67:
			p.addr32 = true
		case 0xf0:
			p.lock = true
		case 0xf2, 0xf3:
			if p.rep != 0 && p.rep != c {
				return p, false
			}
			p.rep = c
		case 0x64, 0x65:
			p.seg = c
		case 0x26, 0x2e, 0x36, 0x3e:
		default:
			break prefixes
		}
	}
	if i < n && b[i]&0xf0 == 0x40 {
		p.rex = b[i]
		i++
	}
	if i >= n {
		return p, false
	}
	p.op0 = i
	switch b[i] {
	case 0x62:
		if p.opsize || p.lock || p.rep != 0 || p.rex != 0 || i+5 >= n {
			return p, false
		}
		p0 := b[i+1]
		p.evex, p.esc = true, p0&7
		p.p1, p.p2 = b[i+2], b[i+3]
		p.rex = 0x40 | ^p0>>5&7 | p.p1>>4&8
		p.hi = ^p0>>4&1 | ^p0>>5&2
		p.vvvv = ^p.p1>>3&15 | ^p.p2&8<<1
		i += 4
		p.op0 = i
	case 0xc4:
		if p.opsize || p.lock || p.rep != 0 || p.rex != 0 || i+3 >= n {
			return p, false
		}
		b1, b2 := b[i+1], b[i+2]
		if m := b1 & 31; m < 1 || m > 3 {
			return p, false
		}
		p.vex, p.esc = true, b1&31
		p.rex = 0x40 | ^b1>>5&7 | b2>>4&8
		p.vvvv, p.vexLP = ^b2>>3&15, b2&7
		i += 3
		p.op0 = i
	case 0xc5:
		if p.opsize || p.lock || p.rep != 0 || p.rex != 0 || i+2 >= n {
			return p, false
		}
		b1 := b[i+1]
		p.vex, p.esc = true, 1
		p.rex = 0x40 | ^b1>>5&4
		p.vvvv, p.vexLP = ^b1>>3&15, b1&7
		i += 2
		p.op0 = i
	case 0x0f:
		i++
		if i >= n {
			return p, false
		}
		p.esc = 1
		if b[i] == 0x38 || b[i] == 0x3a {
			p.esc = 2 + (b[i]&2)>>1
			i++
			if i >= n {
				return p, false
			}
		}
	}
	p.op = b[i]
	i++
	p.opEnd = i
	p.index, p.base = noReg, noReg
	if !p.evex && p.esc < 2 && noModRM[p.esc][p.op] {
		p.imm = i
		return p, true
	}
	if i >= n {
		return p, false
	}
	p.modrm = true
	m := b[i]
	i++
	p.mod, p.reg, p.rm = m>>6, m>>3&7, m&7
	if p.mod == 3 {
		p.imm = i
		return p, true
	}
	dispLen := [...]int{0, 1, 4}[p.mod]
	if p.rm == 4 {
		if i >= n {
			return p, false
		}
		s := b[i]
		i++
		p.sib = true
		p.scale = s >> 6
		if x := s>>3&7 | p.rex&2<<2; x != 4 {
			p.index = x
		}
		if s&7 == 5 && p.mod == 0 {
			dispLen = 4
		} else {
			p.base = s&7 | p.rex&1<<3
		}
	} else if p.rm == 5 && p.mod == 0 {
		p.ripRel, dispLen = true, 4
	} else {
		p.base = p.rm | p.rex&1<<3
	}
	if i+dispLen > n {
		return p, false
	}
	switch dispLen {
	case 1:
		p.disp = int32(int8(b[i]))
	case 4:
		p.disp = int32(le.Uint32(b[i:]))
	}
	p.imm = i + dispLen
	return p, true
}
