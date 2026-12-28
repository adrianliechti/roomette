#include "textflag.h"

// func Counter() uint64
TEXT ·Counter(SB), NOSPLIT, $0-8
	LFENCE
	RDTSC
	SHLQ $32, DX
	ORQ DX, AX
	MOVQ AX, ret+0(FP)
	RET

// func clockCode() uintptr
TEXT ·clockCode(SB), NOSPLIT, $0-8
	LEAQ readClock<>(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// func callClock(code, data uintptr, id uint32, at uint64) (result, host uint64)
//
// Calls the clock as the kernel's code does, for the tests.
TEXT ·callClock(SB), NOSPLIT, $8-48
	MOVQ code+0(FP), R11
	MOVQ data+8(FP), AX
	MOVL id+16(FP), DI
	MOVQ at+24(FP), DX
	CALL R11
	MOVQ AX, result+32(FP)
	MOVQ DX, host+40(FP)
	RET

// clock_time_get(id, precision, at) of the kernel's compiled code, called as
// kernel.Instance.SetNative says, with a Clock in AX.
TEXT readClock<>(SB), NOSPLIT|NOFRAME, $0
	LEAL -1(DI), CX // the clocks 1 to 3 are the monotonic one
	CMPL CX, $2
	JHI  ask
	CMPQ DX, 8(AX)
	JHI  ask
	MOVQ DX, R10
	MOVQ AX, R11
	LFENCE
	RDTSC
	SHLQ $32, DX
	ORQ  DX, AX
	MULQ 16(R11)
	SHRQ $32, AX
	SHLQ $32, DX
	ORQ  DX, AX
	SUBQ 24(R11), AX
	MOVQ AX, CX
	SUBQ 32(R11), CX
	CMPQ CX, 40(R11)
	JHS  ask
	MOVQ 0(R11), CX
	MOVQ AX, (CX)(R10*1)
	XORL AX, AX
	XORL DX, DX
	RET
ask:
	MOVL $1, DX
	RET
