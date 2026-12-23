//go:build linux

#include "textflag.h"

// The monitor runs in ring 0 of the VM, at monitorVA, copied from here. It
// must not depend on its address or call anything. It works on absolute
// addresses in the page of monitorState, with interrupts disabled.
#define STATE(offset) ((offset)-0x1ff000)
#define STACK(offset) ((offset)-0x1fc000)

#define ROOT STATE(0)
#define STALE_COUNT STATE(8)
#define CLOCK STATE(16)
#define SCALE STATE(24)
#define START STATE(32)
#define VECTORS STATE(40)
#define BASES STATE(44)
#define FAST STATE(48)
#define VECTOR STATE(56)
#define CODE STATE(64)
#define FAULT STATE(72)
#define SAVED_AX STATE(80)
#define SAVED_CX STATE(88)
#define SAVED_DX STATE(96)
#define FX STATE(640)
#define GPR(n) STATE(1152+8*n)
#define RIP STATE(1280)
#define FLAGS STATE(1288)
#define FS_BASE STATE(1304)
#define GS_BASE STATE(1312)
#define YMM(n) STATE(1600+64*n)

// What the CPU pushes on the stack, after a vector and an error code.
#define IN_VECTOR STACK(-56)
#define IN_CODE STACK(-48)
#define IN_RIP STACK(-40)
#define IN_CS STACK(-32)
#define IN_FLAGS STACK(-24)
#define IN_SP STACK(-16)
#define IN_SS STACK(-8)

// One entry for each vector, 16 bytes apart. The assembler wants every
// PUSHQ to have its POPQ, so these are bytes.
#define PUSH(n) BYTE $0x6a; BYTE $n
#define TRAP(n) PCALIGN $16; PUSH(0); PUSH(n); JMP trap
#define ERROR(n) PCALIGN $16; PUSH(n); JMP trap

TEXT ·monitor(SB),NOSPLIT|NOFRAME,$0
	TRAP(0)
	TRAP(1)
	TRAP(2)
	TRAP(3)
	TRAP(4)
	TRAP(5)
	TRAP(6)
	TRAP(7)
	ERROR(8)
	TRAP(9)
	ERROR(10)
	ERROR(11)
	ERROR(12)
	PCALIGN $16
	PUSH(13)
	JMP protection
	ERROR(14)
	TRAP(15)
	TRAP(16)
	ERROR(17)
	TRAP(18)
	TRAP(19)
	TRAP(20)
	ERROR(21)
	TRAP(22)
	TRAP(23)
	TRAP(24)
	TRAP(25)
	TRAP(26)
	TRAP(27)
	TRAP(28)
	ERROR(29)
	ERROR(30)
	TRAP(31)
	TRAP(32)

	// syscallOffset: SYSCALL left RIP in CX and the flags in R11.
	PCALIGN $256
	MOVQ AX, GPR(0)
	MOVQ CX, GPR(1)
	MOVQ DX, GPR(2)
	MOVQ BX, GPR(3)
	MOVQ SP, GPR(4)
	MOVQ BP, GPR(5)
	MOVQ SI, GPR(6)
	MOVQ DI, GPR(7)
	MOVQ R8, GPR(8)
	MOVQ R9, GPR(9)
	MOVQ R10, GPR(10)
	MOVQ R11, GPR(11)
	MOVQ R12, GPR(12)
	MOVQ R13, GPR(13)
	MOVQ R14, GPR(14)
	MOVQ R15, GPR(15)
	MOVQ CX, RIP
	MOVQ R11, FLAGS
	MOVQ $256, VECTOR
	JMP leave

	// enterOffset: the host starts here, and comes back after the HLT.
	PCALIGN $1024
enter:
	RDTSC
	SHLQ $32, DX
	ORQ DX, AX
	MOVQ AX, START
	MOVQ ROOT, AX
	TESTQ AX, AX
	JZ keep
	MOVQ AX, CR3
keep:
	MOVQ STALE_COUNT, CX
	TESTQ CX, CX
	JZ flushed
	MOVQ $STATE(128), BX
flush:
	MOVQ (BX), AX
	INVLPG (AX)
	ADDQ $8, BX
	DECQ CX
	JNZ flush
flushed:
	CMPL BASES, $0
	JEQ based
	XORL AX, AX
	MOVW AX, DS
	MOVW AX, ES
	MOVW AX, FS
	MOVW AX, GS
	MOVL $0xc0000100, CX
	MOVL FS_BASE, AX
	MOVL FS_BASE+4, DX
	WRMSR
	MOVL $0xc0000101, CX
	MOVL GS_BASE, AX
	MOVL GS_BASE+4, DX
	WRMSR
based:
	CMPL VECTORS, $0
	JEQ general
	FXRSTOR64 FX
	VMOVDQU YMM(0), Y0
	VMOVDQU YMM(1), Y1
	VMOVDQU YMM(2), Y2
	VMOVDQU YMM(3), Y3
	VMOVDQU YMM(4), Y4
	VMOVDQU YMM(5), Y5
	VMOVDQU YMM(6), Y6
	VMOVDQU YMM(7), Y7
	VMOVDQU YMM(8), Y8
	VMOVDQU YMM(9), Y9
	VMOVDQU YMM(10), Y10
	VMOVDQU YMM(11), Y11
	VMOVDQU YMM(12), Y12
	VMOVDQU YMM(13), Y13
	VMOVDQU YMM(14), Y14
	VMOVDQU YMM(15), Y15
general:
	MOVQ GPR(3), BX
	MOVQ GPR(5), BP
	MOVQ GPR(6), SI
	MOVQ GPR(7), DI
	MOVQ GPR(8), R8
	MOVQ GPR(9), R9
	MOVQ GPR(10), R10
	MOVQ GPR(12), R12
	MOVQ GPR(13), R13
	MOVQ GPR(14), R14
	MOVQ GPR(15), R15
	MOVQ GPR(2), DX
	CMPL FAST, $0
	JEQ slow
	MOVQ GPR(0), AX
	MOVQ GPR(1), CX
	MOVQ GPR(11), R11
	MOVQ GPR(4), SP
	BYTE $0x48
	SYSRET
slow:
	MOVQ $STACK(-40), SP
	MOVQ RIP, AX
	MOVQ AX, IN_RIP
	MOVQ $0x33, IN_CS
	MOVQ FLAGS, AX
	MOVQ AX, IN_FLAGS
	MOVQ GPR(4), AX
	MOVQ AX, IN_SP
	MOVQ $0x2b, IN_SS
	MOVQ GPR(0), AX
	MOVQ GPR(1), CX
	MOVQ GPR(11), R11
	IRETQ

	// CR4.TSD makes RDTSC and RDTSCP protection faults. They count the
	// nanoseconds of the host's clock.
protection:
	MOVQ AX, SAVED_AX
	MOVQ CX, SAVED_CX
	MOVQ DX, SAVED_DX
	CMPQ IN_CODE, $0
	JNE other
	CMPQ SCALE, $0
	JEQ other
	TESTB $3, IN_CS
	JEQ other
	// The CPU fetched all of the instruction, and no byte after it.
	MOVQ IN_RIP, CX
	MOVBLZX (CX), AX
	CMPL AX, $0x0f
	JNE other
	MOVBLZX 1(CX), AX
	MOVL $2, DX
	CMPL AX, $0x31
	JEQ counter
	CMPL AX, $0x01
	JNE other
	MOVBLZX 2(CX), AX
	CMPL AX, $0xf9
	JNE other
	MOVQ $0, SAVED_CX // the CPU's number
	MOVL $3, DX
counter:
	ADDQ DX, IN_RIP
	RDTSC
	SHLQ $32, DX
	ORQ DX, AX
	SUBQ START, AX
	MULQ SCALE
	SHRQ $32, AX
	SHLQ $32, DX
	ORQ DX, AX
	ADDQ CLOCK, AX
	MOVQ AX, DX
	SHRQ $32, DX
	MOVL AX, AX
	MOVQ SAVED_CX, CX
	MOVQ $STACK(-40), SP
	IRETQ
other:
	MOVQ SAVED_AX, AX
	MOVQ SAVED_CX, CX
	MOVQ SAVED_DX, DX
trap:
	TESTB $3, IN_CS
	JEQ broken
	MOVQ AX, GPR(0)
	MOVQ CX, GPR(1)
	MOVQ DX, GPR(2)
	MOVQ BX, GPR(3)
	MOVQ BP, GPR(5)
	MOVQ SI, GPR(6)
	MOVQ DI, GPR(7)
	MOVQ R8, GPR(8)
	MOVQ R9, GPR(9)
	MOVQ R10, GPR(10)
	MOVQ R11, GPR(11)
	MOVQ R12, GPR(12)
	MOVQ R13, GPR(13)
	MOVQ R14, GPR(14)
	MOVQ R15, GPR(15)
	MOVQ IN_SP, AX
	MOVQ AX, GPR(4)
	MOVQ IN_RIP, AX
	MOVQ AX, RIP
	MOVQ IN_FLAGS, AX
	MOVQ AX, FLAGS
	MOVQ IN_VECTOR, AX
	MOVQ AX, VECTOR
	MOVQ IN_CODE, AX
	MOVQ AX, CODE
	MOVQ CR2, AX
	MOVQ AX, FAULT
leave:
	FXSAVE64 FX
	VMOVDQU Y0, YMM(0)
	VMOVDQU Y1, YMM(1)
	VMOVDQU Y2, YMM(2)
	VMOVDQU Y3, YMM(3)
	VMOVDQU Y4, YMM(4)
	VMOVDQU Y5, YMM(5)
	VMOVDQU Y6, YMM(6)
	VMOVDQU Y7, YMM(7)
	VMOVDQU Y8, YMM(8)
	VMOVDQU Y9, YMM(9)
	VMOVDQU Y10, YMM(10)
	VMOVDQU Y11, YMM(11)
	VMOVDQU Y12, YMM(12)
	VMOVDQU Y13, YMM(13)
	VMOVDQU Y14, YMM(14)
	VMOVDQU Y15, YMM(15)
	HLT
	JMP enter
broken:
	// The monitor itself faulted. An I/O exit tells the host.
	MOVQ IN_VECTOR, AX
	MOVQ IN_RIP, DX
	MOVQ AX, VECTOR
	MOVQ DX, FAULT
	OUTB
	JMP broken
	PCALIGN $2048
	RET

TEXT ·monitorCode(SB),NOSPLIT,$0-8
	LEAQ ·monitor(SB), AX
	MOVQ AX, ret+0(FP)
	RET

TEXT ·hostAddressBits(SB),NOSPLIT,$0-4
	MOVL $0x80000008, AX
	CPUID
	ANDL $0xff, AX
	MOVL AX, ret+0(FP)
	RET
