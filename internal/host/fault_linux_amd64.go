package host

// faultRegister is where the signal's context (ucontext_t) has register r:
// uc_mcontext.gregs, which has R8 to R15 first, then RDI, RSI, RBP, RBX,
// RDX, RAX, RCX and RSP.
func faultRegister(r int) uintptr {
	greg := [16]uintptr{13, 14, 12, 11, 15, 10, 9, 8, 0, 1, 2, 3, 4, 5, 6, 7}[r]
	return 40 + 8*greg
}
