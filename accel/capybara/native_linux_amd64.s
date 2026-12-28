#include "textflag.h"

// Offsets in accel.Link.
#define RAM 0
#define BASE 8
#define ROOT 16
#define LEFT 24
#define FLUSHES 32
#define PENDING 40
#define TOOK 48
#define SHORTEST 56
#define EVENT 64
#define ADDRESS 72
#define LAST 80
#define EXITED 88

// func nativeRun() uintptr
TEXT ·nativeRun(SB), NOSPLIT, $0-8
	LEAQ runLinked<>(SB), AX
	MOVQ AX, ret+0(FP)
	RET

// cpu_x64_run(cpu, registers) of the kernel's compiled code, called as
// kernel.Instance.SetNative says, with an accel.Link in AX. It does what Go
// does for a run that ends with a system call.
TEXT runLinked<>(SB), NOSPLIT|NOFRAME, $0
	CMPQ LEFT(AX), $0
	JEQ  ask
	MOVQ RAM(AX), R11
	ADDQ DI, R11 // the kernel's kw_cpu
	MOVQ 0(R11), CX
	CMPQ CX, BASE(AX)
	JNE  ask
	MOVQ 8(R11), CX
	CMPQ CX, ROOT(AX)
	JNE  ask
	CMPQ 24(R11), $1 // the budget
	JLS  ask
	MOVQ 16(R11), CX // where interrupts are
	TESTQ CX, CX
	JEQ  quiet
	ADDQ RAM(AX), CX
	CMPL 0(CX), $0
	JNE  ask
quiet:
	SUBQ $40, SP
	MOVQ BX, 0(SP)
	MOVQ R8, 8(SP)
	MOVQ R9, 16(SP)
	MOVQ R12, 24(SP)
	MOVQ AX, BX
	MOVQ R11, R12
	RDTSC
	SHLQ $32, DX
	ORQ  DX, AX
	MOVQ AX, 32(SP)
	MOVQ SI, DX
	MOVQ DI, SI
	MOVL $2, DI // shadowRun
	XORL R10, R10
	MOVQ FLUSHES(BX), R8
	MOVQ PENDING(BX), R9
	MOVQ $0, PENDING(BX)
	MOVL $0x4342, AX // sysShadow
	SYSCALL
	MOVQ AX, CX
	MOVQ DX, DI
	RDTSC
	SHLQ $32, DX
	ORQ  DX, AX
	SUBQ 32(SP), AX
	CMPQ CX, $1 // exitSyscall
	JNE  other
	ADDQ AX, TOOK(BX)
	CMPQ AX, SHORTEST(BX)
	JCC  longer
	MOVQ AX, SHORTEST(BX)
longer:
	DECQ LEFT(BX)
	DECQ 24(R12)
	INCQ 32(R12) // the instructions so far
	MOVQ $1, 40(R12) // a system call
	MOVQ $0, 48(R12)
	MOVQ $0, 56(R12)
	MOVL $1, AX
	XORL DX, DX
	JMP  done
other:
	MOVQ CX, EVENT(BX)
	MOVQ DI, ADDRESS(BX)
	MOVQ AX, LAST(BX)
	MOVQ $1, EXITED(BX)
	MOVL $1, DX
done:
	MOVQ 0(SP), BX
	MOVQ 8(SP), R8
	MOVQ 16(SP), R9
	MOVQ 24(SP), R12
	ADDQ $40, SP
	RET
ask:
	MOVL $1, DX
	RET
