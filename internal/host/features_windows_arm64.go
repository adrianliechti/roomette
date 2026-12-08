package host

// arm64Features asks Windows, which tells of the atomics
// (PF_ARM_V81_ATOMIC_INSTRUCTIONS_AVAILABLE) and of LDAPR
// (PF_ARM_V83_LRCPC_INSTRUCTIONS_AVAILABLE). Translated code does without
// the rest.
func arm64Features() ARM64Features {
	has := func(feature uintptr) bool {
		r, _, _ := procIsProcessorFeaturePresent.Call(feature)
		return r != 0
	}
	return ARM64Features{LSE: has(34), LRCPC: has(45)}
}
