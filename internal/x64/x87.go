package x64

import (
	"math"
	"math/big"

	x "golang.org/x/arch/x86/x86asm"
)

// The explicit integer bit and 15-bit exponent are retained across stack
// moves and tbyte loads/stores, including values outside binary64's range.
type extended struct {
	significand uint64
	exponent    uint16
}

func unpack80(b []byte) extended  { return extended{le.Uint64(b), le.Uint16(b[8:])} }
func (e extended) store(b []byte) { le.PutUint64(b, e.significand); le.PutUint16(b[8:], e.exponent) }
func (e extended) nan() bool      { return e.exponent&0x7fff == 0x7fff && e.significand != 1<<63 }
func (e extended) negative() bool { return e.exponent>>15 != 0 }

func (e extended) number() *big.Float {
	z := new(big.Float).SetPrec(64)
	if e.exponent&0x7fff == 0x7fff {
		return z.SetInf(e.negative())
	}
	z.SetUint64(e.significand)
	z.SetMantExp(z, max(1, int(e.exponent&0x7fff))-16383-63)
	if e.negative() {
		z.Neg(z)
	}
	return z
}

func fromNumber(z *big.Float) extended {
	var e extended
	if z.Signbit() {
		e.exponent = 0x8000
	}
	if z.IsInf() {
		e.significand = 1 << 63
		e.exponent |= 0x7fff
		return e
	}
	if z.Sign() == 0 {
		return e
	}
	m := new(big.Float).SetPrec(64).Abs(z)
	exp := m.MantExp(m) + 16382
	if exp >= 0x7fff {
		e.exponent |= 0x7fff
		e.significand = 1 << 63
		return e
	}
	shift := 64
	if exp <= 0 {
		shift += exp - 1
	} else {
		e.exponent |= uint16(exp)
	}
	m.SetMantExp(m, shift)
	e.significand, _ = m.Uint64()
	return e
}

func fromFloat(v float64) extended {
	if math.IsNaN(v) {
		return extended{0xc000000000000000, 0x7fff}
	}
	return fromNumber(new(big.Float).SetFloat64(v))
}

func (e extended) float64() float64 {
	if e.nan() {
		return math.NaN()
	}
	v, _ := e.number().Float64()
	return v
}

func (c *CPU) st(i int) int { return (int(c.r.fpuSW>>11) + i) & 7 }
func (c *CPU) setTop(i int) { c.r.fpuSW = c.r.fpuSW&^0x3800 | uint16(i&7)<<11 }
func (c *CPU) setST(i int, e extended) {
	p := c.st(i)
	e.store(c.r.st[p][:])
	tag := uint16(0)
	if e.exponent&0x7fff == 0 && e.significand == 0 {
		tag = 1
	} else if e.exponent&0x7fff == 0x7fff || e.significand>>63 == 0 {
		tag = 2
	}
	c.r.fpuTW = c.r.fpuTW&^(3<<(2*p)) | tag<<(2*p)
}
func (c *CPU) popST() { p := c.st(0); c.r.fpuTW |= 3 << (2 * p); c.setTop(p + 1) }

// x87bytes is the size of the instruction's memory operand. x86asm has none
// for the 80-bit forms of FLD and FSTP, which are DB /5 and DB /7.
func (c *CPU) x87bytes() int {
	n := c.inst.MemBytes
	if n == 0 && c.inst.Opcode>>24 == 0xdb {
		if reg := c.inst.Opcode >> 19 & 7; reg == 5 || reg == 7 {
			return 10
		}
	}
	return n
}

func (c *CPU) x87arg(a x.Arg, integer bool) extended {
	switch t := a.(type) {
	case x.Reg:
		return unpack80(c.r.st[c.st(int(t-x.F0))][:])
	case x.Mem:
		n := c.x87bytes()
		var b [10]byte
		if n > len(b) || !c.transfer(c.address(t, true), b[:n], false) {
			return extended{}
		}
		if integer {
			return fromNumber(new(big.Float).SetInt64(signed(lane(b[:], n), n)))
		}
		if n == 10 {
			return unpack80(b[:])
		}
		return fromFloat(floating(b[:], n))
	}
	return unpack80(c.r.st[c.st(0)][:])
}

func (c *CPU) x87() bool {
	op := c.inst.Op
	a, b := c.inst.Args[0], c.inst.Args[1]
	var value extended
	switch op {
	case x.FNSTENV, x.FLDENV, x.FNSAVE, x.FRSTOR:
		c.x87env(op, a.(x.Mem))
		return true
	case x.FNSTCW:
		c.write(a, 2, uint64(c.r.fpuCW))
		return true
	case x.FLDCW:
		v := c.read(a, 2)
		if c.event == running {
			c.r.fpuCW = uint16(v)
		}
		return true
	case x.FNSTSW:
		c.write(a, 2, uint64(c.r.fpuSW))
		return true
	case x.FWAIT:
		return true
	case x.FNINIT:
		c.r.fpuCW, c.r.fpuSW, c.r.fpuTW = 0x37f, 0, 0xffff
		return true
	case x.FNCLEX:
		c.r.fpuSW &^= 0x80ff
		return true
	case x.FLD, x.FILD:
		value = c.x87arg(a, op == x.FILD)
	case x.FLDZ, x.FLD1, x.FLDPI, x.FLDLN2, x.FLDL2E, x.FLDL2T, x.FLDLG2:
		switch op {
		case x.FLD1:
			value = extended{1 << 63, 0x3fff}
		case x.FLDPI:
			value = extended{0xc90fdaa22168c235, 0x4000}
		case x.FLDLN2:
			value = extended{0xb17217f7d1cf79ac, 0x3ffe}
		case x.FLDL2E:
			value = extended{0xb8aa3b295c17f0bc, 0x3fff}
		case x.FLDL2T:
			value = extended{0xd49a784bcd1b8afe, 0x4000}
		case x.FLDLG2:
			value = extended{0x9a209a84fbcff799, 0x3ffd}
		}
	case x.FPREM, x.FPREM1:
		left, right := c.x87arg(x.F0, false), c.x87arg(x.F1, false)
		result := extended{0xc000000000000000, 0xffff}
		var quotient big.Int
		if !left.nan() && !right.nan() {
			l, r := left.number(), right.number()
			if r.IsInf() && !l.IsInf() {
				result = left
			} else if !l.IsInf() && !r.IsInf() && r.Sign() != 0 {
				la, _ := l.Rat(nil)
				ra, _ := r.Rat(nil)
				q := new(big.Rat).Quo(la, ra)
				var rem big.Int
				quotient.QuoRem(q.Num(), q.Denom(), &rem)
				if op == x.FPREM1 {
					rem.Abs(&rem)
					rem.Lsh(&rem, 1)
					cmp := rem.Cmp(q.Denom())
					if cmp > 0 || cmp == 0 && quotient.Bit(0) == 1 {
						quotient.Add(&quotient, big.NewInt(int64(q.Sign())))
					}
				}
				v := new(big.Rat).Mul(ra, new(big.Rat).SetInt(&quotient))
				result = fromNumber(new(big.Float).SetPrec(64).SetRat(v.Sub(la, v)))
				if result.significand == 0 {
					result.exponent = left.exponent & 0x8000
				}
			}
		}
		c.setST(0, result)
		q := quotient.Uint64()
		c.r.fpuSW = c.r.fpuSW&^0x4700 | uint16((q&4)<<6|(q&2)<<13|(q&1)<<9)
		return true
	case x.FIST, x.FISTP:
		return c.fist(c.r.fpuCW>>10, op == x.FISTP)
	case x.FRNDINT:
		return c.frndint()
	case x.FSQRT:
		value = c.x87arg(nil, false)
		switch {
		case value.nan(), value.exponent&0x7fff == 0 && value.significand == 0:
		case value.negative():
			// The default NaN, and an invalid operation.
			value = extended{0xc000000000000000, 0xffff}
			c.r.fpuSW |= 1
		case value.exponent&0x7fff != 0x7fff:
			value = fromNumber(new(big.Float).SetPrec(64).Sqrt(value.number()))
		}
		c.setST(0, value)
		return true
	case x.FABS, x.FCHS:
		value = c.x87arg(nil, false)
		if op == x.FABS {
			value.exponent &= 0x7fff
		} else {
			value.exponent ^= 0x8000
		}
		c.setST(0, value)
		return true
	case x.FST, x.FSTP:
		value = c.x87arg(nil, false)
		switch dest := a.(type) {
		case x.Reg:
			c.setST(int(dest-x.F0), value)
		case x.Mem:
			var out [10]byte
			n := c.x87bytes()
			if n == 10 {
				value.store(out[:])
			} else {
				setFloat(out[:], n, value.float64())
			}
			if !c.transfer(c.address(dest, true), out[:n], true) {
				return true
			}
		default:
			return false
		}
		if op == x.FSTP {
			c.popST()
		}
		return true
	case x.FXCH:
		idx := 1
		if r, ok := a.(x.Reg); ok {
			idx = int(r - x.F0)
		}
		l, r := c.x87arg(nil, false), c.x87arg(x.F0+x.Reg(idx), false)
		c.setST(0, r)
		c.setST(idx, l)
		return true
	case x.FCOM, x.FCOMP, x.FCOMPP, x.FCOMI, x.FCOMIP, x.FUCOM, x.FUCOMP, x.FUCOMPP, x.FUCOMI, x.FUCOMIP, x.FTST,
		x.FICOM, x.FICOMP:
		left := c.x87arg(nil, false)
		arg := b
		if arg == nil {
			arg = a
		}
		if arg == nil {
			arg = x.F1
		}
		right := c.x87arg(arg, op == x.FICOM || op == x.FICOMP)
		if op == x.FTST {
			right = extended{}
		}
		if c.event != running {
			return true
		}
		var less, equal, unordered bool
		if left.nan() || right.nan() {
			less, equal, unordered = true, true, true
		} else {
			cmp := left.number().Cmp(right.number())
			less, equal = cmp < 0, cmp == 0
		}
		if op == x.FCOMI || op == x.FCOMIP || op == x.FUCOMI || op == x.FUCOMIP {
			c.r.flags = c.r.flags&^ArithmeticFlags | flag(less, CF) | flag(equal, ZF) | flag(unordered, PF)
		} else {
			c.r.fpuSW = c.r.fpuSW&^0x4500 | uint16(flag(less, 1<<8)|flag(equal, 1<<14)|flag(unordered, 1<<10))
		}
		switch op {
		case x.FCOMP, x.FCOMIP, x.FUCOMP, x.FUCOMIP, x.FICOMP:
			c.popST()
		case x.FCOMPP, x.FUCOMPP:
			c.popST()
			c.popST()
		}
		return true
	case x.FADD, x.FADDP, x.FSUB, x.FSUBP, x.FSUBR, x.FSUBRP, x.FMUL, x.FMULP, x.FDIV, x.FDIVP, x.FDIVR, x.FDIVRP,
		x.FIADD, x.FISUB, x.FISUBR, x.FIMUL, x.FIDIV, x.FIDIVR:
		// The FI forms take a 16- or 32-bit integer from memory, and are
		// the operation of the same name on ST(0) otherwise.
		integer := true
		switch op {
		case x.FIADD:
			op = x.FADD
		case x.FISUB:
			op = x.FSUB
		case x.FISUBR:
			op = x.FSUBR
		case x.FIMUL:
			op = x.FMUL
		case x.FIDIV:
			op = x.FDIV
		case x.FIDIVR:
			op = x.FDIVR
		default:
			integer = false
		}
		dst, src := x.F0, a
		if d, ok := a.(x.Reg); ok && b != nil {
			dst, src = d, b
		}
		l, r := c.x87arg(dst, false), c.x87arg(src, integer)
		if c.event != running {
			return true
		}
		if op == x.FSUBR || op == x.FSUBRP || op == x.FDIVR || op == x.FDIVRP {
			l, r = r, l
		}
		result := extended{0xc000000000000000, 0xffff}
		if !l.nan() && !r.nan() {
			z := new(big.Float).SetPrec(64)
			switch (c.r.fpuCW >> 8) & 3 {
			case 0:
				z.SetPrec(24)
			case 2:
				z.SetPrec(53)
			}
			switch (c.r.fpuCW >> 10) & 3 {
			case 1:
				z.SetMode(big.ToNegativeInf)
			case 2:
				z.SetMode(big.ToPositiveInf)
			case 3:
				z.SetMode(big.ToZero)
			}
			lv, rv := l.number(), r.number()
			switch op {
			case x.FADD, x.FADDP:
				if !lv.IsInf() || !rv.IsInf() || lv.Sign() == rv.Sign() {
					result = fromNumber(z.Add(lv, rv))
				}
			case x.FSUB, x.FSUBP, x.FSUBR, x.FSUBRP:
				if !lv.IsInf() || !rv.IsInf() || lv.Sign() != rv.Sign() {
					result = fromNumber(z.Sub(lv, rv))
				}
			case x.FMUL, x.FMULP:
				if !(lv.IsInf() && rv.Sign() == 0 || rv.IsInf() && lv.Sign() == 0) {
					result = fromNumber(z.Mul(lv, rv))
				}
			default:
				if !(lv.Sign() == 0 && rv.Sign() == 0 || lv.IsInf() && rv.IsInf()) {
					result = fromNumber(z.Quo(lv, rv))
				}
			}
		}
		c.setST(int(dst-x.F0), result)
		switch op {
		case x.FADDP, x.FSUBP, x.FSUBRP, x.FMULP, x.FDIVP, x.FDIVRP:
			c.popST()
		}
		return true
	default:
		return false
	}
	if c.event == running {
		c.setTop(c.st(-1))
		c.setST(0, value)
	}
	return true
}

// The legacy x87 environment is still used by libc's floating-point helpers
// in 64-bit processes. FXSAVE has a different layout and compressed tags.
func (c *CPU) x87env(op x.Op, m x.Mem) {
	r := c.r
	short := c.inst.DataSize == 16
	n, stride := 28, 4
	if short {
		n, stride = 14, 2
	}
	full := op == x.FNSAVE || op == x.FRSTOR
	size := n
	if full {
		size += 80
	}
	var buf [108]byte
	addr := c.address(m, true)
	if op == x.FNSTENV || op == x.FNSAVE {
		for j := range buf[:n] {
			buf[j] = 0xff
		}
		le.PutUint16(buf[:], r.fpuCW)
		le.PutUint16(buf[stride:], r.fpuSW)
		le.PutUint16(buf[2*stride:], r.fpuTW)
		if short {
			le.PutUint16(buf[6:], uint16(r.fpuIP))
			le.PutUint16(buf[8:], 0)
			le.PutUint16(buf[10:], uint16(r.fpuDP))
			le.PutUint16(buf[12:], 0)
		} else {
			le.PutUint32(buf[12:], uint32(r.fpuIP))
			le.PutUint16(buf[16:], 0)
			le.PutUint16(buf[18:], r.fpuOp&0x7ff)
			le.PutUint32(buf[20:], uint32(r.fpuDP))
			le.PutUint16(buf[24:], 0)
		}
		if full {
			for j := range 8 {
				copy(buf[n+10*j:], r.st[c.st(j)][:10])
			}
		}
		if c.transfer(addr, buf[:size], true) {
			if full {
				r.fpuCW, r.fpuSW, r.fpuTW = 0x37f, 0, 0xffff
				r.fpuIP, r.fpuDP, r.fpuOp = 0, 0, 0
			} else {
				r.fpuCW |= 0x3f
				r.fpuSW &^= 0x8080
			}
		}
		return
	}
	if !c.transfer(addr, buf[:size], false) {
		return
	}
	r.fpuCW, r.fpuSW, r.fpuTW = le.Uint16(buf[:]), le.Uint16(buf[stride:]), le.Uint16(buf[2*stride:])
	if short {
		r.fpuIP, r.fpuDP = uint64(le.Uint16(buf[6:])), uint64(le.Uint16(buf[10:]))
		r.fpuOp = 0
	} else {
		r.fpuIP, r.fpuDP, r.fpuOp = uint64(le.Uint32(buf[12:])), uint64(le.Uint32(buf[20:])), le.Uint16(buf[18:])&0x7ff
	}
	r.fpuSW &^= 0x8080
	if r.fpuSW&^r.fpuCW&0x3f != 0 {
		r.fpuSW |= 0x8080
	}
	if full {
		for j := range 8 {
			copy(r.st[c.st(j)][:10], buf[n+10*j:n+10*j+10])
		}
	}
}
