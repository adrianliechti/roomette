package x64

import (
	x "golang.org/x/arch/x86/x86asm"
)

// The instructions of AVX and AVX2 that the interpreter runs, decoded by
// vex.go. Most of them are an instruction of SSE on each 128-bit lane of
// their operands, with a first source in VEX.vvvv instead of the
// destination: VEXSSE lists those, and sse runs the instruction of SSE on
// each lane. What has no such instruction is here.
//
// A VEX instruction that writes an XMM register clears the upper half of
// its YMM register; one of SSE leaves it as it is. VEX instructions take
// memory at any alignment, but for the moves that say aligned (MOVAPS,
// MOVAPD, MOVDQA and the non-temporal ones), which want the operand's own.

// vec is a value of a VEX or EVEX operand, of 64 bytes at most: one of
// fewer is in the low bytes.
type vec [64]byte

// VectorReg is the number of the XMM, YMM or ZMM register that a names,
// and its size in bytes.
func VectorReg(a x.Arg) (n, size int, ok bool) {
	r, isReg := a.(x.Reg)
	switch {
	case !isReg:
	case r >= x.X0 && r <= x.X31:
		return int(r - x.X0), 16, true
	case r >= x.Y0 && r <= x.Y31:
		return int(r - x.Y0), 32, true
	case r >= x.Z0 && r <= x.Z31:
		return int(r - x.Z0), 64, true
	}
	return 0, 0, false
}

// VEXEnabled reports whether the guest CPU offers the instruction's
// extension. isaClosure ensures that every VEX extension requires AVX.
func (c *CPU) VEXEnabled(i *x.Inst) bool {
	switch vexFeature(i) {
	case vexAVX2:
		return c.isa&isaAVX2 != 0
	case vexFMA:
		return c.isa&isaFMA != 0
	case vexF16C:
		return c.isa&isaF16C != 0
	case vexAVX512F:
		return c.isa&isaAVX512F != 0
	case vexAVX512DQ:
		return c.isa&isaAVX512DQ != 0
	case vexAVX512BW:
		return c.isa&isaAVX512BW != 0
	}
	return c.isa&isaAVX != 0
}

// vread reads a VEX or EVEX operand into the low bytes of a vec: a vector
// register, the memory that the instruction says how much of (evexLoad for
// EVEX), a general register or a constant.
func (c *CPU) vread(a x.Arg) (v vec, ok bool) {
	if c.event != running {
		return v, false
	}
	switch t := a.(type) {
	case x.Reg:
		if n, size, ok := VectorReg(t); ok {
			copy(v[:size], c.r.zmm[n][:size])
			return v, true
		}
		if _, w, _ := RegInfo(t); w != 0 {
			le.PutUint64(v[:], c.reg(t))
			return v, true
		}
	case x.Mem:
		if IsEVEX(c.inst) {
			return c.evexLoad(t)
		}
		n := c.inst.MemBytes
		return v, n <= 64 && c.transfer(c.address(t, true), v[:n], false)
	case x.Imm:
		v[0] = byte(t)
		return v, true
	}
	return v, false
}

// aligned faults (#GP) unless a, if it is memory, is aligned to its size.
func (c *CPU) aligned(a x.Arg) bool {
	if m, ok := a.(x.Mem); ok && c.address(m, true)&uint64(c.inst.MemBytes-1) != 0 {
		c.event, c.addr = gpf, c.r.rip
		return false
	}
	return true
}

// vwrite writes v to a VEX or EVEX operand: a vector register and zeros
// above it in its ZMM register, as much memory as the instruction says, or
// a general register. An EVEX instruction writes the elements that its
// opmask selects (evexStore).
func (c *CPU) vwrite(a x.Arg, v vec) bool {
	if c.event != running {
		return true
	}
	if IsEVEX(c.inst) {
		return c.evexStore(a, v)
	}
	switch t := a.(type) {
	case x.Reg:
		if n, size, ok := VectorReg(t); ok {
			copy(c.r.zmm[n][:size], v[:size])
			clear(c.r.zmm[n][size:])
			return true
		}
		if _, w, _ := RegInfo(t); w != 0 {
			return c.write(t, w, le.Uint64(v[:]))
		}
	case x.Mem:
		c.transfer(c.address(t, true), v[:c.inst.MemBytes], true)
		return true
	}
	return false
}

// vexSize is how many bytes the vector operand a has: a register's, or
// what the instruction says of memory.
func (c *CPU) vexSize(a x.Arg) int {
	if _, size, ok := VectorReg(a); ok {
		return size
	}
	return c.inst.MemBytes
}

// An SSEForm is the instruction of SSE that a VEX instruction is on each
// lane. shift is how far its constant moves right for the second lane,
// where it has a bit for each element of the whole.
type SSEForm struct {
	Op    x.Op
	Shift uint8
}

var VEXSSE = map[x.Op]SSEForm{
	x.VPADDB: {Op: x.PADDB}, x.VPADDW: {Op: x.PADDW}, x.VPADDD: {Op: x.PADDD}, x.VPADDQ: {Op: x.PADDQ},
	x.VPSUBB: {Op: x.PSUBB}, x.VPSUBW: {Op: x.PSUBW}, x.VPSUBD: {Op: x.PSUBD}, x.VPSUBQ: {Op: x.PSUBQ},
	x.VPADDSB: {Op: x.PADDSB}, x.VPADDSW: {Op: x.PADDSW}, x.VPADDUSB: {Op: x.PADDUSB}, x.VPADDUSW: {Op: x.PADDUSW},
	x.VPSUBSB: {Op: x.PSUBSB}, x.VPSUBSW: {Op: x.PSUBSW}, x.VPSUBUSB: {Op: x.PSUBUSB}, x.VPSUBUSW: {Op: x.PSUBUSW},
	x.VPMULLW: {Op: x.PMULLW}, x.VPMULHW: {Op: x.PMULHW}, x.VPMULHUW: {Op: x.PMULHUW}, x.VPMULUDQ: {Op: x.PMULUDQ},
	x.VPMADDWD: {Op: x.PMADDWD}, x.VPSADBW: {Op: x.PSADBW}, x.VPAVGB: {Op: x.PAVGB}, x.VPAVGW: {Op: x.PAVGW},
	x.VPMINUB: {Op: x.PMINUB}, x.VPMAXUB: {Op: x.PMAXUB}, x.VPMINSW: {Op: x.PMINSW}, x.VPMAXSW: {Op: x.PMAXSW},
	x.VPCMPEQB: {Op: x.PCMPEQB}, x.VPCMPEQW: {Op: x.PCMPEQW}, x.VPCMPEQD: {Op: x.PCMPEQD},
	x.VPCMPGTB: {Op: x.PCMPGTB}, x.VPCMPGTW: {Op: x.PCMPGTW}, x.VPCMPGTD: {Op: x.PCMPGTD},
	x.VPAND: {Op: x.PAND}, x.VPANDN: {Op: x.PANDN}, x.VPOR: {Op: x.POR}, x.VPXOR: {Op: x.PXOR},
	x.VPUNPCKLBW: {Op: x.PUNPCKLBW}, x.VPUNPCKLWD: {Op: x.PUNPCKLWD}, x.VPUNPCKLDQ: {Op: x.PUNPCKLDQ}, x.VPUNPCKLQDQ: {Op: x.PUNPCKLQDQ},
	x.VPUNPCKHBW: {Op: x.PUNPCKHBW}, x.VPUNPCKHWD: {Op: x.PUNPCKHWD}, x.VPUNPCKHDQ: {Op: x.PUNPCKHDQ}, x.VPUNPCKHQDQ: {Op: x.PUNPCKHQDQ},
	x.VPACKSSWB: {Op: x.PACKSSWB}, x.VPACKSSDW: {Op: x.PACKSSDW}, x.VPACKUSWB: {Op: x.PACKUSWB}, x.VPACKUSDW: {Op: x.PACKUSDW},
	x.VPSHUFD: {Op: x.PSHUFD}, x.VPSHUFHW: {Op: x.PSHUFHW}, x.VPSHUFLW: {Op: x.PSHUFLW},
	x.VPSLLW: {Op: x.PSLLW}, x.VPSLLD: {Op: x.PSLLD}, x.VPSLLQ: {Op: x.PSLLQ}, x.VPSRLW: {Op: x.PSRLW},
	x.VPSRLD: {Op: x.PSRLD}, x.VPSRLQ: {Op: x.PSRLQ}, x.VPSRAW: {Op: x.PSRAW}, x.VPSRAD: {Op: x.PSRAD},
	x.VPSLLDQ: {Op: x.PSLLDQ}, x.VPSRLDQ: {Op: x.PSRLDQ},
	x.VPSHUFB: {Op: x.PSHUFB}, x.VPHADDW: {Op: x.PHADDW}, x.VPHADDD: {Op: x.PHADDD}, x.VPHADDSW: {Op: x.PHADDSW},
	x.VPHSUBW: {Op: x.PHSUBW}, x.VPHSUBD: {Op: x.PHSUBD}, x.VPHSUBSW: {Op: x.PHSUBSW}, x.VPMADDUBSW: {Op: x.PMADDUBSW},
	x.VPMULHRSW: {Op: x.PMULHRSW}, x.VPSIGNB: {Op: x.PSIGNB}, x.VPSIGNW: {Op: x.PSIGNW}, x.VPSIGND: {Op: x.PSIGND},
	x.VPABSB: {Op: x.PABSB}, x.VPABSW: {Op: x.PABSW}, x.VPABSD: {Op: x.PABSD}, x.VPALIGNR: {Op: x.PALIGNR},
	x.VPBLENDW: {Op: x.PBLENDW}, x.VPBLENDVB: {Op: x.PBLENDVB},
	x.VPMINSB: {Op: x.PMINSB}, x.VPMINSD: {Op: x.PMINSD}, x.VPMINUW: {Op: x.PMINUW}, x.VPMINUD: {Op: x.PMINUD},
	x.VPMAXSB: {Op: x.PMAXSB}, x.VPMAXSD: {Op: x.PMAXSD}, x.VPMAXUW: {Op: x.PMAXUW}, x.VPMAXUD: {Op: x.PMAXUD},
	x.VPMULDQ: {Op: x.PMULDQ}, x.VPMULLD: {Op: x.PMULLD}, x.VPCMPEQQ: {Op: x.PCMPEQQ}, x.VPCMPGTQ: {Op: x.PCMPGTQ},
	x.VMPSADBW: {Op: x.MPSADBW, Shift: 3}, x.VPHMINPOSUW: {Op: x.PHMINPOSUW},
	// Logic, shuffles, blends and moves of floating-point data, which
	// compute nothing.
	x.VANDPS: {Op: x.ANDPS}, x.VANDPD: {Op: x.ANDPD}, x.VANDNPS: {Op: x.ANDNPS}, x.VANDNPD: {Op: x.ANDNPD},
	x.VORPS: {Op: x.ORPS}, x.VORPD: {Op: x.ORPD}, x.VXORPS: {Op: x.XORPS}, x.VXORPD: {Op: x.XORPD},
	x.VUNPCKLPS: {Op: x.UNPCKLPS}, x.VUNPCKLPD: {Op: x.UNPCKLPD}, x.VUNPCKHPS: {Op: x.UNPCKHPS}, x.VUNPCKHPD: {Op: x.UNPCKHPD},
	x.VSHUFPS: {Op: x.SHUFPS}, x.VSHUFPD: {Op: x.SHUFPD, Shift: 2},
	x.VBLENDPS: {Op: x.BLENDPS, Shift: 4}, x.VBLENDPD: {Op: x.BLENDPD, Shift: 2},
	x.VBLENDVPS: {Op: x.BLENDVPS}, x.VBLENDVPD: {Op: x.BLENDVPD},
	x.VMOVSLDUP: {Op: x.MOVSLDUP}, x.VMOVSHDUP: {Op: x.MOVSHDUP}, x.VMOVDDUP: {Op: x.MOVDDUP},
	// Floating point, as SSE computes it on each lane, and the scalar
	// forms, whose first source gives the rest of the destination.
	x.VADDPS: {Op: x.ADDPS}, x.VADDPD: {Op: x.ADDPD}, x.VSUBPS: {Op: x.SUBPS}, x.VSUBPD: {Op: x.SUBPD},
	x.VMULPS: {Op: x.MULPS}, x.VMULPD: {Op: x.MULPD}, x.VDIVPS: {Op: x.DIVPS}, x.VDIVPD: {Op: x.DIVPD},
	x.VMINPS: {Op: x.MINPS}, x.VMINPD: {Op: x.MINPD}, x.VMAXPS: {Op: x.MAXPS}, x.VMAXPD: {Op: x.MAXPD},
	x.VSQRTPS: {Op: x.SQRTPS}, x.VSQRTPD: {Op: x.SQRTPD}, x.VRSQRTPS: {Op: x.RSQRTPS}, x.VRCPPS: {Op: x.RCPPS},
	x.VHADDPS: {Op: x.HADDPS}, x.VHADDPD: {Op: x.HADDPD}, x.VHSUBPS: {Op: x.HSUBPS}, x.VHSUBPD: {Op: x.HSUBPD},
	x.VADDSUBPS: {Op: x.ADDSUBPS}, x.VADDSUBPD: {Op: x.ADDSUBPD},
	x.VROUNDPS: {Op: x.ROUNDPS}, x.VROUNDPD: {Op: x.ROUNDPD},
	x.VCVTDQ2PS: {Op: x.CVTDQ2PS}, x.VCVTPS2DQ: {Op: x.CVTPS2DQ}, x.VCVTTPS2DQ: {Op: x.CVTTPS2DQ},
	x.VADDSS: {Op: x.ADDSS}, x.VADDSD: {Op: x.ADDSD}, x.VSUBSS: {Op: x.SUBSS}, x.VSUBSD: {Op: x.SUBSD},
	x.VMULSS: {Op: x.MULSS}, x.VMULSD: {Op: x.MULSD}, x.VDIVSS: {Op: x.DIVSS}, x.VDIVSD: {Op: x.DIVSD},
	x.VMINSS: {Op: x.MINSS}, x.VMINSD: {Op: x.MINSD}, x.VMAXSS: {Op: x.MAXSS}, x.VMAXSD: {Op: x.MAXSD},
	x.VSQRTSS: {Op: x.SQRTSS}, x.VSQRTSD: {Op: x.SQRTSD}, x.VRSQRTSS: {Op: x.RSQRTSS}, x.VRCPSS: {Op: x.RCPSS},
	x.VROUNDSS: {Op: x.ROUNDSS}, x.VROUNDSD: {Op: x.ROUNDSD}, x.VCVTSS2SD: {Op: x.CVTSS2SD}, x.VCVTSD2SS: {Op: x.CVTSD2SS},
	x.VCOMISS: {Op: x.COMISS}, x.VCOMISD: {Op: x.COMISD}, x.VUCOMISS: {Op: x.UCOMISS}, x.VUCOMISD: {Op: x.UCOMISD},
}

// vexOwn is the VEX instructions that avx and avx2 run without an
// instruction of SSE.
var vexOwn = append([]x.Op{
	x.VZEROUPPER, x.VZEROALL, x.VMOVAPS, x.VMOVAPD, x.VMOVDQA, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQ, x.VMOVNTDQA,
	x.VMOVUPS, x.VMOVUPD, x.VMOVDQU, x.VLDDQU, x.VMOVSS, x.VMOVSD, x.VMOVLPS, x.VMOVLPD, x.VMOVHPS, x.VMOVHPD,
	x.VMOVHLPS, x.VMOVLHPS, x.VMOVD, x.VMOVQ, x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS,
	x.VPINSRB, x.VPINSRW, x.VPINSRD, x.VPINSRQ, x.VINSERTPS, x.VPMOVMSKB, x.VMOVMSKPS, x.VMOVMSKPD,
	x.VPTEST, x.VTESTPS, x.VTESTPD, x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
	x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ,
	x.VPCMPESTRI, x.VPCMPESTRM, x.VPCMPISTRI, x.VPCMPISTRM, x.VLDMXCSR, x.VSTMXCSR, x.VMASKMOVDQU,
	x.VBROADCASTSS, x.VBROADCASTSD, x.VPBROADCASTB, x.VPBROADCASTW, x.VPBROADCASTD, x.VPBROADCASTQ,
	x.VBROADCASTF128, x.VBROADCASTI128, x.VINSERTF128, x.VINSERTI128, x.VEXTRACTF128, x.VEXTRACTI128,
	x.VPERM2F128, x.VPERM2I128, x.VPERMILPS, x.VPERMILPD, x.VPERMD, x.VPERMPS, x.VPERMQ, x.VPERMPD, x.VPBLENDD,
	x.VPSLLVD, x.VPSLLVQ, x.VPSRLVD, x.VPSRLVQ, x.VPSRAVD, x.VMASKMOVPS, x.VMASKMOVPD, x.VPMASKMOVD, x.VPMASKMOVQ,
	x.VPGATHERDD, x.VPGATHERDQ, x.VPGATHERQD, x.VPGATHERQQ, x.VGATHERDPS, x.VGATHERDPD, x.VGATHERQPS, x.VGATHERQPD,
	// Floating point: avx_fp.go, fma.go and f16c.go.
	x.VDPPS, x.VDPPD, x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD, x.VCVTPS2PD, x.VCVTPD2PS, x.VCVTDQ2PD, x.VCVTPD2DQ, x.VCVTTPD2DQ,
	x.VCVTSI2SS, x.VCVTSI2SD, x.VCVTSS2SI, x.VCVTSD2SI, x.VCVTTSS2SI, x.VCVTTSD2SI, x.VCVTPH2PS, x.VCVTPS2PH,
}, fmaOps...)

// vexInterpreted reports whether the interpreter runs the VEX instruction
// op. What it does not run yet the guest cannot be offered, and the
// translator does not run either.
func vexInterpreted(op x.Op) bool {
	if _, ok := VEXSSE[op]; ok {
		return true
	}
	return vexOwnSet[op]
}

var vexOwnSet = func() map[x.Op]bool {
	m := map[x.Op]bool{}
	for _, op := range vexOwn {
		m[op] = true
	}
	return m
}()

// sse runs the SSE instruction op on each of the lanes of 128 bits of a
// VEX instruction's operands, on registers of their own: the destination,
// XMM1, starts as d, s is the source, in XMM2, m what the instruction
// finds in XMM0, the mask of the variable blends, and imm the constant of
// each lane, if it has one. alone says that op has no source besides its
// destination: a shift by a constant. The task's registers stay as they
// are but for the flags, which are op's. The exceptions of floating point
// that the lanes find are raised together: ok is false if one of them is
// not masked, or if op is no instruction here.
func (c *CPU) sse(op x.Op, lanes int, d, s, m *vec, imm func(lane int) x.Arg, alone bool) (out vec, ok bool) {
	saved, inst, isa := c.r, c.inst, c.isa
	t := &c.lane
	t.mxcsr, t.flags, t.rip, t.xcr0 = saved.mxcsr, saved.flags, saved.rip, saved.xcr0
	c.laneInst = x.Inst{Op: op, Mode: 64, AddrSize: 64, DataSize: 32, Len: inst.Len, Args: x.Args{x.X1, x.X2}}
	c.r, c.inst, c.isa = t, &c.laneInst, ^uint64(0)
	c.collect, c.collected = true, 0
	ok = true
	for k := range lanes {
		copy(t.zmm[1][:16], d[16*k:])
		copy(t.zmm[2][:16], s[16*k:])
		if m != nil {
			copy(t.zmm[0][:16], m[16*k:])
		}
		args := &c.laneInst.Args
		switch {
		case alone && imm != nil:
			args[1] = imm(k)
		case imm != nil:
			args[2] = imm(k)
		}
		if !c.vector() || c.event != running {
			ok = false
			break
		}
		copy(out[16*k:], t.zmm[1][:16])
	}
	c.r, c.inst, c.isa, c.collect = saved, inst, isa, false
	if !ok {
		return out, false
	}
	if c.raise(c.collected) {
		// An exception that is not masked leaves the flags too.
		return out, false
	}
	c.r.flags = t.flags
	return out, true
}

// vexLanes runs an instruction of VEXSSE. Its operands are a destination
// and a first and second source (V H W), or a destination and a source
// (V W), each with a constant or a register in place of one (L) after
// them, or, for a shift by a constant, a destination and the register
// that it shifts (H U I).
func (c *CPU) vexLanes(f SSEForm) bool {
	i := c.inst
	a := i.Args
	_, size, _ := VectorReg(a[0])
	lanes := size / 16
	var d, s, m vec
	var mask *vec
	var ok bool
	last := a[2]
	_, constant := a[2].(x.Imm)
	shift, compare := false, false
	switch f.Op {
	case x.PSLLW, x.PSLLD, x.PSLLQ, x.PSRLW, x.PSRLD, x.PSRLQ, x.PSRAW, x.PSRAD, x.PSLLDQ, x.PSRLDQ:
		shift = true
	case x.COMISS, x.COMISD, x.UCOMISS, x.UCOMISD:
		compare = true
	}
	switch {
	case compare:
		// Two operands that are compared, and the flags.
		d, ok = c.vread(a[0])
		if ok {
			s, ok = c.vread(a[1])
		}
	case shift && constant:
		// The source is what the instruction shifts.
		d, ok = c.vread(a[1])
	case a[2] == nil || constant:
		s, ok = c.vread(a[1])
	default:
		d, ok = c.vread(a[1])
		if ok {
			s, ok = c.vread(a[2])
		}
		if c.vexSize(a[2]) == 16 {
			// A count in an XMM register shifts every lane.
			for k := 1; k < lanes; k++ {
				copy(s[16*k:], s[:16])
			}
		}
		last = a[3]
	}
	if !ok {
		return false
	}
	var imm func(int) x.Arg
	switch t := last.(type) {
	case x.Imm:
		imm = func(lane int) x.Arg { return x.Imm(byte(t) >> (uint(f.Shift) * uint(lane))) }
	case x.Reg:
		if m, ok = c.vread(t); !ok {
			return false
		}
		mask = &m
	}
	out, ok := c.sse(f.Op, lanes, &d, &s, mask, imm, shift && constant)
	if !ok || compare {
		return ok || c.event != running
	}
	return c.vwrite(a[0], out)
}

// avx runs a VEX instruction, or reports that it has none such.
func (c *CPU) avx() bool {
	i := c.inst
	if vexFeature(i) >= vexAVX512F {
		return c.opmask()
	}
	if !c.VEXEnabled(i) || c.r.xcr0&6 != 6 {
		return false
	}
	return c.vexRun()
}

// vexRun runs an instruction of AVX or AVX2, or one of AVX-512 that
// computes as such.
func (c *CPU) vexRun() bool {
	i := c.inst
	a, b, d := i.Args[0], i.Args[1], i.Args[2]
	if f, ok := VEXSSE[i.Op]; ok {
		return c.vexLanes(f)
	}
	switch i.Op {
	case x.VZEROUPPER:
		for k := range 16 {
			clear(c.r.zmm[k][16:])
		}
	case x.VZEROALL:
		for k := range 16 {
			c.r.zmm[k] = [64]byte{}
		}
	case x.VMOVAPS, x.VMOVAPD, x.VMOVDQA, x.VMOVNTPS, x.VMOVNTPD, x.VMOVNTDQ, x.VMOVNTDQA:
		if !c.aligned(a) || !c.aligned(b) {
			return true
		}
		fallthrough
	case x.VMOVUPS, x.VMOVUPD, x.VMOVDQU, x.VLDDQU:
		v, ok := c.vread(b)
		return ok && c.vwrite(a, v)
	case x.VMOVSS, x.VMOVSD:
		n := 4
		if i.Op == x.VMOVSD {
			n = 8
		}
		if d == nil {
			// Memory to the low element of a register, the rest zeros, or
			// that element to memory.
			v, ok := c.vread(b)
			if _, mem := b.(x.Mem); !mem {
				clear(v[n:])
			}
			return ok && c.vwrite(a, v)
		}
		v, ok := c.vread(b)
		low, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		copy(v[:n], low[:n])
		return c.vwrite(a, v)
	case x.VMOVLPS, x.VMOVLPD, x.VMOVHPS, x.VMOVHPD, x.VMOVHLPS, x.VMOVLHPS:
		return c.vexHalves()
	case x.VMOVD, x.VMOVQ:
		n := 4
		if i.Op == x.VMOVQ {
			n = 8
		}
		v, ok := c.vread(b)
		if !ok {
			return false
		}
		clear(v[n:])
		if _, size, _ := VectorReg(a); size == 0 {
			if _, mem := a.(x.Mem); !mem {
				return c.write(a, n, le.Uint64(v[:]))
			}
		}
		return c.vwrite(a, v)
	case x.VPEXTRB, x.VPEXTRW, x.VPEXTRD, x.VPEXTRQ, x.VEXTRACTPS:
		n := elementBytes(i.Op)
		v, ok := c.vread(b)
		if !ok {
			return false
		}
		k := int(byte(c.read(d, 1))) & (16/n - 1)
		if _, mem := a.(x.Mem); mem {
			var out vec
			copy(out[:n], v[k*n:])
			return c.vwrite(a, out)
		}
		return c.write(a, c.width(a), lane(v[k*n:], n))
	case x.VPINSRB, x.VPINSRW, x.VPINSRD, x.VPINSRQ:
		n := elementBytes(i.Op)
		v, ok := c.vread(b)
		e, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		k := int(byte(c.read(i.Args[3], 1))) & (16/n - 1)
		copy(v[k*n:k*n+n], e[:n])
		return c.vwrite(a, v)
	case x.VINSERTPS:
		v, ok := c.vread(b)
		e, ok2 := c.vread(d)
		if !ok || !ok2 {
			return false
		}
		imm := int(byte(c.read(i.Args[3], 1)))
		from := 0
		if _, mem := d.(x.Mem); !mem {
			from = imm >> 6 * 4
		}
		to := imm >> 4 & 3 * 4
		copy(v[to:to+4], e[from:from+4])
		for j := range 4 {
			if imm&(1<<j) != 0 {
				clear(v[4*j : 4*j+4])
			}
		}
		return c.vwrite(a, v)
	case x.VPMOVMSKB, x.VMOVMSKPS, x.VMOVMSKPD:
		v, ok := c.vread(b)
		if !ok {
			return false
		}
		n, size := 4, c.vexSize(b)
		switch i.Op {
		case x.VPMOVMSKB:
			return c.write(a, 4, uint64(byteSignMask(v[:size])))
		case x.VMOVMSKPD:
			n = 8
		}
		var z uint64
		for j := 0; j < size/n; j++ {
			z |= uint64(v[j*n+n-1]>>7) << j
		}
		return c.write(a, 4, z)
	case x.VPTEST, x.VTESTPS, x.VTESTPD:
		l, ok := c.vread(a)
		r, ok2 := c.vread(b)
		if !ok || !ok2 {
			return false
		}
		var and, andn byte
		for j := range c.vexSize(a) {
			// VTESTPS and VTESTPD look at the sign bits alone.
			bit := byte(0xff)
			switch {
			case i.Op == x.VTESTPS && j%4 != 3, i.Op == x.VTESTPD && j%8 != 7:
				bit = 0
			case i.Op != x.VPTEST:
				bit = 0x80
			}
			and |= l[j] & r[j] & bit
			andn |= ^l[j] & r[j] & bit
		}
		c.r.flags = c.r.flags&^ArithmeticFlags | flag(and == 0, ZF) | flag(andn == 0, CF)
	case x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ,
		x.VPMOVZXBW, x.VPMOVZXBD, x.VPMOVZXBQ, x.VPMOVZXWD, x.VPMOVZXWQ, x.VPMOVZXDQ:
		return c.vexWiden()
	case x.VPCMPESTRI, x.VPCMPESTRM, x.VPCMPISTRI, x.VPCMPISTRM:
		legacy := *i
		switch i.Op {
		case x.VPCMPESTRI:
			legacy.Op = x.PCMPESTRI
		case x.VPCMPESTRM:
			legacy.Op = x.PCMPESTRM
		case x.VPCMPISTRI:
			legacy.Op = x.PCMPISTRI
		default:
			legacy.Op = x.PCMPISTRM
		}
		c.inst = &legacy
		ok := c.pcmpstr()
		c.inst = i
		if ok && c.event == running && (i.Op == x.VPCMPESTRM || i.Op == x.VPCMPISTRM) {
			clear(c.r.zmm[0][16:])
		}
		return ok
	case x.VLDMXCSR:
		v := c.read(a, 4)
		if c.event == running {
			if v>>16 != 0 {
				c.event, c.addr = gpf, c.r.rip
			} else {
				c.r.mxcsr = uint32(v)
			}
		}
	case x.VSTMXCSR:
		c.write(a, 4, uint64(c.r.mxcsr))
	case x.VMASKMOVDQU:
		return c.maskStoreBytes()
	case x.VDPPS, x.VDPPD:
		return c.vexDot()
	case x.VCMPPS, x.VCMPPD, x.VCMPSS, x.VCMPSD:
		return c.vexCompare()
	case x.VCVTPS2PD, x.VCVTPD2PS, x.VCVTDQ2PD, x.VCVTPD2DQ, x.VCVTTPD2DQ:
		return c.vexConvert()
	case x.VCVTSI2SS, x.VCVTSI2SD:
		return c.vexFromInteger()
	case x.VCVTSS2SI, x.VCVTSD2SI, x.VCVTTSS2SI, x.VCVTTSD2SI:
		return c.vexToInteger()
	case x.VCVTPH2PS, x.VCVTPS2PH:
		return c.vexHalf()
	default:
		if _, ok := FMAShapes[i.Op]; ok {
			return c.fma()
		}
		return c.avx2()
	}
	return true
}

// vexHalves moves the halves of XMM registers: the MOVLPS kin and
// MOVHLPS and MOVLHPS.
func (c *CPU) vexHalves() bool {
	i := c.inst
	a, b, d := i.Args[0], i.Args[1], i.Args[2]
	high := i.Op == x.VMOVHPS || i.Op == x.VMOVHPD
	if _, mem := a.(x.Mem); mem {
		v, ok := c.vread(b)
		if !ok {
			return false
		}
		if high {
			copy(v[:8], v[8:16])
		}
		return c.vwrite(a, v)
	}
	v, ok := c.vread(b)
	s, ok2 := c.vread(d)
	if !ok || !ok2 {
		return false
	}
	switch i.Op {
	case x.VMOVHLPS:
		copy(v[:8], s[8:16])
	case x.VMOVLHPS, x.VMOVHPS, x.VMOVHPD:
		copy(v[8:16], s[:8])
	default:
		copy(v[:8], s[:8])
	}
	return c.vwrite(a, v)
}

// vexWiden is VPMOVSX and VPMOVZX: the low elements of the source, each
// made twice, four or eight times as wide, with its sign or zeros.
func (c *CPU) vexWiden() bool {
	i := c.inst
	from, to := 1, 2
	switch i.Op {
	case x.VPMOVSXBD, x.VPMOVZXBD:
		to = 4
	case x.VPMOVSXBQ, x.VPMOVZXBQ:
		to = 8
	case x.VPMOVSXWD, x.VPMOVZXWD:
		from, to = 2, 4
	case x.VPMOVSXWQ, x.VPMOVZXWQ:
		from, to = 2, 8
	case x.VPMOVSXDQ, x.VPMOVZXDQ:
		from, to = 4, 8
	}
	s, ok := c.vread(i.Args[1])
	if !ok {
		return false
	}
	sign := false
	switch i.Op {
	case x.VPMOVSXBW, x.VPMOVSXBD, x.VPMOVSXBQ, x.VPMOVSXWD, x.VPMOVSXWQ, x.VPMOVSXDQ:
		sign = true
	default:
		sign = false
	}
	var out vec
	_, size, _ := VectorReg(i.Args[0])
	for j := 0; j < size/to; j++ {
		v := lane(s[j*from:], from)
		if sign {
			v = uint64(signed(v, from))
		}
		setLane(out[j*to:], to, v)
	}
	return c.vwrite(i.Args[0], out)
}

// elementBytes is the size of the element that an instruction extracts,
// inserts or broadcasts.
func elementBytes(op x.Op) int {
	switch op {
	case x.VPEXTRB, x.VPINSRB, x.VPBROADCASTB:
		return 1
	case x.VPEXTRW, x.VPINSRW, x.VPBROADCASTW:
		return 2
	case x.VPEXTRD, x.VPINSRD, x.VEXTRACTPS, x.VBROADCASTSS, x.VPBROADCASTD:
		return 4
	case x.VPEXTRQ, x.VPINSRQ, x.VBROADCASTSD, x.VPBROADCASTQ:
		return 8
	}
	return 16 // VBROADCASTF128 and VBROADCASTI128
}
