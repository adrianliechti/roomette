package a64

// hwcaps pairs the bits of Linux's AT_HWCAP, and of AT_HWCAP2 32 higher,
// with the features that they announce.
var hwcaps = [...]struct {
	bit uint8
	isa uint64
}{
	{3, IsaAES}, {4, IsaPMULL}, {5, IsaSHA1}, {6, IsaSHA2}, {7, IsaCRC32}, {8, IsaLSE},
	{12, IsaRDM}, {13, isaJSCVT}, {14, IsaFCMA}, {15, IsaLRCPC}, {16, isaDPB},
	{17, IsaSHA3}, {20, IsaDotProd}, {21, IsaSHA512}, {22, IsaSVE}, {23, IsaFHM},
	{24, isaDIT}, {25, isaLSE2}, {26, IsaLRCPC2}, {27, isaFlagM}, {29, isaSB},
	{32 + 0, isaDPB2}, {32 + 7, isaFlagM2}, {32 + 8, IsaFRINTTS}, {32 + 14, IsaBF16}, {32 + 20, IsaAFP},
}

// FromHWCAP returns the features that a Linux system announces for its CPU
// in the auxiliary vector.
func FromHWCAP(hwcap, hwcap2 uint64) uint64 {
	caps := hwcap&(1<<32-1) | hwcap2<<32
	var isa uint64
	for _, h := range hwcaps {
		if caps>>h.bit&1 != 0 {
			isa |= h.isa
		}
	}
	// These take two bits each: FPHP with ASIMDHP, and PACA with PACG.
	if caps>>9&3 == 3 {
		isa |= IsaFP16
	}
	if caps>>30&3 == 3 {
		isa |= IsaPAuth
	}
	return isaConsistent(isa)
}
