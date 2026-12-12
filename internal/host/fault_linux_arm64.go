package host

// faultRegister is where the signal's context (ucontext_t) has register r:
// uc_mcontext.regs.
func faultRegister(r int) uintptr { return 184 + 8*uintptr(r) }
