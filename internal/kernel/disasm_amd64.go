package kernel

import "golang.org/x/arch/x86/x86asm"

// disasm is the instruction at the start of code, at pc, and its size.
func disasm(code []byte, pc uint64) (string, int) {
	inst, err := x86asm.Decode(code, 64)
	if err != nil {
		return "", 0
	}
	return x86asm.IntelSyntax(inst, pc, nil), inst.Len
}
