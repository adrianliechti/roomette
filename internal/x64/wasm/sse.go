package wasm

import (
	w "github.com/adrianliechti/roomette/internal/wasm"
	"github.com/adrianliechti/roomette/internal/x64"
	x "golang.org/x/arch/x86/x86asm"
)

// SSE for the translator to WebAssembly: where the XMM and YMM registers
// are (struct kw_x64_regs, or locals in a VEX instruction's lanes), their
// operands of memory, the emitter of floating point with what MXCSR
// collects of it (w.Emitter), WebAssembly's SIMD by the size of lanes; and
// the moves, the bitwise operations and the comparisons and masks that
// string functions use.

// mxcsr translates LDMXCSR and STMXCSR, and their VEX forms: a value with
// a reserved bit set is the interpreter's to fault on.
func (t *xwtr) mxcsr() bool {
	op, a := t.inst.Op, t.inst.Args[0]
	c := &t.C
	m, isMem := a.(x.Mem)
	if !isMem || !t.address(m, true) {
		return false
	}
	if op == x.STMXCSR || op == x.VSTMXCSR {
		t.lookupSplit(4, w.Store, t.splits(m, 4))
		c.LocalGet(t.h)
		c.LocalGet(xlRegs)
		c.Mem(w.I32Load, 0, 2, xrMXCSR)
		c.Mem(w.I32Store, 0, 0, 0)
		return true
	}
	t.lookupSplit(4, w.Load, t.splits(m, 4))
	v := t.Tmp(w.I32)
	c.LocalGet(t.h)
	c.Mem(w.I32Load, 0, 0, 0)
	c.LocalTee(v)
	c.I32Const(16)
	c.Op(w.I32ShrU)
	t.bail()
	c.LocalGet(xlRegs)
	c.LocalGet(v)
	c.Mem(w.I32Store, 0, 2, xrMXCSR)
	return true
}

const (
	xrXCR0 = 288
	xrYMM  = 448
)

// ymmOff is where the frame has vector register n: its XMM and YMM
// registers are the lower parts of its ZMM register.
func ymmOff(n int) uint32 { return xrYMM + 64*uint32(n) }

// clearZMM zeros the upper half of ZMM register n, as an instruction of
// VEX does that writes the register, where the guest may have AVX-512:
// once in a block, until an instruction of EVEX writes the register, and
// of a loop, the first time round only where the half is zeros wherever
// it goes round (zclean).
func (t *xwtr) clearZMM(n int) {
	if x64.SupportedISA&x64.V4ISA == 0 {
		return
	}
	c := &t.C
	bit := uint32(1) << n
	if t.zclean&bit != 0 {
		return
	}
	// Of code that the instruction runs only at times, the half is not
	// zeros after it.
	top := c.Depth() == t.zdepth
	again := top && t.Loop && t.zloop&^t.zsince&bit != 0
	if again {
		if t.zagain == 0 {
			t.zagain = t.Local(w.I32) + 1
		}
		c.LocalGet(t.zagain - 1)
		c.Op(w.I32Eqz)
		c.If(w.Void)
	}
	for k := uint32(32); k < 64; k += 16 {
		c.LocalGet(xlRegs)
		c.V128Const([16]byte{})
		c.V128Store(0, ymmOff(n)+k)
	}
	if again {
		c.End()
	}
	if top {
		t.zclean |= bit
	}
}

// xmmOf says which XMM register a is.
func xmmOf(a x.Arg) (int, bool) {
	r, ok := a.(x.Reg)
	if !ok || r < x.X0 || r > x.X15 {
		return 0, false
	}
	return int(r - x.X0), true
}

// vmem looks up the memory of operand m, size bytes, for access, leaving
// the kernel's address in a local of its own that it returns. aligned
// leaves a misaligned address to the interpreter, which faults (#GP).
func (t *xwtr) vmem(m x.Mem, size int, access int, aligned bool) (uint32, bool) {
	c := &t.C
	if !t.address(m, true) {
		return 0, false
	}
	if aligned {
		c.LocalTee(t.va)
		c.Op(w.I32WrapI64)
		c.I32Const(int32(size - 1))
		c.Op(w.I32And)
		c.If(w.Void)
		t.exitHere()
		c.End()
		c.LocalGet(t.va)
	}
	t.lookupSplit(size, access, !aligned && t.splits(m, size))
	h := t.Tmp(w.I32)
	c.LocalGet(t.h)
	c.LocalSet(h)
	return h, true
}

// v128 prepares the 16 bytes of operand a, an XMM register or memory, to
// be pushed.
func (t *xwtr) v128(a x.Arg, aligned bool) (func(), bool) {
	c := &t.C
	if n, ok := xmmOf(a); ok {
		return func() { t.xget(n) }, true
	}
	m, ok := a.(x.Mem)
	if !ok {
		return nil, false
	}
	h, ok := t.vmem(m, 16, w.Load, aligned)
	if !ok {
		return nil, false
	}
	return func() { c.LocalGet(h); c.V128Load(0, 0) }, true
}

// putXMM stores the 16 bytes that v pushes to the low half of YMM n.
func (t *xwtr) putXMM(n int, v func()) {
	if t.lane != nil {
		v()
		t.C.LocalSet(t.lane[n])
		return
	}
	t.C.LocalGet(xlRegs)
	v()
	t.C.V128Store(0, ymmOff(n))
}

// sseLogic are the instructions of WebAssembly that are the bitwise
// operations and comparisons for equality of SSE.
var sseLogic = map[x.Op]uint32{
	x.PXOR: w.V128Xor, x.XORPD: w.V128Xor, x.XORPS: w.V128Xor,
	x.PAND: w.V128And, x.ANDPD: w.V128And, x.ANDPS: w.V128And,
	x.POR: w.V128Or, x.ORPD: w.V128Or, x.ORPS: w.V128Or,
	x.PCMPEQB: w.I8x16Eq, x.PCMPEQW: w.I16x8Eq, x.PCMPEQD: w.I32x4Eq,
}

// sse translates the SSE instructions that it takes.
func (t *xwtr) sseBasic() bool {
	c := &t.C
	i := &t.inst
	a, b := i.Args[0], i.Args[1]
	switch op := i.Op; op {
	case x.MOVNTDQA, x.LDDQU:
		d, isX := xmmOf(a)
		_, isMem := b.(x.Mem)
		if !isX || !isMem || !t.has(map[x.Op]uint64{x.MOVNTDQA: x64.IsaSSE41, x.LDDQU: x64.IsaSSE3}[op]) {
			return false
		}
		v, ok := t.v128(b, op == x.MOVNTDQA)
		if !ok {
			return false
		}
		t.putXMM(d, v)
		return true
	case x.MOVAPS, x.MOVAPD, x.MOVDQA, x.MOVNTDQ, x.MOVNTPS, x.MOVNTPD, x.MOVUPS, x.MOVUPD, x.MOVDQU:
		aligned := op != x.MOVUPS && op != x.MOVUPD && op != x.MOVDQU
		if d, isX := xmmOf(a); isX {
			v, ok := t.v128(b, aligned)
			if !ok {
				return false
			}
			t.putXMM(d, v)
			return true
		}
		m, isMem := a.(x.Mem)
		s, isX := xmmOf(b)
		if !isMem || !isX {
			return false
		}
		h, ok := t.vmem(m, 16, w.Store, aligned)
		if !ok {
			return false
		}
		c.LocalGet(h)
		c.LocalGet(xlRegs)
		c.V128Load(0, ymmOff(s))
		c.V128Store(0, 0)
		return true
	case x.MOVD, x.MOVQ, x.MOVSS, x.MOVSD_XMM:
		n := 8
		if op == x.MOVD || op == x.MOVSS {
			n = 4
		}
		// The value, n bytes, in t0.
		_, fromMem := b.(x.Mem)
		switch v := b.(type) {
		case x.Mem:
			h, ok := t.vmem(v, n, w.Load, false)
			if !ok {
				return false
			}
			c.LocalGet(h)
			c.Mem(xload(n), 0, 0, 0)
		case x.Reg:
			if s, isX := xmmOf(v); isX {
				c.LocalGet(xlRegs)
				c.Mem(xload(n), 0, 0, ymmOff(s))
			} else if t.readReg(v) {
				t.mask(n)
			} else {
				return false
			}
		default:
			return false
		}
		c.LocalSet(t.t0)
		switch v := a.(type) {
		case x.Reg:
			if d, isX := xmmOf(v); isX {
				if op == x.MOVD || op == x.MOVQ || fromMem {
					// The rest of the low 128 bits are zeros.
					c.LocalGet(xlRegs)
					c.LocalGet(t.t0)
					c.Mem(w.I64Store, 0, 3, ymmOff(d))
					c.LocalGet(xlRegs)
					c.I64Const(0)
					c.Mem(w.I64Store, 0, 3, ymmOff(d)+8)
				} else {
					c.LocalGet(xlRegs)
					c.LocalGet(t.t0)
					c.Mem(xstore(n), 0, 0, ymmOff(d))
				}
				return true
			}
			return t.writeReg(v, func() { c.LocalGet(t.t0) })
		case x.Mem:
			h, ok := t.vmem(v, n, w.Store, false)
			if !ok {
				return false
			}
			c.LocalGet(h)
			c.LocalGet(t.t0)
			c.Mem(xstore(n), 0, 0, 0)
			return true
		}
		return false
	case x.PXOR, x.XORPD, x.XORPS, x.PAND, x.ANDPD, x.ANDPS, x.POR, x.ORPD, x.ORPS, x.PANDN, x.ANDNPD, x.ANDNPS,
		x.PCMPEQB, x.PCMPEQW, x.PCMPEQD, x.PSHUFB:
		d, isX := xmmOf(a)
		if !isX || op == x.PSHUFB && !t.has(x64.IsaSSSE3) {
			return false
		}
		s, ok := t.v128(b, true)
		if !ok {
			return false
		}
		t.putXMM(d, func() {
			dst := func() { t.xget(d) }
			switch op {
			case x.PANDN, x.ANDNPD, x.ANDNPS: // ^d & s
				s()
				dst()
				c.SIMD(w.V128AndNot)
			case x.PSHUFB: // d's bytes that s names, or zero where s's top bit is set
				dst()
				s()
				var m [16]byte
				for k := range m {
					m[k] = 0x8f
				}
				c.V128Const(m)
				c.SIMD(w.V128And)
				c.SIMD(w.I8x16Swizzle)
			default:
				dst()
				s()
				c.SIMD(sseLogic[op])
			}
		})
		return true
	case x.UCOMISD, x.COMISD, x.UCOMISS, x.COMISS:
		return t.comis(op, a, b)
	case x.MOVMSKPS, x.MOVMSKPD:
		r, isReg := a.(x.Reg)
		s, isX := xmmOf(b)
		if !isReg || !isX {
			return false
		}
		return t.writeReg(r, func() {
			c.LocalGet(xlRegs)
			c.V128Load(0, ymmOff(s))
			if op == x.MOVMSKPS {
				c.SIMD(0xa4) // i32x4.bitmask
			} else {
				c.SIMD(0xc4) // i64x2.bitmask
			}
			c.Op(w.I64ExtendI32U)
		})
	case x.PMOVMSKB:
		r, isReg := a.(x.Reg)
		s, isX := xmmOf(b)
		if !isReg || !isX {
			return false
		}
		return t.writeReg(r, func() {
			t.xget(s)
			c.SIMD(w.I8x16Bitmask)
			c.Op(w.I64ExtendI32U)
		})
	}
	return false
}

const xrMXCSR = 284

// xget pushes XMM n.
func (t *xwtr) xget(n int) {
	if t.lane != nil {
		t.C.LocalGet(t.lane[n])
		return
	}
	t.C.LocalGet(xlRegs)
	t.C.V128Load(0, ymmOff(n))
}

func fpKind(n int) w.K { return w.K{Dbl: n == 8} }

// xfloat pushes element e of format k of XMM n.
func (t *xwtr) xfloat(k w.K, n, e int) {
	c := &t.C
	if t.lane != nil {
		c.LocalGet(t.lane[n])
		if k.Dbl {
			c.SIMDLane(w.F64x2Extract, byte(e))
		} else {
			c.SIMDLane(w.F32x4Extract, byte(e))
		}
		return
	}
	c.LocalGet(xlRegs)
	if k.Dbl {
		c.Mem(w.F64Load, 0, 0, ymmOff(n)+8*uint32(e))
	} else {
		c.Mem(w.F32Load, 0, 0, ymmOff(n)+4*uint32(e))
	}
}

// xsetFloat writes local l, of format k, to element e of XMM n.
func (t *xwtr) xsetFloat(k w.K, n, e int, l uint32) {
	c := &t.C
	if t.lane != nil {
		c.LocalGet(t.lane[n])
		c.LocalGet(l)
		if k.Dbl {
			c.SIMDLane(w.F64x2Replace, byte(e))
		} else {
			c.SIMDLane(w.F32x4Replace, byte(e))
		}
		c.LocalSet(t.lane[n])
		return
	}
	c.LocalGet(xlRegs)
	c.LocalGet(l)
	if k.Dbl {
		c.Mem(w.F64Store, 0, 0, ymmOff(n)+8*uint32(e))
	} else {
		c.Mem(w.F32Store, 0, 0, ymmOff(n)+4*uint32(e))
	}
}

// has says whether the guest has the feature: in a VEX instruction's lanes
// it has all of them, as the interpreter runs those.
func (t *xwtr) has(feature uint64) bool {
	return t.lane != nil || t.cpu != nil && t.cpu.ISA()&feature != 0
}

// precision pops an i32 that is 0 or 1 and adds it to MXCSR as PE.
func (t *xwtr) precision() {
	c := &t.C
	v := t.Tmp(w.I32)
	c.LocalSet(v)
	c.LocalGet(xlRegs)
	c.LocalGet(xlRegs)
	c.Mem(w.I32Load, 0, 2, xrMXCSR)
	c.LocalGet(v)
	c.I32Const(5)
	c.Op(w.I32Shl, w.I32Or)
	c.Mem(w.I32Store, 0, 2, xrMXCSR)
}

// sticky pushes an i32 of whether MXCSR has Precision (PE) raised.
func (t *xwtr) sticky() {
	c := &t.C
	c.LocalGet(xlRegs)
	c.Mem(w.I32Load, 0, 2, xrMXCSR)
	c.I32Const(1 << 5)
	c.Op(w.I32And)
}

// fp is the emitter of floating point. It leaves the block for the
// interpreter unless MXCSR masks every exception and rounds to nearest,
// without FTZ or DAZ.
func (t *xwtr) fp() *w.Emitter {
	c := &t.C
	c.LocalGet(xlRegs)
	c.Mem(w.I32Load, 0, 2, xrMXCSR)
	c.I32Const(0xffc0)
	c.Op(w.I32And)
	c.I32Const(0x1f80)
	c.Op(w.I32Ne)
	t.bail()
	return t.em
}

// fsrc is how an instruction's source of floating point is read: element
// e of format k, of a register or of memory (aligned if packed).
func (t *xwtr) fsrc(k w.K, b x.Arg, size int, aligned bool) (func(e int), bool) {
	c := &t.C
	if s, isX := xmmOf(b); isX {
		return func(e int) { t.xfloat(k, s, e) }, true
	}
	m, isMem := b.(x.Mem)
	if !isMem {
		return nil, false
	}
	h, ok := t.vmem(m, size, w.Load, aligned)
	if !ok {
		return nil, false
	}
	return func(e int) {
		c.LocalGet(h)
		if k.Dbl {
			c.Mem(w.F64Load, 0, 0, 8*uint32(e))
		} else {
			c.Mem(w.F32Load, 0, 0, 4*uint32(e))
		}
	}, true
}

// local is a new local of the format, set to what push pushes.
func (t *xwtr) flocal(k w.K, push func()) uint32 {
	l := t.Tmp(k.Ty())
	push()
	t.C.LocalSet(l)
	return l
}

// xsetBits writes the low size bytes of the i64 in local l to element e
// of XMM n.
func (t *xwtr) xsetBits(n, e, size int, l uint32) {
	c := &t.C
	if t.lane != nil {
		c.LocalGet(t.lane[n])
		c.LocalGet(l)
		if size == 8 {
			c.SIMDLane(w.I64x2Replace, byte(e))
		} else {
			c.Op(w.I32WrapI64)
			c.SIMDLane(w.I32x4Replace, byte(e))
		}
		c.LocalSet(t.lane[n])
		return
	}
	c.LocalGet(xlRegs)
	c.LocalGet(l)
	c.Mem(xstore(size), 0, 0, ymmOff(n)+uint32(e*size))
}

func boolU32(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// splatBytes is the vector of the element v of eb bits.
func splatBytes(v uint64, eb uint32) (b [16]byte) {
	for k := 0; k < 16; k += int(eb / 8) {
		for j := range int(eb / 8) {
			b[k+j] = byte(v >> (8 * j))
		}
	}
	return b
}
