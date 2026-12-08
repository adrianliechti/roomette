package host

// ARM64 is what the host's processor has beyond ARMv8.0 of what the
// translators use, if it is an ARM64 one. A processor of another
// architecture has none of it.
var ARM64 = arm64Features()

// ARM64Features are the extensions of ARMv8.1 and later that translated
// code runs as the guest wrote them, or uses itself.
type ARM64Features struct {
	LSE          bool // the atomic instructions of ARMv8.1
	RDM, DotProd bool // SQRDMLAH and SQRDMLSH; SDOT and UDOT
	// LRCPC: the loads that acquire as release consistency with processor
	// consistency has it (LDAPR, ARMv8.3), which a store that releases
	// before them does not wait for. LSE2: an access that acquires or
	// releases may be misaligned within sixteen bytes (ARMv8.4).
	LRCPC, LSE2 bool
	// FlagM: the instructions that set single flags (CFINV, RMIF, SETF);
	// FlagM2: AXFLAG and XAFLAG, which convert a floating-point
	// comparison's flags.
	FlagM, FlagM2 bool
	// The floating-point extensions: half precision (FP16, FHM), the
	// conversion of JavaScript (JSCVT), complex numbers (FCMA), rounding to
	// 32 and 64 bits (FRINTTS), BFloat16 (BF16), and FPCR.AH, FIZ and NEP
	// (AFP), the bits that make floating point behave as it does on x86-64.
	FP16, FHM, JSCVT, FCMA, FRINTTS, BF16, AFP bool
	RPRES                                      bool // FRECPE and FRSQRTE of singles are 12 bits exact under FPCR.AH
}
