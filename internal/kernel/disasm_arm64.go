package kernel

import "golang.org/x/arch/arm64/arm64asm"

// disasm is the instruction at the start of code, at pc, and its size.
func disasm(code []byte, pc uint64) (string, int) {
	if len(code) < 4 {
		return "", 0
	}
	inst, err := arm64asm.Decode(code)
	if err != nil {
		return "", 0
	}
	s := arm64asm.GNUSyntax(inst)
	if s == "" {
		s = inst.String()
	}
	return s, 4
}
