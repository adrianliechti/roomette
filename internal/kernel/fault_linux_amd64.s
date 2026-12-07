#include "go_asm.h"
#include "textflag.h"

// func faultHandler()
//
// The handler of SIGSEGV and SIGBUS (fault_linux.go), with the signal's
// number in DI, its siginfo in SI and the ucontext in DX, and the address
// that returns to the kernel on the stack. A fault of compiled code goes on
// at the stub of its range, with where the fault was (si_addr) in R11 and
// the instruction that made it in R10; any other goes to the handler that
// was there before, with the registers and the stack as they came.
TEXT ·faultHandler(SB),NOSPLIT|NOFRAME,$0-0
	MOVQ	168(DX), AX		// uc_mcontext.gregs[REG_RIP]
	LEAQ	·faultCode(SB), CX
	MOVQ	$const_faultSlots, R8
loop:
	CMPQ	AX, faultRange_end(CX)
	JAE	next
	CMPQ	AX, faultRange_start(CX)
	JB	next
	MOVQ	16(SI), R9		// si_addr
	MOVQ	R9, 64(DX)		// gregs[REG_R11]
	MOVQ	AX, 56(DX)		// gregs[REG_R10]
	MOVQ	faultRange_stub(CX), R9
	MOVQ	R9, 168(DX)
	RET
next:
	ADDQ	$faultRange__size, CX
	DECQ	R8
	JNZ	loop
	CMPQ	DI, $7			// SIGBUS
	JEQ	bus
	MOVQ	·oldSegv(SB), AX
	JMP	AX
bus:
	MOVQ	·oldBus(SB), AX
	JMP	AX

GLOBL	·faultHandlerAddr(SB), RODATA, $8
DATA	·faultHandlerAddr(SB)/8, $·faultHandler(SB)
