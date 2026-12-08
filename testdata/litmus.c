// Litmus tests of the memory order for a guest with several CPUs: threads
// that begin each round together and race on a few places, and count the
// outcomes that the processor's order forbids. On x86-64 the program's
// loads and stores are plain MOVs, and the order is x86-64's (x86-TSO),
// which the translator keeps on an ARM64 host; on AArch64 they are the
// loads that acquire and the stores that release, and the barriers. Either
// way no outcome that it checks may come out. SB's, which both allow, is
// counted. It prints a line for each test, and "litmus ok" at the end, or
// "litmus FAIL".
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -mno-outline-atomics -o litmus-arm64.elf litmus.c
//	... --target=x86_64-linux-gnu -o litmus-amd64.elf litmus.c
//
// The first argument is how many rounds each test runs (20000 if there is
// none).

typedef unsigned long u64;
typedef unsigned int u32;
typedef unsigned char u8;
typedef u32 v4 __attribute__((vector_size(16)));

#if defined(__aarch64__)
#define SYS_write 64
#define SYS_exit 93
#define SYS_exit_group 94
#define SYS_futex 98
#define SYS_sched_yield 124
#define SYS_mmap 222
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d, x4 __asm__("x4") = e, x5 __asm__("x5") = f;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}
__asm__(".text\n.global start_thread\nstart_thread:\n"
	"mov x4, x2\nmov x2, #0\nmov x3, #0\nmov x8, #220\nsvc 0\ncbz x0, 1f\nret\n"
	"1: ldp x1, x0, [sp], #16\nblr x1\nmov x0, #0\nmov x8, #93\nsvc 0\n"
	".global _start\n_start:\nmov x0, sp\nbl start\n");
#define pause() __asm__ volatile("yield")
#else
#define SYS_write 1
#define SYS_exit 60
#define SYS_exit_group 231
#define SYS_futex 202
#define SYS_sched_yield 24
#define SYS_mmap 9
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long r10 __asm__("r10") = d, r8 __asm__("r8") = e, r9 __asm__("r9") = f;
	long r;
	__asm__ volatile("syscall" : "=a"(r) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9) : "rcx", "r11", "memory");
	return r;
}
__asm__(".text\n.global start_thread\nstart_thread:\n"
	"mov %rdx, %r10\nxor %edx, %edx\nxor %r8d, %r8d\nmov $56, %eax\nsyscall\ntest %rax, %rax\njz 1f\nret\n"
	"1: pop %rax\npop %rdi\ncall *%rax\nxor %edi, %edi\nmov $60, %eax\nsyscall\n"
	".global _start\n_start:\nmov %rsp, %rdi\nand $-16, %rsp\ncall start\n");
#define pause() __asm__ volatile("pause")
#endif

long start_thread(long flags, void *stack, int *ctid);

static void print(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	syscall6(SYS_write, 1, (long)s, n, 0, 0, 0);
}
static void number(u64 v) {
	char b[24];
	int i = 23;
	b[i] = 0;
	do
		b[--i] = '0' + v % 10;
	while (v /= 10);
	print(b + i);
}

#define load(p) __atomic_load_n(p, __ATOMIC_ACQUIRE)
#define store(p, v) __atomic_store_n(p, v, __ATOMIC_RELEASE)
#define relaxed(p) __atomic_load_n(p, __ATOMIC_RELAXED)
#define set(p, v) __atomic_store_n(p, v, __ATOMIC_RELAXED)

// The places that the threads race on, each in a cache line of its own.
#define LINE __attribute__((aligned(64)))
static u32 x LINE, y LINE, arrived LINE;
static v4 data LINE, flag LINE;
static u8 bytes[64] LINE;

#define THREADS 4
static int tids[THREADS];
static u64 rounds = 20000;

// run runs f on n threads, the argument of each its number.
static void run(int n, void (*f)(long)) {
	arrived = 0;
	for (long i = 0; i < n; i++) {
		u64 *stack = (u64 *)syscall6(SYS_mmap, 0, 1 << 16, 3, 0x22, -1, 0) + (1 << 13);
		*--stack = i;
		*--stack = (u64)f;
		__atomic_store_n(&tids[i], 1, __ATOMIC_SEQ_CST);
		// CLONE_VM, FS, FILES, SIGHAND, THREAD, SYSVSEM, CHILD_CLEARTID
		if (start_thread(0x100 | 0x200 | 0x400 | 0x800 | 0x10000 | 0x40000 | 0x200000, stack, &tids[i]) < 0) {
			print("litmus FAIL: clone\n");
			syscall6(SYS_exit_group, 1, 0, 0, 0, 0, 0);
		}
	}
	for (int i = 0; i < n; i++) {
		int t;
		while ((t = __atomic_load_n(&tids[i], __ATOMIC_SEQ_CST)) != 0)
			syscall6(SYS_futex, (long)&tids[i], 0, t, 0, 0, 0);
	}
}

// barrier waits until all n threads have come to it as often as this one,
// and then a little more, a random while.
static void barrier(int n, u32 *count, u64 *seed) {
	__atomic_fetch_add(&arrived, 1, __ATOMIC_SEQ_CST);
	*count += n;
	for (int spins = 1; __atomic_load_n(&arrived, __ATOMIC_SEQ_CST) < *count; spins++) {
		pause();
		if (spins % 4096 == 0)
			syscall6(SYS_sched_yield, 0, 0, 0, 0, 0, 0);
	}
	*seed = *seed * 6364136223846793005UL + 1442695040888963407UL;
	for (u64 k = *seed >> 55; k > 0; k--)
		__asm__ volatile("");
}

// What each thread saw in the round, and how often each outcome came.
static u32 seen[THREADS][16] LINE;
static u64 outcomes[256];

// round runs the rounds of a test of n threads: body is what a thread does
// in one, and the first thread counts the outcome after it (with what
// after gives it, if anything) and resets the places.
static void rounds_of(long me, int n, u32 (*body)(long), u32 (*after)(void)) {
	u32 count = 0;
	u64 seed = 0x9e3779b97f4a7c15UL * (me + 1);
	for (u64 r = 0; r < rounds; r++) {
		barrier(n, &count, &seed);
		seen[me][0] = body(me);
		barrier(n, &count, &seed);
		if (me == 0) {
			u32 o = after ? after() : seen[0][0];
			for (int k = 1; k < n; k++)
				o |= seen[k][0] << (2 * k);
			outcomes[o & 255]++;
			x = y = 0;
			data = flag = (v4){0, 0, 0, 0};
			for (int i = 0; i < 64; i++)
				bytes[i] = 0;
		}
	}
}

static u32 mp(long me) {
	if (me == 0) {
		set(&x, 1);
		store(&y, 1);
		return 0;
	}
	u32 a = load(&y);
	return a | load(&x) << 1;
}
static u32 lb(long me) {
	u32 *mine = me ? &y : &x, *other = me ? &x : &y;
	u32 a = load(mine);
	store(other, 1);
	return a;
}
static u32 sb(long me) {
	u32 *mine = me ? &y : &x, *other = me ? &x : &y;
	store(mine, 1);
	return load(other);
}
static u32 sb_fence(long me) {
	u32 *mine = me ? &y : &x, *other = me ? &x : &y;
	store(mine, 1);
	__atomic_thread_fence(__ATOMIC_SEQ_CST);
	return load(other);
}
#if defined(__aarch64__)
// SB of a store that releases and a load that acquires as STLR and LDAR,
// whose order is sequential: that is ARMv8's, not C's. With FEAT_LRCPC2,
// the store is STLUR.
static int has_stlur;
static u32 sb_stlr(long me) {
	u32 *mine = me ? &y : &x, *other = me ? &x : &y, v;
	__asm__ volatile("stlr %w1, [%0]" : : "r"(mine), "r"(1) : "memory");
	__asm__ volatile("ldar %w0, [%1]" : "=r"(v) : "r"(other) : "memory");
	return v;
}
static u32 sb_stlur(long me) {
	register u32 *mine __asm__("x0") = me ? &y : &x;
	register u32 one __asm__("x1") = 1;
	u32 *other = me ? &x : &y, v;
	__asm__ volatile(".inst 0x99000001" : : "r"(mine), "r"(one) : "memory"); // stlur w1, [x0]
	__asm__ volatile("ldar %w0, [%1]" : "=r"(v) : "r"(other) : "memory");
	return v;
}
#endif
static u32 iriw(long me) {
	switch (me) {
	case 0:
		store(&x, 1);
		return 0;
	case 1:
		store(&y, 1);
		return 0;
	case 2: {
		u32 a = load(&x);
		return a | load(&y) << 1;
	}
	}
	u32 a = load(&y);
	return a | load(&x) << 1;
}
static u32 two_two_w(long me) {
	u32 *first = me ? &y : &x, *second = me ? &x : &y;
	store(first, 1);
	store(second, 2);
	return 0;
}
static u32 both_one(void) { return x == 1 && y == 1; }
static u32 mp_vector(long me) {
	if (me == 0) {
		*(volatile v4 *)&data = (v4){1, 1, 1, 1};
		__atomic_thread_fence(__ATOMIC_RELEASE);
		*(volatile v4 *)&flag = (v4){1, 1, 1, 1};
		return 0;
	}
	v4 f = *(volatile v4 *)&flag;
	__atomic_thread_fence(__ATOMIC_ACQUIRE);
	v4 d = *(volatile v4 *)&data;
	u32 seen = (f[0] | f[3]) != 0, short_of = (d[0] & d[1] & d[2] & d[3]) == 0;
	return seen | short_of << 1;
}
static u32 mp_bytes(long me) {
	if (me == 0) {
#if defined(__x86_64__)
		void *d = bytes;
		long n = 64;
		__asm__ volatile("rep stosb" : "+D"(d), "+c"(n) : "a"(1) : "memory");
#else
		for (int i = 0; i < 64; i++)
			((volatile u8 *)bytes)[i] = 1;
#endif
		store(&x, 1);
		return 0;
	}
	u8 copy[64];
	u32 a = load(&x);
#if defined(__x86_64__)
	void *s = bytes, *d = copy;
	long n = 64;
	__asm__ volatile("rep movsb" : "+S"(s), "+D"(d), "+c"(n) : : "memory");
#else
	for (int i = 0; i < 64; i++)
		copy[i] = ((volatile u8 *)bytes)[i];
#endif
	u32 all = 1;
	for (int i = 0; i < 64; i++)
		all &= copy[i];
	return a | !all << 1;
}

// A sequence lock: a reader that sees the same even count before and
// after it reads sees both numbers of the same write.
static u32 sequence LINE, first LINE, second LINE;
static u64 torn;
static void seqlock(long me) {
	if (me == 0) {
		for (u32 i = 1; i <= rounds; i++) {
			set(&sequence, 2 * i - 1);
			__atomic_thread_fence(__ATOMIC_RELEASE);
			set(&first, i);
			set(&second, i);
			store(&sequence, 2 * i);
		}
		return;
	}
	u64 reads = 0;
	for (u32 s; (s = load(&sequence)) < 2 * rounds; reads++) {
		u32 a = relaxed(&first), b = relaxed(&second);
		__atomic_thread_fence(__ATOMIC_ACQUIRE);
		if (s % 2 == 0 && relaxed(&sequence) == s && a != b)
			torn++;
	}
}

// A queue of one writer and one reader, in a ring: the reader must get
// every number in turn.
#define RING 64
static u64 ring[RING] LINE;
static u64 head LINE, tail LINE, wrong;
static void queue(long me) {
	if (me == 0) {
		for (u64 i = 1; i <= rounds * 8; i++) {
			for (int spins = 1; i - 1 - load(&tail) >= RING; spins++)
				if (spins % 4096 == 0)
					syscall6(SYS_sched_yield, 0, 0, 0, 0, 0, 0);
			set(&ring[i % RING], i);
			store(&head, i);
		}
		return;
	}
	for (u64 i = 1; i <= rounds * 8; i++) {
		for (int spins = 1; load(&head) < i; spins++)
			if (spins % 4096 == 0)
				syscall6(SYS_sched_yield, 0, 0, 0, 0, 0, 0);
		if (relaxed(&ring[i % RING]) != i)
			wrong++;
		store(&tail, i);
	}
}

static int failed;

// report prints how often the outcomes that forbidden picks came out.
static void report(const char *name, int (*forbidden)(u32), int (*weak)(u32)) {
	u64 bad = 0, allowed = 0;
	for (int o = 0; o < 256; o++) {
		if (forbidden && forbidden(o))
			bad += outcomes[o];
		if (weak && weak(o))
			allowed += outcomes[o];
		outcomes[o] = 0;
	}
	print(name);
	print(": ");
	number(bad);
	print(" forbidden");
	if (weak) {
		print(", ");
		number(allowed);
		print(" allowed");
	}
	print(" of ");
	number(rounds);
	print("\n");
	failed |= bad != 0;
}

#define TEST(name, n, body, after) \
	static void name##_thread(long me) { rounds_of(me, n, body, after); }
TEST(mp, 2, mp, 0)
TEST(lb, 2, lb, 0)
TEST(sb, 2, sb, 0)
TEST(sb_fence, 2, sb_fence, 0)
TEST(iriw, 4, iriw, 0)
TEST(two_two_w, 2, two_two_w, both_one)
TEST(mp_vector, 2, mp_vector, 0)
TEST(mp_bytes, 2, mp_bytes, 0)
#if defined(__aarch64__)
TEST(sb_stlr, 2, sb_stlr, 0)
TEST(sb_stlur, 2, sb_stlur, 0)
#endif

static int mp_bad(u32 o) { return (o >> 2 & 3) == 1; }
static int mp_flag_bad(u32 o) { return (o >> 2 & 3) == 3; }
static int lb_bad(u32 o) { return (o & 3) == 1 && (o >> 2 & 3) == 1; }
static int sb_bad(u32 o) { return (o & 15) == 0; }
static int iriw_bad(u32 o) { return (o >> 4 & 3) == 1 && (o >> 6 & 3) == 1; }
static int first_bad(u32 o) { return (o & 3) == 1; }

static int argument(const char *a) {
	int n = 0;
	while (*a)
		n = 10 * n + *a++ - '0';
	return n;
}

void start(u64 *sp) {
	if (sp[0] > 1 && argument((char *)sp[2]) > 0)
		rounds = argument((char *)sp[2]);
#if defined(__aarch64__)
	// AT_HWCAP: ilrcpc, bit 26.
	u64 *aux = sp + sp[0] + 2;
	while (*aux)
		aux++;
	for (aux++; aux[0]; aux += 2)
		if (aux[0] == 16)
			has_stlur = aux[1] >> 26 & 1;
#endif
	run(2, mp_thread);
	report("MP", mp_bad, 0);
	run(2, lb_thread);
	report("LB", lb_bad, 0);
	run(2, sb_thread);
	report("SB", 0, sb_bad);
	run(2, sb_fence_thread);
	report("SB+fence", sb_bad, 0);
	run(4, iriw_thread);
	report("IRIW", iriw_bad, 0);
	run(2, two_two_w_thread);
	report("2+2W", first_bad, 0);
	run(2, mp_vector_thread);
	report("MP+vectors", mp_flag_bad, 0);
	run(2, mp_bytes_thread);
	report("MP+strings", mp_flag_bad, 0);
#if defined(__aarch64__)
	run(2, sb_stlr_thread);
	report("SB+STLR+LDAR", sb_bad, 0);
	if (has_stlur) {
		run(2, sb_stlur_thread);
		report("SB+STLUR+LDAR", sb_bad, 0);
	}
#endif
	run(2, seqlock);
	print("seqlock: ");
	number(torn);
	print(" torn reads\n");
	failed |= torn != 0;
	run(2, queue);
	print("queue: ");
	number(wrong);
	print(" wrong of ");
	number(rounds * 8);
	print("\n");
	failed |= wrong != 0;
	print(failed ? "litmus FAIL\n" : "litmus ok\n");
	syscall6(SYS_exit_group, failed, 0, 0, 0, 0, 0);
}
