// Dies of a read at 0x40, or with an argument of one at 1 << 48, which is
// TASK_SIZE: for TestGuestFaultLog.
// clang --target=aarch64-linux-gnu -nostdlib -static -fuse-ld=lld -o segv-arm64.elf segv-arm64.S
	.globl _start
_start:
	ldr x0, [sp]            // argc
	cmp x0, #1
	b.gt 1f
	mov x1, #0x40
	ldr x2, [x1]
1:	movz x1, #1, lsl #48    // no top byte for the tag to be in
	ldr x2, [x1]
