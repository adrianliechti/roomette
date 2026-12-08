package host

import "golang.org/x/sys/unix"

// arm64Features asks macOS. Every Apple silicon processor has the atomic
// instructions of ARMv8.1, the loads that acquire of ARMv8.3 and the flag
// instructions of ARMv8.4 and ARMv8.5; the floating point that behaves as
// x86-64's does came with the M2.
func arm64Features() ARM64Features {
	has := func(name string) bool {
		v, err := unix.SysctlUint32("hw.optional.arm." + name)
		return err == nil && v != 0
	}
	return ARM64Features{
		LSE: true, LRCPC: true, FlagM: true, FlagM2: true,
		RDM: has("FEAT_RDM"), DotProd: has("FEAT_DotProd"), LSE2: has("FEAT_LSE2"),
		FP16: has("FEAT_FP16"), FHM: has("FEAT_FHM"), JSCVT: has("FEAT_JSCVT"), FCMA: has("FEAT_FCMA"),
		FRINTTS: has("FEAT_FRINTTS"), BF16: has("FEAT_BF16"), AFP: has("FEAT_AFP"),
		RPRES: has("FEAT_RPRES"),
	}
}
