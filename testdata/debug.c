// What a debugger and a program that handles its own faults and system
// calls see, for TestGuestDebug. Each mode prints "<mode> ok", or FAIL and
// what went wrong:
//
//	debug vdso   a tracer's breakpoint in the vDSO, which ptrace writes into
//	             the tracee's copy of the page alone, and which the tracee
//	             then hits (both ISAs)
//	debug x7     an arm64 tracer's syscall stops: x7 is 0 at the entry and 1
//	             at the exit, and the tracee's own again after them
//	debug align  an arm64 alignment fault: SIGBUS's address, and the signal
//	             frame's fault_address, are the access's
//	debug fault  the fault that a signal frame has (arm64's fault_address,
//	             x86-64's cr2, trapno and err) is the last that raised a
//	             signal, not one that the kernel handled (both ISAs)
//	debug sud    syscall user dispatch: a call from outside the allowed range
//	             is SIGSYS, whose handler returns through the vDSO's
//	             sigreturn, which is let through (both ISAs)
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -o debug-arm64.elf debug.c
//	... --target=x86_64-linux-gnu -o debug-amd64.elf debug.c

typedef unsigned long u64;
typedef long s64;
typedef unsigned int u32;
typedef unsigned short u16;
typedef unsigned char u8;

#if defined(__aarch64__)
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_ptrace 117
#define SYS_kill 129
#define SYS_rt_sigaction 134
#define SYS_rt_sigreturn 139
#define SYS_prctl 167
#define SYS_getpid 172
#define SYS_clone 220
#define SYS_mmap 222
#define SYS_wait4 260
#define AUDIT_ARCH 0xc00000b7
#define VDSO_CLOCK "__kernel_clock_gettime"
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d, x4 __asm__("x4") = e, x5 __asm__("x5") = f;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}
__asm__(".text\n.global _start\n_start:\nmov x0, sp\nbl start\n");

// The registers of NT_PRSTATUS (struct user_pt_regs).
struct regs {
	u64 x[31], sp, pc, pstate;
};
#define PC(r) ((r).pc)

// The signal frame's context (arm64's struct ucontext).
struct sigcontext {
	u64 fault_address, x[31], sp, pc, pstate;
	u8 reserved[4096] __attribute__((aligned(16)));
};
struct ucontext {
	u64 flags;
	void *link;
	struct {
		void *sp;
		int flags;
		u64 size;
	} stack;
	u64 sigmask;
	u8 unused[1024 / 8 - 8];
	struct sigcontext mc;
};
#define RESULT(uc) ((uc)->mc.x[0])
#define FAULT(uc) ((uc)->mc.fault_address)
#else
#define SYS_write 1
#define SYS_mmap 9
#define SYS_rt_sigaction 13
#define SYS_rt_sigreturn 15
#define SYS_getpid 39
#define SYS_clone 56
#define SYS_wait4 61
#define SYS_kill 62
#define SYS_ptrace 101
#define SYS_prctl 157
#define SYS_exit_group 231
#define AUDIT_ARCH 0xc000003e
#define VDSO_CLOCK "__vdso_clock_gettime"
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long r10 __asm__("r10") = d, r8 __asm__("r8") = e, r9 __asm__("r9") = f;
	long r;
	__asm__ volatile("syscall" : "=a"(r) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9) : "rcx", "r11", "memory");
	return r;
}
__asm__(".text\n.global _start\n_start:\nmov %rsp, %rdi\nand $-16, %rsp\ncall start\n");

// struct user_regs_struct
struct regs {
	u64 r15, r14, r13, r12, rbp, rbx, r11, r10, r9, r8, rax, rcx, rdx, rsi, rdi, orig_rax, rip, cs, eflags, rsp, ss,
		fs_base, gs_base, ds, es, fs, gs;
};
#define PC(r) ((r).rip)

struct ucontext {
	u64 flags;
	void *link;
	struct {
		void *sp;
		int flags;
		u64 size;
	} stack;
	struct {
		u64 r8, r9, r10, r11, r12, r13, r14, r15, rdi, rsi, rbp, rbx, rdx, rax, rcx, rsp, rip, eflags;
		u16 cs, gs, fs, ss;
		u64 err, trapno, oldmask, cr2;
	} mc;
};
#define RESULT(uc) ((uc)->mc.rax)
#define FAULT(uc) ((uc)->mc.cr2)
#endif

#define sys(n, a, b, c, d, e) syscall6(n, (long)(a), (long)(b), (long)(c), (long)(d), (long)(e), 0)

#define SIGTRAP 5
#define SIGBUS 7
#define SIGUSR1 10
#define SIGSEGV 11
#define SIGCHLD 17
#define SIGSTOP 19
#define SIGSYS 31
#define PTRACE_TRACEME 0
#define PTRACE_PEEKTEXT 1
#define PTRACE_POKETEXT 4
#define PTRACE_CONT 7
#define PTRACE_SYSCALL 24
#define PTRACE_SETOPTIONS 0x4200
#define PTRACE_GETREGSET 0x4204
#define PTRACE_SETREGSET 0x4205
#define PTRACE_O_TRACESYSGOOD 1
#define NT_PRSTATUS 1

struct siginfo {
	int signo, err, code;
	union {
		void *addr;
		struct {
			void *call_addr;
			int syscall;
			u32 arch;
		} sys;
		u8 pad[128 - 16];
	} u;
};

struct sigaction {
	void *handler;
	u64 flags;
	void *restorer;
	u64 mask;
};
#define SA_SIGINFO 4

static long length(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	return n;
}
static void print(const char *s) { sys(SYS_write, 1, s, length(s), 0, 0); }
static void hex(u64 v) {
	char b[19];
	b[0] = '0', b[1] = 'x';
	for (int i = 0; i < 16; i++)
		b[2 + i] = "0123456789abcdef"[v >> (60 - 4 * i) & 15];
	b[18] = 0;
	print(b);
}
__attribute__((noreturn)) static void fail(const char *what, u64 got, u64 want) {
	print("FAIL ");
	print(what);
	print(": ");
	hex(got);
	print(", not ");
	hex(want);
	print("\n");
	sys(SYS_exit_group, 1, 0, 0, 0, 0);
	__builtin_unreachable();
}
static int same(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}

// The vDSO's clock_gettime, found through its dynamic symbols.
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

static u8 *vdso_symbol(u64 *sp, const char *name) {
	u64 *p = sp + 1 + sp[0] + 1;
	u8 *vdso = 0;
	while (*p)
		p++;
	for (p++; p[0]; p += 2)
		if (p[0] == 33) // AT_SYSINFO_EHDR
			vdso = (u8 *)p[1];
	if (!vdso)
		fail("AT_SYSINFO_EHDR", 0, 1);
	struct ehdr *eh = (struct ehdr *)vdso;
	struct phdr *ph = (struct phdr *)(vdso + eh->phoff);
	struct sym *syms = 0;
	const char *strs = 0;
	u32 n = 0;
	for (int i = 0; i < eh->phnum; i++) {
		if (ph[i].type != 2) // PT_DYNAMIC
			continue;
		for (s64 *d = (s64 *)(vdso + ph[i].vaddr); d[0]; d += 2) {
			if (d[0] == 4) // DT_HASH
				n = ((u32 *)(vdso + d[1]))[1];
			else if (d[0] == 5)
				strs = (const char *)(vdso + d[1]);
			else if (d[0] == 6)
				syms = (struct sym *)(vdso + d[1]);
		}
	}
	for (u32 i = 0; syms && strs && i < n; i++)
		if (syms[i].value && same(strs + syms[i].name, name))
			return vdso + syms[i].value;
	fail("the vDSO's clock_gettime", 0, 1);
}

static int wait_for(long pid) {
	int status = 0;
	long r = sys(SYS_wait4, pid, &status, 0, 0, 0);
	if (r != pid)
		fail("wait4", r, pid);
	return status;
}
#define STOPPED(s) (((s) & 0xff) == 0x7f)
#define STOPSIG(s) (((s) >> 8) & 0xff)
#define EXITED(s) (((s) & 0x7f) == 0)
#define EXITCODE(s) (((s) >> 8) & 0xff)

static void getregs(long pid, struct regs *r) {
	struct {
		void *base;
		u64 len;
	} iov = {r, sizeof(*r)};
	long e = sys(SYS_ptrace, PTRACE_GETREGSET, pid, NT_PRSTATUS, &iov, 0);
	if (e)
		fail("PTRACE_GETREGSET", e, 0);
}
static void setregs(long pid, struct regs *r) {
	struct {
		void *base;
		u64 len;
	} iov = {r, sizeof(*r)};
	long e = sys(SYS_ptrace, PTRACE_SETREGSET, pid, NT_PRSTATUS, &iov, 0);
	if (e)
		fail("PTRACE_SETREGSET", e, 0);
}

// A child that is traced from its start and stops itself with SIGSTOP.
static long traced_child(void) {
	long pid = sys(SYS_clone, SIGCHLD, 0, 0, 0, 0);
	if (pid < 0)
		fail("clone", pid, 0);
	if (pid == 0) {
		sys(SYS_ptrace, PTRACE_TRACEME, 0, 0, 0, 0);
		sys(SYS_kill, sys(SYS_getpid, 0, 0, 0, 0, 0), SIGSTOP, 0, 0, 0);
		return 0;
	}
	int status = wait_for(pid);
	if (!STOPPED(status) || STOPSIG(status) != SIGSTOP)
		fail("the child's SIGSTOP", status, SIGSTOP << 8 | 0x7f);
	return pid;
}

static void vdso(u64 *sp) {
	struct timespec {
		long sec, nsec;
	} ts;
	long (*clock_gettime)(int, struct timespec *) = (void *)vdso_symbol(sp, VDSO_CLOCK);
	u64 at = (u64)clock_gettime;

	// The child has run the function before its stop, so that the host has
	// it translated already.
	clock_gettime(1, &ts);
	long pid = traced_child();
	if (pid == 0) {
		if (clock_gettime(1, &ts) != 0)
			sys(SYS_exit_group, 2, 0, 0, 0, 0);
		sys(SYS_exit_group, 0, 0, 0, 0, 0);
	}
	u64 word, back, mine = *(volatile u64 *)at;
	long e = sys(SYS_ptrace, PTRACE_PEEKTEXT, pid, at, &word, 0);
	if (e || word != mine)
		fail("PTRACE_PEEKTEXT of the vDSO", e ? (u64)e : word, mine);
#if defined(__aarch64__)
	u64 trap = (word & ~0xffffffffUL) | 0xd4200000; // brk #0
#else
	u64 trap = (word & ~0xffUL) | 0xcc; // int3
#endif
	e = sys(SYS_ptrace, PTRACE_POKETEXT, pid, at, trap, 0);
	if (e)
		fail("PTRACE_POKETEXT of the vDSO", e, 0);
	e = sys(SYS_ptrace, PTRACE_PEEKTEXT, pid, at, &back, 0);
	if (e || back != trap)
		fail("the breakpoint read back", e ? (u64)e : back, trap);
	// The child has a copy of the page; the tracer's own vDSO is as it was.
	if (*(volatile u64 *)at != mine)
		fail("the tracer's vDSO", *(volatile u64 *)at, mine);
	sys(SYS_ptrace, PTRACE_CONT, pid, 0, 0, 0);
	int status = wait_for(pid);
	if (!STOPPED(status) || STOPSIG(status) != SIGTRAP)
		fail("the breakpoint's stop", status, SIGTRAP << 8 | 0x7f);
	struct regs r;
	getregs(pid, &r);
#if defined(__aarch64__)
	if (PC(r) != at)
		fail("the breakpoint's pc", PC(r), at);
#else
	if (PC(r) != at + 1)
		fail("the breakpoint's rip", PC(r), at + 1);
	r.rip = at;
	setregs(pid, &r);
#endif
	e = sys(SYS_ptrace, PTRACE_POKETEXT, pid, at, word, 0);
	if (e)
		fail("PTRACE_POKETEXT to restore", e, 0);
	sys(SYS_ptrace, PTRACE_CONT, pid, 0, 0, 0);
	status = wait_for(pid);
	if (!EXITED(status) || EXITCODE(status) != 0)
		fail("the child's exit", status, 0);
	print("vdso ok\n");
}

#if defined(__aarch64__)
// getpid with x7 set; *after is x7 once the call returned.
static long getpid_x7(u64 x7, u64 *after) {
	register long x8 __asm__("x8") = SYS_getpid, x0 __asm__("x0");
	register u64 r7 __asm__("x7") = x7;
	__asm__ volatile("svc 0" : "=r"(x0), "+r"(r7) : "r"(x8) : "memory");
	*after = r7;
	return x0;
}

static void x7(void) {
	long pid = traced_child();
	if (pid == 0) {
		u64 after;
		getpid_x7(0x7777, &after);
		sys(SYS_exit_group, after == 0x7777 ? 0 : 3, 0, 0, 0, 0);
	}
	sys(SYS_ptrace, PTRACE_SETOPTIONS, pid, 0, PTRACE_O_TRACESYSGOOD, 0);
	struct regs r;
	for (int stop = 0; stop < 2; stop++) {
		sys(SYS_ptrace, PTRACE_SYSCALL, pid, 0, 0, 0);
		int status = wait_for(pid);
		if (!STOPPED(status) || STOPSIG(status) != (SIGTRAP | 0x80))
			fail(stop ? "the exit stop" : "the entry stop", status, (SIGTRAP | 0x80) << 8 | 0x7f);
		getregs(pid, &r);
		if (r.x[8] != SYS_getpid)
			fail("the stop's x8", r.x[8], SYS_getpid);
		if (r.x[7] != (u64)stop)
			fail(stop ? "x7 at the exit stop" : "x7 at the entry stop", r.x[7], stop);
		// What the tracer writes to x7 is lost.
		r.x[7] = 0x1234;
		setregs(pid, &r);
	}
	sys(SYS_ptrace, PTRACE_CONT, pid, 0, 0, 0);
	int status = wait_for(pid);
	if (!EXITED(status) || EXITCODE(status) != 0)
		fail("x7 after the stops (exit 3: not the task's)", status, 0);
	print("x7 ok\n");
}

static u8 buffer[32] __attribute__((aligned(16)));
static u64 misaligned;

static void on_sigbus(int sig, struct siginfo *si, struct ucontext *uc) {
	if (si->code != 1) // BUS_ADRALN
		fail("SIGBUS's si_code", si->code, 1);
	if ((u64)si->u.addr != misaligned)
		fail("SIGBUS's si_addr", (u64)si->u.addr, misaligned);
	if (uc->mc.fault_address != misaligned)
		fail("the frame's fault_address", uc->mc.fault_address, misaligned);
	print("align ok\n");
	sys(SYS_exit_group, 0, 0, 0, 0, 0);
}

static void align(void) {
	struct sigaction sa = {on_sigbus, SA_SIGINFO, 0, 0};
	long e = sys(SYS_rt_sigaction, SIGBUS, &sa, 0, 8, 0);
	if (e)
		fail("rt_sigaction", e, 0);
	// A page fault first, which has an address of its own.
	volatile u8 *page = (u8 *)sys(SYS_mmap, 0, 4096, 3, 0x22, -1);
	page[100] = 1;
	// An exclusive load of 8 bytes across a 16-byte boundary.
	misaligned = (u64)buffer + 12;
	register u64 x1 __asm__("x1") = misaligned, x0 __asm__("x0");
	__asm__ volatile("ldxr %0, [%1]" : "=r"(x0) : "r"(x1) : "memory");
	fail("no SIGBUS", 0, SIGBUS);
}
#endif

static u8 *closed; // a page without access until on_sigsegv opens it
static volatile u64 faulted;
static volatile int caught;
#if defined(__x86_64__)
static volatile u64 trapno, trap_error;
#endif

static void on_sigsegv(int sig, struct siginfo *si, struct ucontext *uc) {
	caught++;
	faulted = FAULT(uc);
#if defined(__x86_64__)
	trapno = uc->mc.trapno, trap_error = uc->mc.err;
#endif
	if (sig == SIGSEGV)
		syscall6(SYS_mmap, (long)closed, 4096, 3, 0x32, -1, 0); // MAP_FIXED
}

// What the frame of a signal has of a fault, against what it should.
static void expect_fault(const char *what, int n, u64 address, u64 trap, u64 error) {
	if (caught != n)
		fail(what, caught, n);
	if (faulted != address)
		fail(what, faulted, address);
#if defined(__x86_64__)
	if (trapno != trap)
		fail(what, trapno, trap);
	if (trap_error != error)
		fail(what, trap_error, error);
#endif
}

static void fault(void) {
	struct sigaction sa = {on_sigsegv, SA_SIGINFO, 0, 0};
	long e = sys(SYS_rt_sigaction, SIGSEGV, &sa, 0, 8, 0);
	if (!e)
		e = sys(SYS_rt_sigaction, SIGUSR1, &sa, 0, 8, 0);
	if (e)
		fail("rt_sigaction", e, 0);
	long pid = sys(SYS_getpid, 0, 0, 0, 0, 0);
	volatile u8 *page = (u8 *)syscall6(SYS_mmap, 0, 2 * 4096, 3, 0x22, -1, 0);
	closed = (u8 *)syscall6(SYS_mmap, 0, 4096, 0, 0x22, -1, 0);
	page[100] = 1; // the kernel maps the page
	sys(SYS_kill, pid, SIGUSR1, 0, 0, 0);
	expect_fault("the frame after a fault that was handled", 1, 0, 0, 0);
	*(volatile u8 *)(closed + 200) = 1;
	expect_fault("the frame of the SIGSEGV", 2, (u64)closed + 200, 14, 6);
	page[4096 + 300] = 1;
	sys(SYS_kill, pid, SIGUSR1, 0, 0, 0);
	expect_fault("the frame after the SIGSEGV", 3, (u64)closed + 200, 14, 6);
	print("fault ok\n");
}

#define PR_SET_SYSCALL_USER_DISPATCH 59
#define PR_SYS_DISPATCH_OFF 0
#define PR_SYS_DISPATCH_EXCLUSIVE_ON 1
#define SYSCALL_DISPATCH_FILTER_ALLOW 0
#define SYSCALL_DISPATCH_FILTER_BLOCK 1
#define SYS_USER_DISPATCH 2

static volatile char selector;
static int dispatched;

static void on_sigsys(int sig, struct siginfo *si, struct ucontext *uc) {
	if (si->u.sys.syscall != SYS_getpid) {
		// The handler's return was dispatched: the vDSO's sigreturn was
		// not let through.
		selector = SYSCALL_DISPATCH_FILTER_ALLOW;
		fail("a dispatched call", si->u.sys.syscall, SYS_getpid);
	}
	if (si->code != SYS_USER_DISPATCH || si->u.sys.arch != AUDIT_ARCH) {
		selector = SYSCALL_DISPATCH_FILTER_ALLOW;
		fail("SIGSYS's si_code and si_arch", (u64)si->code << 32 | si->u.sys.arch,
		     (u64)SYS_USER_DISPATCH << 32 | AUDIT_ARCH);
	}
	dispatched++;
	RESULT(uc) = 4242;
	// Returns through the vDSO's trampoline (no SA_RESTORER), whose
	// rt_sigreturn comes from outside the allowed range while the selector
	// still blocks.
}

static void sud(void) {
	struct sigaction sa = {on_sigsys, SA_SIGINFO, 0, 0};
	long e = sys(SYS_rt_sigaction, SIGSYS, &sa, 0, 8, 0);
	if (e)
		fail("rt_sigaction", e, 0);
	e = sys(SYS_prctl, PR_SET_SYSCALL_USER_DISPATCH, PR_SYS_DISPATCH_EXCLUSIVE_ON, 0, 0, &selector);
	if (e)
		fail("PR_SET_SYSCALL_USER_DISPATCH", e, 0);
	selector = SYSCALL_DISPATCH_FILTER_BLOCK;
	long pid = sys(SYS_getpid, 0, 0, 0, 0, 0);
	selector = SYSCALL_DISPATCH_FILTER_ALLOW;
	if (pid != 4242 || dispatched != 1)
		fail("getpid that the handler answered", pid, 4242);
	e = sys(SYS_prctl, PR_SET_SYSCALL_USER_DISPATCH, PR_SYS_DISPATCH_OFF, 0, 0, 0);
	if (e)
		fail("PR_SYS_DISPATCH_OFF", e, 0);
	print("sud ok\n");
}

void start(u64 *sp) {
	const char *mode = sp[0] > 1 ? (const char *)sp[2] : "";
	if (same(mode, "vdso"))
		vdso(sp);
#if defined(__aarch64__)
	else if (same(mode, "x7"))
		x7();
	else if (same(mode, "align"))
		align();
#endif
	else if (same(mode, "fault"))
		fault();
	else if (same(mode, "sud"))
		sud();
	else
		fail("unknown mode", 0, 0);
	sys(SYS_exit_group, 0, 0, 0, 0, 0);
}
