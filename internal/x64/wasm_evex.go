package x64

import (
	x "golang.org/x/arch/x86/x86asm"
)

// What the translator to WebAssembly (internal/x64/wasm) reads of the
// instructions of AVX-512 that the decoder made: their forms, which say
// how the opmask selects elements and how memory is read and written, and
// whether the guest CPU offers them.

// An EVEXForm is what an EVEX instruction's form says of its opmask and
// its memory operand.
type EVEXForm struct {
	Mask     int // the opmask register, 0 for none
	VL       int // the vector length in bytes
	Elem     int // the bytes of an element that the opmask selects, 0 if it selects none
	Elements int // how many elements the opmask selects among
	// MemBytes is the bytes of a memory operand: all of the vector where
	// EVEX.b broadcasts one element (evexMemBytes).
	MemBytes int
	// Whole: memory is read or written whole, whatever the opmask
	// selects. Repeat: memory is less than the vector, repeated in it.
	// Aligned: memory must be aligned to its size. Scalar: the opmask
	// selects element 0 alone. NoZero: EVEX.z is no instruction, as of a
	// comparison into an opmask register.
	Whole, Repeat, Aligned, Scalar, NoZero bool
}

// EVEXFormOf is the form of the EVEX instruction i.
func EVEXFormOf(i *x.Inst) EVEXForm {
	f := evexOf(i)
	e := EVEXForm{Mask: evexMask(i), VL: evexVL(i), Elem: int(f.elem), Elements: 1, MemBytes: evexMemBytes(i),
		Whole: f.flags&efWhole != 0, Repeat: f.flags&efRepeat != 0, Aligned: f.flags&efAligned != 0,
		Scalar: f.flags&efScalar != 0, NoZero: f.flags&efNoZero != 0}
	if f.elem != 0 && f.flags&efScalar == 0 {
		k := f.args[0]
		if k&15 == eX {
			k = f.args[1]
		}
		e.Elements = evexSize(k&0xf0, e.VL, false) / int(f.elem)
	}
	return e
}

// EVEXOffered reports whether the guest CPU offers the EVEX instruction i:
// its extension of AVX-512 and, below 512 bits, AVX512VL. That XCR0
// enables the state of AVX-512 is the translated code's to check.
func (c *CPU) EVEXOffered(i *x.Inst) bool {
	f := evexOf(i)
	need := isaAVX512F | [...]uint64{evexDQ: isaAVX512DQ, evexBW: isaAVX512BW, evexCD: isaAVX512CD}[f.feat]
	if f.vl&4 != 0 && evexVL(i) < 64 {
		need |= isaAVX512VL
	}
	return c.isa&need == need
}

// IsOpmask reports whether i is a VEX instruction of the opmask registers
// (KMOV, KAND and the rest), which the guest may run if VEXEnabled says
// so and XCR0 enables the state of AVX-512.
func IsOpmask(i *x.Inst) bool { return IsVEX(i) && vexFeature(i) >= vexAVX512F }

// FrameK is where struct kw_x64_regs has the opmask registers k0 to k7,
// after ZMM0 to ZMM31.
const FrameK = 448 + 32*64
