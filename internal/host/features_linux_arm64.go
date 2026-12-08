package host

import (
	"encoding/binary"
	"os"

	"golang.org/x/sys/cpu"
)

// arm64Features reads the kernel's words of processor features in the
// auxiliary vector, HWCAP and HWCAP2.
func arm64Features() (f ARM64Features) {
	f.LSE = cpu.ARM64.HasATOMICS
	auxv, err := os.ReadFile("/proc/self/auxv")
	if err != nil {
		return
	}
	const atHWCAP, atHWCAP2 = 16, 26
	for ; len(auxv) >= 16; auxv = auxv[16:] {
		v := binary.LittleEndian.Uint64(auxv[8:])
		bit := func(n uint) bool { return v&(1<<n) != 0 }
		switch binary.LittleEndian.Uint64(auxv) {
		case atHWCAP:
			f.RDM, f.DotProd, f.FlagM = bit(12), bit(20), bit(27)
			f.FP16 = bit(9) && bit(10) // fphp and asimdhp
			f.FHM, f.JSCVT, f.FCMA = bit(23), bit(13), bit(14)
			f.LRCPC, f.LSE2 = bit(15), bit(25) // lrcpc and uscat
		case atHWCAP2:
			f.FlagM2, f.RPRES = bit(7), bit(21)
			f.FRINTTS, f.BF16, f.AFP = bit(8), bit(14), bit(20)
		}
	}
	return
}
