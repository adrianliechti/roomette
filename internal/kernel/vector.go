//go:build arm64 || amd64

package kernel

import "encoding/binary"

// Vectors: the instructions of the fixed-width SIMD proposal (0xfd) that
// the kernel uses, or that come with them at no cost. A vector is a value
// of 128 bits in a floating-point register, which both hosts have that wide;
// in the frame it takes a slot of 16 bytes. The kernel keeps vectors to its
// functions: none is a parameter, a result or a global, so calls and the
// context know nothing of them.
//
// The machine has what each takes: vload and vstore with their lanes,
// vconst, vshuffle, vsplat, vextract, vreplace, vbin, vun, vshift,
// vbitselect, vtest and vbitmask, which report false for an instruction that
// they have no translation of.

// The instructions with immediates, and where their kinds begin.
const (
	simdLoad       = 0x00 // to 0x0a: v128.load and the loads that extend or splat
	simdStore      = 0x0b
	simdConst      = 0x0c
	simdShuffle    = 0x0d
	simdSplat      = 0x0f // to 0x14: i8x16 to f64x2
	simdLaneFirst  = 0x15 // extract_lane and replace_lane, to 0x22
	simdLaneLast   = 0x22
	simdLoadLane   = 0x54 // to 0x57: 8 to 64 bits
	simdStoreLane  = 0x58 // to 0x5b
	simdLoadZero32 = 0x5c
	simdLoadZero64 = 0x5d
)

// skipVector passes the immediates of a vector instruction.
func (c *compiler) skipVector() {
	switch sub := c.u32(); {
	case sub <= simdStore, sub == simdLoadZero32, sub == simdLoadZero64:
		c.u32()
		c.u32()
	case sub == simdConst, sub == simdShuffle:
		c.pc += 16
	case sub >= simdLaneFirst && sub <= simdLaneLast:
		c.pc++
	case sub >= simdLoadLane && sub <= simdStoreLane+3:
		c.u32()
		c.u32()
		c.pc++
	}
}

// lane reads the lane of an instruction, which has to be one of n.
func (c *compiler) lane(n int) int {
	if c.pc >= len(c.body) {
		c.fail("truncated lane")
		return 0
	}
	l := int(c.body[c.pc])
	c.pc++
	if l >= n {
		c.fail("lane %d of %d", l, n)
		return 0
	}
	return l
}

// imm16 reads the 16 bytes of a constant or a shuffle.
func (c *compiler) imm16() (b [16]byte) {
	if c.pc+16 > len(c.body) {
		c.fail("truncated vector immediate")
		return
	}
	copy(b[:], c.body[c.pc:])
	c.pc += 16
	return
}

// lanes is how many lanes an extract_lane or a replace_lane has, of
// sub-0x15.
var lanes = [...]int{16, 16, 16, 8, 8, 8, 4, 4, 2, 2, 4, 4, 2, 2}

// vector compiles a vector instruction.
func (c *compiler) vector(sub uint32) {
	if p := c.vectorProblem(); p != "" {
		c.fail("vector instruction on %s", p)
		return
	}
	unsupported := func() { c.fail("unsupported instruction fd %d", sub) }
	switch {
	case sub <= 0x0a || sub == simdLoadZero32 || sub == simdLoadZero64:
		off := c.offset()
		a, oa := c.popReg()
		d := c.alloc(V128)
		if !c.vload(sub, d, a, off) {
			unsupported()
		}
		if oa {
			c.release(a)
		}
		c.pushReg(d, V128)
	case sub == simdStore:
		off := c.offset()
		x, ox := c.popReg()
		a, oa := c.popReg()
		c.vstore(x, a, off)
		c.free2(x, ox, a, oa)
	case sub == simdConst:
		b := c.imm16()
		d := c.alloc(V128)
		c.vconst(d, binary.LittleEndian.Uint64(b[:]), binary.LittleEndian.Uint64(b[8:]))
		c.pushReg(d, V128)
	case sub == simdShuffle:
		idx := c.imm16()
		for _, i := range idx {
			if i >= 32 {
				c.fail("shuffle of lane %d", i)
				return
			}
		}
		y, oy := c.popReg()
		x, ox := c.popReg()
		d := c.alloc(V128)
		c.vshuffle(d, x, y, idx)
		c.free2(x, ox, y, oy)
		c.pushReg(d, V128)
	case sub >= simdSplat && sub <= simdSplat+5:
		x, ox := c.popReg()
		d := c.alloc(V128)
		if !c.vsplat(sub, d, x) {
			unsupported()
		}
		c.free2(x, ox, noReg, false)
		c.pushReg(d, V128)
	case sub >= simdLaneFirst && sub <= simdLaneLast:
		l := c.lane(lanes[sub-simdLaneFirst])
		extract := [...]bool{true, true, false, true, true, false, true, false, true, false, true, false, true, false}[sub-simdLaneFirst]
		if extract {
			x, ox := c.popReg()
			t := [...]ValType{I32, I32, 0, I32, I32, 0, I32, 0, I64, 0, F32, 0, F64}[sub-simdLaneFirst]
			d := c.alloc(t)
			if !c.vextract(sub, d, x, l) {
				unsupported()
			}
			c.free2(x, ox, noReg, false)
			c.pushReg(d, t)
			return
		}
		y, oy := c.popReg()
		x, ox := c.popReg()
		d := c.dst(V128, x, ox, noReg, false)
		if d.r != x {
			c.movRR(d.r, x)
		}
		if !c.vreplace(sub, d.r, y, l) {
			unsupported()
		}
		c.free2(noReg, false, y, oy)
		c.done(d, V128, x, ox, noReg, false)
	case sub >= simdLoadLane && sub <= simdLoadLane+3:
		off := c.offset()
		l := c.lane(16 >> (sub - simdLoadLane))
		x, ox := c.popReg()
		a, oa := c.popReg()
		d := c.dst(V128, x, ox, noReg, false)
		if d.r != x {
			c.movRR(d.r, x)
		}
		c.vloadLane(int(sub-simdLoadLane), d.r, a, off, l)
		c.free2(noReg, false, a, oa)
		c.done(d, V128, x, ox, noReg, false)
	case sub >= simdStoreLane && sub <= simdStoreLane+3:
		off := c.offset()
		l := c.lane(16 >> (sub - simdStoreLane))
		x, ox := c.popReg()
		a, oa := c.popReg()
		c.vstoreLane(int(sub-simdStoreLane), x, a, off, l)
		c.free2(x, ox, a, oa)
	case sub == 0x52: // v128.bitselect
		m, om := c.popReg()
		y, oy := c.popReg()
		x, ox := c.popReg()
		d := c.alloc(V128)
		c.vbitselect(d, x, y, m)
		c.free2(x, ox, y, oy)
		c.free2(m, om, noReg, false)
		c.pushReg(d, V128)
	case sub == 0x53 || sub == 0x63 || sub == 0x83 || sub == 0xa3 || sub == 0xc3: // any_true, all_true
		x, ox := c.popReg()
		cc, ok := c.vtest(sub, x)
		if !ok {
			unsupported()
			return
		}
		c.free2(x, ox, noReg, false)
		c.condition(cc)
	case sub == 0x64 || sub == 0x84 || sub == 0xa4 || sub == 0xc4: // bitmask
		x, ox := c.popReg()
		d := c.alloc(I32)
		if !c.vbitmask(sub, d, x) {
			unsupported()
		}
		c.free2(x, ox, noReg, false)
		c.pushReg(d, I32)
	case isVShift(sub):
		n, on := c.popReg()
		x, ox := c.popReg()
		d := c.dst(V128, x, ox, noReg, false)
		if !c.vshift(sub, d.r, x, n) {
			unsupported()
		}
		c.free2(n, on, noReg, false)
		c.done(d, V128, x, ox, noReg, false)
	case vUnary(sub):
		x, ox := c.popReg()
		d := c.dst(V128, x, ox, noReg, false)
		if !c.vun(sub, d.r, x) {
			unsupported()
		}
		c.done(d, V128, x, ox, noReg, false)
	default:
		y, oy := c.popReg()
		x, ox := c.popReg()
		d := c.dst(V128, x, ox, y, oy)
		if !c.vbin(sub, d.r, x, y) {
			unsupported()
		}
		c.done(d, V128, x, ox, y, oy)
	}
}

// free2 releases the registers that are the caller's.
func (c *compiler) free2(x reg, ox bool, y reg, oy bool) {
	if ox {
		c.release(x)
	}
	if oy && y != x {
		c.release(y)
	}
}

// isVShift says whether sub is a shift of lanes by a scalar.
func isVShift(sub uint32) bool {
	switch sub {
	case 0x6b, 0x6c, 0x6d, 0x8b, 0x8c, 0x8d, 0xab, 0xac, 0xad, 0xcb, 0xcc, 0xcd:
		return true
	}
	return false
}

// vUnary says whether sub takes one vector and gives one.
func vUnary(sub uint32) bool {
	switch {
	case sub == 0x4d: // v128.not
		return true
	case sub >= 0x5e && sub <= 0x62: // demote, promote, i8x16 abs, neg, popcnt
		return true
	case sub >= 0x67 && sub <= 0x6a, sub == 0x74, sub == 0x75, sub == 0x7a, sub == 0x94:
		return true // the rounding of floats
	case sub >= 0x7c && sub <= 0x81:
		return true // i16x8 and i32x4 extadd_pairwise, i16x8 abs and neg
	case sub >= 0x87 && sub <= 0x8a, sub >= 0xa0 && sub <= 0xa1:
		return true // the extends of i16x8, i32x4 abs and neg
	case sub >= 0xa7 && sub <= 0xaa, sub >= 0xc0 && sub <= 0xc1, sub >= 0xc7 && sub <= 0xca:
		return true // the extends of i32x4 and i64x2, i64x2 abs and neg
	case sub >= 0xe0 && sub <= 0xe3, sub >= 0xec && sub <= 0xef, sub >= 0xf8:
		return true // float abs, neg, sqrt and the conversions
	}
	return false
}
