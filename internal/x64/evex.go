package x64

import (
	"strings"

	x "golang.org/x/arch/x86/x86asm"
)

// The EVEX prefix of AVX-512: the instructions of its foundation (F), of
// doublewords and quadwords (DQ), of bytes and words (BW) and of conflict
// detection (CD), at the vector lengths of VL. x86asm decodes EVEX too, from
// tables that are not strict about the forms that fault: this decoder
// knows only these extensions and names the instructions with x86asm's
// operations and registers, XMM, YMM and ZMM as the vector length says,
// and K0 to K7 for an opmask operand.
//
// An EVEX prefix is four bytes: 62, then P0 (R X B R' 0 m m m), P1 (W v v
// v v 1 p p) and P2 (z L' L b V' a a a). R, X, B, R', vvvv and V' are
// inverted. Besides its operands an instruction has an opmask (EVEX.aaa)
// that says which of its elements it computes, and EVEX.z that says whether
// the others are zeros or keep the destination's value. EVEX.b broadcasts
// one element of a memory operand to all of them, or with registers only
// says that the instruction raises no exception of floating point and, for
// some, how it rounds (L'L then): x86asm's Broadcast, SAE and Rounding.
// A displacement of 8 bits is a multiple of the bytes that the memory
// operand has, or of its element's when it is one element at a time.
//
// A decoded instruction keeps what the prefix said in its Opcode: 0x62 in
// the top byte, then the opmask in bits 20 to 22, the vector length (16 <<
// bits 16 and 17) and the form in evexTable in the low 16 bits; EVEX.z is
// its Zeroing.

// Operand kinds of an EVEX form, in Intel order, and the size of a vector
// operand in the high bits: the vector length, a half, a quarter or an
// eighth of it, or 16 or 32 bytes whatever it is. A register is at least
// an XMM register; memory has the size exactly.
const (
	eV  = iota + 1 // ModRM.reg: a vector register
	eH             // EVEX.V'vvvv: a vector register
	eW             // ModRM.rm: a vector register or memory
	eU             // ModRM.rm: a vector register only
	eM             // ModRM.rm: memory only
	eK             // ModRM.reg: an opmask register
	eKU            // ModRM.rm: an opmask register only
	eE             // ModRM.rm: a general register of 32 bits, or memory
	eEq            // of 64 bits, or memory
	eR             // ModRM.rm: a general register of 32 bits only
	eRq            // of 64 bits only
	eG             // ModRM.reg: a general register of 32 bits
	eGq            // of 64 bits
	eI             // a constant byte
	eX             // memory with a vector register of indexes (VSIB)

	zFull    = 0 << 4
	zHalf    = 1 << 4
	zQuarter = 2 << 4
	zEighth  = 3 << 4
	z128     = 4 << 4
	z256     = 5 << 4
)

// The extensions of AVX-512 that an instruction belongs to.
const (
	evexF = iota
	evexDQ
	evexBW
	evexCD
)

// What EVEX.b may say of an instruction with registers.
const (
	roundNone = iota
	roundSAE  // no exception
	roundER   // no exception, and the rounding in L'L
)

// Flags of a form.
const (
	efNoZero   = 1 << iota // EVEX.z is no instruction
	efWhole                // memory is accessed whole, whatever the opmask
	efRepeat               // memory is less than the vector, repeated in it
	efAligned              // memory must be aligned to its size
	efScalar               // the opmask selects element 0 alone
	efNeedMask             // EVEX.aaa must name an opmask (gathers, scatters)
)

// An evexForm is one instruction of a map, an implied prefix and an
// opcode. Of the forms of one opcode the first whose conditions hold is
// the instruction; if none does, the bytes are no instruction (#UD).
type evexForm struct {
	op    x.Op
	args  [4]uint8
	n     uint8
	mem   uint8 // the bytes of a memory operand, if its kind does not say
	disp  uint8 // what a displacement of 8 bits is a multiple of, if not of mem
	bcst  uint8 // the bytes of the element that EVEX.b broadcasts, or 0
	elem  uint8 // the bytes of an element that the opmask selects, or 0
	vl    uint8 // the vector lengths it has: 1 for 128 bits, 2 for 256, 4 for 512
	w     uint8
	digit int8
	mod   int8 // -1: any, 3: registers only, 0: memory only
	feat  uint8
	round uint8
	flags uint8
}

// vlIG is the vector lengths of a scalar instruction, which ignores L'L.
const vlIG = 8

var (
	evexTable []evexForm
	// evexIndex has the forms, as indexes of evexTable, by map (0f,
	// 0f38, 0f3a), implied prefix (none, 66, f3, f2) and opcode.
	evexIndex [3][4][256][]uint16
)

func init() {
	kinds := map[string]uint8{"V": eV, "H": eH, "W": eW, "U": eU, "M": eM, "K": eK, "KU": eKU,
		"E": eE, "Eq": eEq, "R": eR, "Rq": eRq, "G": eG, "Gq": eGq, "I": eI, "X": eX}
	sizes := map[byte]uint8{'h': zHalf, 'q': zQuarter, 'o': zEighth, 'x': z128, 'y': z256}
	// add puts a form: m is the map, pp the implied prefix, args the kinds
	// of its operands, each but K, KU, the general registers and I with a
	// size after it (h, q, o, x or y, nothing for the vector length), and
	// opts its conditions: w0, w1; l128, l256+ (256 or 512 bits), l512,
	// lig; dq, bw, cd; b4 or b8, what EVEX.b broadcasts; k1, k2, k4 or
	// k8, the element that the opmask selects, or nok for none; noz;
	// sae, er; m<bytes> of memory; n<bytes> that a displacement of 8
	// bits is a multiple of; whole, repeat, aligned, scalar, needk;
	// /digit.
	add := func(m, pp, code byte, op x.Op, args, opts string) {
		f := evexForm{op: op, digit: -1, mod: -1, vl: 7}
		for _, a := range strings.Fields(args) {
			k, ok := kinds[a]
			if !ok {
				k, ok = kinds[a[:len(a)-1]]
				size, sized := sizes[a[len(a)-1]]
				if !ok || !sized {
					panic("evex: operand " + a)
				}
				k |= size
			}
			f.args[f.n] = k
			f.n++
			switch k & 15 {
			case eU, eKU, eR, eRq:
				f.mod = 3
			case eM, eX:
				f.mod = 0
			}
		}
		masked := false
		for _, o := range strings.Fields(opts) {
			switch {
			case o == "w0":
				f.w = w0
			case o == "w1":
				f.w = w1
			case o == "l128":
				f.vl = 1
			case o == "l256+":
				f.vl = 6
			case o == "l512":
				f.vl = 4
			case o == "lig":
				f.vl = vlIG
			case o == "dq":
				f.feat = evexDQ
			case o == "bw":
				f.feat = evexBW
			case o == "cd":
				f.feat = evexCD
			case o == "b4":
				f.bcst = 4
			case o == "b8":
				f.bcst = 8
			case o == "nok":
				masked = true
			case len(o) == 2 && o[0] == 'k':
				f.elem, masked = o[1]-'0', true
			case o == "noz":
				f.flags |= efNoZero
			case o == "sae":
				f.round = roundSAE
			case o == "er":
				f.round = roundER
			case o == "whole":
				f.flags |= efWhole
			case o == "repeat":
				f.flags |= efRepeat
			case o == "aligned":
				f.flags |= efAligned
			case o == "scalar":
				f.flags |= efScalar
			case o == "needk":
				f.flags |= efNeedMask
			case o[0] == '/':
				f.digit = int8(o[1] - '0')
			case o[0] == 'm':
				f.mem = atoi8(o[1:])
			case o[0] == 'n':
				f.disp = atoi8(o[1:])
			default:
				panic("evex: option " + o)
			}
		}
		if !masked {
			panic("evex: no opmask element for " + op.String())
		}
		if f.vl == vlIG {
			f.flags |= efScalar
		}
		evexIndex[m-1][pp][code] = append(evexIndex[m-1][pp][code], uint16(len(evexTable)))
		evexTable = append(evexTable, f)
	}
	const np, p66, pf3, pf2 = 0, 1, 2, 3

	// The 0f map. Floating point first, packed and scalar.
	for _, e := range []struct {
		code   byte
		ps, pd x.Op
		ss, sd x.Op
		vw     bool // two operands
		opts   string
	}{
		{code: 0x51, ps: x.VSQRTPS, pd: x.VSQRTPD, ss: x.VSQRTSS, sd: x.VSQRTSD, vw: true, opts: "er"},
		{code: 0x54, ps: x.VANDPS, pd: x.VANDPD, opts: "dq"},
		{code: 0x55, ps: x.VANDNPS, pd: x.VANDNPD, opts: "dq"},
		{code: 0x56, ps: x.VORPS, pd: x.VORPD, opts: "dq"},
		{code: 0x57, ps: x.VXORPS, pd: x.VXORPD, opts: "dq"},
		{code: 0x58, ps: x.VADDPS, pd: x.VADDPD, ss: x.VADDSS, sd: x.VADDSD, opts: "er"},
		{code: 0x59, ps: x.VMULPS, pd: x.VMULPD, ss: x.VMULSS, sd: x.VMULSD, opts: "er"},
		{code: 0x5c, ps: x.VSUBPS, pd: x.VSUBPD, ss: x.VSUBSS, sd: x.VSUBSD, opts: "er"},
		{code: 0x5d, ps: x.VMINPS, pd: x.VMINPD, ss: x.VMINSS, sd: x.VMINSD, opts: "sae"},
		{code: 0x5e, ps: x.VDIVPS, pd: x.VDIVPD, ss: x.VDIVSS, sd: x.VDIVSD, opts: "er"},
		{code: 0x5f, ps: x.VMAXPS, pd: x.VMAXPD, ss: x.VMAXSS, sd: x.VMAXSD, opts: "sae"},
	} {
		packed := "V H W"
		if e.vw {
			packed = "V W"
		}
		add(1, np, e.code, e.ps, packed, "w0 b4 k4 "+e.opts)
		add(1, p66, e.code, e.pd, packed, "w1 b8 k8 "+e.opts)
		if e.ss != 0 {
			add(1, pf3, e.code, e.ss, "Vx Hx Wx", "w0 lig k4 m4 "+e.opts)
			add(1, pf2, e.code, e.sd, "Vx Hx Wx", "w1 lig k8 m8 "+e.opts)
		}
	}
	add(1, np, 0x10, x.VMOVUPS, "V W", "w0 k4")
	add(1, p66, 0x10, x.VMOVUPD, "V W", "w1 k8")
	add(1, pf3, 0x10, x.VMOVSS, "Vx Hx Ux", "w0 lig k4")
	add(1, pf3, 0x10, x.VMOVSS, "Vx M", "w0 lig k4 m4")
	add(1, pf2, 0x10, x.VMOVSD, "Vx Hx Ux", "w1 lig k8")
	add(1, pf2, 0x10, x.VMOVSD, "Vx M", "w1 lig k8 m8")
	add(1, np, 0x11, x.VMOVUPS, "W V", "w0 k4")
	add(1, p66, 0x11, x.VMOVUPD, "W V", "w1 k8")
	add(1, pf3, 0x11, x.VMOVSS, "Ux Hx Vx", "w0 lig k4")
	add(1, pf3, 0x11, x.VMOVSS, "M Vx", "w0 lig k4 m4")
	add(1, pf2, 0x11, x.VMOVSD, "Ux Hx Vx", "w1 lig k8")
	add(1, pf2, 0x11, x.VMOVSD, "M Vx", "w1 lig k8 m8")
	add(1, np, 0x12, x.VMOVHLPS, "Vx Hx Ux", "w0 l128 nok")
	add(1, np, 0x12, x.VMOVLPS, "Vx Hx M", "w0 l128 nok m8")
	add(1, p66, 0x12, x.VMOVLPD, "Vx Hx M", "w1 l128 nok m8")
	add(1, pf3, 0x12, x.VMOVSLDUP, "V W", "w0 k4 whole")
	add(1, pf2, 0x12, x.VMOVDDUP, "V Wh", "w1 k8 l128 whole") // a quadword at 128 bits
	add(1, pf2, 0x12, x.VMOVDDUP, "V W", "w1 k8 l256+ whole")
	add(1, np, 0x13, x.VMOVLPS, "M Vx", "w0 l128 nok m8")
	add(1, p66, 0x13, x.VMOVLPD, "M Vx", "w1 l128 nok m8")
	add(1, np, 0x14, x.VUNPCKLPS, "V H W", "w0 b4 k4 whole")
	add(1, p66, 0x14, x.VUNPCKLPD, "V H W", "w1 b8 k8 whole")
	add(1, np, 0x15, x.VUNPCKHPS, "V H W", "w0 b4 k4 whole")
	add(1, p66, 0x15, x.VUNPCKHPD, "V H W", "w1 b8 k8 whole")
	add(1, np, 0x16, x.VMOVLHPS, "Vx Hx Ux", "w0 l128 nok")
	add(1, np, 0x16, x.VMOVHPS, "Vx Hx M", "w0 l128 nok m8")
	add(1, p66, 0x16, x.VMOVHPD, "Vx Hx M", "w1 l128 nok m8")
	add(1, pf3, 0x16, x.VMOVSHDUP, "V W", "w0 k4 whole")
	add(1, np, 0x17, x.VMOVHPS, "M Vx", "w0 l128 nok m8")
	add(1, p66, 0x17, x.VMOVHPD, "M Vx", "w1 l128 nok m8")
	add(1, np, 0x28, x.VMOVAPS, "V W", "w0 k4 aligned")
	add(1, p66, 0x28, x.VMOVAPD, "V W", "w1 k8 aligned")
	add(1, np, 0x29, x.VMOVAPS, "W V", "w0 k4 aligned")
	add(1, p66, 0x29, x.VMOVAPD, "W V", "w1 k8 aligned")
	add(1, pf3, 0x2a, x.VCVTSI2SS, "Vx Hx E", "w0 lig nok er m4")
	add(1, pf3, 0x2a, x.VCVTSI2SS, "Vx Hx Eq", "w1 lig nok er m8")
	add(1, pf2, 0x2a, x.VCVTSI2SD, "Vx Hx E", "w0 lig nok m4 er")
	add(1, pf2, 0x2a, x.VCVTSI2SD, "Vx Hx Eq", "w1 lig nok er m8")
	add(1, np, 0x2b, x.VMOVNTPS, "M V", "w0 nok aligned")
	add(1, p66, 0x2b, x.VMOVNTPD, "M V", "w1 nok aligned")
	for code, ops := range map[byte][3]x.Op{
		0x2c: {x.VCVTTSS2SI, x.VCVTTSD2SI, roundSAE}, 0x2d: {x.VCVTSS2SI, x.VCVTSD2SI, roundER},
		0x78: {x.VCVTTSS2USI, x.VCVTTSD2USI, roundSAE}, 0x79: {x.VCVTSS2USI, x.VCVTSD2USI, roundER},
	} {
		round := map[x.Op]string{roundSAE: "sae", roundER: "er"}[ops[2]]
		add(1, pf3, code, ops[0], "G Wx", "w0 lig nok m4 "+round)
		add(1, pf3, code, ops[0], "Gq Wx", "w1 lig nok m4 "+round)
		add(1, pf2, code, ops[1], "G Wx", "w0 lig nok m8 "+round)
		add(1, pf2, code, ops[1], "Gq Wx", "w1 lig nok m8 "+round)
	}
	add(1, np, 0x2e, x.VUCOMISS, "Vx Wx", "w0 lig nok m4 sae")
	add(1, p66, 0x2e, x.VUCOMISD, "Vx Wx", "w1 lig nok m8 sae")
	add(1, np, 0x2f, x.VCOMISS, "Vx Wx", "w0 lig nok m4 sae")
	add(1, p66, 0x2f, x.VCOMISD, "Vx Wx", "w1 lig nok m8 sae")
	add(1, np, 0x5a, x.VCVTPS2PD, "V Wh", "w0 b4 k8 sae")
	add(1, p66, 0x5a, x.VCVTPD2PS, "Vh W", "w1 b8 k4 er")
	add(1, pf3, 0x5a, x.VCVTSS2SD, "Vx Hx Wx", "w0 lig k8 m4 sae")
	add(1, pf2, 0x5a, x.VCVTSD2SS, "Vx Hx Wx", "w1 lig k4 m8 er")
	add(1, np, 0x5b, x.VCVTDQ2PS, "V W", "w0 b4 k4 er")
	add(1, np, 0x5b, x.VCVTQQ2PS, "Vh W", "w1 b8 k4 er dq")
	add(1, p66, 0x5b, x.VCVTPS2DQ, "V W", "w0 b4 k4 er")
	add(1, pf3, 0x5b, x.VCVTTPS2DQ, "V W", "w0 b4 k4 sae")

	// Integers of SSE, on each lane.
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x60, x.VPUNPCKLBW, "bw k1 whole"}, {0x61, x.VPUNPCKLWD, "bw k2 whole"}, {0x62, x.VPUNPCKLDQ, "w0 b4 k4 whole"},
		{0x63, x.VPACKSSWB, "bw k1 whole"}, {0x67, x.VPACKUSWB, "bw k1 whole"}, {0x68, x.VPUNPCKHBW, "bw k1 whole"},
		{0x69, x.VPUNPCKHWD, "bw k2 whole"}, {0x6a, x.VPUNPCKHDQ, "w0 b4 k4 whole"}, {0x6b, x.VPACKSSDW, "w0 b4 k2 bw whole"},
		{0x6c, x.VPUNPCKLQDQ, "w1 b8 k8 whole"}, {0x6d, x.VPUNPCKHQDQ, "w1 b8 k8 whole"},
		{0xd4, x.VPADDQ, "w1 b8 k8"}, {0xd5, x.VPMULLW, "bw k2"}, {0xd8, x.VPSUBUSB, "bw k1"}, {0xd9, x.VPSUBUSW, "bw k2"},
		{0xda, x.VPMINUB, "bw k1"}, {0xdc, x.VPADDUSB, "bw k1"}, {0xdd, x.VPADDUSW, "bw k2"}, {0xde, x.VPMAXUB, "bw k1"},
		{0xe0, x.VPAVGB, "bw k1"}, {0xe3, x.VPAVGW, "bw k2"}, {0xe4, x.VPMULHUW, "bw k2"}, {0xe5, x.VPMULHW, "bw k2"},
		{0xe8, x.VPSUBSB, "bw k1"}, {0xe9, x.VPSUBSW, "bw k2"}, {0xea, x.VPMINSW, "bw k2"}, {0xec, x.VPADDSB, "bw k1"},
		{0xed, x.VPADDSW, "bw k2"}, {0xee, x.VPMAXSW, "bw k2"}, {0xf4, x.VPMULUDQ, "w1 b8 k8"}, {0xf5, x.VPMADDWD, "bw k4 whole"},
		{0xf6, x.VPSADBW, "bw nok whole"}, {0xf8, x.VPSUBB, "bw k1"}, {0xf9, x.VPSUBW, "bw k2"}, {0xfa, x.VPSUBD, "w0 b4 k4"},
		{0xfb, x.VPSUBQ, "w1 b8 k8"}, {0xfc, x.VPADDB, "bw k1"}, {0xfd, x.VPADDW, "bw k2"}, {0xfe, x.VPADDD, "w0 b4 k4"},
	} {
		add(1, p66, e.code, e.op, "V H W", e.opts)
	}
	for code, ops := range map[byte][2]x.Op{
		0xdb: {x.VPANDD, x.VPANDQ}, 0xdf: {x.VPANDND, x.VPANDNQ}, 0xeb: {x.VPORD, x.VPORQ}, 0xef: {x.VPXORD, x.VPXORQ},
	} {
		add(1, p66, code, ops[0], "V H W", "w0 b4 k4")
		add(1, p66, code, ops[1], "V H W", "w1 b8 k8")
	}
	add(1, p66, 0x64, x.VPCMPGTB, "K H W", "bw k1 noz")
	add(1, p66, 0x65, x.VPCMPGTW, "K H W", "bw k2 noz")
	add(1, p66, 0x66, x.VPCMPGTD, "K H W", "w0 b4 k4 noz")
	add(1, p66, 0x74, x.VPCMPEQB, "K H W", "bw k1 noz")
	add(1, p66, 0x75, x.VPCMPEQW, "K H W", "bw k2 noz")
	add(1, p66, 0x76, x.VPCMPEQD, "K H W", "w0 b4 k4 noz")
	add(1, p66, 0x6e, x.VMOVD, "Vx E", "w0 l128 nok m4")
	add(1, p66, 0x6e, x.VMOVQ, "Vx Eq", "w1 l128 nok m8")
	add(1, p66, 0x6f, x.VMOVDQA32, "V W", "w0 k4 aligned")
	add(1, p66, 0x6f, x.VMOVDQA64, "V W", "w1 k8 aligned")
	add(1, pf3, 0x6f, x.VMOVDQU32, "V W", "w0 k4")
	add(1, pf3, 0x6f, x.VMOVDQU64, "V W", "w1 k8")
	add(1, pf2, 0x6f, x.VMOVDQU8, "V W", "w0 k1 bw")
	add(1, pf2, 0x6f, x.VMOVDQU16, "V W", "w1 k2 bw")
	add(1, p66, 0x7f, x.VMOVDQA32, "W V", "w0 k4 aligned")
	add(1, p66, 0x7f, x.VMOVDQA64, "W V", "w1 k8 aligned")
	add(1, pf3, 0x7f, x.VMOVDQU32, "W V", "w0 k4")
	add(1, pf3, 0x7f, x.VMOVDQU64, "W V", "w1 k8")
	add(1, pf2, 0x7f, x.VMOVDQU8, "W V", "w0 k1 bw")
	add(1, pf2, 0x7f, x.VMOVDQU16, "W V", "w1 k2 bw")
	add(1, p66, 0x70, x.VPSHUFD, "V W I", "w0 b4 k4 whole")
	add(1, pf3, 0x70, x.VPSHUFHW, "V W I", "bw k2 whole")
	add(1, pf2, 0x70, x.VPSHUFLW, "V W I", "bw k2 whole")
	// Shifts and rotates by a constant: the destination is EVEX.vvvv.
	add(1, p66, 0x71, x.VPSRLW, "H W I", "/2 bw k2")
	add(1, p66, 0x71, x.VPSRAW, "H W I", "/4 bw k2")
	add(1, p66, 0x71, x.VPSLLW, "H W I", "/6 bw k2")
	add(1, p66, 0x72, x.VPRORD, "H W I", "/0 w0 b4 k4")
	add(1, p66, 0x72, x.VPRORQ, "H W I", "/0 w1 b8 k8")
	add(1, p66, 0x72, x.VPROLD, "H W I", "/1 w0 b4 k4")
	add(1, p66, 0x72, x.VPROLQ, "H W I", "/1 w1 b8 k8")
	add(1, p66, 0x72, x.VPSRLD, "H W I", "/2 w0 b4 k4")
	add(1, p66, 0x72, x.VPSRAD, "H W I", "/4 w0 b4 k4")
	add(1, p66, 0x72, x.VPSRAQ, "H W I", "/4 w1 b8 k8")
	add(1, p66, 0x72, x.VPSLLD, "H W I", "/6 w0 b4 k4")
	add(1, p66, 0x73, x.VPSRLQ, "H W I", "/2 w1 b8 k8")
	add(1, p66, 0x73, x.VPSRLDQ, "H W I", "/3 bw nok whole")
	add(1, p66, 0x73, x.VPSLLQ, "H W I", "/6 w1 b8 k8")
	add(1, p66, 0x73, x.VPSLLDQ, "H W I", "/7 bw nok whole")
	// Shifts by the count in the low quadword of an XMM register or
	// memory.
	add(1, p66, 0xd1, x.VPSRLW, "V H Wx", "bw k2 whole")
	add(1, p66, 0xd2, x.VPSRLD, "V H Wx", "w0 k4 whole")
	add(1, p66, 0xd3, x.VPSRLQ, "V H Wx", "w1 k8 whole")
	add(1, p66, 0xe1, x.VPSRAW, "V H Wx", "bw k2 whole")
	add(1, p66, 0xe2, x.VPSRAD, "V H Wx", "w0 k4 whole")
	add(1, p66, 0xe2, x.VPSRAQ, "V H Wx", "w1 k8 whole")
	add(1, p66, 0xf1, x.VPSLLW, "V H Wx", "bw k2 whole")
	add(1, p66, 0xf2, x.VPSLLD, "V H Wx", "w0 k4 whole")
	add(1, p66, 0xf3, x.VPSLLQ, "V H Wx", "w1 k8 whole")
	// Conversions of AVX-512 with unsigned integers and quadwords.
	add(1, np, 0x78, x.VCVTTPS2UDQ, "V W", "w0 b4 k4 sae")
	add(1, np, 0x78, x.VCVTTPD2UDQ, "Vh W", "w1 b8 k4 sae")
	add(1, p66, 0x78, x.VCVTTPS2UQQ, "V Wh", "w0 b4 k8 sae dq")
	add(1, p66, 0x78, x.VCVTTPD2UQQ, "V W", "w1 b8 k8 sae dq")
	add(1, np, 0x79, x.VCVTPS2UDQ, "V W", "w0 b4 k4 er")
	add(1, np, 0x79, x.VCVTPD2UDQ, "Vh W", "w1 b8 k4 er")
	add(1, p66, 0x79, x.VCVTPS2UQQ, "V Wh", "w0 b4 k8 er dq")
	add(1, p66, 0x79, x.VCVTPD2UQQ, "V W", "w1 b8 k8 er dq")
	add(1, p66, 0x7a, x.VCVTTPS2QQ, "V Wh", "w0 b4 k8 sae dq")
	add(1, p66, 0x7a, x.VCVTTPD2QQ, "V W", "w1 b8 k8 sae dq")
	add(1, pf3, 0x7a, x.VCVTUDQ2PD, "V Wh", "w0 b4 k8 er")
	add(1, pf3, 0x7a, x.VCVTUQQ2PD, "V W", "w1 b8 k8 er dq")
	add(1, pf2, 0x7a, x.VCVTUDQ2PS, "V W", "w0 b4 k4 er")
	add(1, pf2, 0x7a, x.VCVTUQQ2PS, "Vh W", "w1 b8 k4 er dq")
	add(1, p66, 0x7b, x.VCVTPS2QQ, "V Wh", "w0 b4 k8 er dq")
	add(1, p66, 0x7b, x.VCVTPD2QQ, "V W", "w1 b8 k8 er dq")
	add(1, pf3, 0x7b, x.VCVTUSI2SS, "Vx Hx E", "w0 lig nok er m4")
	add(1, pf3, 0x7b, x.VCVTUSI2SS, "Vx Hx Eq", "w1 lig nok er m8")
	add(1, pf2, 0x7b, x.VCVTUSI2SD, "Vx Hx E", "w0 lig nok m4 er")
	add(1, pf2, 0x7b, x.VCVTUSI2SD, "Vx Hx Eq", "w1 lig nok er m8")
	add(1, p66, 0x7e, x.VMOVD, "E Vx", "w0 l128 nok m4")
	add(1, p66, 0x7e, x.VMOVQ, "Eq Vx", "w1 l128 nok m8")
	add(1, pf3, 0x7e, x.VMOVQ, "Vx Wx", "w1 l128 nok m8")
	add(1, p66, 0xd6, x.VMOVQ, "Wx Vx", "w1 l128 nok m8")
	add(1, np, 0xc2, x.VCMPPS, "K H W I", "w0 b4 k4 sae noz")
	add(1, p66, 0xc2, x.VCMPPD, "K H W I", "w1 b8 k8 sae noz")
	add(1, pf3, 0xc2, x.VCMPSS, "K Hx Wx I", "w0 lig k4 m4 sae noz")
	add(1, pf2, 0xc2, x.VCMPSD, "K Hx Wx I", "w1 lig k8 m8 sae noz")
	add(1, p66, 0xc4, x.VPINSRW, "Vx Hx E I", "l128 nok m2 bw")
	add(1, p66, 0xc5, x.VPEXTRW, "G Ux I", "l128 nok bw")
	add(1, np, 0xc6, x.VSHUFPS, "V H W I", "w0 b4 k4 whole")
	add(1, p66, 0xc6, x.VSHUFPD, "V H W I", "w1 b8 k8 whole")
	add(1, p66, 0xe6, x.VCVTTPD2DQ, "Vh W", "w1 b8 k4 sae")
	add(1, pf3, 0xe6, x.VCVTDQ2PD, "V Wh", "w0 b4 k8 er")
	add(1, pf3, 0xe6, x.VCVTQQ2PD, "V W", "w1 b8 k8 er dq")
	add(1, pf2, 0xe6, x.VCVTPD2DQ, "Vh W", "w1 b8 k4 er")
	add(1, p66, 0xe7, x.VMOVNTDQ, "M V", "w0 nok aligned")

	// The 0f38 map.
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x00, x.VPSHUFB, "bw k1 whole"}, {0x04, x.VPMADDUBSW, "bw k2 whole"}, {0x0b, x.VPMULHRSW, "bw k2"},
		{0x2b, x.VPACKUSDW, "w0 b4 k2 bw whole"}, {0x38, x.VPMINSB, "bw k1"}, {0x3a, x.VPMINUW, "bw k2"},
		{0x3c, x.VPMAXSB, "bw k1"}, {0x3e, x.VPMAXUW, "bw k2"},
		{0x0c, x.VPERMILPS, "w0 b4 k4 whole"}, {0x0d, x.VPERMILPD, "w1 b8 k8 whole"},
		{0x16, x.VPERMPS, "w0 b4 k4 l256+ whole"}, {0x16, x.VPERMPD, "w1 b8 k8 l256+ whole"},
		{0x36, x.VPERMD, "w0 b4 k4 l256+ whole"}, {0x36, x.VPERMQ, "w1 b8 k8 l256+ whole"},
		{0x10, x.VPSRLVW, "w1 bw k2"}, {0x11, x.VPSRAVW, "w1 bw k2"}, {0x12, x.VPSLLVW, "w1 bw k2"},
		{0x14, x.VPRORVD, "w0 b4 k4"}, {0x14, x.VPRORVQ, "w1 b8 k8"}, {0x15, x.VPROLVD, "w0 b4 k4"}, {0x15, x.VPROLVQ, "w1 b8 k8"},
		{0x28, x.VPMULDQ, "w1 b8 k8"}, {0x2c, x.VSCALEFPS, "w0 b4 k4 er"}, {0x2c, x.VSCALEFPD, "w1 b8 k8 er"},
		{0x39, x.VPMINSD, "w0 b4 k4"}, {0x39, x.VPMINSQ, "w1 b8 k8"}, {0x3b, x.VPMINUD, "w0 b4 k4"}, {0x3b, x.VPMINUQ, "w1 b8 k8"},
		{0x3d, x.VPMAXSD, "w0 b4 k4"}, {0x3d, x.VPMAXSQ, "w1 b8 k8"}, {0x3f, x.VPMAXUD, "w0 b4 k4"}, {0x3f, x.VPMAXUQ, "w1 b8 k8"},
		{0x40, x.VPMULLD, "w0 b4 k4"}, {0x40, x.VPMULLQ, "w1 b8 k8 dq"},
		{0x45, x.VPSRLVD, "w0 b4 k4"}, {0x45, x.VPSRLVQ, "w1 b8 k8"}, {0x46, x.VPSRAVD, "w0 b4 k4"}, {0x46, x.VPSRAVQ, "w1 b8 k8"},
		{0x47, x.VPSLLVD, "w0 b4 k4"}, {0x47, x.VPSLLVQ, "w1 b8 k8"},
		{0x64, x.VPBLENDMD, "w0 b4 k4"}, {0x64, x.VPBLENDMQ, "w1 b8 k8"}, {0x65, x.VBLENDMPS, "w0 b4 k4"}, {0x65, x.VBLENDMPD, "w1 b8 k8"},
		{0x66, x.VPBLENDMB, "w0 bw k1"}, {0x66, x.VPBLENDMW, "w1 bw k2"},
		{0x75, x.VPERMI2W, "w1 bw k2 whole"}, {0x76, x.VPERMI2D, "w0 b4 k4 whole"}, {0x76, x.VPERMI2Q, "w1 b8 k8 whole"},
		{0x77, x.VPERMI2PS, "w0 b4 k4 whole"}, {0x77, x.VPERMI2PD, "w1 b8 k8 whole"},
		{0x7d, x.VPERMT2W, "w1 bw k2 whole"}, {0x7e, x.VPERMT2D, "w0 b4 k4 whole"}, {0x7e, x.VPERMT2Q, "w1 b8 k8 whole"},
		{0x7f, x.VPERMT2PS, "w0 b4 k4 whole"}, {0x7f, x.VPERMT2PD, "w1 b8 k8 whole"}, {0x8d, x.VPERMW, "w1 bw k2 whole"},
	} {
		add(2, p66, e.code, e.op, "V H W", e.opts)
	}
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x1c, x.VPABSB, "bw k1"}, {0x1d, x.VPABSW, "bw k2"}, {0x1e, x.VPABSD, "w0 b4 k4"}, {0x1f, x.VPABSQ, "w1 b8 k8"},
		{0x42, x.VGETEXPPS, "w0 b4 k4 sae"}, {0x42, x.VGETEXPPD, "w1 b8 k8 sae"},
		{0x44, x.VPLZCNTD, "w0 b4 k4 cd"}, {0x44, x.VPLZCNTQ, "w1 b8 k8 cd"},
		{0x4c, x.VRCP14PS, "w0 b4 k4"}, {0x4c, x.VRCP14PD, "w1 b8 k8"}, {0x4e, x.VRSQRT14PS, "w0 b4 k4"}, {0x4e, x.VRSQRT14PD, "w1 b8 k8"},
		{0xc4, x.VPCONFLICTD, "w0 b4 k4 cd whole"}, {0xc4, x.VPCONFLICTQ, "w1 b8 k8 cd whole"},
	} {
		add(2, p66, e.code, e.op, "V W", e.opts)
	}
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x2d, x.VSCALEFSS, "w0 k4 m4 er"}, {0x2d, x.VSCALEFSD, "w1 k8 m8 er"},
		{0x43, x.VGETEXPSS, "w0 k4 m4 sae"}, {0x43, x.VGETEXPSD, "w1 k8 m8 sae"},
		{0x4d, x.VRCP14SS, "w0 k4 m4"}, {0x4d, x.VRCP14SD, "w1 k8 m8"}, {0x4f, x.VRSQRT14SS, "w0 k4 m4"}, {0x4f, x.VRSQRT14SD, "w1 k8 m8"},
	} {
		add(2, p66, e.code, e.op, "Vx Hx Wx", "lig "+e.opts)
	}
	// Widening and narrowing moves of integers. A narrowing move keeps
	// the low bits of each element, saturates them as signed numbers
	// (VPMOVS) or as unsigned ones (VPMOVUS).
	for _, e := range []struct {
		code       byte
		sx, zx     x.Op
		from, to   string // the source's size, the element that the opmask selects
		trunc      [3]x.Op
		half, elem string // the narrow side's size and its element
		bw         string
	}{
		{0x20, x.VPMOVSXBW, x.VPMOVZXBW, "Wh", "k2", [3]x.Op{x.VPMOVSWB, x.VPMOVWB, x.VPMOVUSWB}, "Wh", "k1", "bw"},
		{0x21, x.VPMOVSXBD, x.VPMOVZXBD, "Wq", "k4", [3]x.Op{x.VPMOVSDB, x.VPMOVDB, x.VPMOVUSDB}, "Wq", "k1", ""},
		{0x22, x.VPMOVSXBQ, x.VPMOVZXBQ, "Wo", "k8", [3]x.Op{x.VPMOVSQB, x.VPMOVQB, x.VPMOVUSQB}, "Wo", "k1", ""},
		{0x23, x.VPMOVSXWD, x.VPMOVZXWD, "Wh", "k4", [3]x.Op{x.VPMOVSDW, x.VPMOVDW, x.VPMOVUSDW}, "Wh", "k2", ""},
		{0x24, x.VPMOVSXWQ, x.VPMOVZXWQ, "Wq", "k8", [3]x.Op{x.VPMOVSQW, x.VPMOVQW, x.VPMOVUSQW}, "Wq", "k2", ""},
		{0x25, x.VPMOVSXDQ, x.VPMOVZXDQ, "Wh", "k8", [3]x.Op{x.VPMOVSQD, x.VPMOVQD, x.VPMOVUSQD}, "Wh", "k4", ""},
	} {
		w := ""
		if e.code == 0x25 {
			w = "w0 "
		}
		bw := map[bool]string{true: e.bw, false: ""}[e.code == 0x20]
		add(2, p66, e.code, e.sx, "V "+e.from, w+e.to+" "+bw)
		add(2, p66, e.code+0x10, e.zx, "V "+e.from, w+e.to+" "+bw)
		add(2, pf3, e.code, e.trunc[0], e.half+" V", "w0 "+e.elem+" "+bw)
		add(2, pf3, e.code+0x10, e.trunc[1], e.half+" V", "w0 "+e.elem+" "+bw)
		add(2, pf3, e.code-0x10, e.trunc[2], e.half+" V", "w0 "+e.elem+" "+bw)
	}
	add(2, p66, 0x13, x.VCVTPH2PS, "V Wh", "w0 k4 sae")
	add(2, p66, 0x18, x.VBROADCASTSS, "V Wx", "w0 k4 m4 repeat")
	add(2, p66, 0x19, x.VBROADCASTSD, "V Wx", "w1 k8 m8 l256+ repeat")
	add(2, p66, 0x19, x.VBROADCASTF32X2, "V Wx", "w0 k4 m8 l256+ dq repeat")
	add(2, p66, 0x1a, x.VBROADCASTF32X4, "V Mx", "w0 k4 l256+ repeat")
	add(2, p66, 0x1a, x.VBROADCASTF64X2, "V Mx", "w1 k8 l256+ dq repeat")
	add(2, p66, 0x1b, x.VBROADCASTF32X8, "V My", "w0 k4 l512 dq repeat")
	add(2, p66, 0x1b, x.VBROADCASTF64X4, "V My", "w1 k8 l512 repeat")
	add(2, p66, 0x58, x.VPBROADCASTD, "V Wx", "w0 k4 m4 repeat")
	add(2, p66, 0x59, x.VPBROADCASTQ, "V Wx", "w1 k8 m8 repeat")
	add(2, p66, 0x59, x.VBROADCASTI32X2, "V Wx", "w0 k4 m8 dq repeat")
	add(2, p66, 0x5a, x.VBROADCASTI32X4, "V Mx", "w0 k4 l256+ repeat")
	add(2, p66, 0x5a, x.VBROADCASTI64X2, "V Mx", "w1 k8 l256+ dq repeat")
	add(2, p66, 0x5b, x.VBROADCASTI32X8, "V My", "w0 k4 l512 dq repeat")
	add(2, p66, 0x5b, x.VBROADCASTI64X4, "V My", "w1 k8 l512 repeat")
	add(2, p66, 0x78, x.VPBROADCASTB, "V Wx", "w0 k1 m1 bw repeat")
	add(2, p66, 0x79, x.VPBROADCASTW, "V Wx", "w0 k2 m2 bw repeat")
	add(2, p66, 0x7a, x.VPBROADCASTB, "V R", "w0 k1 bw")
	add(2, p66, 0x7b, x.VPBROADCASTW, "V R", "w0 k2 bw")
	add(2, p66, 0x7c, x.VPBROADCASTD, "V R", "w0 k4")
	add(2, p66, 0x7c, x.VPBROADCASTQ, "V Rq", "w1 k8")
	add(2, p66, 0x26, x.VPTESTMB, "K H W", "w0 k1 bw noz")
	add(2, p66, 0x26, x.VPTESTMW, "K H W", "w1 k2 bw noz")
	add(2, pf3, 0x26, x.VPTESTNMB, "K H W", "w0 k1 bw noz")
	add(2, pf3, 0x26, x.VPTESTNMW, "K H W", "w1 k2 bw noz")
	add(2, p66, 0x27, x.VPTESTMD, "K H W", "w0 b4 k4 noz")
	add(2, p66, 0x27, x.VPTESTMQ, "K H W", "w1 b8 k8 noz")
	add(2, pf3, 0x27, x.VPTESTNMD, "K H W", "w0 b4 k4 noz")
	add(2, pf3, 0x27, x.VPTESTNMQ, "K H W", "w1 b8 k8 noz")
	add(2, p66, 0x29, x.VPCMPEQQ, "K H W", "w1 b8 k8 noz")
	add(2, p66, 0x37, x.VPCMPGTQ, "K H W", "w1 b8 k8 noz")
	add(2, pf3, 0x28, x.VPMOVM2B, "V KU", "w0 nok bw")
	add(2, pf3, 0x28, x.VPMOVM2W, "V KU", "w1 nok bw")
	add(2, pf3, 0x38, x.VPMOVM2D, "V KU", "w0 nok dq")
	add(2, pf3, 0x38, x.VPMOVM2Q, "V KU", "w1 nok dq")
	add(2, pf3, 0x29, x.VPMOVB2M, "K U", "w0 nok bw")
	add(2, pf3, 0x29, x.VPMOVW2M, "K U", "w1 nok bw")
	add(2, pf3, 0x39, x.VPMOVD2M, "K U", "w0 nok dq")
	add(2, pf3, 0x39, x.VPMOVQ2M, "K U", "w1 nok dq")
	add(2, pf3, 0x2a, x.VPBROADCASTMB2Q, "V KU", "w1 nok cd")
	add(2, pf3, 0x3a, x.VPBROADCASTMW2D, "V KU", "w0 nok cd")
	add(2, p66, 0x2a, x.VMOVNTDQA, "V M", "w0 nok aligned")
	add(2, p66, 0x88, x.VEXPANDPS, "V W", "w0 k4 n4")
	add(2, p66, 0x88, x.VEXPANDPD, "V W", "w1 k8 n8")
	add(2, p66, 0x89, x.VPEXPANDD, "V W", "w0 k4 n4")
	add(2, p66, 0x89, x.VPEXPANDQ, "V W", "w1 k8 n8")
	add(2, p66, 0x8a, x.VCOMPRESSPS, "W V", "w0 k4 n4")
	add(2, p66, 0x8a, x.VCOMPRESSPD, "W V", "w1 k8 n8")
	add(2, p66, 0x8b, x.VPCOMPRESSD, "W V", "w0 k4 n4")
	add(2, p66, 0x8b, x.VPCOMPRESSQ, "W V", "w1 k8 n8")
	// Gathers and scatters: the size of the index register is that of
	// the elements, the size of the data register that of theirs.
	for code, ops := range map[byte][4]x.Op{
		0x90: {x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ}, 0x92: {x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD},
		0xa0: {x.VPSCATTERDD, x.VPSCATTERDQ, x.VPSCATTERQD, x.VPSCATTERQQ}, 0xa2: {x.VSCATTERDPS, x.VSCATTERDPD, x.VSCATTERQPS, x.VSCATTERQPD},
	} {
		order := func(v, xs string) string { return v + " " + xs }
		if code >= 0xa0 {
			order = func(v, xs string) string { return xs + " " + v }
		}
		add(2, p66, code, ops[0], order("V", "X"), "w0 k4 m4 needk noz")
		add(2, p66, code, ops[1], order("V", "Xh"), "w1 k8 m8 needk noz")
		add(2, p66, code+1, ops[2], order("Vh", "X"), "w0 k4 m4 needk noz")
		add(2, p66, code+1, ops[3], order("V", "X"), "w1 k8 m8 needk noz")
	}
	// Fused multiply-adds: the forms 132, 213 and 231 in the high nibble.
	for _, e := range []struct {
		code           byte
		ps, pd, ss, sd x.Op
	}{
		{0x96, x.VFMADDSUB132PS, x.VFMADDSUB132PD, 0, 0}, {0xa6, x.VFMADDSUB213PS, x.VFMADDSUB213PD, 0, 0},
		{0xb6, x.VFMADDSUB231PS, x.VFMADDSUB231PD, 0, 0}, {0x97, x.VFMSUBADD132PS, x.VFMSUBADD132PD, 0, 0},
		{0xa7, x.VFMSUBADD213PS, x.VFMSUBADD213PD, 0, 0}, {0xb7, x.VFMSUBADD231PS, x.VFMSUBADD231PD, 0, 0},
		{0x98, x.VFMADD132PS, x.VFMADD132PD, x.VFMADD132SS, x.VFMADD132SD},
		{0xa8, x.VFMADD213PS, x.VFMADD213PD, x.VFMADD213SS, x.VFMADD213SD},
		{0xb8, x.VFMADD231PS, x.VFMADD231PD, x.VFMADD231SS, x.VFMADD231SD},
		{0x9a, x.VFMSUB132PS, x.VFMSUB132PD, x.VFMSUB132SS, x.VFMSUB132SD},
		{0xaa, x.VFMSUB213PS, x.VFMSUB213PD, x.VFMSUB213SS, x.VFMSUB213SD},
		{0xba, x.VFMSUB231PS, x.VFMSUB231PD, x.VFMSUB231SS, x.VFMSUB231SD},
		{0x9c, x.VFNMADD132PS, x.VFNMADD132PD, x.VFNMADD132SS, x.VFNMADD132SD},
		{0xac, x.VFNMADD213PS, x.VFNMADD213PD, x.VFNMADD213SS, x.VFNMADD213SD},
		{0xbc, x.VFNMADD231PS, x.VFNMADD231PD, x.VFNMADD231SS, x.VFNMADD231SD},
		{0x9e, x.VFNMSUB132PS, x.VFNMSUB132PD, x.VFNMSUB132SS, x.VFNMSUB132SD},
		{0xae, x.VFNMSUB213PS, x.VFNMSUB213PD, x.VFNMSUB213SS, x.VFNMSUB213SD},
		{0xbe, x.VFNMSUB231PS, x.VFNMSUB231PD, x.VFNMSUB231SS, x.VFNMSUB231SD},
	} {
		add(2, p66, e.code, e.ps, "V H W", "w0 b4 k4 er")
		add(2, p66, e.code, e.pd, "V H W", "w1 b8 k8 er")
		if e.ss != 0 {
			add(2, p66, e.code+1, e.ss, "Vx Hx Wx", "w0 lig k4 m4 er")
			add(2, p66, e.code+1, e.sd, "Vx Hx Wx", "w1 lig k8 m8 er")
		}
	}

	// The 0f3a map.
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x03, x.VALIGND, "w0 b4 k4 whole"}, {0x03, x.VALIGNQ, "w1 b8 k8 whole"}, {0x0f, x.VPALIGNR, "bw k1 whole"},
		{0x23, x.VSHUFF32X4, "w0 b4 k4 l256+ whole"}, {0x23, x.VSHUFF64X2, "w1 b8 k8 l256+ whole"},
		{0x43, x.VSHUFI32X4, "w0 b4 k4 l256+ whole"}, {0x43, x.VSHUFI64X2, "w1 b8 k8 l256+ whole"},
		{0x25, x.VPTERNLOGD, "w0 b4 k4"}, {0x25, x.VPTERNLOGQ, "w1 b8 k8"}, {0x42, x.VDBPSADBW, "w0 bw k2 whole"},
		{0x50, x.VRANGEPS, "w0 b4 k4 sae dq"}, {0x50, x.VRANGEPD, "w1 b8 k8 sae dq"},
		{0x54, x.VFIXUPIMMPS, "w0 b4 k4 sae"}, {0x54, x.VFIXUPIMMPD, "w1 b8 k8 sae"},
	} {
		add(3, p66, e.code, e.op, "V H W I", e.opts)
	}
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x00, x.VPERMQ, "w1 b8 k8 l256+ whole"}, {0x01, x.VPERMPD, "w1 b8 k8 l256+ whole"},
		{0x04, x.VPERMILPS, "w0 b4 k4 whole"}, {0x05, x.VPERMILPD, "w1 b8 k8 whole"},
		{0x08, x.VRNDSCALEPS, "w0 b4 k4 sae"}, {0x09, x.VRNDSCALEPD, "w1 b8 k8 sae"},
		{0x26, x.VGETMANTPS, "w0 b4 k4 sae"}, {0x26, x.VGETMANTPD, "w1 b8 k8 sae"},
		{0x56, x.VREDUCEPS, "w0 b4 k4 sae dq"}, {0x56, x.VREDUCEPD, "w1 b8 k8 sae dq"},
	} {
		add(3, p66, e.code, e.op, "V W I", e.opts)
	}
	for _, e := range []struct {
		code byte
		op   x.Op
		opts string
	}{
		{0x0a, x.VRNDSCALESS, "w0 k4 m4 sae"}, {0x0b, x.VRNDSCALESD, "w1 k8 m8 sae"},
		{0x27, x.VGETMANTSS, "w0 k4 m4 sae"}, {0x27, x.VGETMANTSD, "w1 k8 m8 sae"},
		{0x51, x.VRANGESS, "w0 k4 m4 sae dq"}, {0x51, x.VRANGESD, "w1 k8 m8 sae dq"},
		{0x55, x.VFIXUPIMMSS, "w0 k4 m4 sae"}, {0x55, x.VFIXUPIMMSD, "w1 k8 m8 sae"},
		{0x57, x.VREDUCESS, "w0 k4 m4 sae dq"}, {0x57, x.VREDUCESD, "w1 k8 m8 sae dq"},
	} {
		add(3, p66, e.code, e.op, "Vx Hx Wx I", "lig "+e.opts)
	}
	add(3, p66, 0x14, x.VPEXTRB, "E Vx I", "l128 nok m1 bw")
	add(3, p66, 0x15, x.VPEXTRW, "E Vx I", "l128 nok m2 bw")
	add(3, p66, 0x16, x.VPEXTRD, "E Vx I", "w0 l128 nok m4 dq")
	add(3, p66, 0x16, x.VPEXTRQ, "Eq Vx I", "w1 l128 nok m8 dq")
	add(3, p66, 0x17, x.VEXTRACTPS, "E Vx I", "l128 nok m4")
	add(3, p66, 0x20, x.VPINSRB, "Vx Hx E I", "l128 nok m1 bw")
	add(3, p66, 0x21, x.VINSERTPS, "Vx Hx Wx I", "w0 l128 nok m4")
	add(3, p66, 0x22, x.VPINSRD, "Vx Hx E I", "w0 l128 nok m4 dq")
	add(3, p66, 0x22, x.VPINSRQ, "Vx Hx Eq I", "w1 l128 nok m8 dq")
	for code, ops := range map[byte][4]x.Op{
		0x18: {x.VINSERTF32X4, x.VINSERTF64X2, x.VINSERTF32X8, x.VINSERTF64X4},
		0x38: {x.VINSERTI32X4, x.VINSERTI64X2, x.VINSERTI32X8, x.VINSERTI64X4},
	} {
		add(3, p66, code, ops[0], "V H Wx I", "w0 k4 l256+ whole")
		add(3, p66, code, ops[1], "V H Wx I", "w1 k8 l256+ whole dq")
		add(3, p66, code+2, ops[2], "V H Wy I", "w0 k4 l512 whole dq")
		add(3, p66, code+2, ops[3], "V H Wy I", "w1 k8 l512 whole")
	}
	for code, ops := range map[byte][4]x.Op{
		0x19: {x.VEXTRACTF32X4, x.VEXTRACTF64X2, x.VEXTRACTF32X8, x.VEXTRACTF64X4},
		0x39: {x.VEXTRACTI32X4, x.VEXTRACTI64X2, x.VEXTRACTI32X8, x.VEXTRACTI64X4},
	} {
		// The processor checks that all of the memory may be written,
		// whatever the opmask selects.
		add(3, p66, code, ops[0], "Wx V I", "w0 k4 l256+ whole")
		add(3, p66, code, ops[1], "Wx V I", "w1 k8 l256+ whole dq")
		add(3, p66, code+2, ops[2], "Wy V I", "w0 k4 l512 whole dq")
		add(3, p66, code+2, ops[3], "Wy V I", "w1 k8 l512 whole")
	}
	add(3, p66, 0x1d, x.VCVTPS2PH, "Wh V I", "w0 k2 sae")
	add(3, p66, 0x1e, x.VPCMPUD, "K H W I", "w0 b4 k4 noz")
	add(3, p66, 0x1e, x.VPCMPUQ, "K H W I", "w1 b8 k8 noz")
	add(3, p66, 0x1f, x.VPCMPD, "K H W I", "w0 b4 k4 noz")
	add(3, p66, 0x1f, x.VPCMPQ, "K H W I", "w1 b8 k8 noz")
	add(3, p66, 0x3e, x.VPCMPUB, "K H W I", "w0 k1 bw noz")
	add(3, p66, 0x3e, x.VPCMPUW, "K H W I", "w1 k2 bw noz")
	add(3, p66, 0x3f, x.VPCMPB, "K H W I", "w0 k1 bw noz")
	add(3, p66, 0x3f, x.VPCMPW, "K H W I", "w1 k2 bw noz")
	add(3, p66, 0x66, x.VFPCLASSPS, "K W I", "w0 b4 k4 dq noz")
	add(3, p66, 0x66, x.VFPCLASSPD, "K W I", "w1 b8 k8 dq noz")
	add(3, p66, 0x67, x.VFPCLASSSS, "K Wx I", "w0 lig k4 m4 dq noz")
	add(3, p66, 0x67, x.VFPCLASSSD, "K Wx I", "w1 lig k8 m8 dq noz")
}

func atoi8(s string) uint8 {
	n := 0
	for _, d := range s {
		n = n*10 + int(d-'0')
	}
	return uint8(n)
}

// IsEVEX reports whether i is an instruction of AVX-512 with an EVEX prefix.
func IsEVEX(i *x.Inst) bool { return i.Opcode>>24 == 0x62 }

// evexOf is the form of an instruction that decodeEVEX made, its opmask
// register (0 for none) and its vector length in bytes.
func evexOf(i *x.Inst) *evexForm { return &evexTable[i.Opcode&0xffff] }
func evexMask(i *x.Inst) int     { return int(i.Opcode >> 20 & 7) }
func evexVL(i *x.Inst) int       { return 16 << (i.Opcode >> 16 & 3) }

// evexSize is the bytes of a vector operand of size z at vector length vl:
// of a register, at least 16.
func evexSize(z uint8, vl int, register bool) int {
	switch z {
	case z128:
		return 16
	case z256:
		return 32
	}
	n := vl >> (z >> 4)
	if register {
		n = max(n, 16)
	}
	return n
}

// vecReg is the XMM, YMM or ZMM register n of size bytes.
func vecReg(n int, size int) x.Reg {
	switch size {
	case 32:
		return x.Y0 + x.Reg(n)
	case 64:
		return x.Z0 + x.Reg(n)
	}
	return x.X0 + x.Reg(n)
}

// decodeEVEX decodes the instruction whose EVEX prefix is at b[p], after
// the segment and address size prefixes b[:p].
func decodeEVEX(b []byte, p int) (x.Inst, error) {
	at := p + 4 // the opcode
	if len(b) <= at+1 {
		return x.Inst{}, x.ErrTruncated
	}
	p0, p1, p2 := b[p+1], b[p+2], b[p+3]
	r, xb, bb, r2 := ^p0>>7&1, ^p0>>6&1, ^p0>>5&1, ^p0>>4&1
	m := p0 & 7
	if p0&8 != 0 || m < 1 || m > 3 || p1&4 == 0 {
		return x.Inst{}, x.ErrUnrecognized
	}
	w, vvvv, pp := p1>>7, ^p1>>3&15, p1&3
	z, ll, bc, v2, aaa := p2>>7, p2>>5&3, p2>>4&1, ^p2>>3&1, p2&7
	code := b[at]
	modrm := b[at+1]
	mod, reg := modrm>>6, int8(modrm>>3&7)
	// The vector length: with registers and EVEX.b, that of 512 bits and
	// L'L the rounding. Otherwise L'L of 3 is no length, even where the
	// instruction ignores it.
	vl := 16 << ll
	if mod == 3 && bc != 0 {
		vl = 64
	} else if ll == 3 {
		return x.Inst{}, x.ErrUnrecognized
	}
	var f *evexForm
	var index uint16
	for _, k := range evexIndex[m-1][pp][code] {
		c := &evexTable[k]
		switch {
		case c.w == w0 && w != 0, c.w == w1 && w != 1:
		case c.digit >= 0 && c.digit != reg:
		case c.mod == 3 && mod != 3, c.mod == 0 && mod == 3:
		case c.vl != vlIG && c.vl&byte(vl>>4) == 0:
		default:
			f, index = c, k
		}
		if f != nil {
			break
		}
	}
	if f == nil {
		return x.Inst{}, x.ErrUnrecognized
	}
	if f.vl == vlIG {
		vl = 16
	}
	// EVEX.b, the opmask and EVEX.z where the form has none.
	switch {
	case bc != 0 && mod != 3 && f.bcst == 0,
		bc != 0 && mod == 3 && f.round == roundNone,
		aaa != 0 && f.elem == 0,
		aaa == 0 && f.flags&efNeedMask != 0,
		z != 0 && (aaa == 0 || f.flags&efNoZero != 0):
		return x.Inst{}, x.ErrUnrecognized
	}
	vsib, named := false, false
	for _, k := range f.args[:f.n] {
		switch k & 15 {
		case eH:
			named = true
		case eX:
			vsib = true
		case eM, eW:
			if k == f.args[0] && mod != 3 && z != 0 {
				// Zeros to memory.
				return x.Inst{}, x.ErrUnrecognized
			}
		case eK:
			// ModRM.reg names one of eight opmask registers: EVEX.R and
			// EVEX.R' have to be clear.
			if r != 0 || r2 != 0 {
				return x.Inst{}, x.ErrUnrecognized
			}
		case eG, eGq:
			if r2 != 0 {
				return x.Inst{}, x.ErrUnrecognized
			}
		}
	}
	if !named && (vvvv != 0 || v2 != 0 && !vsib) {
		return x.Inst{}, x.ErrUnrecognized
	}
	inst := x.Inst{Op: f.op, Mode: 64, AddrSize: 64,
		Opcode: 0x62<<24 | uint32(aaa)<<20 | uint32(vl>>5)<<16 | uint32(index)}
	inst.Zeroing = z != 0
	if mod == 3 && bc != 0 {
		inst.SAE = true
		inst.Rounding = -1
		if f.round == roundER {
			inst.Rounding = int8(ll)
		}
	}
	n := 0
	for _, v := range b[:p] {
		inst.Prefix[n] = x.Prefix(v)
		if v&0xf0 == 0x40 {
			inst.Prefix[n] |= x.PrefixIgnored
		} else if v == 0x67 {
			inst.AddrSize = 32
		}
		n++
	}
	inst.Prefix[n] = x.Prefix(b[p]) | x.PrefixImplicit
	length := at + 2
	var rm x.Arg
	memBytes := 0
	for _, k := range f.args[:f.n] {
		switch k & 15 {
		case eW, eM, eX:
			memBytes = evexSize(k&0xf0, vl, false)
		case eE, eEq:
			memBytes = 4
		}
	}
	if f.mem != 0 {
		memBytes = int(f.mem)
	}
	if mod != 3 {
		if bc != 0 {
			memBytes = int(f.bcst)
			inst.Broadcast = true
		}
		var buf [15]byte
		raw, delta := vexModRMBytes(buf[:], b, p, at+1, 0x48|r<<2|xb<<1|bb)
		mov, err := x.Decode(raw, 64)
		if err != nil || mov.Op != x.MOV {
			return x.Inst{}, x.ErrTruncated
		}
		length = mov.Len + delta
		mem := mov.Args[1].(x.Mem)
		if mod == 1 {
			// A displacement of 8 bits counts in units of the operand.
			scale := memBytes
			if f.disp != 0 {
				scale = int(f.disp)
			}
			mem.Disp *= int64(scale)
		}
		if vsib {
			// No SIB byte, or a vector index that is the destination, is
			// no instruction.
			if modrm&7 != 4 {
				return x.Inst{}, x.ErrUnrecognized
			}
			sib := b[at+2]
			index := sib>>3&7 | xb<<3 | v2<<4
			mem.Scale, mem.Index = 1<<(sib>>6), x.Reg(index)
			if f.args[0]&15 == eV && index == byte(reg)|r<<3|r2<<4 {
				return x.Inst{}, x.ErrUnrecognized
			}
		}
		rm = mem
	} else {
		rm = x.Reg(modrm&7 | bb<<3 | xb<<4)
	}
	imm := -1
	for _, k := range f.args[:f.n] {
		if k == eI {
			imm = length
			length++
		}
	}
	if length > len(b) {
		return x.Inst{}, x.ErrTruncated
	}
	if length > 15 {
		return x.Inst{}, x.ErrUnrecognized
	}
	inst.Len = length
	regNum := int(reg) | int(r)<<3 | int(r2)<<4
	for j, k := range f.args[:f.n] {
		var a x.Arg
		size := evexSize(k&0xf0, vl, true)
		switch k & 15 {
		case eV:
			a = vecReg(regNum, size)
		case eH:
			a = vecReg(int(vvvv)|int(v2)<<4, size)
		case eW, eU, eM:
			if mem, ok := rm.(x.Mem); ok {
				a = mem
				inst.MemBytes = memBytes
			} else {
				a = vecReg(int(rm.(x.Reg)), size)
			}
		case eK:
			a = x.K0 + x.Reg(reg)
		case eKU:
			a = x.K0 + x.Reg(modrm&7)
		case eE, eEq, eR, eRq:
			inst.DataSize = 32
			if k == eEq || k == eRq {
				inst.DataSize = 64
			}
			if mem, ok := rm.(x.Mem); ok {
				a = mem
				inst.MemBytes = memBytes
			} else if inst.DataSize == 32 {
				a = x.EAX + x.Reg(modrm&7|bb<<3)
			} else {
				a = x.RAX + x.Reg(modrm&7|bb<<3)
			}
		case eG:
			a, inst.DataSize = x.EAX+x.Reg(int(reg)|int(r)<<3), 32
		case eGq:
			a, inst.DataSize = x.RAX+x.Reg(int(reg)|int(r)<<3), 64
		case eI:
			a = x.Imm(b[imm])
		case eX:
			mem := rm.(x.Mem)
			mem.Index = vecReg(int(mem.Index), size)
			a = mem
			inst.MemBytes = memBytes
		}
		inst.Args[j] = a
	}
	return inst, nil
}
