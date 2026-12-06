// vexprobe runs each 32-byte slot of a file on the processor and prints,
// one line per slot, the signal that ended it and the offset in the slot
// that the signal came from: 4 at 0 is an instruction that the processor
// refuses, 4 elsewhere the UD2 that the slot has where the instruction
// ends. TestVEXOracle compares that with the decoder (vex_oracle_test.go).
//
// It needs no C library. Build it on any host and link it on Linux x86-64:
//
//	clang -target x86_64-linux-gnu -O2 -ffreestanding -fno-stack-protector \
//		-fno-pic -mgeneral-regs-only -c vexprobe.c -o vexprobe.o
//	ld -static -e _start vexprobe.o -o vexprobe
//	./vexprobe vex.bin > hw.txt
//
// Every general register holds the address of a large readable and
// writable mapping, so that any address that ModRM, SIB and a small
// displacement make from them is in it, and the vector registers are
// zero. RSP too: an instruction that the decoder refuses runs into the
// bytes after it, which may return or push.

typedef unsigned long u64;
typedef unsigned int u32;

static long sys(long n, long a, long b, long c, long d, long e, long f) {
	long ret;
	register long r10 __asm__("r10") = d;
	register long r8 __asm__("r8") = e;
	register long r9 __asm__("r9") = f;
	__asm__ volatile("syscall" : "=a"(ret) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9) : "rcx", "r11", "memory");
	return ret;
}

#define ARENA 0x1000000UL // where the data is, and how much of it there is: nine times as much
#define CODE 0x40000000UL
#define ALT 0x50000000UL

u64 saved[8]; // rbx, rbp, r12 to r15, rsp
u64 result[2];

void recover(void);
void enter(void);

__asm__(".text\n"
	"enter:\n"
	"	mov %rbx, saved+0(%rip)\n"
	"	mov %rbp, saved+8(%rip)\n"
	"	mov %r12, saved+16(%rip)\n"
	"	mov %r13, saved+24(%rip)\n"
	"	mov %r14, saved+32(%rip)\n"
	"	mov %r15, saved+40(%rip)\n"
	"	mov %rsp, saved+48(%rip)\n"
	"	vzeroall\n"
	"	movl $0x1f80, saved+56(%rip)\n"
	"	ldmxcsr saved+56(%rip)\n"
	"	mov $0x1000000, %rax\n"
	"	mov %rax, %rbx\n mov %rax, %rcx\n mov %rax, %rdx\n mov %rax, %rsi\n mov %rax, %rdi\n mov %rax, %rbp\n"
	"	mov %rax, %r8\n mov %rax, %r9\n mov %rax, %r10\n mov %rax, %r11\n"
	"	mov %rax, %r12\n mov %rax, %r13\n mov %rax, %r14\n mov %rax, %r15\n"
	"	push $0x202\n popf\n"
	"	mov $0x1000000, %rsi\n"
	"	mov %rsi, %rsp\n"
	"	jmp *code_at(%rip)\n"
	"recover:\n"
	"	mov saved+0(%rip), %rbx\n"
	"	mov saved+8(%rip), %rbp\n"
	"	mov saved+16(%rip), %r12\n"
	"	mov saved+24(%rip), %r13\n"
	"	mov saved+32(%rip), %r14\n"
	"	mov saved+40(%rip), %r15\n"
	"	mov saved+48(%rip), %rsp\n"
	"	vzeroall\n"
	"	ret\n"
	"restorer:\n"
	"	mov $15, %eax\n"
	"	syscall\n");

u64 code_at = CODE;
void restorer(void);

static void handler(int sig, void *info, void *ucontext) {
	u64 *uc = ucontext;
	// uc_mcontext starts at byte 40: r8 to r15, rdi, rsi, rbp, rbx, rdx,
	// rax, rcx, rsp, rip, eflags.
	u64 *g = (u64 *)((char *)uc + 40);
	result[0] = sig;
	result[1] = g[16] - CODE;
	g[16] = (u64)recover;
	g[15] = saved[6];
	g[17] = 0x202;
	(void)info;
}

static void put(char *buf, int *n, u64 v) {
	char t[24];
	int k = 0;
	do {
		t[k++] = '0' + v % 10;
		v /= 10;
	} while (v);
	while (k)
		buf[(*n)++] = t[--k];
}

void _start_c(u64 *sp) {
	char *path = (char *)sp[2];
	long fd = sys(2, (long)path, 0, 0, 0, 0, 0);
	if (fd < 0)
		sys(60, 1, 0, 0, 0, 0, 0);
	long size = sys(8, fd, 0, 2, 0, 0, 0); // lseek to the end
	sys(8, fd, 0, 0, 0, 0, 0);
	char *in = (char *)sys(9, 0, size, 3, 0x22, -1, 0);
	for (long got = 0; got < size;) {
		long n = sys(0, fd, (long)in + got, size - got, 0, 0, 0);
		if (n <= 0)
			sys(60, 2, 0, 0, 0, 0, 0);
		got += n;
	}
	// MAP_FIXED_NOREPLACE | MAP_PRIVATE | MAP_ANONYMOUS
	if (sys(9, ARENA - 0x100000, 10 * ARENA, 3, 0x100022, -1, 0) != (long)(ARENA - 0x100000))
		sys(60, 3, 0, 0, 0, 0, 0);
	if (sys(9, CODE, 4096, 3, 0x100022, -1, 0) != (long)CODE)
		sys(60, 4, 0, 0, 0, 0, 0);
	if (sys(9, ALT, 65536, 3, 0x100022, -1, 0) != (long)ALT)
		sys(60, 5, 0, 0, 0, 0, 0);
	u64 ss[3] = {ALT, 0, 65536};
	sys(131, (long)ss, 0, 0, 0, 0, 0);
	u64 act[4] = {(u64)handler, 0x04000004UL | 0x08000000UL | 0x40000000UL, (u64)restorer, 0};
	for (int sig = 4; sig <= 11; sig++)
		if (sig != 9)
			sys(13, sig, (long)act, 0, 8, 0, 0);
	char out[1 << 16];
	int n = 0;
	for (long at = 0; at + 32 <= size; at += 32) {
		char *code = (char *)CODE;
		sys(10, CODE, 4096, 3, 0, 0, 0);
		for (int i = 0; i < 32; i++)
			code[i] = in[at + i];
		code[32] = 0x0f;
		code[33] = 0x0b;
		// What the instruction stores relative to the pc faults.
		sys(10, CODE, 4096, 5, 0, 0, 0);
		result[0] = result[1] = 0;
		enter();
		put(out, &n, result[0]);
		out[n++] = ' ';
		put(out, &n, result[1]);
		out[n++] = '\n';
		if (n > (1 << 16) - 64) {
			sys(1, 1, (long)out, n, 0, 0, 0);
			n = 0;
		}
	}
	sys(1, 1, (long)out, n, 0, 0, 0);
	sys(60, 0, 0, 0, 0, 0, 0);
}

__asm__(".globl _start\n"
	"_start:\n"
	"	mov %rsp, %rdi\n"
	"	and $-16, %rsp\n"
	"	call _start_c\n");
