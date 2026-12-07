// The vDSO's clock functions (the kernel's patch "wasm: a vDSO for every
// task that reads the clock"): what they give lies between what the system
// call gives before and after, for every clock that they keep, and they
// make no system call for those (a seccomp filter fails the ones that they
// would make). On threads of several CPUs the monotonic clock goes back for
// none of them. In a time namespace, which they leave to the system calls,
// the namespace's offset applies. It prints how long a read of the clock
// takes both ways, and "clock ok", or what went wrong.
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -mno-outline-atomics -o clock-arm64.elf clock.c
//	... --target=x86_64-linux-gnu -o clock-amd64.elf clock.c

typedef unsigned long u64;
typedef long s64;
typedef unsigned int u32;
typedef unsigned short u16;
typedef unsigned char u8;

struct timespec {
	long sec, nsec;
};
struct timeval {
	long sec, usec;
};
struct timezone {
	int minuteswest, dsttime;
};

#if defined(__aarch64__)
#define SYS_openat 56
#define SYS_close 57
#define SYS_write 64
#define SYS_exit 93
#define SYS_exit_group 94
#define SYS_unshare 97
#define SYS_futex 98
#define SYS_clock_gettime 113
#define SYS_clock_getres 114
#define SYS_sched_yield 124
#define SYS_prctl 167
#define SYS_gettimeofday 169
#define SYS_clone 220
#define SYS_mmap 222
#define SYS_wait4 260
#define SYS_time -1
#define VDSO_PREFIX "__kernel_"
#define VDSO_VERSION "LINUX_2.6.39"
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
#define SYS_close 3
#define SYS_mmap 9
#define SYS_sched_yield 24
#define SYS_clone 56
#define SYS_exit 60
#define SYS_wait4 61
#define SYS_gettimeofday 96
#define SYS_prctl 157
#define SYS_time 201
#define SYS_futex 202
#define SYS_clock_gettime 228
#define SYS_clock_getres 229
#define SYS_exit_group 231
#define SYS_openat 257
#define SYS_unshare 272
#define VDSO_PREFIX "__vdso_"
#define VDSO_VERSION "LINUX_2.6"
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

#define syscall2(n, a, b) syscall6(n, (long)(a), (long)(b), 0, 0, 0, 0)

long start_thread(long flags, void *stack, int *ctid);

static long length(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	return n;
}
static void print(const char *s) { syscall6(SYS_write, 1, (long)s, length(s), 0, 0, 0); }
static void number(u64 v) {
	char b[24];
	int i = 23;
	b[i] = 0;
	do
		b[--i] = '0' + v % 10;
	while (v /= 10);
	print(b + i);
}
__attribute__((noreturn)) static void fail(const char *what, u64 got, u64 want) {
	print("FAIL ");
	print(what);
	print(": ");
	number(got);
	print(", not ");
	number(want);
	print("\n");
	syscall6(SYS_exit_group, 1, 0, 0, 0, 0, 0);
	__builtin_unreachable();
}
static int same(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}

// The vDSO's symbols, of the version that a library looks them up by.
struct ehdr {
	u8 ident[16];
	u16 type, machine;
	u32 version;
	u64 entry, phoff, shoff;
	u32 flags;
	u16 ehsize, phentsize, phnum, shentsize, shnum, shstrndx;
};
struct phdr {
	u32 type, flags;
	u64 offset, vaddr, paddr, filesz, memsz, align;
};
struct sym {
	u32 name;
	u8 info, other;
	u16 shndx;
	u64 value, size;
};
struct verdef {
	u16 version, flags, ndx, cnt;
	u32 hash, aux, next;
};

static u8 *vdso;
static struct sym *syms;
static const char *strs;
static u32 nsyms;
static u16 *versyms;
static u8 *verdefs;

static void load(u64 *sp) {
	u64 *p = sp + 1 + sp[0] + 1;
	while (*p)
		p++;
	for (p++; p[0]; p += 2)
		if (p[0] == 33) // AT_SYSINFO_EHDR
			vdso = (u8 *)p[1];
	if (!vdso)
		fail("AT_SYSINFO_EHDR", 0, 1);
	struct ehdr *eh = (struct ehdr *)vdso;
	struct phdr *ph = (struct phdr *)(vdso + eh->phoff);
	for (int i = 0; i < eh->phnum; i++) {
		if (ph[i].type != 2) // PT_DYNAMIC
			continue;
		for (s64 *d = (s64 *)(vdso + ph[i].vaddr); d[0]; d += 2) {
			u8 *at = vdso + d[1];
			switch (d[0]) {
			case 4: // DT_HASH
				nsyms = ((u32 *)at)[1];
				break;
			case 5:
				strs = (const char *)at;
				break;
			case 6:
				syms = (struct sym *)at;
				break;
			case 0x6ffffff0:
				versyms = (u16 *)at;
				break;
			case 0x6ffffffc:
				verdefs = at;
				break;
			}
		}
	}
	if (!nsyms || !strs || !syms || !versyms || !verdefs)
		fail("the vDSO's dynamic section", 0, 1);
}

static void *symbol(const char *name) {
	char full[64];
	long n = length(VDSO_PREFIX);
	for (long i = 0; i < n; i++)
		full[i] = VDSO_PREFIX[i];
	for (long i = 0; name[i]; i++)
		full[n++] = name[i];
	full[n] = 0;
	for (u32 i = 1; i < nsyms; i++) {
		if (!same(strs + syms[i].name, full))
			continue;
		for (struct verdef *d = (struct verdef *)verdefs;; d = (struct verdef *)((u8 *)d + d->next)) {
			if (d->ndx == (versyms[i] & 0x7fff) && same(strs + ((u32 *)((u8 *)d + d->aux))[0], VDSO_VERSION))
				return vdso + syms[i].value;
			if (!d->next)
				break;
		}
	}
	print("FAIL no ");
	print(full);
	print("@" VDSO_VERSION " in the vDSO\n");
	syscall6(SYS_exit_group, 1, 0, 0, 0, 0, 0);
	return 0;
}

static int (*vgettime)(int, struct timespec *);
static int (*vgetres)(int, struct timespec *);
static int (*vgettimeofday)(struct timeval *, struct timezone *);
static long (*vtime)(long *);

static u64 ns(struct timespec t) { return (u64)t.sec * 1000000000 + t.nsec; }
static u64 now(void) {
	struct timespec t;
	vgettime(1, &t);
	return ns(t);
}

// The clocks that the vDSO keeps: realtime, monotonic, monotonic raw,
// the coarse realtime and monotonic, boottime and TAI.
static const int kept[] = {0, 1, 4, 5, 6, 7, 11};
#define KEPT (sizeof(kept) / sizeof(kept[0]))

static void between(void) {
	for (u32 c = 0; c < KEPT; c++) {
		int id = kept[c];
		for (int i = 0; i < 2000; i++) {
			struct timespec a, v, b;
			if (syscall2(SYS_clock_gettime, id, &a) || vgettime(id, &v) || syscall2(SYS_clock_gettime, id, &b))
				fail("clock_gettime", id, 0);
			if (v.nsec < 0 || v.nsec >= 1000000000)
				fail("nanoseconds", v.nsec, 0);
			if (ns(v) < ns(a))
				fail("the vDSO's time is before the system call's before it", ns(v), ns(a));
			if (ns(v) > ns(b))
				fail("the vDSO's time is after the system call's after it", ns(v), ns(b));
		}
	}
	for (int i = 0; i < 2000; i++) {
		struct timeval a, v, b;
		struct timezone tz = {-1, -1};
		if (syscall2(SYS_gettimeofday, &a, 0) || vgettimeofday(&v, &tz) || syscall2(SYS_gettimeofday, &b, 0))
			fail("gettimeofday", 0, 0);
		u64 at = a.sec * 1000000 + a.usec, vt = v.sec * 1000000 + v.usec, bt = b.sec * 1000000 + b.usec;
		if (vt < at || vt > bt || v.usec >= 1000000)
			fail("gettimeofday between the system call's", vt, at);
		if (tz.minuteswest != 0 || tz.dsttime != 0)
			fail("the time zone", tz.minuteswest, 0);
	}
	if (vtime) {
		long a = syscall2(SYS_time, 0, 0), t, v = vtime(&t), b = syscall2(SYS_time, 0, 0);
		if (v != t || v < a || v > b)
			fail("time", v, a);
	}
	// Their resolution, and that of a clock that the vDSO leaves to the
	// system call (the process's CPU time).
	for (u32 c = 0; c <= KEPT; c++) {
		int id = c < KEPT ? kept[c] : 2;
		struct timespec s, v;
		if (syscall2(SYS_clock_getres, id, &s) || vgetres(id, &v))
			fail("clock_getres", id, 0);
		if (s.sec != v.sec || s.nsec != v.nsec)
			fail("the resolution", v.nsec, s.nsec);
	}
}

// Threads on the guest's CPUs: none sees the monotonic clock before a time
// that another read before it.
#define THREADS 4
static int tids[THREADS];
static u64 latest;

static void reader(void *arg) {
	(void)arg;
	for (int i = 0; i < 20000; i++) {
		u64 seen = __atomic_load_n(&latest, __ATOMIC_SEQ_CST), t = now();
		if (t < seen)
			fail("the monotonic clock went back between CPUs", t, seen);
		while (seen < t && !__atomic_compare_exchange_n(&latest, &seen, t, 0, __ATOMIC_SEQ_CST, __ATOMIC_SEQ_CST))
			;
	}
}

static void threads(void) {
	for (long i = 0; i < THREADS; i++) {
		u64 *stack = (u64 *)syscall6(SYS_mmap, 0, 1 << 16, 3, 0x22, -1, 0) + (1 << 13);
		*--stack = i;
		*--stack = (u64)reader;
		__atomic_store_n(&tids[i], 1, __ATOMIC_SEQ_CST);
		// CLONE_VM, FS, FILES, SIGHAND, THREAD, SYSVSEM, CHILD_CLEARTID
		if (start_thread(0x100 | 0x200 | 0x400 | 0x800 | 0x10000 | 0x40000 | 0x200000, stack, &tids[i]) < 0)
			fail("clone", i, 0);
	}
	for (int i = 0; i < THREADS; i++) {
		int t;
		while ((t = __atomic_load_n(&tids[i], __ATOMIC_SEQ_CST)) != 0)
			syscall6(SYS_futex, (long)&tids[i], 0, t, 0, 0, 0);
	}
}

// A child in a time namespace whose monotonic clock is ahead by a day.
#define DAY 86400UL
static void namespace(void) {
	static const char offsets[] = "monotonic 86400 0\nboottime 86400 0\n";
	if (syscall2(SYS_unshare, 0x80, 0)) // CLONE_NEWTIME
		fail("unshare", 0, 0);
	long fd = syscall6(SYS_openat, -100, (long)"/proc/self/timens_offsets", 1, 0, 0, 0);
	if (fd < 0)
		fail("timens_offsets", -fd, 0);
	if (syscall6(SYS_write, fd, (long)offsets, sizeof(offsets) - 1, 0, 0, 0) != sizeof(offsets) - 1)
		fail("the offsets", 0, 0);
	syscall2(SYS_close, fd, 0);
	u64 before = now();
	long pid = syscall6(SYS_clone, 17, 0, 0, 0, 0, 0); // SIGCHLD
	if (pid < 0)
		fail("fork", -pid, 0);
	if (pid == 0) {
		for (u32 c = 0; c < KEPT; c++) {
			int id = kept[c];
			struct timespec a, v, b;
			if (syscall2(SYS_clock_gettime, id, &a) || vgettime(id, &v) || syscall2(SYS_clock_gettime, id, &b))
				fail("clock_gettime in a time namespace", id, 0);
			if (ns(v) < ns(a) || ns(v) > ns(b))
				fail("the vDSO's time in a time namespace", ns(v), ns(a));
			if ((id == 1 || id == 7) && ns(v) < before + DAY * 1000000000)
				fail("the namespace's offset", ns(v), before + DAY * 1000000000);
		}
		syscall6(SYS_exit_group, 0, 0, 0, 0, 0, 0);
	}
	int status = -1;
	if (syscall6(SYS_wait4, pid, (long)&status, 0, 0, 0, 0) != pid || status != 0)
		fail("the child in the time namespace", status, 0);
}

// The cost of a read of the monotonic clock through the vDSO and through
// the system call, in nanoseconds.
static void cost(void) {
	struct timespec t;
	u64 start = now();
	for (int i = 0; i < 100000; i++)
		vgettime(1, &t);
	u64 vdso = (now() - start) / 100000;
	start = now();
	for (int i = 0; i < 100000; i++)
		syscall2(SYS_clock_gettime, 1, &t);
	u64 sys = (now() - start) / 100000;
	print("clock_gettime: ");
	number(vdso);
	print(" ns in the vDSO, ");
	number(sys);
	print(" ns as a system call\n");
}

// A seccomp filter that fails the clock's system calls: the vDSO answers
// for the clocks that it keeps, and passes on what the call returns for
// the others.
struct filter {
	u16 code;
	u8 jt, jf;
	u32 k;
};
static void nocalls(void) {
	struct filter f[] = {
	    {0x20, 0, 0, 0}, // ld [nr]
	    {0x15, 4, 0, SYS_clock_gettime},
	    {0x15, 3, 0, SYS_gettimeofday},
	    {0x15, 2, 0, SYS_clock_getres},
	    {0x15, 1, 0, (u32)SYS_time},
	    {0x06, 0, 0, 0x7fff0000}, // allow
	    {0x06, 0, 0, 0x00050001}, // EPERM
	};
	struct {
		u16 len;
		struct filter *filter;
	} prog = {sizeof(f) / sizeof(f[0]), f};
	if (syscall6(SYS_prctl, 38, 1, 0, 0, 0, 0) || syscall6(SYS_prctl, 22, 2, (long)&prog, 0, 0, 0))
		fail("seccomp", 0, 0);
	struct timespec t;
	if (syscall2(SYS_clock_gettime, 1, &t) != -1)
		fail("the filter", 0, 0);
	for (u32 c = 0; c < KEPT; c++)
		if (vgettime(kept[c], &t) || vgetres(kept[c], &t))
			fail("a system call for a clock that the vDSO keeps", kept[c], 0);
	struct timeval tv;
	struct timezone tz;
	if (vgettimeofday(&tv, &tz) || (vtime && vtime(0) <= 0))
		fail("a system call for the time of day", 0, 0);
	if (vgettime(2, &t) != -1)
		fail("the system call's answer for the CPU time", 0, 0);
}

void start(u64 *sp) {
	load(sp);
	vgettime = symbol("clock_gettime");
	vgetres = symbol("clock_getres");
	vgettimeofday = symbol("gettimeofday");
#ifdef __x86_64__
	vtime = symbol("time");
#endif
	between();
	threads();
	namespace();
	cost();
	nocalls();
	print("clock ok\n");
	syscall6(SYS_exit_group, 0, 0, 0, 0, 0, 0);
}
