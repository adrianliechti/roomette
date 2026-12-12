#include "go_asm.h"
#include "textflag.h"

// func faultHandler()
//
// The handler of SIGSEGV and SIGBUS (fault_linux.go), with the signal's
// number in R0, its siginfo in R1, the ucontext in R2 and the return to the
// kernel in R30. A fault of watched code goes on at the stub of its range,
// with where the fault was (si_addr) in X16 and the instruction that made
// it in X17, or for code that keeps its registers both in the memory that
// its register points at; any other goes to the handler that was there
// before, with the registers that it needs as they came. R18 and R28 are
// left alone.
TEXT ·faultHandler(SB),NOSPLIT|NOFRAME,$0-0
	MOVD	440(R2), R3		// uc_mcontext.pc
	MOVD	$·faultCode(SB), R4
	MOVD	$const_faultSlots, R5
loop:
	MOVD	faultRange_end(R4), R6
	CMP	R6, R3
	BHS	next
	MOVD	faultRange_start(R4), R6
	CMP	R6, R3
	BLO	next
	MOVD	16(R1), R6		// si_addr
	MOVD	faultRange_base(R4), R7
	CBNZ	R7, into
	MOVD	R6, 312(R2)		// uc_mcontext.regs[16]
	MOVD	R3, 320(R2)		// uc_mcontext.regs[17]
	B	stub
into:
	MOVD	(R2)(R7), R7		// the register that points at the memory
	MOVD	faultRange_save(R4), R8
	ADD	R8, R7
	MOVD	R3, 0(R7)
	MOVD	R6, 8(R7)
stub:
	MOVD	faultRange_stub(R4), R6
	MOVD	R6, 440(R2)
	RET
next:
	ADD	$faultRange__size, R4
	SUBS	$1, R5
	BNE	loop
	CMP	$7, R0			// SIGBUS
	BEQ	bus
	MOVD	·oldSegv(SB), R6
	JMP	(R6)
bus:
	MOVD	·oldBus(SB), R6
	JMP	(R6)

GLOBL	·faultHandlerAddr(SB), RODATA, $8
DATA	·faultHandlerAddr(SB)/8, $·faultHandler(SB)
