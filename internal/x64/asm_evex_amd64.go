package x64

import (
	"encoding/binary"
	"math"
)

// What translated code computes AVX-512 with on a host without it
// (translate_evex_amd64.go): AVX2, BMI2, and constants that the engine
// keeps beside its stubs (zmmConsts).

// The implied prefixes of VEX.
const ppNone, pp66, ppF3, ppF2 = 0, 1, 2, 3

// vx emits an instruction of AVX or AVX2 of map m (1 for 0f, 2 for 0f 38,
// 3 for 0f 3a), implied prefix pp and length l: 0 for 128 bits, 1 for 256.
func (a *asm) vx(m, pp, l byte, w bool, vvvv, reg uint8, rm opnd, op byte) {
	a.vexIns(m, l<<2|pp, w, vvvv, reg, rm, op)
}

// VMOVDQU to and from memory, and VMOVDQA of registers.
func (a *asm) vload(l byte, r uint8, m opnd)  { a.vx(1, ppF3, l, false, 0, r, m, 0x6f) }
func (a *asm) vstore(l byte, m opnd, r uint8) { a.vx(1, ppF3, l, false, 0, r, m, 0x7f) }
func (a *asm) vcopy(l byte, dst, src uint8) {
	if dst != src {
		a.vx(1, pp66, l, false, 0, dst, xr(src), 0x6f)
	}
}

// The logic of integers, of 66 0f: VPAND, VPANDN (the first source
// inverted), VPOR and VPXOR.
const vAnd, vAndn, vOr, vXor = 0xdb, 0xdf, 0xeb, 0xef

func (a *asm) vlogic(op, l byte, dst, s1 uint8, s2 opnd) { a.vx(1, pp66, l, false, s1, dst, s2, op) }

// vzero clears all of a YMM register, vones sets all of it.
func (a *asm) vzero(r uint8) { a.vlogic(vXor, 0, r, r, xr(r)) }
func (a *asm) vones(r uint8) { a.vx(1, pp66, 1, false, r, r, xr(r), 0x76) }

// vblend is VPBLENDVB: dst has s1 where the byte of mask has its top bit
// set, else s0.
func (a *asm) vblend(l byte, dst, s0 uint8, s1 opnd, mask uint8) {
	a.vx(3, pp66, l, false, s0, dst, s1, 0x4c)
	a.raw(mask << 4)
}

// vextract128 and vinsert128 move the high lane of a YMM register.
func (a *asm) vextract128(dst opnd, src uint8, lane byte) {
	a.vx(3, pp66, 1, false, 0, src, dst, 0x39)
	a.raw(lane)
}
func (a *asm) vinsert128(dst, s1 uint8, s2 opnd, lane byte) {
	a.vx(3, pp66, 1, false, s1, dst, s2, 0x38)
	a.raw(lane)
}

// Moves between general and vector registers, and the masks of the top bits
// of a vector's elements in a general register, which these leave clear above
// them: VPMOVMSKB, VMOVMSKPS and VMOVMSKPD.
func (a *asm) vmovd(w bool, v, g uint8)               { a.vx(1, pp66, 0, w, 0, v, xr(g), 0x6e) }
func (a *asm) movmskb(l byte, g, v uint8)             { a.vx(1, pp66, l, false, 0, g, xr(v), 0xd7) }
func (a *asm) movmsk(pp, l byte, g, v uint8)          { a.vx(1, pp, l, false, 0, g, xr(v), 0x50) }
func (a *asm) vbroadcast(op, l byte, v uint8, m opnd) { a.vx(2, pp66, l, false, 0, v, m, op) }

// The broadcasts of AVX2 by the bytes of their element.
var broadcastOp = [9]byte{1: 0x78, 2: 0x79, 4: 0x58, 8: 0x59}

// General registers, without a flag changed.

// pext and pdep take the bits of src that mask selects to the bottom of dst,
// and back.
func (a *asm) pext(w bool, dst, src uint8, mask opnd) { a.vx(2, ppF3, 0, w, src, dst, mask, 0xf5) }
func (a *asm) pdep(w bool, dst, src uint8, mask opnd) { a.vx(2, ppF2, 0, w, src, dst, mask, 0xf5) }
func (a *asm) not(w bool, r uint8)                    { a.ins(0, w, 2, xr(r), 0xf7) }
func (a *asm) movzx8(dst uint8, src opnd)             { a.ins(0, false, dst, src, 0x0f, 0xb6) }
func (a *asm) movByte(m opnd, v byte)                 { a.ins(0, false, 0, m, 0xc6); a.raw(v) }

// rorx32 is rorx of 32 bits.
func (a *asm) rorx32(dst, src, n uint8) {
	b1 := byte(0xe3)
	if dst >= 8 {
		b1 &^= 0x80
	}
	if src >= 8 {
		b1 &^= 0x20
	}
	a.raw(0xc4, b1, 0x7b, 0xf0, 0xc0|dst&7<<3|src&7, n)
}

// And these do: POPCNT, ADCX (only the carry), ANDN.
func (a *asm) popcnt(w bool, dst, src uint8)  { a.ins(0xf3, w, dst, xr(src), 0x0f, 0xb8) }
func (a *asm) adcx(w bool, dst, src uint8)    { a.ins(0x66, w, dst, xr(src), 0x0f, 0x38, 0xf6) }
func (a *asm) andn(w bool, dst, s1, s2 uint8) { a.vx(2, ppNone, 0, w, s1, dst, xr(s2), 0xf2) }

// Where zmmConsts has its constants.
const (
	cBits4 = 0   // doublewords 1<<i, for i from 0 to 15
	cBits8 = 64  // quadwords 1<<i, for i from 0 to 7
	cBits2 = 128 // words 1<<i, for i from 0 to 15
	cBits1 = 160 // bytes 1<<(i%8)
	cShuf1 = 192 // bytes i/8, for VPSHUFB
	cOne4  = 224 // the doubleword 1, then zeros
	cOne8  = 256 // the quadword 1, then zeros
	cAlign = 288 // eight times doublewords (i+s)%8 for the shifts s of VALIGND
	cSign8 = 544 // quadwords with the top bit set
	cWords = 576 // the doubleword 0x00ff00ff, for PEXT
	cPair  = 608 // doublewords 0 and 1, four times
	cF1    = 640 // floats 1.0
	cD1    = 672 // doubles 1.0
	cLow16 = 704 // doublewords 0xffff
	cLow8  = 736 // words 0xff
	cLow32 = 768 // quadwords 0xffffffff
	cQ67   = 800 // doubles 3<<67, 3<<67 + 1<<52, 1<<52, 1<<84 and 1<<84 + 1<<52, for VCVTQQ2PD
	cF16   = 960 // floats 65536.0
	cLow4  = 992 // doublewords 0xff
	// For VPSHUFB, of quadwords of the first or second half of a vector,
	// their low byte, then their low word: those of each lane of 128 bits
	// after those of the lanes before it, in the lane.
	cNarrowQ = 1024
	cLZ      = 1152 // doublewords 158, then 32, then 0xff000000, for VPLZCNTD
	cEnd     = 1248
)

// zmmConsts is the constants of translated code on a host without AVX-512.
func zmmConsts() []byte {
	b := make([]byte, cEnd)
	le := binary.LittleEndian
	for i := range 16 {
		le.PutUint32(b[cBits4+4*i:], 1<<i)
		le.PutUint16(b[cBits2+2*i:], 1<<i)
	}
	for i := range 8 {
		le.PutUint64(b[cBits8+8*i:], 1<<i)
	}
	for i := range 32 {
		b[cBits1+i] = 1 << (i % 8)
		b[cShuf1+i] = byte(i / 8)
	}
	b[cOne4], b[cOne8] = 1, 1
	for s := range 8 {
		for i := range 8 {
			le.PutUint32(b[cAlign+32*s+4*i:], uint32((i+s)%8))
		}
	}
	for i := range 4 {
		le.PutUint64(b[cSign8+8*i:], 1<<63)
	}
	le.PutUint32(b[cWords:], 0x00ff00ff)
	for i := range 8 {
		le.PutUint32(b[cPair+4*i:], uint32(i&1))
		le.PutUint32(b[cF1+4*i:], math.Float32bits(1))
		le.PutUint32(b[cLow16+4*i:], 0xffff)
		le.PutUint32(b[cF16+4*i:], math.Float32bits(65536))
		le.PutUint32(b[cLZ+4*i:], 158)
		le.PutUint32(b[cLZ+32+4*i:], 32)
		le.PutUint32(b[cLZ+64+4*i:], 0xff000000)
		le.PutUint32(b[cLow4+4*i:], 0xff)
	}
	for i := range 16 {
		le.PutUint16(b[cLow8+2*i:], 0xff)
	}
	for i := range 4 {
		le.PutUint64(b[cD1+8*i:], math.Float64bits(1))
		le.PutUint64(b[cLow32+8*i:], 0xffffffff)
		for k, v := range []float64{0x1.8p68, 0x1.8p68 + 0x1p52, 0x1p52, 0x1p84, 0x1p84 + 0x1p52} {
			le.PutUint64(b[cQ67+32*k+8*i:], math.Float64bits(v))
		}
	}
	for k := range 4 {
		to, h := k/2+1, k%2
		c := b[cNarrowQ+32*k : cNarrowQ+32*k+32]
		for j := range c {
			c[j] = 0x80
		}
		for jl := range 2 {
			for q := range 2 {
				for n := range to {
					c[16*jl+(2*(2*h+jl)+q)*to+n] = byte(8*q + n)
				}
			}
		}
	}
	return b
}
