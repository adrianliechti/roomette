#include "textflag.h"

// func fence()
TEXT ·fence(SB),NOSPLIT,$0-0
	WORD	$0xd5033bbf // dmb ish
	RET

// func pause()
TEXT ·pause(SB),NOSPLIT,$0-0
	MOVD	$8, R0
again:
	WORD	$0xd5033fdf // isb: a yield does nothing on most processors
	SUB	$1, R0
	CBNZ	R0, again
	RET
