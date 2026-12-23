#include "textflag.h"

TEXT ·call(SB),NOSPLIT,$16-16
	MOVD code+0(FP), R1
	CALL (R1)
	MOVD R0, ret+8(FP)
	RET

// clean does what __clear_cache of libgcc does, with the lines of CTR_EL0.
TEXT ·clean(SB),NOSPLIT,$0-16
	MOVD code+0(FP), R0
	MOVD size+8(FP), R1
	ADD R0, R1
	WORD $0xd53b0022 // MRS CTR_EL0, X2
	MOVD $4, R3
	UBFX $16, R2, $4, R4
	LSL R4, R3, R4
	AND $15, R2, R5
	LSL R5, R3, R5
	MOVD R0, R6
	TBNZ $28, R2, cleaned
data:
	WORD $0xd50b7b26 // DC CVAU, X6
	ADD R4, R6
	CMP R1, R6
	BLO data
cleaned:
	DSB $11
	TBNZ $29, R2, done
	MOVD R0, R6
code:
	WORD $0xd50b7526 // IC IVAU, X6
	ADD R5, R6
	CMP R1, R6
	BLO code
	DSB $11
done:
	ISB $15
	RET
