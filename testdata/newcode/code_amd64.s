#include "textflag.h"

TEXT ·call(SB),NOSPLIT,$0-16
	MOVQ code+0(FP), AX
	CALL AX
	MOVQ AX, ret+8(FP)
	RET

TEXT ·clean(SB),NOSPLIT,$0-16
	RET
