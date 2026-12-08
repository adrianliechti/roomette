#include "textflag.h"

// func fence()
TEXT ·fence(SB),NOSPLIT,$0-0
	WORD	$0xd5033bbf // dmb ish
	RET
