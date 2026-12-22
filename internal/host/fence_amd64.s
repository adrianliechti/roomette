#include "textflag.h"

// func fence()
TEXT ·fence(SB),NOSPLIT,$0-0
	MFENCE
	RET

// func pause()
TEXT ·pause(SB),NOSPLIT,$0-0
	MOVL	$8, AX
again:
	PAUSE
	SUBL	$1, AX
	JNE	again
	RET
