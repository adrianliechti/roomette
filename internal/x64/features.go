package x64

import (
	"fmt"
	"hash/crc32"
	"math/bits"
	"os"

	x "golang.org/x/arch/x86/x86asm"
)

// These bits are the kernel's kw_x64_set_isa ABI. Linux queries SupportedISA
// at boot, then applies kw.x86isa before exporting the features to user space.
const (
	IsaSSE3     uint64 = 1 << 0
	IsaSSSE3    uint64 = 1 << 2
	isaFMA      uint64 = 1 << 3
	IsaCX16     uint64 = 1 << 4
	IsaSSE41    uint64 = 1 << 5
	IsaSSE42    uint64 = 1 << 6
	IsaMOVBE    uint64 = 1 << 7
	IsaPOPCNT   uint64 = 1 << 8
	isaXSAVE    uint64 = 1 << 10
	isaAVX      uint64 = 1 << 11
	isaF16C     uint64 = 1 << 12
	IsaBMI1     uint64 = 1 << 14
	isaAVX2     uint64 = 1 << 15
	IsaBMI2     uint64 = 1 << 16
	IsaLZCNT    uint64 = 1 << 19
	IsaLAHF     uint64 = 1 << 20
	isaXSAVEOPT uint64 = 1 << 21
	isaXSAVEC   uint64 = 1 << 22
	isaAVX512F  uint64 = 1 << 25
	isaAVX512DQ uint64 = 1 << 26
	isaAVX512CD uint64 = 1 << 27
	isaAVX512BW uint64 = 1 << 28
	isaAVX512VL uint64 = 1 << 29

	baseISA = IsaSSE3 | IsaSSSE3 | IsaCX16 | IsaSSE41 | IsaSSE42 | IsaPOPCNT | IsaLAHF |
		IsaMOVBE | IsaBMI1 | IsaBMI2 | IsaLZCNT

	// V3ISA is what x86-64-v3 adds to the features above: XSAVE and its
	// kin, AVX, AVX2, FMA and F16C.
	V3ISA = isaFMA | isaXSAVE | isaAVX | isaF16C | isaAVX2 | isaXSAVEOPT | isaXSAVEC

	// V4ISA is what x86-64-v4 adds to x86-64-v3: the foundation of
	// AVX-512, its instructions of doublewords and quadwords, of bytes and
	// words and of conflict detection, and its vector lengths of 128 and
	// 256 bits.
	V4ISA = isaAVX512F | isaAVX512DQ | isaAVX512CD | isaAVX512BW | isaAVX512VL
)

// SupportedISA is the features that x86-64 guests are offered: x86-64-v3,
// and x86-64-v4 where the host's processor has AVX-512 itself (hostV4ISA).
// Only there does translated code run a guest's AVX-512 as it is, and only
// there does offering it cost programs that know nothing of it nothing:
// glibc picks its EVEX string functions for every program once it sees
// AVX-512, and where translated code computes those with other
// instructions they are slower than its AVX2 ones. ROOMETTE_X64_LEVEL=v4
// offers x86-64-v4 on any host, and v3 offers x86-64-v3 on any host.
var SupportedISA = levelISA(os.Getenv("ROOMETTE_X64_LEVEL"))

// levelISA is the features of a level that ROOMETTE_X64_LEVEL names, or
// the host's (SupportedISA) for none or one that it does not know.
func levelISA(level string) uint64 {
	switch level {
	case "v3":
		return baseISA | V3ISA
	case "v4":
		return baseISA | V3ISA | V4ISA
	}
	return baseISA | V3ISA | hostV4ISA()
}

// CheckLevel reports a ROOMETTE_X64_LEVEL that names no level, which
// SupportedISA takes for none.
func CheckLevel() error {
	switch level := os.Getenv("ROOMETTE_X64_LEVEL"); level {
	case "", "v3", "v4":
		return nil
	default:
		return fmt.Errorf("ROOMETTE_X64_LEVEL=%s: the levels are v3 and v4", level)
	}
}

// isaClosure drops the features of mask whose prerequisites it lacks, as
// the kernel does: AVX, XSAVEOPT and XSAVEC need XSAVE; FMA, F16C, AVX2 and
// AVX512F need AVX; and the other extensions of AVX-512 need AVX512F.
func isaClosure(mask uint64) uint64 {
	if mask&isaXSAVE == 0 {
		mask &^= isaAVX | isaXSAVEOPT | isaXSAVEC
	}
	if mask&isaAVX == 0 {
		mask &^= isaFMA | isaF16C | isaAVX2 | isaAVX512F
	}
	if mask&isaAVX512F == 0 {
		mask &^= isaAVX512DQ | isaAVX512CD | isaAVX512BW | isaAVX512VL
	}
	return mask
}

// featureEBX7 is EBX of CPUID leaf 7: BMI1, AVX2, BMI2 and AVX-512.
func (c *CPU) featureEBX7() uint32 {
	return uint32(flag(c.isa&IsaBMI1 != 0, 1<<3) | flag(c.isa&isaAVX2 != 0, 1<<5) | flag(c.isa&IsaBMI2 != 0, 1<<8) |
		flag(c.isa&isaAVX512F != 0, 1<<16) | flag(c.isa&isaAVX512DQ != 0, 1<<17) |
		flag(c.isa&isaAVX512CD != 0, 1<<28) | flag(c.isa&isaAVX512BW != 0, 1<<30) |
		flag(c.isa&isaAVX512VL != 0, 1<<31))
}

func (c *CPU) featureECX() uint32 {
	return uint32(flag(c.isa&IsaSSE3 != 0, 1) | flag(c.isa&IsaSSSE3 != 0, 1<<9) |
		flag(c.isa&IsaCX16 != 0, 1<<13) | flag(c.isa&IsaSSE41 != 0, 1<<19) |
		flag(c.isa&IsaSSE42 != 0, 1<<20) | flag(c.isa&IsaPOPCNT != 0, 1<<23) | flag(c.isa&IsaMOVBE != 0, 1<<22) |
		flag(c.isa&isaFMA != 0, 1<<12) | flag(c.isa&isaAVX != 0, 1<<28) | flag(c.isa&isaF16C != 0, 1<<29) |
		// OSXSAVE: the kernel enables XSAVE whenever it offers it.
		flag(c.isa&isaXSAVE != 0, 1<<26|1<<27))
}

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

func (c *CPU) extension() bool {
	i := c.inst
	if IsEVEX(i) {
		return c.avx512()
	}
	a, b := i.Args[0], i.Args[1]
	switch i.Op {
	case OpANDN, OpBEXTR, OpBLSI, OpBLSMSK, OpBLSR, OpBZHI, OpMULX, OpPDEP, OpPEXT, OpRORX, OpSARX, OpSHLX, OpSHRX:
		return c.bmi()
	case x.MOVBE:
		if c.isa&IsaMOVBE == 0 {
			return false
		}
		n := c.width(a)
		v := bits.ReverseBytes64(c.read(b, n)) >> (64 - 8*n)
		c.write(a, n, v)
	case x.POPCNT:
		if c.isa&IsaPOPCNT == 0 {
			return false
		}
		n := c.width(a)
		v := c.read(b, n) & Mask(n)
		if c.write(a, n, uint64(bits.OnesCount64(v))) {
			c.r.flags = c.r.flags&^ArithmeticFlags | flag(v == 0, ZF)
		}
	case x.CMPXCHG16B:
		if c.isa&IsaCX16 == 0 {
			return false
		}
		va := c.address(a.(x.Mem), true)
		if va&15 != 0 {
			c.event, c.addr = gpf, c.r.rip
			return true
		}
		// The aligned operand fits on one page. Even a failed compare is a
		// write cycle. No other guest task can run during this instruction.
		page := c.page(va, 1)
		if page == nil {
			return true
		}
		p := page[va&4095:]
		lo, hi := le.Uint64(p), le.Uint64(p[8:])
		match := lo == c.r.gpr[0] && hi == c.r.gpr[2]
		if match {
			le.PutUint64(p, c.r.gpr[3])
			le.PutUint64(p[8:], c.r.gpr[1])
		} else {
			c.r.gpr[0], c.r.gpr[2] = lo, hi
		}
		c.r.flags = c.r.flags&^ZF | flag(match, ZF)
	case x.CRC32:
		if c.isa&IsaSSE42 == 0 {
			return false
		}
		n := c.width(b)
		var in [8]byte
		le.PutUint64(in[:], c.read(b, n))
		sum := ^crc32.Update(^uint32(c.read(a, 4)), castagnoli, in[:n])
		c.write(a, c.width(a), uint64(sum))
	case x.ADDSUBPD, x.ADDSUBPS, x.HADDPD, x.HADDPS, x.HSUBPD, x.HSUBPS,
		x.MOVDDUP, x.MOVSHDUP, x.MOVSLDUP, x.LDDQU:
		return c.isa&IsaSSE3 != 0 && c.sse3()
	case x.FISTTP:
		return c.isa&IsaSSE3 != 0 && c.fisttp()
	case x.PABSB, x.PABSW, x.PABSD, x.PALIGNR, x.PHADDW, x.PHADDD, x.PHADDSW,
		x.PHSUBW, x.PHSUBD, x.PHSUBSW, x.PMADDUBSW, x.PMULHRSW, x.PSHUFB,
		x.PSIGNB, x.PSIGNW, x.PSIGND:
		return c.isa&IsaSSSE3 != 0 && c.ssse3()
	case x.BLENDPD, x.BLENDPS, x.BLENDVPD, x.BLENDVPS, x.PBLENDW, x.PBLENDVB,
		x.DPPD, x.DPPS, x.EXTRACTPS, x.INSERTPS, x.MPSADBW, x.MOVNTDQA, x.PACKUSDW,
		x.PCMPEQQ, x.PEXTRB, x.PEXTRD, x.PEXTRQ, x.PHMINPOSUW, x.PINSRB, x.PINSRD,
		x.PINSRQ, x.PMAXSB, x.PMAXSD, x.PMAXUW, x.PMAXUD, x.PMINSB, x.PMINSD, x.PMINUW,
		x.PMINUD, x.PMOVSXBW, x.PMOVSXBD, x.PMOVSXBQ, x.PMOVSXWD, x.PMOVSXWQ,
		x.PMOVSXDQ, x.PMOVZXBW, x.PMOVZXBD, x.PMOVZXBQ, x.PMOVZXWD, x.PMOVZXWQ,
		x.PMOVZXDQ, x.PMULDQ, x.PMULLD, x.PTEST, x.ROUNDPD, x.ROUNDPS, x.ROUNDSD, x.ROUNDSS:
		return c.isa&IsaSSE41 != 0 && c.sse41()
	case x.PCMPGTQ:
		return c.isa&IsaSSE42 != 0 && c.sse41()
	case x.PCMPESTRI, x.PCMPESTRM, x.PCMPISTRI, x.PCMPISTRM:
		return c.isa&IsaSSE42 != 0 && c.pcmpstr()
	case x.XGETBV, x.XSAVE, x.XSAVE64, x.XSAVEOPT, x.XSAVEOPT64, x.XSAVEC, x.XSAVEC64, x.XRSTOR, x.XRSTOR64:
		return c.xstate()
	default:
		if IsVEX(i) {
			return c.avx()
		}
		return c.x87()
	}
	return true
}
