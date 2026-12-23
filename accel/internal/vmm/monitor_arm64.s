//go:build linux || darwin

#include "textflag.h"

// The monitor runs at EL1 of the VM, at monitorVA, copied from here. It must
// not depend on its address or call anything. Its stack pointer is the page
// of monitorState, of which the registers come first. Interrupts are masked.
#define SP0 248
#define PC0 256
#define NZCV0 264
#define FPCR0 268
#define FPSR0 272
#define PSTATE0 276
#define TLS0 280
#define ROOT 800
#define STALE_PAGES 808
#define STALE_SPACES 816
#define CLOCK 824
#define SCALE 832
#define START 840
#define VECTORS 848
#define NEW_CODE 856
#define REASON 864
#define SYNDROME 872
#define FAULT 880
#define PAGES 928
#define SPACES 1440
#define DOORBELL 8192

#define SYNC 0
#define INTERRUPT 1
#define BROKEN 2

#define VECTOR(reason, handler) PCALIGN $128; STP (R0, R1), (RSP); MOVD $reason, R1; JMP handler

TEXT ·monitor(SB),NOSPLIT|NOFRAME,$0
	// From EL1 itself, which has no exceptions. The first is written out for
	// go vet, which else takes what follows for a function that Go calls.
	STP (R0, R1), (RSP)
	MOVD $BROKEN, R1
	JMP broken
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	// From user code: synchronous, IRQ, FIQ and SError.
	VECTOR(SYNC, sync)
	VECTOR(INTERRUPT, save)
	VECTOR(INTERRUPT, save)
	VECTOR(BROKEN, broken)
	// From 32-bit user code, which there is not.
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)
	VECTOR(BROKEN, broken)

	// enterOffset: the host starts here, and comes back after the doorbell.
	PCALIGN $2048
enter:
	ISB $15
	MRS CNTVCT_EL0, R0
	MOVD R0, START(RSP)
	DSB $15
	MOVD ROOT(RSP), R0
	CBZ R0, rooted
	MSR R0, TTBR0_EL1
	ISB $15
rooted:
	MOVD STALE_PAGES(RSP), R1
	MOVD STALE_SPACES(RSP), R2
	ORR R1, R2, R3
	CBZ R3, flushed
	ADD $PAGES, RSP, R3
	CBZ R1, spaces
page:
	MOVD.P 8(R3), R0
	TLBI VAE1, R0
	SUB $1, R1
	CBNZ R1, page
spaces:
	ADD $SPACES, RSP, R3
	CBZ R2, wait
space:
	MOVD.P 8(R3), R0
	TLBI ASIDE1, R0
	SUB $1, R2
	CBNZ R2, space
wait:
	DSB $15
	ISB $15
flushed:
	MOVD NEW_CODE(RSP), R0
	CBZ R0, coded
	WORD $0xd508751f // IC IALLU
	DSB $15
	ISB $15
coded:
	MOVD VECTORS(RSP), R0
	CBZ R0, general
	MOVWU FPCR0(RSP), R0
	MOVWU FPSR0(RSP), R1
	MSR R0, FPCR
	MSR R1, FPSR
	FLDPQ 288(RSP), (F0, F1)
	FLDPQ 320(RSP), (F2, F3)
	FLDPQ 352(RSP), (F4, F5)
	FLDPQ 384(RSP), (F6, F7)
	FLDPQ 416(RSP), (F8, F9)
	FLDPQ 448(RSP), (F10, F11)
	FLDPQ 480(RSP), (F12, F13)
	FLDPQ 512(RSP), (F14, F15)
	FLDPQ 544(RSP), (F16, F17)
	FLDPQ 576(RSP), (F18, F19)
	FLDPQ 608(RSP), (F20, F21)
	FLDPQ 640(RSP), (F22, F23)
	FLDPQ 672(RSP), (F24, F25)
	FLDPQ 704(RSP), (F26, F27)
	FLDPQ 736(RSP), (F28, F29)
	FLDPQ 768(RSP), (F30, F31)
general:
	// Only the flags and DIT are user code's.
	MOVWU NZCV0(RSP), R0
	MOVWU PSTATE0(RSP), R1
	AND $0xf0000000, R0
	AND $0x1000000, R1
	ORR R1, R0
	MSR R0, SPSR_EL1
	MOVD TLS0(RSP), R0
	MSR R0, TPIDR_EL0
	LDP SP0(RSP), (R0, R1)
	MSR R0, SP_EL0
	MSR R1, ELR_EL1
	LDP 16(RSP), (R2, R3)
	LDP 32(RSP), (R4, R5)
	LDP 48(RSP), (R6, R7)
	LDP 64(RSP), (R8, R9)
	LDP 80(RSP), (R10, R11)
	LDP 96(RSP), (R12, R13)
	LDP 112(RSP), (R14, R15)
	LDP 128(RSP), (R16, R17)
	LDP 144(RSP), (R18_PLATFORM, R19)
	LDP 160(RSP), (R20, R21)
	LDP 176(RSP), (R22, R23)
	LDP 192(RSP), (R24, R25)
	LDP 208(RSP), (R26, R27)
	LDP 224(RSP), (g, R29)
	MOVD 240(RSP), R30
	LDP (RSP), (R0, R1)
	ERET

sync:
	MRS ESR_EL1, R0
	LSR $26, R0, R1
	CMP $0x18, R1
	BEQ system
other:
	MOVD $SYNC, R1
	JMP save

	// CNTKCTL_EL1 traps reads of the counter and of its frequency. It
	// counts the nanoseconds of the host's clock.
system:
	STP (R2, R3), 16(RSP)
	// The assembler would take R27, which is the user's, for this mask.
	MOVD $0x3ffc1f, R2
	AND R2, R0, R1
	UBFX $5, R0, $5, R3 // the destination
	MOVD $0x30f801, R2 // MRS CNTFRQ_EL0
	CMP R2, R1
	BEQ frequency
	MOVD $0x34f801, R2 // MRS CNTVCT_EL0
	CMP R2, R1
	BEQ counter
	LDP 16(RSP), (R2, R3)
	JMP other
frequency:
	MOVD $1000000000, R2
	JMP answer
counter:
	ISB $15
	MRS CNTVCT_EL0, R2
	MOVD START(RSP), R0
	SUB R0, R2
	MOVD SCALE(RSP), R0
	UMULH R0, R2, R1
	MUL R0, R2, R2
	EXTR $32, R2, R1, R2
	MOVD CLOCK(RSP), R0
	ADD R0, R2
answer:
	MRS ELR_EL1, R0
	ADD $4, R0
	MSR R0, ELR_EL1
	ADR registers, R1
	ADD R3<<3, R1
	JMP (R1)
registers:
	MOVD R2, 0(RSP)
	JMP answered
	MOVD R2, 8(RSP)
	JMP answered
	MOVD R2, 16(RSP)
	JMP answered
	MOVD R2, 24(RSP)
	JMP answered
	MOVD R2, R4
	JMP answered
	MOVD R2, R5
	JMP answered
	MOVD R2, R6
	JMP answered
	MOVD R2, R7
	JMP answered
	MOVD R2, R8
	JMP answered
	MOVD R2, R9
	JMP answered
	MOVD R2, R10
	JMP answered
	MOVD R2, R11
	JMP answered
	MOVD R2, R12
	JMP answered
	MOVD R2, R13
	JMP answered
	MOVD R2, R14
	JMP answered
	MOVD R2, R15
	JMP answered
	MOVD R2, R16
	JMP answered
	MOVD R2, R17
	JMP answered
	MOVD R2, R18_PLATFORM
	JMP answered
	MOVD R2, R19
	JMP answered
	MOVD R2, R20
	JMP answered
	MOVD R2, R21
	JMP answered
	MOVD R2, R22
	JMP answered
	MOVD R2, R23
	JMP answered
	MOVD R2, R24
	JMP answered
	MOVD R2, R25
	JMP answered
	MOVD R2, R26
	JMP answered
	MOVD R2, R27
	JMP answered
	MOVD R2, g
	JMP answered
	MOVD R2, R29
	JMP answered
	MOVD R2, R30
	JMP answered
	NOOP
answered:
	LDP 16(RSP), (R2, R3)
	LDP (RSP), (R0, R1)
	ERET

save:
	MOVD R1, REASON(RSP)
	STP (R2, R3), 16(RSP)
	STP (R4, R5), 32(RSP)
	STP (R6, R7), 48(RSP)
	STP (R8, R9), 64(RSP)
	STP (R10, R11), 80(RSP)
	STP (R12, R13), 96(RSP)
	STP (R14, R15), 112(RSP)
	STP (R16, R17), 128(RSP)
	STP (R18_PLATFORM, R19), 144(RSP)
	STP (R20, R21), 160(RSP)
	STP (R22, R23), 176(RSP)
	STP (R24, R25), 192(RSP)
	STP (R26, R27), 208(RSP)
	STP (g, R29), 224(RSP)
	MOVD R30, 240(RSP)
	FSTPQ (F0, F1), 288(RSP)
	FSTPQ (F2, F3), 320(RSP)
	FSTPQ (F4, F5), 352(RSP)
	FSTPQ (F6, F7), 384(RSP)
	FSTPQ (F8, F9), 416(RSP)
	FSTPQ (F10, F11), 448(RSP)
	FSTPQ (F12, F13), 480(RSP)
	FSTPQ (F14, F15), 512(RSP)
	FSTPQ (F16, F17), 544(RSP)
	FSTPQ (F18, F19), 576(RSP)
	FSTPQ (F20, F21), 608(RSP)
	FSTPQ (F22, F23), 640(RSP)
	FSTPQ (F24, F25), 672(RSP)
	FSTPQ (F26, F27), 704(RSP)
	FSTPQ (F28, F29), 736(RSP)
	FSTPQ (F30, F31), 768(RSP)
	MRS SP_EL0, R0
	MRS ELR_EL1, R1
	STP (R0, R1), SP0(RSP)
	MRS SPSR_EL1, R0
	AND $0xf0000000, R0, R1
	MOVW R1, NZCV0(RSP)
	AND $0x1000000, R0, R1
	MOVW R1, PSTATE0(RSP)
	MRS FPCR, R0
	MRS FPSR, R1
	MOVW R0, FPCR0(RSP)
	MOVW R1, FPSR0(RSP)
	MRS TPIDR_EL0, R0
	MOVD R0, TLS0(RSP)
	MRS ESR_EL1, R0
	MRS FAR_EL1, R1
	STP (R0, R1), SYNDROME(RSP)
	ADD $DOORBELL, RSP, R1
	MOVD ZR, (R1)
	JMP enter

broken:
	MOVD R1, REASON(RSP)
	MRS ESR_EL1, R0
	MRS FAR_EL1, R1
	STP (R0, R1), SYNDROME(RSP)
	MRS ELR_EL1, R0
	ADD $DOORBELL, RSP, R1
	MOVD R0, (R1)
	JMP broken
	PCALIGN $2048
	RET

TEXT ·monitorCode(SB),NOSPLIT,$0-8
	MOVD $·monitor(SB), R0
	MOVD R0, ret+0(FP)
	RET

TEXT ·cleanData(SB),NOSPLIT,$0-24
	MOVD at+0(FP), R0
	MOVD size+8(FP), R2
	MOVD line+16(FP), R1
	ADD R0, R2
clean:
	WORD $0xd50b7b20 // DC CVAU, X0
	ADD R1, R0
	CMP R2, R0
	BLO clean
	DSB $11
	RET

TEXT ·counterFrequency(SB),NOSPLIT,$0-8
	MRS CNTFRQ_EL0, R0
	MOVD R0, ret+0(FP)
	RET

TEXT ·zeroBlock(SB),NOSPLIT,$0-8
	MRS DCZID_EL0, R0
	MOVD R0, ret+0(FP)
	RET
