#include "textflag.h"

// func enter(code, st uintptr)
//
// Calls translated code with st in R0. The code keeps the stack pointer, R18
// and R28 (g) as they are and may change every other register, so nothing
// here lives in one across the call: the frame makes the assembler save and
// restore the frame pointer and the link register.
TEXT ·enter(SB),NOSPLIT,$16-16
	MOVD	code+0(FP), R16
	MOVD	st+8(FP), R0
	CALL	(R16)
	RET

// func callNative(code, cpu, regs, data uintptr) (event, host uint64)
//
// Calls code as the kernel's compiled code calls CPU.Native: for tests. The
// code takes 144 bytes of the stack below this frame.
TEXT ·callNative(SB),NOSPLIT,$32-48
	MOVD	code+0(FP), R16
	MOVD	cpu+8(FP), R0
	MOVD	regs+16(FP), R1
	MOVD	data+24(FP), R8
	CALL	(R16)
	MOVD	R0, event+32(FP)
	MOVD	R1, host+40(FP)
	RET
