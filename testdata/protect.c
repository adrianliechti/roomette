// What a protection does for as long as it lasts, for a guest with several
// CPUs. It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -mno-outline-atomics -o protect-arm64.elf protect.c
//	... --target=x86_64-linux-gnu -o protect-amd64.elf protect.c
//
//	protect stores [threads [rounds [pages [hot]]]]
//
// Threads store into pages that another thread takes their access from and
// gives it back to (mprotect()), while the kernel moves the pages elsewhere
// (/proc/sys/vm/compact_memory). A store that finds no access faults, and its
// thread tries again: none may go to the page's old place once the kernel has
// copied it (pte_accessible()). Each round has a new mapping of <pages>, of
// which each of the threads that store has <hot> of its own: few, so that a
// CPU still knows them all.
//
//	protect exec
//
// READ_IMPLIES_EXEC ends with the program that asked for it, and
// ADDR_NO_RANDOMIZE stays for the one that it executes.
//
// Each prints "<what> OK" or "FAIL ..." and exits 0 or 1.

typedef unsigned long u64;

#if defined(__aarch64__)
#define SYS_write 64
#define SYS_openat 56
#define SYS_mprotect 226
#define SYS_munmap 215
#define SYS_rt_sigaction 134
#define SYS_exit_group 94
#define SYS_futex 98
#define SYS_sched_yield 124
#define SYS_mmap 222
#define SYS_clone 220
#define SYS_personality 92
#define SYS_execve 221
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
#define SYS_openat 257
#define SYS_mprotect 10
#define SYS_munmap 11
#define SYS_rt_sigaction 13
#define SYS_exit_group 231
#define SYS_futex 202
#define SYS_sched_yield 24
#define SYS_mmap 9
#define SYS_clone 56
#define SYS_personality 135
#define SYS_execve 59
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
static void fail(const char *what, u64 got) {
	print("FAIL ");
	print(what);
	print(": ");
	number(got);
	print("\n");
	syscall6(SYS_exit_group, 1, 0, 0, 0, 0, 0);
}
static void yield(void) { syscall6(SYS_sched_yield, 0, 0, 0, 0, 0, 0); }
static int load(int *p) { return __atomic_load_n(p, __ATOMIC_ACQUIRE); }
static void set(int *p, int v) { __atomic_store_n(p, v, __ATOMIC_SEQ_CST); }

// The least that a handler can do: the thread tries its access again.
static void retry(int sig) { (void)sig; }
#if defined(__x86_64__)
void restorer(void);
__asm__(".text\nrestorer: mov $15, %eax\nsyscall\n");
static u64 action[4] = {(u64)retry, 0x04000000, (u64)restorer, 0};
#else
static u64 action[4] = {(u64)retry, 0, 0, 0};
#endif

#define MAX 16
static int tids[MAX];
static u64 threads = 4, rounds = 20, pages = 16384, hot = 128;

static u64 region;                 // this round's mapping
static int started, compacted;     // the last round that began, that the kernel moved pages in
static int stop, stopped;          // this round's end, and the threads that saw it
static u64 stored, lost;

// store has the thread's pages count up together. They are everywhere in the
// mapping, as the kernel moves half of it.
static void store(u64 me, int round) {
	while (load(&started) < round)
		yield();
	u64 all = (threads - 2) * hot, n = 0;
	for (; !load(&stop); n++)
		for (u64 i = me; i < all; i += threads - 2) {
			volatile u64 *p = (volatile u64 *)(region + i * (pages / all) * 4096);
			if (*p != n)
				__atomic_fetch_add(&lost, 1, __ATOMIC_SEQ_CST);
			*p = n + 1;
		}
	__atomic_fetch_add(&stored, n * hot, __ATOMIC_SEQ_CST);
	__atomic_fetch_add(&stopped, 1, __ATOMIC_SEQ_CST);
}

static void compact(int round) {
	static long fd;
	if (!fd && (fd = syscall6(SYS_openat, -100, (long)"/proc/sys/vm/compact_memory", 1, 0, 0, 0)) < 0)
		fail("compact_memory", -fd);
	while (load(&started) < round)
		yield();
	syscall6(SYS_write, fd, (long)"1", 1, 0, 0, 0);
	set(&compacted, round);
}

static u64 map(void) {
	long m = syscall6(SYS_mmap, 0, pages * 4096, 3, 0x22, -1, 0); // MAP_PRIVATE, MAP_ANONYMOUS
	if (m < 0 && m > -4096)
		fail("mmap", -m);
	return m;
}
static void unmap(u64 m) { syscall6(SYS_munmap, m, pages * 4096, 0, 0, 0, 0); }

static void protect(int round) {
	// The kernel moves the lowest pages up, into gaps between others: it
	// leaves a block whose pages are all free alone. So the pages of this
	// round's mapping come in turn with those of another, which then goes.
	if (region)
		unmap(region);
	region = map();
	u64 other = map();
	for (u64 i = 0; i < pages; i++) {
		*(volatile u64 *)(region + i * 4096) = 0;
		*(volatile u64 *)(other + i * 4096) = 0;
	}
	unmap(other);
	set(&stop, 0);
	set(&stopped, 0);
	set(&started, round);
	while (load(&compacted) < round) {
		syscall6(SYS_mprotect, region, pages * 4096, 0, 0, 0, 0);
		syscall6(SYS_mprotect, region, pages * 4096, 3, 0, 0, 0);
	}
	set(&stop, 1);
	while (load(&stopped) < (int)threads - 2)
		yield();
}

static void thread(void *arg) {
	for (int round = 1; round <= (int)rounds; round++)
		if ((u64)arg == 0)
			protect(round);
		else if ((u64)arg == 1)
			compact(round);
		else
			store((u64)arg - 2, round);
}

static void stores(void) {
	if (threads < 3 || threads > MAX || (threads - 2) * hot > pages)
		fail("arguments", threads);
	if (syscall6(SYS_rt_sigaction, 11, (long)action, 0, 8, 0, 0))
		fail("sigaction", 0);
	for (u64 i = 0; i < threads; i++) {
		u64 *stack = (u64 *)syscall6(SYS_mmap, 0, 1 << 16, 3, 0x22, -1, 0) + (1 << 13);
		*--stack = i;
		*--stack = (u64)thread;
		set(&tids[i], 1);
		// CLONE_VM, FS, FILES, SIGHAND, THREAD, SYSVSEM, CHILD_CLEARTID
		if (start_thread(0x100 | 0x200 | 0x400 | 0x800 | 0x10000 | 0x40000 | 0x200000, stack, &tids[i]) < 0)
			fail("clone", i);
	}
	for (u64 i = 0; i < threads; i++) {
		int t;
		while ((t = load(&tids[i])) != 0)
			syscall6(SYS_futex, (long)&tids[i], 0, t, 0, 0, 0);
	}
	if (!stored)
		fail("stores", 0);
	if (lost)
		fail("stores lost", lost);
	print("stores OK\n");
}

#define ADDR_NO_RANDOMIZE 0x0040000
#define READ_IMPLIES_EXEC 0x0400000

static void exec(char **argv) {
	long had = syscall6(SYS_personality, ADDR_NO_RANDOMIZE | READ_IMPLIES_EXEC, 0, 0, 0, 0, 0);
	if (had < 0)
		fail("personality", -had);
	char *args[] = {argv[0], "executed", 0}, *env[] = {0};
	fail("execve", -syscall6(SYS_execve, (long)argv[0], (long)args, (long)env, 0, 0, 0));
}
static void executed(void) {
	long has = syscall6(SYS_personality, 0xffffffff, 0, 0, 0, 0, 0);
	if (has != ADDR_NO_RANDOMIZE)
		fail("personality after execve", has);
	print("exec OK\n");
}

static u64 parse(const char *s) {
	u64 v = 0;
	while (*s >= '0' && *s <= '9')
		v = v * 10 + (u64)(*s++ - '0');
	return v;
}
static int same(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}

void start(u64 *sp) {
	long argc = (long)sp[0];
	char **argv = (char **)(sp + 1);
	u64 *numbers[] = {&threads, &rounds, &pages, &hot};
	for (long i = 2; i < argc && i < 6; i++)
		*numbers[i - 2] = parse(argv[i]);
	if (argc > 1 && same(argv[1], "stores"))
		stores();
	else if (argc > 1 && same(argv[1], "exec"))
		exec(argv);
	else if (argc > 1 && same(argv[1], "executed"))
		executed();
	else
		fail("arguments", argc);
	syscall6(SYS_exit_group, 0, 0, 0, 0, 0, 0);
}
