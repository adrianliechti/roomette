#include "textflag.h"

// func dczid() uint64
TEXT ·dczid(SB),NOSPLIT,$0-8
	WORD	$0xd53b00e0 // mrs x0, dczid_el0
	MOVD	R0, ret+0(FP)
	RET
