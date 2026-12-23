package x64

import "golang.org/x/sys/cpu"

func enter(code, st uintptr)
func cpuid(leaf, sub uint32) (a, b, c, d uint32)
func dotProbe(ps *[8]uint32, pd *[4]uint64)
func rcp14Probe(in *[16]uint32, out *[32]uint32)

// hostSlowPDEP reports whether the host's PDEP is microcode, which takes
// tens of cycles or more where others take three: AMD's processors before
// Zen 3, of family 0x17, and Hygon's of 0x18, which are those.
// translator.jcFind takes the bits with shifts there.
var hostSlowPDEP = func() bool {
	_, b, c, d := cpuid(0, 0)
	amd := b == 0x68747541 && d == 0x69746e65 && c == 0x444d4163   // AuthenticAMD
	hygon := b == 0x6f677948 && d == 0x6e65476e && c == 0x656e6975 // HygonGenuine
	if !amd && !hygon {
		return false
	}
	a, _, _, _ := cpuid(1, 0)
	family := a >> 8 & 0xf
	if family == 0xf {
		family += a >> 20 & 0xff
	}
	return family == 0x17 || family == 0x18
}()

// hostDotAsInterpreter reports whether the host's DPPS and DPPD choose the
// NaN that the interpreter's do (dot): in every lane the first product's,
// of the products that are NaNs. AMD's processors do; Intel's add the
// products in another order in each lane, so a lane can get another NaN.
// The translator leaves DPPS, DPPD, VDPPS and VDPPD to the interpreter on
// a host that differs, so that the guest sees the same either way.
var hostDotAsInterpreter = func() bool {
	if !cpu.X86.HasSSE41 {
		return false
	}
	// NaNs that tell the products apart, each times 1.
	ps := [8]uint32{0x7fc00001, 0x7fc00002, 0x7fc00003, 0x7fc00004, 0x3f800000, 0x3f800000, 0x3f800000, 0x3f800000}
	pd := [4]uint64{0x7ff8000000000001, 0x7ff8000000000002, 0x3ff0000000000000, 0x3ff0000000000000}
	dotProbe(&ps, &pd)
	return ps[0] == 0x7fc00001 && ps[1] == 0x7fc00001 && ps[2] == 0x7fc00001 && ps[3] == 0x7fc00001 &&
		pd[0] == 0x7ff8000000000001 && pd[1] == 0x7ff8000000000001
}()

// hostRcp14AsInterpreter reports whether the host's VRCP14 and VRSQRT14
// give what the interpreter's do (reciprocal14), which has the tables of
// Intel's processors: the manuals only bound their error. The translator
// leaves the instructions to the interpreter on a host that differs.
var hostRcp14AsInterpreter = func() bool {
	if !cpu.X86.HasAVX512F {
		return false
	}
	// Sixteen mantissas across the tables' intervals, and odd and even
	// exponents.
	var in [16]uint32
	for j := range in {
		in[j] = uint32(126+j%2)<<23 | uint32(j)*0x7ffff
	}
	var out [32]uint32
	rcp14Probe(&in, &out)
	c := &CPU{r: &registers{mxcsr: 0x1f80}}
	for j, v := range in {
		if c.reciprocal14(uint64(v), singleFormat, false) != uint64(out[j]) || c.reciprocal14(uint64(v), singleFormat, true) != uint64(out[16+j]) {
			return false
		}
	}
	return true
}()

// hostF16C reports whether the host converts between half and single
// precision, which x/sys/cpu does not say.
func hostF16C() bool {
	_, _, c1, _ := cpuid(1, 0)
	return c1&(1<<29) != 0
}

// hostExtended reports whether the host has the instructions that the guest
// may use and that x/sys/cpu does not name: MOVBE, LZCNT and LAHF in 64-bit
// mode.
func hostExtended() bool {
	_, _, c1, _ := cpuid(1, 0)
	if top, _, _, _ := cpuid(0x80000000, 0); top < 0x80000001 {
		return false
	}
	_, _, c81, _ := cpuid(0x80000001, 0)
	return c1&(1<<22) != 0 && c81&(1<<5) != 0 && c81&1 != 0
}

// HostISA is the features of SupportedISA's kind that the host's processor
// and system have, whether or not guests are offered them.
func HostISA() uint64 {
	var isa uint64
	has := func(register uint32, bit int, feature uint64) {
		if register>>bit&1 != 0 {
			isa |= feature
		}
	}
	_, _, c1, _ := cpuid(1, 0)
	has(c1, 0, IsaSSE3)
	has(c1, 9, IsaSSSE3)
	has(c1, 13, IsaCX16)
	has(c1, 19, IsaSSE41)
	has(c1, 20, IsaSSE42)
	has(c1, 22, IsaMOVBE)
	has(c1, 23, IsaPOPCNT)
	has(c1, 27, isaXSAVE)
	if cpu.X86.HasAVX { // and the system keeps YMM registers
		isa |= isaAVX
	}
	has(c1, 12, isaFMA)
	has(c1, 29, isaF16C)
	top, _, _, _ := cpuid(0, 0)
	if top >= 7 {
		_, b7, _, _ := cpuid(7, 0)
		has(b7, 3, IsaBMI1)
		has(b7, 5, isaAVX2)
		has(b7, 8, IsaBMI2)
		if hostV4ISA() != 0 {
			isa |= V4ISA
		}
	}
	if top >= 0xd {
		a, _, _, _ := cpuid(0xd, 1)
		has(a, 0, isaXSAVEOPT)
		has(a, 1, isaXSAVEC)
	}
	if top, _, _, _ := cpuid(0x80000000, 0); top >= 0x80000001 {
		_, _, c81, _ := cpuid(0x80000001, 0)
		has(c81, 0, IsaLAHF)
		has(c81, 5, IsaLZCNT)
	}
	return isaClosure(isa)
}
