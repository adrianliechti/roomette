// evexprobe runs instructions of AVX-512 on the processor, each from the
// state that a case gives, and records what they left: the signal that
// ended them (SIGILL from the UD2 after the instruction, or the fault that
// it raised), where it came from, its address or code, MXCSR, the flags,
// the general registers, K0 to K7, ZMM0 to ZMM31 as the signal frame has
// them, and a hash of the memory that the instruction may write.
// TestEVEXProcessor (evex_probe_test.go) writes the cases and compares the
// interpreter with what this prints.
//
// Build it as vexprobe.c says, and run it as
//
//	./evexprobe cases.bin > results.bin
//
// A case is 2264 bytes: the length of the code and 15 bytes of it, MXCSR,
// the seed of the memory, the sixteen general registers, K0 to K7 and ZMM0
// to ZMM31. A result is 2272 bytes: the signal, the offset in the code it
// came from, the faulting address of SIGSEGV or the code of SIGFPE, MXCSR,
// RFLAGS, the general registers, K0 to K7, ZMM0 to ZMM31 and the hash.
//
// The memory is four pages at DATA: two that may be written, one that may
// only be read and one that is not there. Before each case the first two
// are filled from the case's seed; the third is filled once from seed 0.

typedef unsigned long u64;
typedef unsigned int u32;
typedef unsigned char u8;

static long sys(long n, long a, long b, long c, long d, long e, long f) {
	long ret;
	register long r10 __asm__("r10") = d;
	register long r8 __asm__("r8") = e;
	register long r9 __asm__("r9") = f;
	__asm__ volatile("syscall" : "=a"(ret) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9) : "rcx", "r11", "memory");
	return ret;
}

void *memcpy(void *d, const void *s, unsigned long n) {
	for (unsigned long i = 0; i < n; i++)
		((char *)d)[i] = ((const char *)s)[i];
	return d;
}

void *memset(void *d, int c, unsigned long n) {
	for (unsigned long i = 0; i < n; i++)
		((char *)d)[i] = c;
	return d;
}

#define CODE 0x40000000UL
#define ALT 0x48000000UL
#define DATA 0x50000000UL

struct input {
	u8 len, code[15];
	u32 mxcsr, seed;
	u64 gpr[16]; // RAX, RCX, RDX, RBX, RSP, RBP, RSI, RDI, R8 to R15
	u64 k[8];
	u8 zmm[32][64];
};
struct output {
	u32 sig, at;
	u64 addr;
	u32 mxcsr, flags;
	u64 gpr[16];
	u64 k[8];
	u8 zmm[32][64];
	u64 mem;
};

u64 saved[8];
struct input *current;
struct output result;
u32 offset[8]; // of the state components in the signal frame, from CPUID

void recover(void);
void enter(void);
void restorer(void);
u64 code_at = CODE;

#define Z(n) "	vmovdqu64 " #n "*64+216(%rsi), %zmm" #n "\n"
__asm__(".text\n"
	"enter:\n"
	"	mov %rbx, saved+0(%rip)\n mov %rbp, saved+8(%rip)\n mov %r12, saved+16(%rip)\n"
	"	mov %r13, saved+24(%rip)\n mov %r14, saved+32(%rip)\n mov %r15, saved+40(%rip)\n"
	"	mov %rsp, saved+48(%rip)\n"
	"	mov current(%rip), %rsi\n"
	"	ldmxcsr 16(%rsi)\n"
	Z(0) Z(1) Z(2) Z(3) Z(4) Z(5) Z(6) Z(7) Z(8) Z(9) Z(10) Z(11) Z(12) Z(13) Z(14) Z(15)
	Z(16) Z(17) Z(18) Z(19) Z(20) Z(21) Z(22) Z(23) Z(24) Z(25) Z(26) Z(27) Z(28) Z(29) Z(30) Z(31)
	"	kmovq 152(%rsi), %k0\n kmovq 160(%rsi), %k1\n kmovq 168(%rsi), %k2\n kmovq 176(%rsi), %k3\n"
	"	kmovq 184(%rsi), %k4\n kmovq 192(%rsi), %k5\n kmovq 200(%rsi), %k6\n kmovq 208(%rsi), %k7\n"
	"	push $0x202\n popf\n"
	"	mov 24(%rsi), %rax\n mov 32(%rsi), %rcx\n mov 40(%rsi), %rdx\n mov 48(%rsi), %rbx\n"
	"	mov 56(%rsi), %rsp\n mov 64(%rsi), %rbp\n mov 80(%rsi), %rdi\n"
	"	mov 88(%rsi), %r8\n mov 96(%rsi), %r9\n mov 104(%rsi), %r10\n mov 112(%rsi), %r11\n"
	"	mov 120(%rsi), %r12\n mov 128(%rsi), %r13\n mov 136(%rsi), %r14\n mov 144(%rsi), %r15\n"
	"	mov 72(%rsi), %rsi\n"
	"	jmp *code_at(%rip)\n"
	"recover:\n"
	"	mov saved+0(%rip), %rbx\n mov saved+8(%rip), %rbp\n mov saved+16(%rip), %r12\n"
	"	mov saved+24(%rip), %r13\n mov saved+32(%rip), %r14\n mov saved+40(%rip), %r15\n"
	"	mov saved+48(%rip), %rsp\n"
	"	ret\n"
	"restorer:\n"
	"	mov $15, %eax\n"
	"	syscall\n");

// The registers of the signal frame's general registers in the order of
// their numbers: RAX, RCX, RDX, RBX, RSP, RBP, RSI, RDI, R8 to R15.
static const int greg[16] = {13, 14, 12, 11, 15, 10, 9, 8, 0, 1, 2, 3, 4, 5, 6, 7};

static void handler(int sig, void *info, void *ucontext) {
	u64 *g = (u64 *)((char *)ucontext + 40);
	u8 *fp = *(u8 **)((char *)ucontext + 224);
	result.sig = sig;
	result.at = g[16] - CODE;
	result.addr = 0;
	if (sig == 11 || sig == 7)
		result.addr = *(u64 *)((char *)info + 16);
	if (sig == 8)
		result.addr = *(u32 *)((char *)info + 8); // si_code
	result.flags = g[17];
	for (int i = 0; i < 16; i++)
		result.gpr[i] = g[greg[i]];
	result.mxcsr = *(u32 *)(fp + 24);
	u64 bv = *(u64 *)(fp + 512);
	for (int i = 0; i < 32; i++)
		for (int j = 0; j < 64; j++) {
			u8 v = 0;
			if (i < 16 && j < 16)
				v = fp[160 + 16 * i + j];
			else if (i < 16 && j < 32)
				v = bv & 4 ? fp[offset[2] + 16 * i + j - 16] : 0;
			else if (i < 16)
				v = bv & 64 ? fp[offset[6] + 32 * i + j - 32] : 0;
			else
				v = bv & 128 ? fp[offset[7] + 64 * (i - 16) + j] : 0;
			result.zmm[i][j] = v;
		}
	for (int i = 0; i < 8; i++)
		result.k[i] = bv & 32 ? *(u64 *)(fp + offset[5] + 8 * i) : 0;
	g[16] = (u64)recover;
	g[15] = saved[6];
	g[17] = 0x202;
	// The handler's own MXCSR goes back too: no exception left pending.
	*(u32 *)(fp + 24) = 0x1f80;
}

// next is the generator of the memory's numbers, xorshift64*; one in
// sixteen is a special one.
static u64 next(u64 *s) {
	u64 x = *s;
	x ^= x >> 12;
	x ^= x << 25;
	x ^= x >> 27;
	*s = x;
	return x * 0x2545f4914f6cdd1dUL;
}
static const u64 special[] = {
	0, 0x8000000000000000UL, 0x7ff0000000000000UL, 0xfff0000000000000UL, 0x7ff8000000000000UL,
	0x7ff4000000000000UL, 1, 0x000fffffffffffffUL, 0x3ff0000000000000UL, 0xbff0000000000000UL,
	0x7fefffffffffffffUL, 0x0010000000000000UL, 0x3f8000007f800000UL, 0xff80000000000001UL,
	0x7fc000007fa00000UL, 0x8000000000000000UL, 0x7f7fffff00800000UL, 0x4b000000cf000000UL,
};
static void fill(u64 *p, int words, u32 seed) {
	u64 s = (u64)seed * 0x9e3779b97f4a7c15UL + 1;
	for (int i = 0; i < words; i++) {
		u64 v = next(&s);
		if (v >> 60 == 0)
			v = special[(v >> 32) % (sizeof special / sizeof special[0])];
		p[i] = v;
	}
}

static u64 hash(const u8 *p, long n) {
	u64 h = 0xcbf29ce484222325UL;
	for (long i = 0; i < n; i++) {
		h ^= p[i];
		h *= 0x100000001b3UL;
	}
	return h;
}

static void writeAll(char *b, long n) {
	while (n > 0) {
		long k = sys(1, 1, (long)b, n, 0, 0, 0);
		if (k <= 0)
			sys(60, 4, 0, 0, 0, 0, 0);
		b += k;
		n -= k;
	}
}

void _start_c(u64 *sp) {
	long fd = sys(2, sp[2], 0, 0, 0, 0, 0);
	if (fd < 0)
		sys(60, 1, 0, 0, 0, 0, 0);
	long size = sys(8, fd, 0, 2, 0, 0, 0);
	sys(8, fd, 0, 0, 0, 0, 0);
	char *in = (char *)sys(9, 0, size, 3, 0x22, -1, 0);
	for (long got = 0; got < size;) {
		long n = sys(0, fd, (long)in + got, size - got, 0, 0, 0);
		if (n <= 0)
			sys(60, 2, 0, 0, 0, 0, 0);
		got += n;
	}
	if (sys(9, CODE, 4096, 3, 0x100022, -1, 0) != (long)CODE || sys(9, ALT, 65536, 3, 0x100022, -1, 0) != (long)ALT ||
		sys(9, DATA, 3 * 4096, 3, 0x100022, -1, 0) != (long)DATA)
		sys(60, 3, 0, 0, 0, 0, 0);
	fill((u64 *)(DATA + 8192), 512, 0);
	sys(10, DATA + 8192, 4096, 1, 0, 0, 0);
	for (u32 i = 2; i < 8; i++) {
		u32 a = 0xd, b = 0, c = i, d = 0;
		__asm__ volatile("cpuid" : "+a"(a), "+b"(b), "+c"(c), "=d"(d));
		offset[i] = b;
	}
	u64 ss[3] = {ALT, 0, 65536};
	sys(131, (long)ss, 0, 0, 0, 0, 0);
	u64 act[4] = {(u64)handler, 0x04000004UL | 0x08000000UL | 0x40000000UL, (u64)restorer, 0};
	for (int sig = 4; sig <= 11; sig++)
		if (sig != 9)
			sys(13, sig, (long)act, 0, 8, 0, 0);
	static struct output out[64];
	int n = 0;
	for (long at = 0; at + (long)sizeof(struct input) <= size; at += sizeof(struct input)) {
		current = (struct input *)(in + at);
		u8 *code = (u8 *)CODE;
		sys(10, CODE, 4096, 3, 0, 0, 0);
		for (int i = 0; i < 15; i++)
			code[i] = i < current->len ? current->code[i] : 0x90;
		code[current->len] = 0x0f;
		code[current->len + 1] = 0x0b;
		sys(10, CODE, 4096, 5, 0, 0, 0);
		fill((u64 *)DATA, 1024, current->seed);
		enter();
		result.mem = hash((u8 *)DATA, 8192);
		out[n++] = result;
		if (n == 64) {
			writeAll((char *)out, sizeof out);
			n = 0;
		}
	}
	writeAll((char *)out, n * sizeof(struct output));
	sys(60, 0, 0, 0, 0, 0, 0);
}

__asm__(".globl _start\n_start:\n mov %rsp, %rdi\n and $-16, %rsp\n call _start_c\n");
