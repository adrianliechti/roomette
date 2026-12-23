//go:build amd64 || arm64

package x64

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"testing"

	x "golang.org/x/arch/x86/x86asm"
)

// Random programs, each run by the interpreter and by the translator from
// the same registers and memory, as the snippets of translate_test.go are.
//
// A program names every register, but writes only to some: RDX, RSI, RDI,
// R12, RBP and RSP keep pointing into the data and the stack, and R14
// stays a small number to index with. Instructions that leave flags
// undefined are followed by one that reads none and defines them all.

type randomProgram struct {
	rng  *rand.Rand
	at   uint64
	b    []byte
	note []uint64 // one per instruction: where it starts
	// The data of the instruction that is being put together.
	rex    byte
	needs  bool // a REX prefix even if it is 0x40
	never  bool // a high byte register: no REX prefix
	ripAt  int  // where the disp32 of a pc-relative operand is, or 0
	ripTo  uint64
	vector bool
	// The next instruction names SPL, BPL, SIL or DIL in a way that put
	// does not see.
	needsREX bool
	// The arithmetic flags that are undefined now, and before each
	// instruction, by its address.
	undefined uint64
	before    map[uint64]uint64
}

const (
	rRAX = iota
	rRCX
	rRDX
	rRBX
	rRSP
	rRBP
	rRSI
	rRDI
)

// The registers a program may change, and the ones that hold addresses.
var randomData = []int{rRAX, rRCX, rRBX, 8, 9, 10, 11, 13, 15}
var randomBase = []int{rRDX, rRSI, rRDI, 12, rRBP, rRSP}

// A randomOperand is a register or a place in memory.
type randomOperand struct {
	reg         int  // or -1
	high        bool // AH, CH, DH or BH: reg is 4 to 7
	base, index int  // -1: none
	scale       byte
	disp        int32
	long        bool   // four bytes of displacement whatever it is
	pc          uint64 // the address of a pc-relative operand
	prefix      []byte
}

func (p *randomProgram) pick(from []int) int { return from[p.rng.IntN(len(from))] }
func (p *randomProgram) chance(percent int) bool {
	return p.rng.IntN(100) < percent
}

// size picks the width of an operand in bytes.
func (p *randomProgram) size() int { return []int{1, 2, 4, 4, 8, 8, 8}[p.rng.IntN(7)] }

// register picks a register operand of n bytes: one that may be written,
// or any. noREX keeps to the ones that an instruction with a high byte
// register can name.
func (p *randomProgram) register(n int, written, noREX bool) randomOperand {
	o := randomOperand{base: -1, index: -1}
	for {
		if written {
			o.reg = p.pick(randomData)
		} else {
			o.reg = p.rng.IntN(16)
		}
		o.high = false
		if n == 1 && p.chance(25) {
			// AH, CH, DH and BH; DH is part of a pointer.
			o.reg, o.high = 4+p.rng.IntN(4), true
			if written && o.reg == 6 {
				continue
			}
		}
		if noREX && !o.high && (o.reg >= 8 || n == 1 && o.reg >= 4) {
			continue
		}
		return o
	}
}

// memory picks a memory operand of n bytes, mostly in the page of data.
// align is what its address is a multiple of.
func (p *randomProgram) memory(n int, align int32, noREX bool) randomOperand {
	o := randomOperand{reg: -1, base: -1, index: -1}
	offset := func(limit int32) int32 { return p.rng.Int32N(limit/align) * align }
	switch k := p.rng.IntN(100); {
	case k < 55:
		o.base = p.pick(randomBase)
		o.disp = offset(128)
		if p.chance(4) && align == 1 {
			o.disp = -1 - p.rng.Int32N(64)
		}
		o.long = p.chance(15)
	case k < 70 && align <= 8:
		o.base, o.index, o.scale = p.pick(randomBase), 14, byte(p.rng.IntN(4))
		o.disp = offset(64)
		if align > 1 {
			o.scale = 3
		}
	case k < 78:
		o.pc = 0x2000 + uint64(offset(0x800))
	case k < 86:
		o.disp = 0x2000 + offset(0x800)
	case k < 90:
		o.prefix, o.disp = []byte{0x64 + byte(p.rng.IntN(2))}, offset(0x400)
	case k < 93:
		// The 32-bit address of a 64-bit pointer.
		o.prefix, o.base, o.disp = []byte{0x67}, p.pick(randomBase), offset(128)
	case k < 95 && align == 1:
		// Across the end of a page: of the data into what may only be
		// read, or of the code into the data.
		o.disp = []int32{0x3000, 0x2000}[p.rng.IntN(2)] - 1 - p.rng.Int32N(int32(n))
	case k < 97:
		o.disp = 0x3000 + offset(0x800) // may be read
	case k < 98:
		o.disp = 0x8000 + offset(0x800) // is not there
	default:
		o.base, o.disp = p.pick(randomBase), offset(128)
	}
	if noREX && (o.base >= 8 || o.index >= 8) {
		o.base, o.index, o.scale = rRSI, -1, 0
	}
	return o
}

// operand picks a register or, more rarely, a memory operand.
func (p *randomProgram) operand(n int, written, noREX bool) randomOperand {
	if p.chance(35) {
		return p.memory(n, 1, noREX)
	}
	return p.register(n, written, noREX)
}

// begin starts an instruction; put ends it with its opcode, the register
// that the reg field of ModRM names (or the digit that extends the opcode)
// and its other operand.
func (p *randomProgram) begin() {
	p.rex, p.needs, p.never, p.ripAt = 0, false, false, 0
	p.note = append(p.note, p.at+uint64(len(p.b)))
	p.before[p.at+uint64(len(p.b))] = p.undefined
}

func (p *randomProgram) put(prefix []byte, wide bool, opcode []byte, reg randomOperand, rm randomOperand, imm []byte) {
	p.begin()
	p.b = append(p.b, rm.prefix...)
	p.b = append(p.b, prefix...)
	if wide {
		p.rex |= 8
	}
	name := func(o randomOperand, bit byte, byteSized bool) byte {
		if o.high {
			p.never = true
			return byte(o.reg)
		}
		if o.reg >= 8 {
			p.rex |= bit
		}
		if byteSized && o.reg >= 4 {
			p.needs = true
		}
		return byte(o.reg) & 7
	}
	byteSized := !p.vector && (opcode[len(opcode)-1]&1 == 0 || len(opcode) == 1 && opcode[0] >= 0xb0 && opcode[0] < 0xb8)
	if len(opcode) >= 2 && opcode[0] == 0x0f {
		// Of the two-byte opcodes only these few have byte operands.
		switch opcode[1] {
		case 0xb0, 0xc0:
			byteSized = true
		case 0xb6, 0xbe:
			byteSized = false
			if rm.reg >= 4 && !rm.high {
				p.needs = true
			}
		default:
			byteSized = opcode[1]&0xf0 == 0x90
		}
	}
	regBits := name(reg, 4, byteSized)
	var modrm, sib []byte
	var disp []byte
	disp32 := func(v int32) []byte { return le.AppendUint32(nil, uint32(v)) }
	switch {
	case rm.reg >= 0:
		modrm = []byte{0xc0 | regBits<<3 | name(rm, 1, byteSized)}
	case rm.pc != 0:
		modrm = []byte{regBits<<3 | 5}
		disp = disp32(0)
		p.ripTo = rm.pc
	case rm.base < 0 && rm.index < 0:
		modrm, sib = []byte{regBits<<3 | 4}, []byte{0x25}
		disp = disp32(rm.disp)
	default:
		mod := byte(0x40)
		disp = []byte{byte(rm.disp)}
		if rm.long || rm.disp < -128 || rm.disp > 127 {
			mod, disp = 0x80, disp32(rm.disp)
		} else if rm.disp == 0 && rm.base&7 != 5 {
			mod, disp = 0, nil
		}
		if rm.base >= 8 {
			p.rex |= 1
		}
		if rm.index >= 8 {
			p.rex |= 2
		}
		if rm.index >= 0 || rm.base&7 == 4 {
			index := byte(4)
			if rm.index >= 0 {
				index = byte(rm.index) & 7
			}
			modrm, sib = []byte{mod | regBits<<3 | 4}, []byte{rm.scale<<6 | index<<3 | byte(rm.base)&7}
		} else {
			modrm = []byte{mod | regBits<<3 | byte(rm.base)&7}
		}
	}
	if (p.rex != 0 || p.needs || p.needsREX) && !p.never {
		p.b = append(p.b, 0x40|p.rex)
	} else if p.rex != 0 {
		panic("a high byte register next to one that needs a REX prefix")
	}
	p.b = append(p.b, opcode...)
	p.b = append(p.b, modrm...)
	p.b = append(p.b, sib...)
	if rm.pc != 0 {
		p.ripAt = len(p.b)
	}
	p.b = append(p.b, disp...)
	p.b = append(p.b, imm...)
	if p.ripAt != 0 {
		le.PutUint32(p.b[p.ripAt:], uint32(p.ripTo-(p.at+uint64(len(p.b)))))
	}
}

// raw puts an instruction that is given as bytes.
func (p *randomProgram) raw(b ...byte) {
	p.begin()
	p.b = append(p.b, b...)
}

func (p *randomProgram) immediate(n int) []byte {
	v := p.rng.Uint64()
	switch p.rng.IntN(4) {
	case 0:
		v = uint64(p.rng.IntN(4))
	case 1:
		v = uint64(int64(int8(v)))
	}
	b := le.AppendUint64(nil, v)
	return b[:min(n, 4)]
}

// sized gives the prefix and the opcode of an instruction for n bytes,
// from the opcode of its byte form.
func sized(n int, opcode ...byte) (prefix []byte, wide bool, op []byte) {
	op = append([]byte{}, opcode...)
	if n > 1 && len(op) > 0 {
		op[len(op)-1] |= 1
	}
	if n == 2 {
		prefix = []byte{0x66}
	}
	return prefix, n == 8, op
}

// pair picks the two operands of an instruction that has one in ModRM's
// reg field: at most one of them is memory, and written says which of
// them the instruction writes to (0: reg, 1: r/m, 2: both, -1: neither).
func (p *randomProgram) pair(n int, written int) (reg, rm randomOperand) {
	reg = p.register(n, written == 0 || written == 2, false)
	noREX := reg.high
	if !noREX && n == 1 && reg.reg < 4 && p.chance(30) {
		noREX = true
	}
	rm = p.operand(n, written == 1 || written == 2, noREX)
	if rm.high && (reg.reg >= 8 || reg.reg >= 4 && !reg.high) {
		rm.high, rm.reg = false, rRAX
	}
	return reg, rm
}

var none = randomOperand{reg: 0, base: -1, index: -1}

func digit(d int) randomOperand { return randomOperand{reg: d, base: -1, index: -1} }

// defined puts an instruction that reads no flag and defines them all.
func (p *randomProgram) defined() {
	n := p.size()
	reg, rm := p.pair(n, -1)
	prefix, wide, op := sized(n, 0x38)
	p.put(prefix, wide, op, reg, rm, nil)
}

// integer puts one instruction, or a few that belong together, and
// reports which of the arithmetic flags they leave undefined.
func (p *randomProgram) integer() (undefined uint64) {
	n := p.size()
	switch k := p.rng.IntN(100); {
	case k < 22: // ADD OR ADC SBB AND SUB XOR CMP, in both directions
		op := byte(p.rng.IntN(8)) << 3
		if p.chance(50) {
			reg, rm := p.pair(n, 1)
			if op == 0x38 {
				reg, rm = p.pair(n, -1)
			}
			prefix, wide, o := sized(n, op)
			if rm.reg < 0 && op != 0x38 && p.chance(30) {
				prefix = append([]byte{0xf0}, prefix...)
			}
			p.put(prefix, wide, o, reg, rm, nil)
		} else {
			reg, rm := p.pair(n, 0)
			if op == 0x38 {
				reg, rm = p.pair(n, -1)
			}
			prefix, wide, o := sized(n, op|2)
			p.put(prefix, wide, o, reg, rm, nil)
		}
	case k < 32: // the same with an immediate
		d := p.rng.IntN(8)
		rm := p.operand(n, d != 7, false)
		prefix, wide, o := sized(n, 0x80)
		imm := p.immediate(n)
		if n > 1 && p.chance(50) {
			o[0], imm = 0x83, imm[:1]
		}
		if rm.reg < 0 && d != 7 && p.chance(20) {
			prefix = append([]byte{0xf0}, prefix...)
		}
		p.put(prefix, wide, o, digit(d), rm, imm)
	case k < 36: // TEST
		if p.chance(50) {
			reg, rm := p.pair(n, -1)
			prefix, wide, o := sized(n, 0x84)
			p.put(prefix, wide, o, reg, rm, nil)
		} else {
			prefix, wide, o := sized(n, 0xf6)
			p.put(prefix, wide, o, digit(0), p.operand(n, false, false), p.immediate(n))
		}
	case k < 46: // MOV
		switch p.rng.IntN(4) {
		case 0:
			reg, rm := p.pair(n, 1)
			prefix, wide, o := sized(n, 0x88)
			p.put(prefix, wide, o, reg, rm, nil)
		case 1:
			reg, rm := p.pair(n, 0)
			prefix, wide, o := sized(n, 0x8a)
			p.put(prefix, wide, o, reg, rm, nil)
		case 2:
			prefix, wide, o := sized(n, 0xc6)
			p.put(prefix, wide, o, digit(0), p.operand(n, true, false), p.immediate(n))
		default:
			r := p.register(n, true, false)
			prefix, wide, _ := sized(n)
			op := byte(0xb0)
			imm := le.AppendUint64(nil, p.rng.Uint64())[:n]
			if n > 1 {
				op = 0xb8
			}
			p.begin()
			p.b = append(p.b, prefix...)
			rex := byte(0)
			if wide {
				rex |= 8
			}
			if r.reg >= 8 {
				rex |= 1
			}
			if rex != 0 || n == 1 && r.reg >= 4 && !r.high {
				p.b = append(p.b, 0x40|rex)
			}
			p.b = append(p.b, op|byte(r.reg)&7)
			p.b = append(p.b, imm...)
		}
	case k < 51: // LEA, of any registers
		m := randomOperand{reg: -1, base: p.rng.IntN(16), index: -1, disp: int32(p.rng.Uint32()) >> uint(p.rng.IntN(32)), long: p.chance(30)}
		if p.chance(60) {
			for m.index = p.rng.IntN(16); m.index == rRSP; m.index = p.rng.IntN(16) {
			}
			m.scale = byte(p.rng.IntN(4))
		}
		switch p.rng.IntN(10) {
		case 0:
			m = randomOperand{reg: -1, base: -1, index: -1, pc: p.rng.Uint64() >> 40}
		case 1:
			m.prefix = []byte{0x67}
		case 2:
			m.prefix = []byte{0x64}
		}
		w := []int{2, 4, 8, 8}[p.rng.IntN(4)]
		prefix, wide, _ := sized(w)
		p.put(prefix, wide, []byte{0x8d}, p.register(w, true, false), m, nil)
	case k < 56: // MOVZX, MOVSX, MOVSXD
		from := 1 + p.rng.IntN(2)
		to := []int{2, 4, 8}[p.rng.IntN(3)]
		if to <= from {
			to = 4
		}
		prefix, wide, _ := sized(to)
		op := []byte{0x0f, 0xb6 | byte(p.rng.IntN(2))<<3 | byte(from-1)}
		src := p.operand(from, false, false)
		if p.chance(15) {
			op, src = []byte{0x63}, p.operand(4, false, false)
		}
		if src.high && to == 8 {
			to = 4
			prefix, wide, _ = sized(to)
		}
		dst := p.register(to, true, false)
		if src.high {
			dst.reg &= 3
			if dst.reg == rRDX {
				dst.reg = rRAX
			}
		}
		p.put(prefix, wide, op, dst, src, nil)
	case k < 61: // NOT, NEG, INC, DEC
		rm := p.operand(n, true, false)
		prefix, wide, o := sized(n, 0xf6)
		d := 2 + p.rng.IntN(2)
		if p.chance(50) {
			o[0], d = o[0]|8, p.rng.IntN(2)
		}
		if rm.reg < 0 && p.chance(20) {
			prefix = append([]byte{0xf0}, prefix...)
		}
		p.put(prefix, wide, o, digit(d), rm, nil)
	case k < 66: // IMUL with two and three operands
		if n == 1 {
			n = 4
		}
		reg, rm := p.pair(n, 0)
		prefix, wide, _ := sized(n)
		switch p.rng.IntN(3) {
		case 0:
			p.put(prefix, wide, []byte{0x0f, 0xaf}, reg, rm, nil)
		case 1:
			p.put(prefix, wide, []byte{0x69}, reg, rm, p.immediate(n))
		default:
			p.put(prefix, wide, []byte{0x6b}, reg, rm, p.immediate(1))
		}
		undefined = SF | ZF | AF | PF
	case k < 70: // MUL, IMUL, DIV and IDIV of the accumulator
		undefined = p.wide(n)
	case k < 80: // shifts and rotates
		undefined = p.shift(n)
	case k < 84: // BT, BTS, BTR, BTC
		if n == 1 {
			n = 8
		}
		prefix, wide, _ := sized(n)
		d := 4 + p.rng.IntN(4)
		if p.chance(50) {
			rm := p.operand(n, d != 4, false)
			if rm.reg < 0 && d != 4 && p.chance(20) {
				prefix = append([]byte{0xf0}, prefix...)
			}
			p.put(prefix, wide, []byte{0x0f, 0xba}, digit(d), rm, []byte{byte(p.rng.Uint32())})
		} else {
			p.put(prefix, wide, []byte{0x0f, 0x83 | byte(d)<<3}, p.register(n, false, false), p.register(n, d != 4, false), nil)
		}
		undefined = OF | SF | AF | PF
	case k < 87: // BSF, BSR, TZCNT, LZCNT, POPCNT
		if n == 1 {
			n = 4
		}
		reg, rm := p.pair(n, 0)
		prefix, wide, _ := sized(n)
		switch p.rng.IntN(5) {
		case 0, 1:
			p.put(prefix, wide, []byte{0x0f, 0xbc | byte(p.rng.IntN(2))}, reg, rm, nil)
			undefined = CF | OF | SF | AF | PF
		case 2, 3:
			p.put(append(prefix, 0xf3), wide, []byte{0x0f, 0xbc | byte(p.rng.IntN(2))}, reg, rm, nil)
			undefined = OF | SF | AF | PF
		default:
			p.put(append(prefix, 0xf3), wide, []byte{0x0f, 0xb8}, reg, rm, nil)
		}
	case k < 91: // XCHG, XADD, CMPXCHG
		reg, rm := p.pair(n, 2)
		prefix, wide, o := sized(n, []byte{0x86}...)
		switch p.rng.IntN(3) {
		case 1:
			_, _, o = sized(n, 0x0f, 0xc0)
		case 2:
			_, _, o = sized(n, 0x0f, 0xb0)
		}
		if rm.reg < 0 && p.chance(50) {
			prefix = append([]byte{0xf0}, prefix...)
		}
		p.put(prefix, wide, o, reg, rm, nil)
	case k < 93: // BSWAP, MOVBE
		w := 4 + 4*p.rng.IntN(2)
		prefix, wide, _ := sized(w)
		if p.chance(60) {
			r := p.register(w, true, false)
			p.begin()
			rex := byte(0)
			if wide {
				rex = 8
			}
			if r.reg >= 8 {
				rex |= 1
			}
			if rex != 0 {
				p.b = append(p.b, 0x40|rex)
			}
			p.b = append(p.b, 0x0f, 0xc8|byte(r.reg)&7)
			return
		}
		if p.chance(25) { // MOVBE of 16 bits, which BSWAP has not
			w = 2
			prefix, wide, _ = sized(w)
		}
		if p.chance(50) {
			p.put(prefix, wide, []byte{0x0f, 0x38, 0xf0}, p.register(w, true, false), p.memory(w, 1, false), nil)
		} else {
			p.put(prefix, wide, []byte{0x0f, 0x38, 0xf1}, p.register(w, false, false), p.memory(w, 1, false), nil)
		}
	case k < 96: // what widens the accumulator, and the flags by name
		switch p.rng.IntN(12) {
		case 0:
			p.raw(0x66, 0x98)
		case 1:
			p.raw(0x98)
		case 2:
			p.raw(0x48, 0x98)
		case 3:
			p.raw(0xf8)
		case 4:
			p.raw(0xf9)
		case 5:
			p.raw(0xf5)
		case 6:
			p.raw(0x9f) // LAHF
		case 7:
			p.raw(0x9e) // SAHF
		case 8:
			// CLD, or what widens the accumulator into RDX, which then
			// gets its address back.
			switch p.rng.IntN(4) {
			case 0:
				p.raw(0xfc)
			case 1:
				p.raw(0x66, 0x99)
			case 2:
				p.raw(0x99)
			default:
				p.raw(0x48, 0x99)
			}
			p.raw(0xba, 0x00, 0x20, 0x00, 0x00)
		case 9:
			p.raw(0x9c)                                                                // PUSHFQ
			p.put(nil, false, []byte{0x8f}, digit(0), p.register(8, true, false), nil) // POP
		default:
			// CRC32
			w := p.size()
			prefix, wide, o := sized(w, 0x0f, 0x38, 0xf0)
			src := p.operand(w, false, false)
			if w == 1 {
				// The byte form may have REX.W, which changes nothing.
				wide = p.chance(20) && !src.high
			}
			dst := p.register(4+4*btoi(wide), true, src.high)
			p.vector = w == 1 && !src.high && src.reg < 8 && dst.reg < 8 && !wide && src.reg < 4
			if w == 1 && src.reg >= 4 && !src.high {
				p.needsREX = true
			}
			p.put(append(prefix, 0xf2), wide, o, dst, src, nil)
			p.vector, p.needsREX = false, false
		}
	case k < 98: // repeated fills and copies
		p.strings()
	default: // the stack
		p.stack()
	}
	return undefined
}

// strings puts a repeated STOS or MOVS of a few elements in the data, or
// near the end of it, and gives RSI and RDI their addresses back.
func (p *randomProgram) strings() {
	place := func() []byte {
		at := 0x2000 + p.rng.Uint32N(0xf00)
		if p.chance(8) {
			at = 0x2ff8 - p.rng.Uint32N(64) // may run into the page that is only read
		}
		return le.AppendUint32(nil, at)
	}
	p.raw(append([]byte{0xb9}, le.AppendUint32(nil, p.rng.Uint32N(40))...)...) // mov ecx,count
	p.raw(append([]byte{0xbf}, place()...)...)                                 // mov edi,to
	p.raw(append([]byte{0xbe}, place()...)...)                                 // mov esi,from
	op := []byte{0xaa, 0xab, 0xa4, 0xa5}[p.rng.IntN(4)]
	rep := []byte{0xf3}
	if p.chance(40) {
		// One element, of STOS, MOVS or LODS.
		rep = nil
		if p.chance(30) {
			op = 0xac
		}
	}
	switch p.rng.IntN(4) {
	case 0:
		p.raw(append(rep, op)...)
	case 1:
		p.raw(append(append([]byte{0x66}, rep...), op|1)...)
	case 2:
		p.raw(append(rep, 0x48, op|1)...)
	default:
		p.raw(append(rep, op|1)...)
	}
	p.raw(0xbe, 0x80, 0x20, 0x00, 0x00) // mov esi,0x2080
	p.raw(0xbf, 0x00, 0x21, 0x00, 0x00) // mov edi,0x2100
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// wide puts a multiplication or division that has the accumulator and RDX
// for its result, and gives RDX its address back.
func (p *randomProgram) wide(n int) (undefined uint64) {
	prefix, wide, o := sized(n, 0xf6)
	d := 4 + p.rng.IntN(4)
	// A multiplication says in two flags whether its upper half counts;
	// a division defines none.
	undefined = SF | ZF | AF | PF
	if d >= 6 {
		undefined = ArithmeticFlags
	}
	rm := p.operand(n, false, false)
	if d >= 6 {
		// A dividend that is likely to give a quotient that fits.
		switch {
		case n == 1 && d == 6:
			p.raw(0x0f, 0xb6, 0xc0) // movzx eax,al
		case n == 1:
			p.raw(0x66, 0x98) // cbw
		case d == 6:
			p.raw(0x31, 0xd2) // xor edx,edx
		case n == 2:
			p.raw(0x66, 0x99)
		case n == 4:
			p.raw(0x99)
		default:
			p.raw(0x48, 0x99)
		}
		if rm.base == rRDX || rm.index == rRDX || rm.reg == rRDX {
			rm = randomOperand{reg: rRBX, base: -1, index: -1}
		}
	}
	p.put(prefix, wide, o, digit(d), rm, nil)
	p.raw(0xba, 0x00, 0x20, 0x00, 0x00) // mov edx,0x2000
	return undefined
}

// shift puts a shift or a rotate by one, by an immediate or by CL.
func (p *randomProgram) shift(n int) (undefined uint64) {
	width := 8 * n
	limit := 32
	if n == 8 {
		limit = 64
	}
	if p.chance(12) {
		// SHLD and SHRD
		if n == 1 {
			n, width = 4, 32
		}
		reg, rm := p.pair(n, 1)
		prefix, wide, _ := sized(n)
		count := p.rng.IntN(width)
		op := byte(0xa4) | byte(p.rng.IntN(2))<<3
		if p.chance(50) {
			p.put(prefix, wide, []byte{0x0f, op}, reg, rm, []byte{byte(count)})
		} else {
			p.raw(0xb1, byte(count)) // mov cl,count
			if reg.reg == rRCX || rm.reg == rRCX {
				// The count is in the operand: only the first bit of
				// the result's definition is at stake.
				reg, rm = randomOperand{reg: rRAX, base: -1, index: -1}, randomOperand{reg: rRBX, base: -1, index: -1}
			}
			p.put(prefix, wide, []byte{0x0f, op | 1}, reg, rm, nil)
		}
		if count == 0 {
			return 0
		}
		if count == 1 {
			return AF
		}
		return AF | OF
	}
	d := []int{0, 1, 2, 3, 4, 5, 7}[p.rng.IntN(7)]
	rm := p.operand(n, true, false)
	prefix, wide, o := sized(n, 0xc0)
	count := p.rng.IntN(limit)
	if p.chance(30) {
		count = p.rng.IntN(width + 1)
	}
	switch p.rng.IntN(3) {
	case 0:
		count, o = 1, []byte{o[0] | 0x10}
		p.put(prefix, wide, o, digit(d), rm, nil)
	case 1:
		p.put(prefix, wide, o, digit(d), rm, []byte{byte(count)})
	default:
		p.raw(0xb1, byte(count)) // mov cl,count
		if rm.reg == rRCX {
			rm = randomOperand{reg: rRBX, base: -1, index: -1}
		}
		p.put(prefix, wide, []byte{o[0] | 0x12}, digit(d), rm, nil)
	}
	count &= limit - 1
	switch {
	case count == 0:
		return 0
	case d < 4:
		// A rotate: the overflow flag is defined for a count of one.
		if count == 1 {
			return 0
		}
		return OF
	case count == 1:
		return AF
	case count >= width:
		return AF | OF | CF
	}
	return AF | OF
}

// stack puts a push and a pop, with the stack pointer where it was after
// the two.
func (p *randomProgram) stack() {
	reg := func(op byte, r int) {
		p.begin()
		if r >= 8 {
			p.b = append(p.b, 0x41)
		}
		p.b = append(p.b, op|byte(r)&7)
	}
	switch p.rng.IntN(5) {
	case 0:
		reg(0x50, p.rng.IntN(16))
	case 1:
		p.raw(append([]byte{0x68}, p.immediate(4)...)...)
	case 2:
		p.raw(0x6a, byte(p.rng.Uint32()))
	case 3:
		p.put(nil, false, []byte{0xff}, digit(6), p.memory(8, 1, false), nil)
	default:
		p.raw(0x9c)
	}
	if p.chance(30) {
		p.put(nil, false, []byte{0x8f}, digit(0), p.memory(8, 1, false), nil)
	} else {
		reg(0x58, p.pick(randomData))
	}
}

// branch puts a conditional or an unconditional jump over the next few
// instructions, or what reads a condition into a register.
func (p *randomProgram) condition(body func()) {
	cc := byte(p.rng.IntN(16))
	switch p.rng.IntN(4) {
	case 0:
		n := []int{2, 4, 8}[p.rng.IntN(3)]
		reg, rm := p.pair(n, 0)
		prefix, wide, _ := sized(n)
		p.put(prefix, wide, []byte{0x0f, 0x40 | cc}, reg, rm, nil)
	case 1:
		p.put(nil, false, []byte{0x0f, 0x90 | cc}, none, p.operand(1, true, false), nil)
	default:
		long := p.chance(30)
		p.begin()
		switch {
		case p.chance(6):
			// JRCXZ and JECXZ, which read no flag.
			if p.chance(30) {
				p.b = append(p.b, 0x67)
			}
			p.b, long = append(p.b, 0xe3, 0), false
		case p.chance(10) && long:
			p.b = append(p.b, 0xe9, 0, 0, 0, 0)
		case p.chance(10):
			p.b, long = append(p.b, 0xeb, 0), false
		case long:
			p.b = append(p.b, 0x0f, 0x80|cc, 0, 0, 0, 0)
		default:
			p.b = append(p.b, 0x70|cc, 0)
		}
		from := len(p.b)
		for range 1 + p.rng.IntN(3) {
			body()
		}
		if long {
			le.PutUint32(p.b[from-4:], uint32(len(p.b)-from))
		} else if len(p.b)-from < 128 {
			p.b[from-1] = byte(len(p.b) - from)
		} else {
			p.b = p.b[:from]
		}
	}
}

// A vectorForm is an instruction of SSE: what precedes 0F in it, the
// opcode after 0F, and what its operands are.
type vectorForm struct {
	prefix byte
	opcode []byte
	kind   int
}

const (
	vXM   = iota // xmm, xmm/m128, the memory operand aligned
	vXMu         // the same, at any address
	vXMi         // with an immediate
	vMX          // xmm/m128, xmm
	vXM64        // xmm, xmm/m64
	vXM32        // xmm, xmm/m32
	vM64X        // m64, xmm
	vM32X
	vGX // r32, xmm
	vShift
	vXG // xmm, r/m32 or r/m64
	vGXw
	vG64 // r32 or r64, xmm/m64
	vG32 // r32 or r64, xmm/m32
	vOut // r32/m, xmm, with an immediate: the bytes of memory are in the form
	vIn  // xmm, r32/m, with an immediate
)

var vectorForms = func() (forms []vectorForm) {
	add := func(prefix byte, kind int, opcodes ...byte) {
		for _, o := range opcodes {
			forms = append(forms, vectorForm{prefix, []byte{o}, kind})
		}
	}
	// Packed integers.
	add(0x66, vXM, 0x60, 0x61, 0x62, 0x63, 0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6a, 0x6b, 0x6c, 0x6d,
		0x74, 0x75, 0x76, 0xd4, 0xd5, 0xd8, 0xd9, 0xda, 0xdb, 0xdc, 0xdd, 0xde, 0xdf,
		0xe0, 0xe3, 0xe4, 0xe5, 0xe8, 0xe9, 0xea, 0xeb, 0xec, 0xed, 0xee, 0xef,
		0xf4, 0xf5, 0xf6, 0xf8, 0xf9, 0xfa, 0xfb, 0xfc, 0xfd, 0xfe)
	add(0x66, vXM, 0xd1, 0xd2, 0xd3, 0xe1, 0xe2, 0xf1, 0xf2, 0xf3)
	// Bits of floating point, and what only moves it.
	add(0, vXM, 0x14, 0x15, 0x54, 0x55, 0x56, 0x57)
	add(0x66, vXM, 0x14, 0x15, 0x54, 0x55, 0x56, 0x57)
	add(0, vXM, 0x28)
	add(0x66, vXM, 0x28, 0x6f)
	add(0, vXMu, 0x10)
	add(0x66, vXMu, 0x10)
	add(0xf3, vXMu, 0x6f)
	add(0, vMX, 0x29, 0x11)
	add(0x66, vMX, 0x29, 0x11, 0x7f)
	add(0xf3, vMX, 0x7f)
	add(0x66, vXMi, 0x70)
	add(0xf2, vXMi, 0x70)
	add(0xf3, vXMi, 0x70)
	add(0, vXMi, 0xc6)
	add(0x66, vXMi, 0xc6)
	add(0xf3, vXM64, 0x7e)
	add(0xf2, vXM64, 0x10)
	add(0xf3, vXM32, 0x10)
	add(0x66, vM64X, 0xd6)
	add(0xf2, vM64X, 0x11)
	add(0xf3, vM32X, 0x11)
	add(0x66, vGX, 0xd7, 0x50)
	add(0, vGX, 0x50)
	add(0x66, vShift, 0x71, 0x72, 0x73)
	add(0x66, vXG, 0x6e)
	add(0x66, vGXw, 0x7e)
	// Floating point: one number, or all of them.
	for range 3 {
		add(0xf2, vXM64, 0x58, 0x59, 0x5c, 0x5e, 0x5d, 0x5f, 0x51, 0x5a)
		add(0xf3, vXM32, 0x58, 0x59, 0x5c, 0x5e, 0x5d, 0x5f, 0x51, 0x5a)
		add(0x66, vXM64, 0x2e, 0x2f)
		add(0, vXM32, 0x2e, 0x2f)
		add(0xf2, vXG, 0x2a)
		add(0xf3, vXG, 0x2a)
		add(0xf2, vG64, 0x2c, 0x2d)
		add(0xf3, vG32, 0x2c, 0x2d)
	}
	add(0, vXM, 0x58, 0x59, 0x5c, 0x5e, 0x5d, 0x5f, 0x51)
	add(0x66, vXM, 0x58, 0x59, 0x5c, 0x5e, 0x5d, 0x5f, 0x51)
	forms = append(forms,
		vectorForm{0x66, []byte{0xc5}, vGX}, // PEXTRW to a register, and the others
		vectorForm{0x66, []byte{0x3a, 0x14}, vOut}, vectorForm{0x66, []byte{0x3a, 0x15}, vOut},
		vectorForm{0x66, []byte{0x3a, 0x16}, vOut},
		vectorForm{0x66, []byte{0xc4}, vIn}, vectorForm{0x66, []byte{0x3a, 0x20}, vIn},
		vectorForm{0x66, []byte{0x3a, 0x22}, vIn},
		vectorForm{0xf2, []byte{0x12}, vXM64},                                    // MOVDDUP
		vectorForm{0xf3, []byte{0x12}, vXM}, vectorForm{0xf3, []byte{0x16}, vXM}, // MOVSLDUP, MOVSHDUP
		vectorForm{0x66, []byte{0x38, 0x28}, vXM}, vectorForm{0x66, []byte{0x38, 0x2b}, vXM}, // PMULDQ, PACKUSDW
		vectorForm{0x66, []byte{0x38, 0x17}, vXM}, vectorForm{0x66, []byte{0x38, 0x17}, vXM}, // PTEST
		vectorForm{0x66, []byte{0x38, 0x20}, vXM64}, vectorForm{0x66, []byte{0x38, 0x21}, vXM32}, // PMOVSX
		vectorForm{0x66, []byte{0x38, 0x23}, vXM64}, vectorForm{0x66, []byte{0x38, 0x24}, vXM32},
		vectorForm{0x66, []byte{0x38, 0x25}, vXM64},
		vectorForm{0x66, []byte{0x38, 0x30}, vXM64}, vectorForm{0x66, []byte{0x38, 0x31}, vXM32}, // PMOVZX
		vectorForm{0x66, []byte{0x38, 0x33}, vXM64}, vectorForm{0x66, []byte{0x38, 0x34}, vXM32},
		vectorForm{0x66, []byte{0x38, 0x35}, vXM64},
		vectorForm{0x66, []byte{0x38, 0x00}, vXM},  // PSHUFB
		vectorForm{0x66, []byte{0x3a, 0x0f}, vXMi}, // PALIGNR
		vectorForm{0x66, []byte{0x38, 0x29}, vXM},  // PCMPEQQ
		vectorForm{0x66, []byte{0x38, 0x37}, vXM},  // PCMPGTQ
		vectorForm{0x66, []byte{0x38, 0x40}, vXM},  // PMULLD
		vectorForm{0x66, []byte{0x38, 0x38}, vXM}, vectorForm{0x66, []byte{0x38, 0x39}, vXM},
		vectorForm{0x66, []byte{0x38, 0x3a}, vXM}, vectorForm{0x66, []byte{0x38, 0x3b}, vXM},
		vectorForm{0x66, []byte{0x38, 0x3c}, vXM}, vectorForm{0x66, []byte{0x38, 0x3d}, vXM},
		vectorForm{0x66, []byte{0x38, 0x3e}, vXM}, vectorForm{0x66, []byte{0x38, 0x3f}, vXM},
		vectorForm{0xf2, []byte{0xf0}, vXMu}, // LDDQU, from memory only
	)
	return forms
}()

func (p *randomProgram) xmm() randomOperand {
	return randomOperand{reg: p.rng.IntN(16), base: -1, index: -1}
}

// simd puts one instruction of SSE.
func (p *randomProgram) simd() {
	f := vectorForms[p.rng.IntN(len(vectorForms))]
	p.vector = true
	defer func() { p.vector = false }()
	var prefix []byte
	if f.prefix != 0 {
		prefix = []byte{f.prefix}
	}
	opcode := append([]byte{0x0f}, f.opcode...)
	reg := p.xmm()
	rm := p.xmm()
	memory := func(n int, align int32) {
		if p.chance(40) {
			if p.chance(4) {
				align = 1
			}
			rm = p.memory(n, align, false)
		}
	}
	var imm []byte
	wide := false
	switch f.kind {
	case vXM, vMX:
		memory(16, 16)
	case vXMu:
		memory(16, 1)
		if f.prefix == 0xf2 {
			rm = p.memory(16, 1, false)
		}
	case vXMi:
		memory(16, 16)
		imm = []byte{byte(p.rng.Uint32())}
	case vXM64:
		memory(8, 1)
	case vXM32:
		memory(4, 1)
	case vM64X:
		memory(8, 1)
	case vM32X:
		memory(4, 1)
	case vGX:
		reg = p.register(4, true, false)
		if f.opcode[0] == 0xc5 {
			imm = []byte{byte(p.rng.Uint32())}
		}
	case vShift:
		d := []int{2, 4, 6}[p.rng.IntN(3)]
		if f.opcode[0] == 0x73 {
			d = []int{2, 3, 6, 7}[p.rng.IntN(4)]
		}
		reg = digit(d)
		imm = []byte{byte(p.rng.IntN(70))}
	case vXG, vGXw:
		wide = p.chance(50)
		n := 4 + 4*btoi(wide)
		rm = p.operand(n, f.kind == vGXw, false)
	case vG64, vG32:
		wide = p.chance(50)
		reg = p.register(4+4*btoi(wide), true, false)
		memory(8-4*btoi(f.kind == vG32), 1)
	case vOut, vIn:
		// PEXTRB, PEXTRW, PEXTRD and, with REX.W, PEXTRQ; PINSRW, PINSRB,
		// PINSRD and PINSRQ.
		n := map[byte]int{0x14: 1, 0x15: 2, 0x16: 4, 0xc4: 2, 0x20: 1, 0x22: 4}[f.opcode[len(f.opcode)-1]]
		if n == 4 {
			wide = p.chance(50)
			n += 4 * btoi(wide)
		}
		rm = p.register(max(n, 4), f.kind == vOut, false)
		if p.chance(40) {
			rm = p.memory(n, 1, false)
		}
		imm = []byte{byte(p.rng.Uint32())}
	}
	p.put(prefix, wide, opcode, reg, rm, imm)
}

// randomCode makes a program of about count instructions.
func randomCode(seed uint64, at uint64, count int) *randomProgram {
	p := &randomProgram{rng: rand.New(rand.NewPCG(seed, 7)), at: at, before: map[uint64]uint64{}}
	var one func()
	one = func() {
		if p.chance(22) {
			p.simd()
			return
		}
		first := len(p.note)
		undefined := p.integer()
		if undefined == 0 {
			return
		}
		// A group of instructions is taken to leave them undefined
		// from its second instruction on.
		for _, at := range p.note[first+1:] {
			p.before[at] = undefined
		}
		p.undefined = undefined
		// What is defined of them may be read first.
		if p.chance(50) {
			for range 3 {
				cc := byte(p.rng.IntN(16))
				reads := [8]uint64{OF, CF, ZF, CF | ZF, SF, PF, SF | OF, SF | OF | ZF}[cc>>1]
				if reads&undefined == 0 {
					p.put(nil, false, []byte{0x0f, 0x90 | cc}, none, p.register(1, true, false), nil)
					break
				}
			}
		}
		p.defined()
		p.undefined = 0
	}
	for len(p.note) < count {
		if p.chance(12) {
			p.condition(one)
		} else {
			one()
		}
	}
	p.before[at+uint64(len(p.b))] = 0
	return p
}

// Numbers that arithmetic has rules of its own for: zeros, infinities,
// NaNs that are quiet and that signal, the smallest and the largest, and a
// few of ordinary size.
var specialDoubles = []uint64{
	0, 1 << 63, 0x7ff0000000000000, 0xfff0000000000000, 0x7ff8000000000000, 0xfff8000000000123, 0x7ff0000000000456,
	0xfff4000000000000, 1, 0x800fffffffffffff, 0x7fefffffffffffff, 0xffefffffffffffff, 0x3ff0000000000000, 0xbff8000000000000,
	0x4059000000000000, 0xc1e0000000000000, 0x41dfffffffc00000, 0x43e0000000000000, 0xc3e0000000000000, 0x3fe0000000000000,
	0x4004000000000000, 0x3cb0000000000000, 0x7fe0000000000000, 0x0010000000000000,
}

var specialFloats = []uint32{
	0, 1 << 31, 0x7f800000, 0xff800000, 0x7fc00000, 0xffc00123, 0x7f800456, 0xffa00000, 1, 0x807fffff, 0x7f7fffff, 0xff7fffff,
	0x3f800000, 0xbfc00000, 0x42c80000, 0xcf000000, 0x4effffff, 0x5f000000, 0xdf000000, 0x3f000000, 0x40200000, 0x33800000,
}

// special overwrites some of b with such numbers.
func special(rng *rand.Rand, b []byte) {
	for at := 0; at+8 <= len(b); at += 8 {
		switch rng.IntN(4) {
		case 0:
			le.PutUint64(b[at:], specialDoubles[rng.IntN(len(specialDoubles))])
		case 1:
			le.PutUint32(b[at:], specialFloats[rng.IntN(len(specialFloats))])
			le.PutUint32(b[at+4:], specialFloats[rng.IntN(len(specialFloats))])
		}
	}
}

// A randomPair is an interpreter and a translator that run the same
// programs, one after the other, as the tasks of a guest do.
type randomPair struct {
	c [2]*CPU
	m [2]*testMemory
	r [2]*registers
}

// randomISA, if it is not zero, is what the pairs are offered in place of
// SupportedISA, without the state of AVX-512.
var randomISA uint64

func newRandomPair(t *testing.T) *randomPair {
	var p randomPair
	for i := range p.c {
		p.c[i], p.m[i], p.r[i] = bareCPU()
	}
	p.c[1].EnableNative()
	if randomISA != 0 {
		for _, c := range p.c {
			c.SetISA(randomISA)
		}
	}
	if p.c[1].eng == nil || !p.c[1].eng.ready() {
		p.close()
		t.Skip("executable memory unavailable")
	}
	return &p
}

func (p *randomPair) close() {
	for _, c := range p.c {
		c.Close()
	}
}

// load gives both the program and the data that seed decides, as a kernel
// would that mapped other pages there.
func (p *randomPair) load(code *randomProgram, seed uint64) {
	for i, m := range p.m {
		rng := rand.New(rand.NewPCG(seed, 1))
		m.page[0], m.page[1] = [4096]byte{}, [4096]byte{}
		for j := range m.page[2] {
			m.page[2][j] = byte(rng.Uint32())
			m.page[3][j] = byte(rng.Uint32())
			m.page[4][j] = byte(rng.Uint32())
		}
		special(rng, m.page[2][:])
		for j, b := range append(code.b[:len(code.b):len(code.b)], 0xf4) {
			at := code.at + uint64(j)
			m.page[at>>12][at&4095] = b
		}
		p.c[i].Flush(0, 0)
	}
}

// TestRandomPrograms runs programs that randomCode makes. ROOMETTE_RANDOM
// is how many, and ROOMETTE_RANDOM_SEED the first of them.
func TestRandomPrograms(t *testing.T) { randomPrograms(t, 4000) }

// The programs that end early leave the interpreter's flags as well.
func TestRandomProgramsExactFlags(t *testing.T) {
	exactFlags(t, true)
	randomPrograms(t, 2000)
}

// The pages of data are not there until the translated program reaches
// them, as a kernel maps memory. That changes nothing about how the program
// ends, whatever the flags are at those faults.
func TestRandomProgramsPaged(t *testing.T) {
	defer func() { pagedRandom = false }()
	pagedRandom = true
	for _, exact := range []bool{false, true} {
		t.Run(fmt.Sprintf("exact=%v", exact), func(t *testing.T) {
			exactFlags(t, exact)
			randomPrograms(t, 2000)
		})
	}
}

// The programs with the budget in slices, which end in their loops.
func TestRandomProgramsSliced(t *testing.T) {
	defer func() { slicedRandom = false }()
	slicedRandom = true
	randomPrograms(t, 2000)
}

// pagedRandom has randomRun take the pages of data from the translator's CPU
// before each run.
var pagedRandom bool

// runPaged is run without the pages of data, each of which it maps when the
// program faults there: for reading at first, if that is what the fault was.
func runPaged(c *CPU, m *testMemory, left uint64) uint64 {
	access := m.access
	defer func() {
		m.access = access
		c.Flush(0, 0)
	}()
	for i := 2; i < len(access); i++ {
		m.access[i] = 0
	}
	c.Flush(0, 0)
	ev := run(c, left)
	for ev == fault {
		page, bit := c.addr>>12, uint8(1)<<c.access
		if page >= uint64(len(access)) || access[page]&bit == 0 || m.access[page]&bit != 0 {
			break // the program's own fault
		}
		m.access[page] |= bit | 1
		ev = c.Run(0, 128) // with what is left
	}
	return ev
}

func randomPrograms(t *testing.T, programs uint64) { randomProgramsOf(t, programs, randomCode) }

// randomProgramsOf runs programs that gen makes.
func randomProgramsOf(t *testing.T, programs uint64, gen func(seed, at uint64, count int) *randomProgram) {
	first := uint64(1)
	if n, err := strconv.ParseUint(os.Getenv("ROOMETTE_RANDOM"), 10, 64); err == nil {
		programs = n
	}
	if n, err := strconv.ParseUint(os.Getenv("ROOMETTE_RANDOM_SEED"), 10, 64); err == nil {
		first = n
	}
	pair := newRandomPair(t)
	defer func() { pair.close() }()
	failed := 0
	var ended, retired, translated uint64
	ends := map[uint64]int{}
	tally := func() {
		retired += le.Uint64(pair.c[1].ram[32:])
		translated += pair.c[1].NativeInstructions
	}
	defer func() {
		tally()
		t.Logf("%d programs, %d of them to their end (other events: %v); %d instructions, %d of them translated", programs, ended, ends, retired, translated)
	}()
	for seed := first; seed < first+programs && failed < 8; seed++ {
		if seed%64 == 0 {
			tally()
			pair.close()
			pair = newRandomPair(t)
		}
		code, problem := randomRun(pair, seed, gen)
		if problem == "" {
			if pair.r[0].rip == code.at+uint64(len(code.b)) {
				ended++
			} else {
				ends[le.Uint64(pair.c[0].ram[40:])&0xff]++
			}
			continue
		}
		failed++
		// Alone, on a translator that has run nothing else?
		pair.close()
		pair = newRandomPair(t)
		alone := "also alone"
		if _, again := randomRun(pair, seed, gen); again == "" {
			alone = "not alone"
		}
		pair.close()
		pair = newRandomPair(t)
		t.Errorf("seed %d (%s): %s\n%s", seed, alone, problem, code.listing())
	}
}

// randomVectors gives the vector registers that the frame's XCR0 enables
// values that special picks: XMM0 to XMM15; with AVX the upper halves of
// YMM0 to YMM15; and with AVX-512 the upper halves of ZMM0 to ZMM15,
// ZMM16 to ZMM31 and the opmask registers. Of the upper parts of ZMM0 to
// ZMM15, one program in four leaves all zeros, and one more those above
// the YMM registers.
func randomVectors(r *registers, rng *rand.Rand, seed uint64) {
	regs := 16
	if r.xcr0&0xe0 == 0xe0 {
		regs = 32
	}
	for i := range regs {
		special(rng, r.zmm[i][:16])
		switch {
		case r.xcr0&4 == 0, i < 16 && seed%4 == 1:
		case r.xcr0&0xe0 == 0, i < 16 && seed%4 == 2:
			special(rng, r.zmm[i][16:32])
		default:
			special(rng, r.zmm[i][16:])
		}
	}
	if r.xcr0&0xe0 == 0xe0 {
		for i := range r.k {
			r.k[i] = rng.Uint64() >> (rng.IntN(4) * 16)
		}
	}
}

// slicedRandom has the translator run the programs a few instructions at a
// time, so that the budget ends in their loops.
var slicedRandom bool

// runSliced is run with the budget in slices, and leaves what is left of all
// of it where run does.
func runSliced(c *CPU, left, slice uint64) (event uint64) {
	for event = EvBudget; event == EvBudget && left != 0; {
		given := min(left, slice)
		event = run(c, given)
		left -= given - le.Uint64(c.ram[24:])
	}
	le.PutUint64(c.ram[24:], left)
	return event
}

func randomRun(pair *randomPair, seed uint64, gen func(seed, at uint64, count int) *randomProgram) (code *randomProgram, problem string) {
	at := []uint64{0, 0x40, 0xf80, 0xfc8}[seed%4]
	code = gen(seed, at, 6+int(seed%29))
	pair.load(code, seed)
	ci, cn, mi, mn, ri, rn := pair.c[0], pair.c[1], pair.m[0], pair.m[1], pair.r[0], pair.r[1]
	for round := range 2 {
		for _, r := range pair.r {
			*r = registers{fpuCW: 0x37f, fpuTW: 0xffff}
			snippetRegisters(r, at, seed)
			if randomISA != 0 {
				r.xcr0 = 7
			}
			// One program in eight rounds down, up or toward zero.
			if seed%8 == 5 {
				r.mxcsr |= uint32(1+seed/8%3) << 13
			}
			// Some take denormals for zeros, flush them, or have an
			// exception that is not masked.
			switch seed % 16 {
			case 3:
				r.mxcsr |= mxcsrDAZ
			case 7:
				r.mxcsr |= mxcsrDAZ | mxcsrFTZ
			case 11:
				r.mxcsr |= mxcsrFTZ
			case 13:
				r.mxcsr &^= 1 << (7 + seed/16%6)
			}
			r.gpr[14] = seed >> 3 & 15
			r.flags = 0x202 | seed>>1&0x8d5
			randomVectors(r, rand.New(rand.NewPCG(seed, 3)), seed)
		}
		ei, en := run(ci, 100000), uint64(0)
		switch {
		case pagedRandom:
			en = runPaged(cn, mn, 100000)
		case slicedRandom:
			en = runSliced(cn, 100000, 5+seed*7%90)
		default:
			en = run(cn, 100000)
		}
		if ei == illegal {
			return code, fmt.Sprintf("round %d: the interpreter has no such instruction at %#x", round, ri.rip)
		}
		if en != ei {
			return code, fmt.Sprintf("round %d: event %d at %#x, the interpreter's is %d at %#x", round, en, rn.rip, ei, ri.rip)
		}
		maskExceptionFlags(ri, rn)
		// Where the program ended, some flags may be undefined.
		undefined, known := code.before[ri.rip]
		if !known {
			undefined = ArithmeticFlags
		}
		// Translated code keeps no flags for a fault that the
		// instructions after it set before they read them, unless it is
		// asked to: a program that ends early has any there.
		if !ExactFlags && ri.rip != code.at+uint64(len(code.b)) {
			undefined = ArithmeticFlags
		}
		ri.flags &^= undefined
		rn.flags &^= undefined
		if *ri != *rn {
			var diff string
			for g := range ri.gpr {
				if ri.gpr[g] != rn.gpr[g] {
					diff += fmt.Sprintf("\n  %v: %#x, the interpreter's is %#x", x.Reg(int(x.RAX)+g), rn.gpr[g], ri.gpr[g])
				}
			}
			for i := range ri.zmm {
				if ri.zmm[i] != rn.zmm[i] {
					diff += fmt.Sprintf("\n  zmm%d: %x, the interpreter's is %x", i, rn.zmm[i], ri.zmm[i])
				}
			}
			if ri.k != rn.k {
				diff += fmt.Sprintf("\n  k: %x, the interpreter's is %x", rn.k, ri.k)
			}
			return code, fmt.Sprintf("round %d: event %d, rip %#x flags %#x mxcsr %#x, the interpreter's are %#x %#x %#x%s",
				round, ei, rn.rip, rn.flags, rn.mxcsr, ri.rip, ri.flags, ri.mxcsr, diff)
		}
		if mi.page != mn.page {
			for pg := range mi.page {
				for i := range mi.page[pg] {
					if mi.page[pg][i] != mn.page[pg][i] {
						return code, fmt.Sprintf("round %d: memory at %#x is %#x, the interpreter's is %#x", round, pg<<12|i, mn.page[pg][i], mi.page[pg][i])
					}
				}
			}
		}
		if string(ci.ram[24:64]) != string(cn.ram[24:64]) {
			return code, fmt.Sprintf("round %d: budget, count and event %x, the interpreter's are %x", round, cn.ram[24:64], ci.ram[24:64])
		}
	}
	return code, ""
}

// listing disassembles the program.
func (p *randomProgram) listing() string {
	var s string
	for at := 0; at < len(p.b); {
		i, err := Decode(p.b[at:])
		if err != nil || i.Len == 0 {
			s += fmt.Sprintf("  %#06x  % x  ?\n", p.at+uint64(at), p.b[at:min(at+15, len(p.b))])
			break
		}
		s += fmt.Sprintf("  %#06x  %-32x %v\n", p.at+uint64(at), p.b[at:at+i.Len], i)
		at += i.Len
	}
	return s
}

// An instruction that the translator's memory of decoded instructions has
// is the one that the decoder makes of the bytes, whatever follows them.
func TestDecodedBytes(t *testing.T) {
	c, _, _ := testCPU(t)
	filler := []byte{0x90, 0xcc, 0x48, 0x0f, 0xff}
	for seed := uint64(1); seed <= 400; seed++ {
		code := randomCode(seed, 0, 40).b
		for at := 0; at < len(code); {
			// Twice with other bytes after the instruction: the second
			// time it is one that was decoded before.
			var inst x.Inst
			for round := range 2 {
				b := append(append([]byte{}, code[at:min(at+15, len(code))]...), make([]byte, 15)...)
				want, err := Decode(b)
				if err != nil || want.Len == 0 {
					t.Fatalf("seed %d: no instruction at %d: % x", seed, at, b[:15])
				}
				for i := want.Len; i < len(b); i++ {
					b[i] = filler[(i+round)%len(filler)]
				}
				found, err := c.DecodeBytes(b)
				got := *found
				if err != nil || fmt.Sprint(got) != fmt.Sprint(want) || got.Len != want.Len || got.Args != want.Args || got.Prefix != want.Prefix || got.MemBytes != want.MemBytes || got.DataSize != want.DataSize || got.AddrSize != want.AddrSize {
					t.Fatalf("seed %d: % x decodes to %v, from memory %v", seed, b[:want.Len], want, got)
				}
				inst = want
			}
			at += inst.Len
		}
	}
}
