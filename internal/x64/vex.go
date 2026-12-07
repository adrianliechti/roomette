package x64

import (
	"strings"

	x "golang.org/x/arch/x86/x86asm"
)

// The VEX prefix of AVX, AVX2, FMA and F16C. x86asm decodes VEX too, from
// tables that have every extension since and are not strict about the
// forms that fault: this decoder knows only the instructions of x86-64-v3
// and names them with x86asm's operations and registers. An instruction of
// 128 bits has XMM registers, one of 256 bits YMM registers.
//
// A decoded instruction keeps what the prefix said in its Opcode: 0xc4 in
// the top byte, then the map and the opcode byte, VEX.W in bit 7, the
// extension that it belongs to in bits 4 to 6, VEX.L in bit 2 and the
// implied prefix in bits 0 and 1.

// Operand kinds of a VEX form, in Intel order. A vector register is an XMM
// or a YMM register as VEX.L says, unless the kind ends in x: an XMM
// register whatever VEX.L is.
const (
	oV  = iota + 1 // ModRM.reg
	oVx            //
	oH             // VEX.vvvv
	oHx            //
	oW             // ModRM.rm: a register or memory
	oWx            //
	oU             // ModRM.rm: a register only
	oUx            //
	oM             // ModRM.rm: memory only
	oE             // ModRM.rm: a general register of 32 bits, or memory
	oEq            // of 64 bits, or memory
	oG             // ModRM.reg: a general register of 32 bits
	oGq            // of 64 bits
	oI             // a constant byte
	oL             // the vector register in bits 7:4 of the constant byte
	oX             // memory with a vector register of indexes (VSIB)
	oXx            //
	oK             // ModRM.reg: an opmask register of AVX-512
	oKH            // VEX.vvvv: an opmask register
	oKW            // ModRM.rm: an opmask register or memory
	oKU            // ModRM.rm: an opmask register only
	oR             // ModRM.rm: a general register of 32 bits only
	oRq            // of 64 bits only
)

// The extensions that a VEX instruction belongs to. vexInt is AVX's with
// VEX.L 0 and AVX2's with VEX.L 1: the integer instructions of SSE. The
// instructions of opmask registers are AVX-512's, of its foundation, DQ or
// BW.
const (
	vexAVX = iota
	vexAVX2
	vexFMA
	vexF16C
	vexInt
	vexAVX512F
	vexAVX512DQ
	vexAVX512BW
)

// What a form asks of VEX.L and VEX.W.
const (
	lAny = iota // 128 or 256 bits
	l0          // 128 bits only
	l1          // 256 bits only
	lIG         // ignored: the instruction is scalar, or of 128 bits
	wIG  = 0    // VEX.W ignored
	w0   = 1    // VEX.W must be 0
	w1   = 2    // VEX.W must be 1
)

// A vexForm is one instruction of a map, an opcode and an implied prefix.
// Of the forms of one opcode the first whose conditions hold is the
// instruction; if none does, the bytes are no instruction (#UD).
type vexForm struct {
	op    x.Op
	args  [4]uint8
	n     int      // operands
	mem   [2]uint8 // the bytes of a memory operand with VEX.L 0 and 1
	l, w  uint8
	digit int8 // ModRM.reg, or -1
	mod   int8 // -1: any, 3: registers only, 0: memory only
	feat  uint8
}

// vexForms has the forms by map (0f, 0f38, 0f3a), implied prefix (none,
// 66, f3, f2) and opcode.
var vexForms [3][4][256][]vexForm

// vexHasModRM is false for the one VEX opcode without a ModRM byte:
// VZEROUPPER and VZEROALL.
func vexHasModRM(m, code byte) bool { return m != 1 || code != 0x77 }

func init() {
	kinds := map[string]uint8{"V": oV, "Vx": oVx, "H": oH, "Hx": oHx, "W": oW, "Wx": oWx, "U": oU, "Ux": oUx,
		"M": oM, "E": oE, "Eq": oEq, "G": oG, "Gq": oGq, "I": oI, "L": oL, "X": oX, "Xx": oXx,
		"K": oK, "KH": oKH, "KW": oKW, "KU": oKU, "R": oR, "Rq": oRq}
	// add puts a form: m is the map, pp the implied prefix, args the
	// kinds of its operands and opts its conditions and memory size:
	// l0, l1, lig, w0, w1, /digit, the extension (avx2, int, fma,
	// f16c, f, dq, bw) and m<bytes> or m<bytes>,<bytes> for VEX.L 0 and 1.
	add := func(m, pp, code byte, op x.Op, args, opts string) {
		f := vexForm{op: op, digit: -1, mod: -1, mem: [2]uint8{16, 32}}
		for _, a := range strings.Fields(args) {
			k, ok := kinds[a]
			if !ok {
				panic("vex: operand " + a)
			}
			f.args[f.n] = k
			f.n++
			switch k {
			case oU, oUx, oKU, oR, oRq:
				f.mod = 3
			case oM, oX, oXx:
				f.mod = 0
			case oWx:
				f.mem = [2]uint8{16, 16}
			}
		}
		for _, o := range strings.Fields(opts) {
			switch {
			case o == "l0":
				f.l = l0
			case o == "l1":
				f.l = l1
			case o == "lig":
				f.l = lIG
			case o == "w0":
				f.w = w0
			case o == "w1":
				f.w = w1
			case o == "avx2":
				f.feat = vexAVX2
			case o == "int":
				f.feat = vexInt
			case o == "fma":
				f.feat = vexFMA
			case o == "f":
				f.feat = vexAVX512F
			case o == "dq":
				f.feat = vexAVX512DQ
			case o == "bw":
				f.feat = vexAVX512BW
			case o == "f16c":
				f.feat = vexF16C
			case o[0] == '/':
				f.digit = int8(o[1] - '0')
			case o[0] == 'm':
				var sizes [2]int
				n := 0
				for _, s := range strings.Split(o[1:], ",") {
					for _, d := range s {
						sizes[n] = sizes[n]*10 + int(d-'0')
					}
					n++
				}
				if n == 1 {
					sizes[1] = sizes[0]
				}
				f.mem = [2]uint8{uint8(sizes[0]), uint8(sizes[1])}
			default:
				panic("vex: option " + o)
			}
		}
		vexForms[m-1][pp][code] = append(vexForms[m-1][pp][code], f)
	}
	const np, p66, pf3, pf2 = 0, 1, 2, 3

	// The 0f map.
	for _, e := range []struct {
		code     byte
		ps, pd   x.Op
		ss, sd   x.Op
		vw, ssm4 bool // two operands; scalar forms of four and eight bytes
	}{
		{code: 0x51, ps: x.VSQRTPS, pd: x.VSQRTPD, ss: x.VSQRTSS, sd: x.VSQRTSD, vw: true},
		{code: 0x52, ps: x.VRSQRTPS, ss: x.VRSQRTSS, vw: true},
		{code: 0x53, ps: x.VRCPPS, ss: x.VRCPSS, vw: true},
		{code: 0x54, ps: x.VANDPS, pd: x.VANDPD},
		{code: 0x55, ps: x.VANDNPS, pd: x.VANDNPD},
		{code: 0x56, ps: x.VORPS, pd: x.VORPD},
		{code: 0x57, ps: x.VXORPS, pd: x.VXORPD},
		{code: 0x58, ps: x.VADDPS, pd: x.VADDPD, ss: x.VADDSS, sd: x.VADDSD},
		{code: 0x59, ps: x.VMULPS, pd: x.VMULPD, ss: x.VMULSS, sd: x.VMULSD},
		{code: 0x5c, ps: x.VSUBPS, pd: x.VSUBPD, ss: x.VSUBSS, sd: x.VSUBSD},
		{code: 0x5d, ps: x.VMINPS, pd: x.VMINPD, ss: x.VMINSS, sd: x.VMINSD},
		{code: 0x5e, ps: x.VDIVPS, pd: x.VDIVPD, ss: x.VDIVSS, sd: x.VDIVSD},
		{code: 0x5f, ps: x.VMAXPS, pd: x.VMAXPD, ss: x.VMAXSS, sd: x.VMAXSD},
	} {
		packed := "V H W"
		if e.vw {
			packed = "V W"
		}
		add(1, np, e.code, e.ps, packed, "")
		if e.pd != 0 {
			add(1, p66, e.code, e.pd, packed, "")
		}
		if e.ss != 0 {
			add(1, pf3, e.code, e.ss, "Vx Hx Wx", "lig m4")
		}
		if e.sd != 0 {
			add(1, pf2, e.code, e.sd, "Vx Hx Wx", "lig m8")
		}
	}
	add(1, np, 0x10, x.VMOVUPS, "V W", "")
	add(1, p66, 0x10, x.VMOVUPD, "V W", "")
	add(1, pf3, 0x10, x.VMOVSS, "Vx Hx Ux", "lig")
	add(1, pf3, 0x10, x.VMOVSS, "Vx M", "lig m4")
	add(1, pf2, 0x10, x.VMOVSD, "Vx Hx Ux", "lig")
	add(1, pf2, 0x10, x.VMOVSD, "Vx M", "lig m8")
	add(1, np, 0x11, x.VMOVUPS, "W V", "")
	add(1, p66, 0x11, x.VMOVUPD, "W V", "")
	add(1, pf3, 0x11, x.VMOVSS, "Ux Hx Vx", "lig")
	add(1, pf3, 0x11, x.VMOVSS, "M Vx", "lig m4")
	add(1, pf2, 0x11, x.VMOVSD, "Ux Hx Vx", "lig")
	add(1, pf2, 0x11, x.VMOVSD, "M Vx", "lig m8")
	add(1, np, 0x12, x.VMOVHLPS, "Vx Hx Ux", "l0")
	add(1, np, 0x12, x.VMOVLPS, "Vx Hx M", "l0 m8")
	add(1, p66, 0x12, x.VMOVLPD, "Vx Hx M", "l0 m8")
	add(1, pf3, 0x12, x.VMOVSLDUP, "V W", "")
	add(1, pf2, 0x12, x.VMOVDDUP, "V W", "m8,32")
	add(1, np, 0x13, x.VMOVLPS, "M Vx", "l0 m8")
	add(1, p66, 0x13, x.VMOVLPD, "M Vx", "l0 m8")
	add(1, np, 0x14, x.VUNPCKLPS, "V H W", "")
	add(1, p66, 0x14, x.VUNPCKLPD, "V H W", "")
	add(1, np, 0x15, x.VUNPCKHPS, "V H W", "")
	add(1, p66, 0x15, x.VUNPCKHPD, "V H W", "")
	add(1, np, 0x16, x.VMOVLHPS, "Vx Hx Ux", "l0")
	add(1, np, 0x16, x.VMOVHPS, "Vx Hx M", "l0 m8")
	add(1, p66, 0x16, x.VMOVHPD, "Vx Hx M", "l0 m8")
	add(1, pf3, 0x16, x.VMOVSHDUP, "V W", "")
	add(1, np, 0x17, x.VMOVHPS, "M Vx", "l0 m8")
	add(1, p66, 0x17, x.VMOVHPD, "M Vx", "l0 m8")
	add(1, np, 0x28, x.VMOVAPS, "V W", "")
	add(1, p66, 0x28, x.VMOVAPD, "V W", "")
	add(1, np, 0x29, x.VMOVAPS, "W V", "")
	add(1, p66, 0x29, x.VMOVAPD, "W V", "")
	add(1, pf3, 0x2a, x.VCVTSI2SS, "Vx Hx E", "lig w0 m4")
	add(1, pf3, 0x2a, x.VCVTSI2SS, "Vx Hx Eq", "lig w1 m8")
	add(1, pf2, 0x2a, x.VCVTSI2SD, "Vx Hx E", "lig w0 m4")
	add(1, pf2, 0x2a, x.VCVTSI2SD, "Vx Hx Eq", "lig w1 m8")
	add(1, np, 0x2b, x.VMOVNTPS, "M V", "")
	add(1, p66, 0x2b, x.VMOVNTPD, "M V", "")
	for code, ops := range map[byte][2]x.Op{0x2c: {x.VCVTTSS2SI, x.VCVTTSD2SI}, 0x2d: {x.VCVTSS2SI, x.VCVTSD2SI}} {
		add(1, pf3, code, ops[0], "G Wx", "lig w0 m4")
		add(1, pf3, code, ops[0], "Gq Wx", "lig w1 m4")
		add(1, pf2, code, ops[1], "G Wx", "lig w0 m8")
		add(1, pf2, code, ops[1], "Gq Wx", "lig w1 m8")
	}
	add(1, np, 0x2e, x.VUCOMISS, "Vx Wx", "lig m4")
	add(1, p66, 0x2e, x.VUCOMISD, "Vx Wx", "lig m8")
	add(1, np, 0x2f, x.VCOMISS, "Vx Wx", "lig m4")
	add(1, p66, 0x2f, x.VCOMISD, "Vx Wx", "lig m8")
	add(1, np, 0x50, x.VMOVMSKPS, "G U", "")
	add(1, p66, 0x50, x.VMOVMSKPD, "G U", "")
	add(1, np, 0x5a, x.VCVTPS2PD, "V Wx", "m8,16")
	add(1, p66, 0x5a, x.VCVTPD2PS, "Vx W", "")
	add(1, pf3, 0x5a, x.VCVTSS2SD, "Vx Hx Wx", "lig m4")
	add(1, pf2, 0x5a, x.VCVTSD2SS, "Vx Hx Wx", "lig m8")
	add(1, np, 0x5b, x.VCVTDQ2PS, "V W", "")
	add(1, p66, 0x5b, x.VCVTPS2DQ, "V W", "")
	add(1, pf3, 0x5b, x.VCVTTPS2DQ, "V W", "")
	for code, op := range map[byte]x.Op{
		0x60: x.VPUNPCKLBW, 0x61: x.VPUNPCKLWD, 0x62: x.VPUNPCKLDQ, 0x63: x.VPACKSSWB, 0x64: x.VPCMPGTB,
		0x65: x.VPCMPGTW, 0x66: x.VPCMPGTD, 0x67: x.VPACKUSWB, 0x68: x.VPUNPCKHBW, 0x69: x.VPUNPCKHWD,
		0x6a: x.VPUNPCKHDQ, 0x6b: x.VPACKSSDW, 0x6c: x.VPUNPCKLQDQ, 0x6d: x.VPUNPCKHQDQ,
		0x74: x.VPCMPEQB, 0x75: x.VPCMPEQW, 0x76: x.VPCMPEQD,
		0xd4: x.VPADDQ, 0xd5: x.VPMULLW, 0xd8: x.VPSUBUSB, 0xd9: x.VPSUBUSW, 0xda: x.VPMINUB, 0xdb: x.VPAND,
		0xdc: x.VPADDUSB, 0xdd: x.VPADDUSW, 0xde: x.VPMAXUB, 0xdf: x.VPANDN,
		0xe0: x.VPAVGB, 0xe3: x.VPAVGW, 0xe4: x.VPMULHUW, 0xe5: x.VPMULHW,
		0xe8: x.VPSUBSB, 0xe9: x.VPSUBSW, 0xea: x.VPMINSW, 0xeb: x.VPOR, 0xec: x.VPADDSB, 0xed: x.VPADDSW,
		0xee: x.VPMAXSW, 0xef: x.VPXOR, 0xf4: x.VPMULUDQ, 0xf5: x.VPMADDWD, 0xf6: x.VPSADBW,
		0xf8: x.VPSUBB, 0xf9: x.VPSUBW, 0xfa: x.VPSUBD, 0xfb: x.VPSUBQ, 0xfc: x.VPADDB, 0xfd: x.VPADDW, 0xfe: x.VPADDD,
	} {
		add(1, p66, code, op, "V H W", "int")
	}
	// Shifts by the count in an XMM register or memory.
	for code, op := range map[byte]x.Op{0xd1: x.VPSRLW, 0xd2: x.VPSRLD, 0xd3: x.VPSRLQ, 0xe1: x.VPSRAW, 0xe2: x.VPSRAD,
		0xf1: x.VPSLLW, 0xf2: x.VPSLLD, 0xf3: x.VPSLLQ} {
		add(1, p66, code, op, "V H Wx", "int")
	}
	add(1, p66, 0x6e, x.VMOVD, "Vx E", "l0 w0 m4")
	add(1, p66, 0x6e, x.VMOVQ, "Vx Eq", "l0 w1 m8")
	add(1, p66, 0x6f, x.VMOVDQA, "V W", "")
	add(1, pf3, 0x6f, x.VMOVDQU, "V W", "")
	add(1, p66, 0x70, x.VPSHUFD, "V W I", "int")
	add(1, pf3, 0x70, x.VPSHUFHW, "V W I", "int")
	add(1, pf2, 0x70, x.VPSHUFLW, "V W I", "int")
	// Shifts by a constant: ModRM.reg is part of the opcode.
	for _, s := range []struct {
		code  byte
		digit string
		op    x.Op
	}{
		{0x71, "/2", x.VPSRLW}, {0x71, "/4", x.VPSRAW}, {0x71, "/6", x.VPSLLW},
		{0x72, "/2", x.VPSRLD}, {0x72, "/4", x.VPSRAD}, {0x72, "/6", x.VPSLLD},
		{0x73, "/2", x.VPSRLQ}, {0x73, "/3", x.VPSRLDQ}, {0x73, "/6", x.VPSLLQ}, {0x73, "/7", x.VPSLLDQ},
	} {
		add(1, p66, s.code, s.op, "H U I", "int "+s.digit)
	}
	add(1, np, 0x77, x.VZEROUPPER, "", "l0")
	add(1, np, 0x77, x.VZEROALL, "", "l1")
	add(1, p66, 0x7c, x.VHADDPD, "V H W", "")
	add(1, pf2, 0x7c, x.VHADDPS, "V H W", "")
	add(1, p66, 0x7d, x.VHSUBPD, "V H W", "")
	add(1, pf2, 0x7d, x.VHSUBPS, "V H W", "")
	add(1, p66, 0x7e, x.VMOVD, "E Vx", "l0 w0 m4")
	add(1, p66, 0x7e, x.VMOVQ, "Eq Vx", "l0 w1 m8")
	add(1, pf3, 0x7e, x.VMOVQ, "Vx Wx", "l0 m8")
	add(1, p66, 0x7f, x.VMOVDQA, "W V", "")
	add(1, pf3, 0x7f, x.VMOVDQU, "W V", "")
	add(1, np, 0xae, x.VLDMXCSR, "M", "l0 m4 /2")
	add(1, np, 0xae, x.VSTMXCSR, "M", "l0 m4 /3")
	add(1, np, 0xc2, x.VCMPPS, "V H W I", "")
	add(1, p66, 0xc2, x.VCMPPD, "V H W I", "")
	add(1, pf3, 0xc2, x.VCMPSS, "Vx Hx Wx I", "lig m4")
	add(1, pf2, 0xc2, x.VCMPSD, "Vx Hx Wx I", "lig m8")
	add(1, p66, 0xc4, x.VPINSRW, "Vx Hx E I", "l0 m2")
	add(1, p66, 0xc5, x.VPEXTRW, "G Ux I", "l0")
	add(1, np, 0xc6, x.VSHUFPS, "V H W I", "")
	add(1, p66, 0xc6, x.VSHUFPD, "V H W I", "")
	add(1, p66, 0xd0, x.VADDSUBPD, "V H W", "")
	add(1, pf2, 0xd0, x.VADDSUBPS, "V H W", "")
	add(1, p66, 0xd6, x.VMOVQ, "Wx Vx", "l0 m8")
	add(1, p66, 0xd7, x.VPMOVMSKB, "G U", "int")
	add(1, p66, 0xe6, x.VCVTTPD2DQ, "Vx W", "")
	add(1, pf3, 0xe6, x.VCVTDQ2PD, "V Wx", "m8,16")
	add(1, pf2, 0xe6, x.VCVTPD2DQ, "Vx W", "")
	add(1, p66, 0xe7, x.VMOVNTDQ, "M V", "")
	add(1, pf2, 0xf0, x.VLDDQU, "V M", "")
	add(1, p66, 0xf7, x.VMASKMOVDQU, "Vx Ux", "l0")

	// The 0f38 map.
	for code, op := range map[byte]x.Op{
		0x00: x.VPSHUFB, 0x01: x.VPHADDW, 0x02: x.VPHADDD, 0x03: x.VPHADDSW, 0x04: x.VPMADDUBSW, 0x05: x.VPHSUBW,
		0x06: x.VPHSUBD, 0x07: x.VPHSUBSW, 0x08: x.VPSIGNB, 0x09: x.VPSIGNW, 0x0a: x.VPSIGND, 0x0b: x.VPMULHRSW,
		0x28: x.VPMULDQ, 0x29: x.VPCMPEQQ, 0x2b: x.VPACKUSDW, 0x37: x.VPCMPGTQ,
		0x38: x.VPMINSB, 0x39: x.VPMINSD, 0x3a: x.VPMINUW, 0x3b: x.VPMINUD, 0x3c: x.VPMAXSB, 0x3d: x.VPMAXSD,
		0x3e: x.VPMAXUW, 0x3f: x.VPMAXUD, 0x40: x.VPMULLD,
	} {
		add(2, p66, code, op, "V H W", "int")
	}
	add(2, p66, 0x0c, x.VPERMILPS, "V H W", "w0")
	add(2, p66, 0x0d, x.VPERMILPD, "V H W", "w0")
	add(2, p66, 0x0e, x.VTESTPS, "V W", "w0")
	add(2, p66, 0x0f, x.VTESTPD, "V W", "w0")
	add(2, p66, 0x13, x.VCVTPH2PS, "V Wx", "w0 m8,16 f16c")
	add(2, p66, 0x16, x.VPERMPS, "V H W", "w0 l1 avx2")
	add(2, p66, 0x17, x.VPTEST, "V W", "")
	add(2, p66, 0x18, x.VBROADCASTSS, "V Wx", "w0 m4")
	add(2, p66, 0x19, x.VBROADCASTSD, "V Wx", "w0 l1 m8")
	add(2, p66, 0x1a, x.VBROADCASTF128, "V M", "w0 l1 m16")
	add(2, p66, 0x1c, x.VPABSB, "V W", "int")
	add(2, p66, 0x1d, x.VPABSW, "V W", "int")
	add(2, p66, 0x1e, x.VPABSD, "V W", "int")
	for _, e := range []struct {
		code   byte
		sx, zx x.Op
		mem    string
	}{
		{0x20, x.VPMOVSXBW, x.VPMOVZXBW, "m8,16"}, {0x21, x.VPMOVSXBD, x.VPMOVZXBD, "m4,8"},
		{0x22, x.VPMOVSXBQ, x.VPMOVZXBQ, "m2,4"}, {0x23, x.VPMOVSXWD, x.VPMOVZXWD, "m8,16"},
		{0x24, x.VPMOVSXWQ, x.VPMOVZXWQ, "m4,8"}, {0x25, x.VPMOVSXDQ, x.VPMOVZXDQ, "m8,16"},
	} {
		add(2, p66, e.code, e.sx, "V Wx", "int "+e.mem)
		add(2, p66, e.code+0x10, e.zx, "V Wx", "int "+e.mem)
	}
	add(2, p66, 0x2a, x.VMOVNTDQA, "V M", "int")
	add(2, p66, 0x2c, x.VMASKMOVPS, "V H M", "w0")
	add(2, p66, 0x2d, x.VMASKMOVPD, "V H M", "w0")
	add(2, p66, 0x2e, x.VMASKMOVPS, "M H V", "w0")
	add(2, p66, 0x2f, x.VMASKMOVPD, "M H V", "w0")
	add(2, p66, 0x36, x.VPERMD, "V H W", "w0 l1 avx2")
	add(2, p66, 0x41, x.VPHMINPOSUW, "Vx Wx", "l0")
	add(2, p66, 0x45, x.VPSRLVD, "V H W", "w0 avx2")
	add(2, p66, 0x45, x.VPSRLVQ, "V H W", "w1 avx2")
	add(2, p66, 0x46, x.VPSRAVD, "V H W", "w0 avx2")
	add(2, p66, 0x47, x.VPSLLVD, "V H W", "w0 avx2")
	add(2, p66, 0x47, x.VPSLLVQ, "V H W", "w1 avx2")
	add(2, p66, 0x58, x.VPBROADCASTD, "V Wx", "w0 avx2 m4")
	add(2, p66, 0x59, x.VPBROADCASTQ, "V Wx", "w0 avx2 m8")
	add(2, p66, 0x5a, x.VBROADCASTI128, "V M", "w0 l1 avx2 m16")
	add(2, p66, 0x78, x.VPBROADCASTB, "V Wx", "w0 avx2 m1")
	add(2, p66, 0x79, x.VPBROADCASTW, "V Wx", "w0 avx2 m2")
	add(2, p66, 0x8c, x.VPMASKMOVD, "V H M", "w0 avx2")
	add(2, p66, 0x8c, x.VPMASKMOVQ, "V H M", "w1 avx2")
	add(2, p66, 0x8e, x.VPMASKMOVD, "M H V", "w0 avx2")
	add(2, p66, 0x8e, x.VPMASKMOVQ, "M H V", "w1 avx2")
	// Gathers: the memory operand's size is an element's.
	add(2, p66, 0x90, x.VPGATHERDD, "V X H", "w0 avx2 m4")
	add(2, p66, 0x90, x.VPGATHERDQ, "V Xx H", "w1 avx2 m8")
	add(2, p66, 0x91, x.VPGATHERQD, "Vx X Hx", "w0 avx2 m4")
	add(2, p66, 0x91, x.VPGATHERQQ, "V X H", "w1 avx2 m8")
	add(2, p66, 0x92, x.VGATHERDPS, "V X H", "w0 avx2 m4")
	add(2, p66, 0x92, x.VGATHERDPD, "V Xx H", "w1 avx2 m8")
	add(2, p66, 0x93, x.VGATHERQPS, "Vx X Hx", "w0 avx2 m4")
	add(2, p66, 0x93, x.VGATHERQPD, "V X H", "w1 avx2 m8")
	// FMA: VEX.W says single or double precision. The forms 132, 213
	// and 231 are 0x10 apart, each packed and then scalar.
	for _, f := range []struct {
		code byte
		ops  [3][4]x.Op // packed single, double, scalar single, double
	}{
		{0x96, [3][4]x.Op{{x.VFMADDSUB132PS, x.VFMADDSUB132PD}, {x.VFMADDSUB213PS, x.VFMADDSUB213PD}, {x.VFMADDSUB231PS, x.VFMADDSUB231PD}}},
		{0x97, [3][4]x.Op{{x.VFMSUBADD132PS, x.VFMSUBADD132PD}, {x.VFMSUBADD213PS, x.VFMSUBADD213PD}, {x.VFMSUBADD231PS, x.VFMSUBADD231PD}}},
		{0x98, [3][4]x.Op{{x.VFMADD132PS, x.VFMADD132PD, x.VFMADD132SS, x.VFMADD132SD},
			{x.VFMADD213PS, x.VFMADD213PD, x.VFMADD213SS, x.VFMADD213SD}, {x.VFMADD231PS, x.VFMADD231PD, x.VFMADD231SS, x.VFMADD231SD}}},
		{0x9a, [3][4]x.Op{{x.VFMSUB132PS, x.VFMSUB132PD, x.VFMSUB132SS, x.VFMSUB132SD},
			{x.VFMSUB213PS, x.VFMSUB213PD, x.VFMSUB213SS, x.VFMSUB213SD}, {x.VFMSUB231PS, x.VFMSUB231PD, x.VFMSUB231SS, x.VFMSUB231SD}}},
		{0x9c, [3][4]x.Op{{x.VFNMADD132PS, x.VFNMADD132PD, x.VFNMADD132SS, x.VFNMADD132SD},
			{x.VFNMADD213PS, x.VFNMADD213PD, x.VFNMADD213SS, x.VFNMADD213SD}, {x.VFNMADD231PS, x.VFNMADD231PD, x.VFNMADD231SS, x.VFNMADD231SD}}},
		{0x9e, [3][4]x.Op{{x.VFNMSUB132PS, x.VFNMSUB132PD, x.VFNMSUB132SS, x.VFNMSUB132SD},
			{x.VFNMSUB213PS, x.VFNMSUB213PD, x.VFNMSUB213SS, x.VFNMSUB213SD}, {x.VFNMSUB231PS, x.VFNMSUB231PD, x.VFNMSUB231SS, x.VFNMSUB231SD}}},
	} {
		for k, ops := range f.ops {
			code := f.code + 0x10*byte(k)
			add(2, p66, code, ops[0], "V H W", "w0 fma")
			add(2, p66, code, ops[1], "V H W", "w1 fma")
			if ops[2] != 0 {
				add(2, p66, code+1, ops[2], "Vx Hx Wx", "w0 lig m4 fma")
				add(2, p66, code+1, ops[3], "Vx Hx Wx", "w1 lig m8 fma")
			}
		}
	}

	// The 0f3a map.
	add(3, p66, 0x00, x.VPERMQ, "V W I", "w1 l1 avx2")
	add(3, p66, 0x01, x.VPERMPD, "V W I", "w1 l1 avx2")
	add(3, p66, 0x02, x.VPBLENDD, "V H W I", "w0 avx2")
	add(3, p66, 0x04, x.VPERMILPS, "V W I", "w0")
	add(3, p66, 0x05, x.VPERMILPD, "V W I", "w0")
	add(3, p66, 0x06, x.VPERM2F128, "V H W I", "w0 l1")
	add(3, p66, 0x08, x.VROUNDPS, "V W I", "")
	add(3, p66, 0x09, x.VROUNDPD, "V W I", "")
	add(3, p66, 0x0a, x.VROUNDSS, "Vx Hx Wx I", "lig m4")
	add(3, p66, 0x0b, x.VROUNDSD, "Vx Hx Wx I", "lig m8")
	add(3, p66, 0x0c, x.VBLENDPS, "V H W I", "")
	add(3, p66, 0x0d, x.VBLENDPD, "V H W I", "")
	add(3, p66, 0x0e, x.VPBLENDW, "V H W I", "int")
	add(3, p66, 0x0f, x.VPALIGNR, "V H W I", "int")
	add(3, p66, 0x14, x.VPEXTRB, "E Vx I", "l0 m1")
	add(3, p66, 0x15, x.VPEXTRW, "E Vx I", "l0 m2")
	add(3, p66, 0x16, x.VPEXTRD, "E Vx I", "l0 w0 m4")
	add(3, p66, 0x16, x.VPEXTRQ, "Eq Vx I", "l0 w1 m8")
	add(3, p66, 0x17, x.VEXTRACTPS, "E Vx I", "l0 m4")
	add(3, p66, 0x18, x.VINSERTF128, "V H Wx I", "w0 l1")
	add(3, p66, 0x19, x.VEXTRACTF128, "Wx V I", "w0 l1")
	add(3, p66, 0x1d, x.VCVTPS2PH, "Wx V I", "w0 m8,16 f16c")
	add(3, p66, 0x20, x.VPINSRB, "Vx Hx E I", "l0 m1")
	add(3, p66, 0x21, x.VINSERTPS, "Vx Hx Wx I", "l0 m4")
	add(3, p66, 0x22, x.VPINSRD, "Vx Hx E I", "l0 w0 m4")
	add(3, p66, 0x22, x.VPINSRQ, "Vx Hx Eq I", "l0 w1 m8")
	add(3, p66, 0x38, x.VINSERTI128, "V H Wx I", "w0 l1 avx2")
	add(3, p66, 0x39, x.VEXTRACTI128, "Wx V I", "w0 l1 avx2")
	add(3, p66, 0x40, x.VDPPS, "V H W I", "")
	add(3, p66, 0x41, x.VDPPD, "Vx Hx Wx I", "l0")
	add(3, p66, 0x42, x.VMPSADBW, "V H W I", "int")
	add(3, p66, 0x46, x.VPERM2I128, "V H W I", "w0 l1 avx2")
	add(3, p66, 0x4a, x.VBLENDVPS, "V H W L", "w0")
	add(3, p66, 0x4b, x.VBLENDVPD, "V H W L", "w0")
	add(3, p66, 0x4c, x.VPBLENDVB, "V H W L", "w0 int")
	add(3, p66, 0x60, x.VPCMPESTRM, "Vx Wx I", "l0")
	add(3, p66, 0x61, x.VPCMPESTRI, "Vx Wx I", "l0")
	add(3, p66, 0x62, x.VPCMPISTRM, "Vx Wx I", "l0")
	add(3, p66, 0x63, x.VPCMPISTRI, "Vx Wx I", "l0")

	// The opmask registers of AVX-512. Of each operation on them the
	// implied prefix and VEX.W say the width: none and W0 a word, 66 and W0
	// a byte, none and W1 a quadword, 66 and W1 a doubleword.
	for _, e := range []struct {
		code       byte
		b, w, d, q x.Op
		args, l    string
		wf         string // the extension of the operation on words
	}{
		{0x41, x.KANDB, x.KANDW, x.KANDD, x.KANDQ, "K KH KU", "l1", "f"},
		{0x42, x.KANDNB, x.KANDNW, x.KANDND, x.KANDNQ, "K KH KU", "l1", "f"},
		{0x44, x.KNOTB, x.KNOTW, x.KNOTD, x.KNOTQ, "K KU", "l0", "f"},
		{0x45, x.KORB, x.KORW, x.KORD, x.KORQ, "K KH KU", "l1", "f"},
		{0x46, x.KXNORB, x.KXNORW, x.KXNORD, x.KXNORQ, "K KH KU", "l1", "f"},
		{0x47, x.KXORB, x.KXORW, x.KXORD, x.KXORQ, "K KH KU", "l1", "f"},
		{0x4a, x.KADDB, x.KADDW, x.KADDD, x.KADDQ, "K KH KU", "l1", "dq"},
		{0x90, x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ, "K KW", "l0", "f"},
		{0x91, x.KMOVB, x.KMOVW, x.KMOVD, x.KMOVQ, "M K", "l0", "f"},
		{0x98, x.KORTESTB, x.KORTESTW, x.KORTESTD, x.KORTESTQ, "K KU", "l0", "f"},
		{0x99, x.KTESTB, x.KTESTW, x.KTESTD, x.KTESTQ, "K KU", "l0", "dq"},
	} {
		add(1, p66, e.code, e.b, e.args, e.l+" w0 dq m1")
		add(1, np, e.code, e.w, e.args, e.l+" w0 m2 "+e.wf)
		add(1, p66, e.code, e.d, e.args, e.l+" w1 bw m4")
		add(1, np, e.code, e.q, e.args, e.l+" w1 bw m8")
	}
	add(1, np, 0x4b, x.KUNPCKWD, "K KH KU", "l1 w0 bw")
	add(1, np, 0x4b, x.KUNPCKDQ, "K KH KU", "l1 w1 bw")
	add(1, p66, 0x4b, x.KUNPCKBW, "K KH KU", "l1 w0 f")
	add(1, p66, 0x92, x.KMOVB, "K R", "l0 w0 dq")
	add(1, np, 0x92, x.KMOVW, "K R", "l0 w0 f")
	add(1, pf2, 0x92, x.KMOVD, "K R", "l0 w0 bw")
	add(1, pf2, 0x92, x.KMOVQ, "K Rq", "l0 w1 bw")
	add(1, p66, 0x93, x.KMOVB, "G KU", "l0 w0 dq")
	add(1, np, 0x93, x.KMOVW, "G KU", "l0 w0 f")
	add(1, pf2, 0x93, x.KMOVD, "G KU", "l0 w0 bw")
	add(1, pf2, 0x93, x.KMOVQ, "Gq KU", "l0 w1 bw")
	add(3, p66, 0x30, x.KSHIFTRB, "K KU I", "l0 w0 dq")
	add(3, p66, 0x30, x.KSHIFTRW, "K KU I", "l0 w1 f")
	add(3, p66, 0x31, x.KSHIFTRD, "K KU I", "l0 w0 bw")
	add(3, p66, 0x31, x.KSHIFTRQ, "K KU I", "l0 w1 bw")
	add(3, p66, 0x32, x.KSHIFTLB, "K KU I", "l0 w0 dq")
	add(3, p66, 0x32, x.KSHIFTLW, "K KU I", "l0 w1 f")
	add(3, p66, 0x33, x.KSHIFTLD, "K KU I", "l0 w0 bw")
	add(3, p66, 0x33, x.KSHIFTLQ, "K KU I", "l0 w1 bw")
}

// vexAfterPrefix reports whether b, which starts with a legacy or REX
// prefix, goes on to a VEX prefix that one of them makes no instruction:
// an operand size, repeat or lock prefix, or a REX prefix right in front
// of it.
func vexAfterPrefix(b []byte) bool {
	bad := false
	for i, v := range b[:min(15, len(b))] {
		switch {
		case v == 0x66 || v == 0xf0 || v == 0xf2 || v == 0xf3:
			bad = true
		case v == 0x26 || v == 0x2e || v == 0x36 || v == 0x3e || v == 0x64 || v == 0x65 || v == 0x67:
		case v&0xf0 == 0x40:
			// A REX prefix counts only right in front of the opcode.
			if i+1 < len(b) && (b[i+1] == 0xc4 || b[i+1] == 0xc5) {
				return true
			}
		default:
			return bad && (v == 0xc4 || v == 0xc5)
		}
	}
	return false
}

// vexL, vexW and vexFeature are what an instruction that decodeVEX made
// says of VEX.L, VEX.W and its extension.
func vexL(i *x.Inst) int       { return int(i.Opcode >> 2 & 1) }
func vexW(i *x.Inst) bool      { return i.Opcode>>7&1 != 0 }
func vexFeature(i *x.Inst) int { return int(i.Opcode >> 4 & 7) }

// IsVEX reports whether i is an instruction of AVX, AVX2, FMA or F16C.
func IsVEX(i *x.Inst) bool { return i.Opcode>>24 == 0xc4 }

// vexModRMBytes substitutes a MOV with the same addressing bytes for x86asm.
// Adding delta to a MOV offset gives its position in the original instruction.
func vexModRMBytes(buf, b []byte, vexAt, modrmAt int, rex byte) (mov []byte, delta int) {
	n := 0
	for _, v := range b[:vexAt] {
		if v&0xf0 != 0x40 { // a REX before a segment or address-size prefix is ignored
			buf[n] = v
			n++
		}
	}
	buf[n], buf[n+1] = rex, 0x8b
	n += 2
	k := copy(buf[n:], b[modrmAt:])
	return buf[:n+k], modrmAt - n
}

// decodeVEX decodes the instruction whose VEX prefix is at b[p], after the
// segment and address size prefixes b[:p].
func decodeVEX(b []byte, p int) (x.Inst, error) {
	three := b[p] == 0xc4
	at := p + 2 // the opcode
	if three {
		at++
	}
	if len(b) <= at {
		return x.Inst{}, x.ErrTruncated
	}
	var r, xb, bb, w, m, vvvv, l, pp byte
	if three {
		b1, b2 := b[p+1], b[p+2]
		r, xb, bb, m = ^b1>>7&1, ^b1>>6&1, ^b1>>5&1, b1&31
		w, vvvv, l, pp = b2>>7, ^b2>>3&15, b2>>2&1, b2&3
	} else {
		b1 := b[p+1]
		r, m = ^b1>>7&1, 1
		vvvv, l, pp = ^b1>>3&15, b1>>2&1, b1&3
	}
	if m < 1 || m > 3 {
		return x.Inst{}, x.ErrUnrecognized
	}
	if three && m != 1 {
		if inst, ok, err := decodeBMI(b, p); ok {
			return inst, err
		}
	}
	code := b[at]
	forms := vexForms[m-1][pp][code]
	if len(forms) == 0 {
		return x.Inst{}, x.ErrUnrecognized
	}
	modrm := byte(0xc0)
	hasModRM := vexHasModRM(m, code)
	if hasModRM {
		if len(b) <= at+1 {
			return x.Inst{}, x.ErrTruncated
		}
		modrm = b[at+1]
	}
	mod, reg := modrm>>6, int8(modrm>>3&7)
	var f *vexForm
	for k := range forms {
		c := &forms[k]
		switch {
		case c.l == l0 && l != 0, c.l == l1 && l != 1:
		case c.w == w0 && w != 0, c.w == w1 && w != 1:
		case c.digit >= 0 && c.digit != reg:
		case c.mod == 3 && mod != 3, c.mod == 0 && mod == 3:
		default:
			f = c
		}
		if f != nil {
			break
		}
	}
	if f == nil {
		return x.Inst{}, x.ErrUnrecognized
	}
	vsib, named := false, false
	for _, k := range f.args[:f.n] {
		switch k {
		case oH, oHx:
			named = true
		case oX, oXx:
			vsib, named = true, true
		case oK, oKH:
			// There are eight opmask registers: VEX.R and the high bit
			// of VEX.vvvv that would name others have to be clear.
			if k == oK && r != 0 || k == oKH && vvvv > 7 {
				return x.Inst{}, x.ErrUnrecognized
			}
			named = named || k == oKH
		}
	}
	if !named && vvvv != 0 {
		return x.Inst{}, x.ErrUnrecognized
	}
	feat := f.feat
	if feat == vexInt {
		feat = vexAVX + l
	}
	if f.op == x.VBROADCASTSS || f.op == x.VBROADCASTSD {
		if mod == 3 {
			feat = vexAVX2
		}
	}
	inst := x.Inst{Op: f.op, Mode: 64, AddrSize: 64,
		Opcode: 0xc4<<24 | uint32(m)<<16 | uint32(code)<<8 | uint32(w)<<7 | uint32(feat)<<4 | uint32(l)<<2 | uint32(pp)}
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
	length := at + 1
	var rm x.Arg
	if mod != 3 {
		var buf [15]byte
		raw, delta := vexModRMBytes(buf[:], b, p, at+1, 0x48|r<<2|xb<<1|bb)
		mov, err := x.Decode(raw, 64)
		if err != nil || mov.Op != x.MOV {
			return x.Inst{}, x.ErrTruncated
		}
		length = mov.Len + delta
		rm = mov.Args[1]
		if vsib {
			// No SIB byte, or a vector index that is the destination or
			// the mask, is no instruction.
			mem := rm.(x.Mem)
			if modrm&7 != 4 {
				return x.Inst{}, x.ErrUnrecognized
			}
			sib := b[at+2]
			index := sib>>3&7 | xb<<3
			mem.Scale, mem.Index = 1<<(sib>>6), x.Reg(index)
			rm = mem
			if index == byte(reg)|r<<3 || index == vvvv || vvvv == byte(reg)|r<<3 {
				return x.Inst{}, x.ErrUnrecognized
			}
		}
	} else if hasModRM {
		rm = x.RAX + x.Reg(modrm&7|bb<<3)
		length++
	}
	imm := -1
	for _, k := range f.args[:f.n] {
		if k == oI || k == oL {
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
	vector := func(n byte, wide bool) x.Reg {
		if wide && l == 1 && f.l != lIG {
			return x.Y0 + x.Reg(n)
		}
		return x.X0 + x.Reg(n)
	}
	regNum := byte(reg) | r<<3
	for j, k := range f.args[:f.n] {
		var a x.Arg
		switch k {
		case oV, oVx:
			a = vector(regNum, k == oV)
		case oH, oHx:
			a = vector(vvvv, k == oH)
		case oW, oWx, oU, oUx, oM:
			if m, ok := rm.(x.Mem); ok {
				a = m
				inst.MemBytes = int(f.mem[l])
			} else {
				a = vector(byte(rm.(x.Reg)-x.RAX), k == oW || k == oU)
			}
		case oE, oEq:
			inst.DataSize = 32
			if k == oEq {
				inst.DataSize = 64
			}
			if m, ok := rm.(x.Mem); ok {
				a = m
				inst.MemBytes = int(f.mem[l])
			} else if k == oE {
				a = rm.(x.Reg) - x.RAX + x.EAX
			} else {
				a = rm
			}
		case oG:
			a, inst.DataSize = x.EAX+x.Reg(regNum), 32
		case oGq:
			a, inst.DataSize = x.RAX+x.Reg(regNum), 64
		case oI:
			a = x.Imm(b[imm])
		case oL:
			a = vector(b[imm]>>4, true)
		case oX, oXx:
			mem := rm.(x.Mem)
			mem.Index = vector(byte(mem.Index), k == oX)
			a = mem
			inst.MemBytes = int(f.mem[0])
		case oK:
			a = x.K0 + x.Reg(reg)
		case oKH:
			a = x.K0 + x.Reg(vvvv&7)
		case oKW, oKU:
			if m, ok := rm.(x.Mem); ok {
				a = m
				inst.MemBytes = int(f.mem[0])
			} else {
				a = x.K0 + x.Reg(modrm&7)
			}
		case oR:
			a, inst.DataSize = rm.(x.Reg)-x.RAX+x.EAX, 32
		case oRq:
			a, inst.DataSize = rm, 64
		}
		inst.Args[j] = a
	}
	switch f.op {
	case x.VPCMPESTRI, x.VPCMPESTRM:
		// VEX.W says how wide the lengths in RAX and RDX are.
		inst.DataSize = 32
		if w != 0 {
			inst.DataSize = 64
		}
	}
	return inst, nil
}
