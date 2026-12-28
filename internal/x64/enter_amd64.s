#include "textflag.h"

// func enter(code, st uintptr)
//
// Calls translated code with st in DI. The code keeps the stack pointer and
// may change every other register: the frame makes the assembler save and
// restore BP, and Go's own callers reload what they keep in R14 and X15.
TEXT ·enter(SB),NOSPLIT,$8-16
	MOVQ	code+0(FP), AX
	MOVQ	st+8(FP), DI
	CALL	AX
	RET

// func callNative(code, cpu, regs, data uintptr) (event, host uint64)
//
// Calls the way in for the kernel's code as that does (CPU.Native), for the
// tests. It changes nothing that Go's callers do not reload.
TEXT ·callNative(SB),NOSPLIT,$8-48
	MOVQ	code+0(FP), R11
	MOVQ	cpu+8(FP), DI
	MOVQ	regs+16(FP), SI
	MOVQ	data+24(FP), AX
	CALL	R11
	MOVQ	AX, event+32(FP)
	MOVQ	DX, host+40(FP)
	RET

// func cpuid(leaf, sub uint32) (a, b, c, d uint32)
TEXT ·cpuid(SB),NOSPLIT,$0-24
	MOVL	leaf+0(FP), AX
	MOVL	sub+4(FP), CX
	CPUID
	MOVL	AX, a+8(FP)
	MOVL	BX, b+12(FP)
	MOVL	CX, c+16(FP)
	MOVL	DX, d+20(FP)
	RET

// func dotProbe(ps *[8]uint32, pd *[4]uint64)
//
// DPPS of ps[0:4] and ps[4:8] with every element (0xff), and DPPD of
// pd[0:2] and pd[2:4] (0x33), each result over its first operand.
TEXT ·dotProbe(SB),NOSPLIT,$0-16
	MOVQ	ps+0(FP), AX
	MOVOU	(AX), X0
	MOVOU	16(AX), X1
	DPPS	$0xff, X1, X0
	MOVOU	X0, (AX)
	MOVQ	pd+8(FP), AX
	MOVOU	(AX), X0
	MOVOU	16(AX), X1
	DPPD	$0x33, X1, X0
	MOVOU	X0, (AX)
	RET

// func rcp14Probe(in *[16]uint32, out *[32]uint32)
//
// VRCP14PS of in into out[0:16] and VRSQRT14PS of it into out[16:32].
TEXT ·rcp14Probe(SB),NOSPLIT,$0-16
	MOVQ	in+0(FP), AX
	MOVQ	out+8(FP), BX
	VMOVDQU32	(AX), Z0
	VRCP14PS	Z0, Z1
	VRSQRT14PS	Z0, Z2
	VMOVDQU32	Z1, (BX)
	VMOVDQU32	Z2, 64(BX)
	VZEROUPPER
	RET
