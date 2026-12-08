# Dies of a read at 0x40, or with an argument of one above x86-64's
# TASK_SIZE, which is a page less than 1 << 47: for TestGuestFaultLog.
# clang --target=x86_64-linux-gnu -nostdlib -static -fuse-ld=lld -o segv-amd64.elf segv-amd64.S
	.globl _start
_start:
	cmpq $1, (%rsp)         # argc
	jg 1f
	movq $0x40, %rax
	movq (%rax), %rbx
1:	movabsq $0x7ffffffff800, %rax
	movq (%rax), %rbx
