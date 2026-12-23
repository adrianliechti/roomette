// A program of several threads whose mappings change while its threads
// run on other CPUs, for a guest with several CPUs that runs several of
// it at once: a CPU that keeps what it knew of an address space while it
// runs another (kw_switch_pgd) has to drop that if the address space
// changed meanwhile, and so does one that runs it. It prints "spaces ok",
// or what went wrong.
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -mno-outline-atomics -o spaces-arm64.elf spaces.c
//	... --target=x86_64-linux-gnu -o spaces-amd64.elf spaces.c
//
// Its arguments, all optional, are the number of threads (4), of moves
// (20000), of forks (200) and of blocks given back (20000):
//
//   - A page that moves: one thread puts a new page at one address again
//     and again, each with a number one more than the one before, and then
//     says the number. The others read the number and then the page, which
//     must not be older than the number.
//   - Forks: threads store into a page while another forks. The child reads
//     the page, lets others run for a while and reads it again: the parent's
//     stores after the fork go to a copy, and the child's page stays.
//   - Blocks of 2 MiB that go: one thread gives back their memory
//     (MADV_DONTNEED), and the kernel their page tables with it, while the
//     others store into pages of the same blocks. A thread reads from a page
//     of its own what it stored there, or nothing.

typedef unsigned long u64;

#if defined(__aarch64__)
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_futex 98
#define SYS_sched_yield 124
#define SYS_mmap 222
#define SYS_mremap 216
#define SYS_madvise 233
#define SYS_clone 220
#define SYS_wait4 260
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d, x4 __asm__("x4") = e, x5 __asm__("x5") = f;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}
// start_thread(flags, stack, ctid): the child takes its function and
// argument from its stack.
__asm__(".text\n.global start_thread\nstart_thread:\n"
	"mov x4, x2\nmov x2, #0\nmov x3, #0\nmov x8, #220\nsvc 0\ncbz x0, 1f\nret\n"
	"1: ldp x1, x0, [sp], #16\nblr x1\nmov x0, #0\nmov x8, #93\nsvc 0\n"
	".global _start\n_start:\nmov x0, sp\nbl start\n");
#else
#define SYS_write 1
#define SYS_exit_group 231
#define SYS_futex 202
#define SYS_sched_yield 24
#define SYS_mmap 9
#define SYS_mremap 25
#define SYS_madvise 28
#define SYS_clone 56
#define SYS_wait4 61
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
static void fail(const char *what, u64 got, u64 want) {
	print("FAIL ");
	print(what);
	print(": ");
	number(got);
	print(", not ");
	number(want);
	print("\n");
	syscall6(SYS_exit_group, 1, 0, 0, 0, 0, 0);
}
static void yield(void) { syscall6(SYS_sched_yield, 0, 0, 0, 0, 0, 0); }

#define MAX 16
static int threads = 4;
static int tids[MAX];

static void run(void (*f)(void *)) {
	for (long i = 0; i < threads; i++) {
		u64 *stack = (u64 *)syscall6(SYS_mmap, 0, 1 << 16, 3, 0x22, -1, 0) + (1 << 13);
		*--stack = i;
		*--stack = (u64)f;
		__atomic_store_n(&tids[i], 1, __ATOMIC_SEQ_CST);
		// CLONE_VM, FS, FILES, SIGHAND, THREAD, SYSVSEM, CHILD_CLEARTID
		if (start_thread(0x100 | 0x200 | 0x400 | 0x800 | 0x10000 | 0x40000 | 0x200000, stack, &tids[i]) < 0)
			fail("clone", i, 0);
	}
	for (int i = 0; i < threads; i++) {
		int t;
		while ((t = __atomic_load_n(&tids[i], __ATOMIC_SEQ_CST)) != 0)
			syscall6(SYS_futex, (long)&tids[i], 0, t, 0, 0, 0);
	}
}

// Where the page that moves is, and where it is made.
#define AT 0x200000000UL
#define NEW 0x300000000UL

static u64 moves = 20000, forks = 200;
static u64 said;
static int over;

static void move(void *arg) {
	if (arg) {
		// Another thread: the page has to be as new as the number.
		for (int spins = 0; !__atomic_load_n(&over, __ATOMIC_ACQUIRE);) {
			u64 want = __atomic_load_n(&said, __ATOMIC_ACQUIRE);
			u64 got = *(volatile u64 *)AT;
			if (got < want)
				fail("a page that moved", got, want);
			if (++spins % 16 == 0)
				yield();
		}
		return;
	}
	for (u64 i = 1; i <= moves; i++) {
		// MAP_PRIVATE | MAP_ANONYMOUS | MAP_FIXED, and MREMAP_MAYMOVE |
		// MREMAP_FIXED: the page has its number before it is at AT.
		if (syscall6(SYS_mmap, NEW, 4096, 3, 0x32, -1, 0) != (long)NEW)
			fail("mmap", i, 0);
		*(volatile u64 *)NEW = i;
		if (syscall6(SYS_mremap, NEW, 4096, 4096, 3, AT, 0) != (long)AT)
			fail("mremap", i, 0);
		__atomic_store_n(&said, i, __ATOMIC_RELEASE);
		if (i % 32 == 0)
			yield();
	}
	__atomic_store_n(&over, 1, __ATOMIC_RELEASE);
}

// The page that threads store into while another forks, a counter of each
// thread's on a line of its own.
static volatile u64 cells[512] __attribute__((aligned(4096)));
static int forked;

static void fork(void *arg) {
	u64 me = (u64)arg;
	if (me) {
		while (!__atomic_load_n(&forked, __ATOMIC_ACQUIRE))
			cells[8 * me] = cells[8 * me] + 1;
		return;
	}
	for (u64 i = 0; i < forks; i++) {
		long pid = syscall6(SYS_clone, 17, 0, 0, 0, 0, 0); // SIGCHLD
		if (pid == 0) {
			u64 seen[MAX];
			for (int t = 1; t < threads; t++)
				seen[t] = cells[8 * t];
			for (int k = 0; k < 16; k++)
				yield();
			for (int t = 1; t < threads; t++)
				if (cells[8 * t] != seen[t])
					syscall6(SYS_exit_group, 2, 0, 0, 0, 0, 0);
			syscall6(SYS_exit_group, 0, 0, 0, 0, 0, 0);
		}
		if (pid < 0)
			fail("fork", -pid, 0);
		int status = 0;
		if (syscall6(SYS_wait4, pid, (long)&status, 0, 0, 0, 0) != pid)
			fail("wait", i, 0);
		if (status != 0)
			fail("a child's page that its parent's threads stored into", status >> 8, 0);
	}
	__atomic_store_n(&forked, 1, __ATOMIC_RELEASE);
}

// The blocks that go, each what one page table maps. Every thread has every
// sixteenth page.
#define BLOCKS 0x400000000UL
#define BLOCK (2UL << 20)
static u64 drops = 20000;
static int dropped;

static void drop(void *arg) {
	u64 me = (u64)arg;
	if (me) {
		for (u64 i = 1; !__atomic_load_n(&dropped, __ATOMIC_ACQUIRE); i++) {
			volatile u64 *p = (volatile u64 *)(BLOCKS + i % 4 * BLOCK + (i * MAX + me) % 512 * 4096);
			u64 mine = me << 56 | i;
			*p = mine;
			for (int k = 0; k < 4; k++) {
				u64 got = *p;
				if (got != mine && got != 0)
					fail("a page of a block that went", got, mine);
			}
		}
		return;
	}
	for (u64 i = 1; i <= drops; i++) {
		if (syscall6(SYS_madvise, BLOCKS + i % 4 * BLOCK, BLOCK, 4, 0, 0, 0) != 0) // MADV_DONTNEED
			fail("madvise", i, 0);
		if (i % 32 == 0)
			yield();
	}
	__atomic_store_n(&dropped, 1, __ATOMIC_RELEASE);
}

static u64 parse(const char *s) {
	u64 v = 0;
	while (*s >= '0' && *s <= '9')
		v = v * 10 + (u64)(*s++ - '0');
	return v;
}

void start(u64 *sp) {
	long argc = (long)sp[0];
	char **argv = (char **)(sp + 1);
	if (argc > 1)
		threads = (int)parse(argv[1]);
	if (argc > 2)
		moves = parse(argv[2]);
	if (argc > 3)
		forks = parse(argv[3]);
	if (argc > 4)
		drops = parse(argv[4]);
	if (threads < 2 || threads > MAX)
		fail("threads", (u64)threads, 4);
	if (syscall6(SYS_mmap, AT, 4096, 3, 0x32, -1, 0) != (long)AT)
		fail("mmap", 0, 0);
	run(move);
	run(fork);
	if (syscall6(SYS_mmap, BLOCKS, 4 * BLOCK, 3, 0x32, -1, 0) != (long)BLOCKS)
		fail("mmap", 0, 0);
	run(drop);
	print("spaces ok\n");
	syscall6(SYS_exit_group, 0, 0, 0, 0, 0, 0);
}
