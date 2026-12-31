package a64

// memOp describes a load or store that the translator handles.
type memOp struct {
	Kind     uint8 // MSingle, MPair, MLiteral
	Elem     uint8 // bytes of one register's data
	Total    uint8 // bytes accessed
	Store    bool
	Vec      bool  // rt and Rt2 are V registers
	Prefetch bool  // no access at all
	Base     uint8 // guest register, 31 for the stack pointer
	Rt, Rt2  uint8
	Wback    bool  // the base is updated by wdisp
	Disp     int64 // from the base to the first byte
	Wdisp    int64
	Regoff   bool // the address is base + extend(rm) << shift
	Rm       uint8
	Option   uint8
	Shift    uint8
	Lit      int64 // MLiteral: from the instruction to the data
	excl     bool  // a load or store exclusive
	structs  bool  // an AdvSIMD load or store of structures
}

const (
	MSingle = iota
	MPair
	MLiteral
)

func Sext(v uint32, bits uint) int64 {
	return int64(int32(v<<(32-bits)) >> (32 - bits))
}

// DecodeMem decodes the loads and stores of a single register, of a pair
// and of a literal, in every addressing mode. It reports false for the rest
// of the group (exclusives, atomics, AdvSIMD structures, unprivileged and
// tagged forms) and for encodings that are not allocated or not predictable.
func DecodeMem(inst uint32) (m memOp, ok bool) {
	v := inst>>26&1 != 0
	m.Vec = v
	m.Rt = uint8(inst & 31)
	m.Base = uint8(inst >> 5 & 31)
	switch {
	case inst&0x3b000000 == 0x18000000: // literal
		m.Kind = MLiteral
		opc := inst >> 30
		switch {
		case opc == 3 && v:
			return m, false
		case opc == 3:
			m.Prefetch = true
		case opc == 2 && v:
			m.Elem = 16
		case opc == 1:
			m.Elem = 8
		default:
			m.Elem = 4
		}
		m.Total = m.Elem
		m.Lit = Sext(inst>>5&0x7ffff, 19) << 2
		return m, true

	case inst&0x3a000000 == 0x28000000: // pair
		m.Kind = MPair
		m.Rt2 = uint8(inst >> 10 & 31)
		opc, load, form := inst>>30, inst>>22&1 != 0, inst>>23&3
		switch {
		case opc == 3:
			return m, false
		case v:
			m.Elem = 4 << opc
		case opc == 1: // LDPSW; STGP is not handled
			if !load || form == 0 {
				return m, false
			}
			m.Elem = 4
		default:
			m.Elem = 4 << (opc >> 1)
		}
		m.Total = 2 * m.Elem
		m.Store = !load
		imm := Sext(inst>>15&0x7f, 7) * int64(m.Elem)
		switch form {
		case 1: // post-index
			m.Wback, m.Wdisp = true, imm
		case 3: // pre-index
			m.Wback, m.Wdisp, m.Disp = true, imm, imm
		default:
			m.Disp = imm
		}
		if !v && load && m.Rt == m.Rt2 {
			return m, false // unpredictable
		}
		if !v && m.Wback && m.Base != 31 && (m.Rt == m.Base || m.Rt2 == m.Base) {
			if !load {
				return m, false // unpredictable
			}
			m.Wback = false // the loaded value stays
		}
		return m, true

	case inst&0x3a000000 == 0x38000000: // single register
		m.Kind = MSingle
		size, opc := inst>>30, inst>>22&3
		shift := size
		switch {
		case v && opc >= 2:
			if size != 0 {
				return m, false
			}
			m.Elem, shift = 16, 4
		case v:
			m.Elem = 1 << size
		case opc == 2 && size == 3:
			m.Prefetch = true
		case opc == 3 && size >= 2:
			return m, false
		default:
			m.Elem = 1 << size
		}
		m.Total = m.Elem
		m.Store = opc&1 == 0 && !(opc == 2 && !v)
		switch {
		case inst>>24&1 != 0: // unsigned offset
			m.Disp = int64(inst>>10&0xfff) << shift
		case inst>>21&1 == 0:
			imm := Sext(inst>>12&0x1ff, 9)
			switch inst >> 10 & 3 {
			case 0:
				m.Disp = imm
			case 1:
				m.Wback, m.Wdisp = true, imm
			case 3:
				m.Wback, m.Wdisp, m.Disp = true, imm, imm
			default:
				return m, false // unprivileged
			}
			if m.Prefetch && m.Wback {
				return m, false
			}
		case inst>>10&3 == 2: // register offset
			m.Regoff = true
			m.Rm = uint8(inst >> 16 & 31)
			m.Option = uint8(inst >> 13 & 7)
			if m.Option&2 == 0 {
				return m, false
			}
			if inst>>12&1 != 0 {
				m.Shift = uint8(shift)
			}
		default:
			return m, false // atomics, pointer authentication
		}
		if !v && m.Wback && m.Base != 31 && m.Rt == m.Base {
			if m.Store {
				return m, false // unpredictable
			}
			m.Wback = false
		}
		return m, true
	}
	return m, false
}

// validBitmask reports whether a logical immediate is allocated.
func validBitmask(sf, n, imms uint32) bool {
	if sf == 0 && n != 0 {
		return false
	}
	v := n<<6 | ^imms&0x3f
	length := -1
	for i := 6; i >= 0; i-- {
		if v>>uint(i)&1 != 0 {
			length = i
			break
		}
	}
	if length < 1 {
		return false
	}
	levels := uint32(1)<<uint(length) - 1
	return imms&levels != levels
}

// A use is one register field of an instruction that may name a guest
// general register.
type use struct {
	pos   uint8
	flags uint8
}

const (
	fR  = 1 << iota // read
	fW              // written
	fSP             // 31 is the stack pointer, not the zero register
)

var (
	uRd, uRn, uRm, uRa = use{0, fW}, use{5, fR}, use{16, fR}, use{10, fR}
	uRdRW              = use{0, fR | fW}
	uRdSP, uRnSP       = use{0, fW | fSP}, use{5, fR | fSP}
)

// regOnly classifies an instruction that works on registers alone and can
// run on the host as it is, once its general registers are renamed. It
// returns those register fields.
func regOnly(inst uint32) (uses []use, ok bool) {
	sf := inst >> 31
	switch inst >> 25 & 0xf {
	case 8, 9: // data processing, immediate
		switch inst >> 23 & 7 {
		case 2: // add, sub
			if inst>>29&1 != 0 {
				return []use{uRd, uRnSP}, true
			}
			return []use{uRdSP, uRnSP}, true
		case 4: // logical
			if !validBitmask(sf, inst>>22&1, inst>>10&0x3f) {
				return nil, false
			}
			if inst>>29&3 == 3 {
				return []use{uRd, uRn}, true
			}
			return []use{uRdSP, uRn}, true
		case 5: // move wide
			if inst>>29&3 == 1 || sf == 0 && inst>>22&1 != 0 {
				return nil, false
			}
			return []use{uRdRW}, true
		case 6: // bitfield
			if inst>>29&3 == 3 || sf != inst>>22&1 || sf == 0 && (inst>>21&1 != 0 || inst>>15&1 != 0) {
				return nil, false
			}
			return []use{uRdRW, uRn}, true
		case 7: // extract
			if inst>>29&3 != 0 || inst>>21&1 != 0 || sf != inst>>22&1 || sf == 0 && inst>>15&1 != 0 {
				return nil, false
			}
			return []use{uRd, uRn, uRm}, true
		}
	case 5, 13: // data processing, register
		if inst>>28&1 == 0 {
			switch {
			case inst>>24&1 == 0: // logical, shifted register
				if sf == 0 && inst>>15&1 != 0 {
					return nil, false
				}
				return []use{uRd, uRn, uRm}, true
			case inst>>21&1 == 0: // add, sub, shifted register
				if inst>>22&3 == 3 || sf == 0 && inst>>15&1 != 0 {
					return nil, false
				}
				return []use{uRd, uRn, uRm}, true
			default: // add, sub, extended register
				if inst>>22&3 != 0 || inst>>10&7 > 4 {
					return nil, false
				}
				if inst>>29&1 != 0 {
					return []use{uRd, uRnSP, uRm}, true
				}
				return []use{uRdSP, uRnSP, uRm}, true
			}
		}
		switch op2 := inst >> 21 & 0xf; {
		case op2 == 0: // adc, sbc
			if inst>>10&0x3f != 0 {
				return nil, false
			}
			return []use{uRd, uRn, uRm}, true
		case op2 == 2: // conditional compare
			if inst>>29&1 == 0 || inst>>10&1 != 0 || inst>>4&1 != 0 {
				return nil, false
			}
			if inst>>11&1 != 0 {
				return []use{uRn}, true
			}
			return []use{uRn, uRm}, true
		case op2 == 4: // conditional select
			if inst>>29&1 != 0 || inst>>11&1 != 0 {
				return nil, false
			}
			return []use{uRd, uRn, uRm}, true
		case op2 == 6 && inst>>30&1 == 0: // two sources
			if inst>>29&1 != 0 {
				return nil, false
			}
			switch op := inst >> 10 & 0x3f; {
			case op == 2, op == 3, op >= 8 && op <= 11: // divide, shifts
			case op >= 16 && op <= 23: // crc32
				if (op&3 == 3) != (sf == 1) {
					return nil, false
				}
			default:
				return nil, false
			}
			return []use{uRd, uRn, uRm}, true
		case op2 == 6: // one source
			if inst>>29&1 != 0 || inst>>16&31 != 0 {
				return nil, false
			}
			if op := inst >> 10 & 0x3f; op > 5 || op == 3 && sf == 0 {
				return nil, false
			}
			return []use{uRd, uRn}, true
		case op2 >= 8: // three sources
			op31, o0 := inst>>21&7, inst>>15&1
			if inst>>29&3 != 0 {
				return nil, false
			}
			if op31 != 0 && !(sf == 1 && (op31 == 1 || op31 == 5 || o0 == 0 && (op31 == 2 || op31 == 6))) {
				return nil, false
			}
			return []use{uRd, uRn, uRm, uRa}, true
		}
	case 7, 15: // floating point and AdvSIMD: only these name general registers
		switch {
		case inst&0x7f20fc00 == 0x1e200000: // between floating point and integer
			if op := inst >> 16 & 7; op == 2 || op == 3 || op == 7 {
				return []use{uRn}, true
			}
			return []use{uRd}, true
		case inst&0x7f200000 == 0x1e000000: // between floating point and fixed point
			if sf == 0 && inst>>15&1 == 0 {
				return nil, false
			}
			if op := inst >> 16 & 7; op == 2 || op == 3 {
				return []use{uRn}, true
			}
			return []use{uRd}, true
		case inst&0x9fe08400 == 0x0e000400 && inst>>29&1 == 0: // AdvSIMD copy
			switch inst >> 11 & 0xf {
			case 1, 3: // dup, ins from a general register
				return []use{uRn}, true
			case 5, 7: // smov, umov
				return []use{uRd}, true
			}
		}
		return nil, true
	}
	return nil, false
}

// access describes the memory that any instruction the translator handles
// reaches: DecodeMem's, the exclusive and ordered ones, compare and swap, the
// atomic operations and DC ZVA.
func access(inst uint32) (m memOp, ok bool) {
	if m, ok = DecodeMem(inst); ok {
		return
	}
	m = memOp{Kind: MSingle, Base: uint8(inst >> 5 & 31)}
	bytes := uint8(1) << (inst >> 30)
	switch {
	case inst&0xffffffe0 == 0xd50b7420:
		// At the address that it names, as its fault is, though it clears
		// the 64 bytes around that: they are all in one page.
		m.Base, m.Total, m.Store = uint8(inst&31), 1, true
	case dcClean(inst):
		m.Base, m.Total = uint8(inst&31), 1
	case inst&0x3f000000 == 0x08000000:
		cas := inst>>23&1 != 0 && inst>>21&1 != 0
		if inst>>21&1 != 0 && !cas {
			return m, false // pairs
		}
		m.Total, m.Store = bytes, cas || inst>>22&1 == 0
		m.excl = inst>>23&1 == 0 && !cas
	case inst&0x3f200c00 == 0x38200000:
		m.Total, m.Store = bytes, true
	case inst&0xbf000000 == 0x0c000000 || inst&0xbf000000 == 0x0d000000:
		n, ok := structBytes(inst)
		if !ok {
			return m, false
		}
		m.Total, m.Store, m.structs = n, inst>>22&1 == 0, true
	default:
		return m, false
	}
	m.Elem = m.Total
	return m, true
}

// dcClean says whether inst is DC CVAC, DC CVAU or DC CIVAC: there is no
// cache to clean, but the address has to be one that the guest may read.
func dcClean(inst uint32) bool {
	switch inst &^ 31 {
	case 0xd50b7a20, 0xd50b7b20, 0xd50b7e20:
		return true
	}
	return false
}

// structBytes is how much memory an AdvSIMD load or store of structures
// reaches, for the encodings that are allocated.
func structBytes(inst uint32) (n uint8, ok bool) {
	q, size, opcode := inst>>30&1, inst>>10&3, inst>>12&0xf
	post := inst>>23&1 != 0
	if !post && inst>>16&31 != 0 {
		return 0, false
	}
	if inst>>24&1 == 0 { // whole registers
		if inst>>21&1 != 0 {
			return 0, false
		}
		regs := [16]uint8{0: 4, 2: 4, 4: 3, 6: 3, 7: 1, 8: 2, 10: 2}[opcode]
		if regs == 0 || size == 3 && q == 0 && opcode&2 == 0 {
			return 0, false
		}
		return regs * 8 << q, true
	}
	// One element of each of 1 to 4 registers, or one replicated. Here
	// the opcode is bits 15:13: its low bit and bit 21 count the
	// registers, the other two give the element's size.
	load, s := inst>>22&1 != 0, inst>>12&1
	count := uint8(inst>>13&1<<1|inst>>21&1) + 1
	elem := uint8(1)
	switch inst >> 14 & 3 {
	case 1:
		if size&1 != 0 {
			return 0, false
		}
		elem = 2
	case 2:
		switch {
		case size == 0:
			elem = 4
		case size == 1 && s == 0:
			elem = 8
		default:
			return 0, false
		}
	case 3:
		if !load || s != 0 {
			return 0, false
		}
		elem = 1 << size
	}
	return count * elem, true
}
