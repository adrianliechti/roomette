// What arch/wasm gives an x86-64 program where it follows x86-64 rather
// than arm64, each as x86-64 has it (TestAMD64ABI):
//
//	x86abi vsyscall    the vsyscall page: gettimeofday, time, getcpu; a bad pointer
//	x86abi vseccomp    the vsyscall page under seccomp: a skipped call, a trapped one
//	x86abi pipe2       pipe2 with x86-64's O_DIRECT, a pipe of packets
//	x86abi fanotify    fanotify_init with x86-64's O_LARGEFILE, and its fdinfo
//	x86abi restart     syscall restart, also after a tracer moved rip
//	x86abi regs        ptrace's writes of the registers and struct user
//	x86abi fpstate     rt_sigreturn of a frame without FP state
//	x86abi frame       rt_sigreturn of frames whose XSAVE image a handler changed
//	x86abi xstate      ptrace's write of NT_X86_XSTATE and its XSTATE_BV
//	x86abi crash       dies of SIGILL with known registers, for a core dump
//	x86abi core FILE   the x86-64 core dump's NT_PRSTATUS
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=x86_64-linux-gnu -o x86abi-amd64.elf x86abi.c

typedef unsigned long u64;
typedef unsigned int u32;
typedef unsigned short u16;
typedef unsigned char u8;
typedef long s64;

#define SYS_read 0
#define SYS_write 1
#define SYS_close 3
#define SYS_rt_sigaction 13
#define SYS_rt_sigreturn 15
#define SYS_pread64 17
#define SYS_nanosleep 35
#define SYS_getpid 39
#define SYS_fork 57
#define SYS_wait4 61
#define SYS_kill 62
#define SYS_fcntl 72
#define SYS_gettimeofday 96
#define SYS_ptrace 101
#define SYS_prctl 157
#define SYS_time 201
#define SYS_exit_group 231
#define SYS_openat 257
#define SYS_pipe2 293
#define SYS_fanotify_init 300
#define SYS_getcpu 309
#define SYS_seccomp 317

static long sys6(long n, long a, long b, long c, long d, long e, long f) {
	register long r10 __asm__("r10") = d, r8 __asm__("r8") = e, r9 __asm__("r9") = f;
	long r;
	__asm__ volatile("syscall" : "=a"(r) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9)
			 : "rcx", "r11", "memory");
	return r;
}
#define sys0(n) sys6(n, 0, 0, 0, 0, 0, 0)
#define sys1(n, a) sys6(n, (long)(a), 0, 0, 0, 0, 0)
#define sys2(n, a, b) sys6(n, (long)(a), (long)(b), 0, 0, 0, 0)
#define sys3(n, a, b, c) sys6(n, (long)(a), (long)(b), (long)(c), 0, 0, 0)
#define sys4(n, a, b, c, d) sys6(n, (long)(a), (long)(b), (long)(c), (long)(d), 0, 0)

__asm__(".text\n.global _start\n_start:\nmov %rsp, %rdi\nand $-16, %rsp\ncall start\nud2\n");

static void out(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	sys3(SYS_write, 1, s, n);
}
static void outdec(long v) {
	char b[24];
	int i = sizeof(b);
	unsigned long u = v < 0 ? -(unsigned long)v : (unsigned long)v;
	b[--i] = 0;
	do {
		b[--i] = '0' + u % 10;
		u /= 10;
	} while (u);
	if (v < 0)
		b[--i] = '-';
	out(b + i);
}
static void outhex(unsigned long u) {
	char b[20];
	int i = sizeof(b);
	b[--i] = 0;
	do {
		b[--i] = "0123456789abcdef"[u & 15];
		u >>= 4;
	} while (u);
	out(b + i);
}
static void kv(const char *k, long v) {
	out(" ");
	out(k);
	out("=");
	outdec(v);
}
static void kx(const char *k, unsigned long v) {
	out(" ");
	out(k);
	out("=");
	outhex(v);
}
static __attribute__((noreturn)) void leave(int code) {
	sys1(SYS_exit_group, code);
	__builtin_unreachable();
}
// What the compiler calls for copies and zeroed structs.
void *memcpy(void *d, const void *s, unsigned long n) {
	volatile u8 *dd = d;
	const u8 *ss = s;
	while (n--)
		*dd++ = *ss++;
	return d;
}
void *memset(void *d, int c, unsigned long n) {
	volatile u8 *dd = d;
	while (n--)
		*dd++ = c;
	return d;
}
static int streq(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}
static void msleep(long ms) {
	long ts[2] = {ms / 1000, (ms % 1000) * 1000000};
	sys2(SYS_nanosleep, ts, 0);
}
static int waitstatus(long pid) {
	int status = 0;
	sys4(SYS_wait4, pid, &status, 0x40000000 /* __WALL */, 0);
	return status;
}

// ---- signals ----

#define SIGILL 4
#define SIGKILL 9
#define SIGUSR1 10
#define SIGSEGV 11
#define SIGCONT 18
#define SIGSTOP 19
#define SIGSYS 31
#define SA_SIGINFO 4
#define SA_RESTORER 0x04000000
#define SA_RESTART 0x10000000

struct ksigaction {
	void *handler;
	u64 flags;
	void *restorer;
	u64 mask;
};
void restorer(void);
__asm__(".text\n.global restorer\nrestorer:\nmov $15, %eax\nsyscall\nud2\n");

static void handle(int sig, void *fn, u64 flags) {
	struct ksigaction sa = {fn, flags | SA_RESTORER | SA_SIGINFO, restorer, 0};
	sys4(SYS_rt_sigaction, sig, &sa, 0, 8);
}

// siginfo: si_signo, si_errno, si_code, then the union at 16.
struct ksiginfo {
	int signo, errno_, code, pad;
	u64 addr;   // si_addr, or SIGSYS's si_call_addr
	int syscall_;
	u32 arch;
};

// ucontext's sigcontext_64 starts at 40: ip at 128 in it, fpstate at 184.
#define UC_IP(uc) (*(u64 *)((u8 *)(uc) + 40 + 128))
#define UC_FPSTATE(uc) (*(u64 *)((u8 *)(uc) + 40 + 184))

// ---- the vsyscall page ----

#define VSYSCALL 0xffffffffff600000UL

static long vcall(unsigned long off, long a, long b) {
	long r;
	register long rdx __asm__("rdx") = 0x7777; // getcpu ignores its third argument
	__asm__ volatile("call *%1"
			 : "=a"(r)
			 : "r"(VSYSCALL + off), "D"(a), "S"(b), "r"(rdx)
			 : "rcx", "r8", "r9", "r10", "r11", "memory");
	return r;
}

static void on_segv(int sig, struct ksiginfo *si, void *uc) {
	out("segv");
	kv("code", si->code);
	kx("addr", si->addr);
	kx("ip", UC_IP(uc));
	out("\n");
	leave(0);
}

static void vsyscall(void) {
	long tv[2] = {0, -1}, tz[2] = {-1, -1}, t = 0;
	u32 cpu = 99, node = 99;
	long r;

	r = vcall(0, (long)tv, (long)tz);
	out("vgettimeofday");
	kv("ret", r);
	kv("sec", tv[0] > 1000000000);
	kv("usec", tv[1] >= 0 && tv[1] < 1000000);
	out("\n");
	r = vcall(0x400, (long)&t, 0);
	out("vtime");
	kv("ret", r == t && r - tv[0] >= 0 && r - tv[0] < 5);
	out("\n");
	r = vcall(0x800, (long)&cpu, (long)&node);
	out("vgetcpu");
	kv("ret", r);
	kv("cpu", cpu < 64);
	kv("node", node);
	out("\n");

	// A pointer past user space, and one to no page: SIGSEGV at the call.
	for (int i = 0; i < 3; i++) {
		long pid = sys0(SYS_fork);
		if (pid == 0) {
			handle(SIGSEGV, on_segv, 0);
			if (i == 0)
				vcall(0, 0x800000000000L, 0);
			else if (i == 1)
				vcall(0x800, 0x1000, 0);
			else
				vcall(0x200, 0, 0); // not a call that the page has
			out("no segv\n");
			leave(1);
		}
		waitstatus(pid);
	}
}

// ---- the vsyscall page under seccomp ----

struct sock_filter {
	u16 code;
	u8 jt, jf;
	u32 k;
};
struct sock_fprog {
	u16 len;
	struct sock_filter *filter;
};

static void on_sigsys(int sig, struct ksiginfo *si, void *uc) {
	out("sigsys");
	kv("nr", si->syscall_);
	kx("addr", si->addr);
	kx("arch", si->arch);
	kx("ip", UC_IP(uc));
	out("\n");
}

static void vseccomp(void) {
	// gettimeofday: EPERM, getcpu: SIGSYS, the rest allowed.
	struct sock_filter f[] = {
		{0x20, 0, 0, 4},		       // ld arch
		{0x15, 1, 0, 0xc000003e},	       // jeq x86_64
		{0x06, 0, 0, 0x80000000},	       // kill
		{0x20, 0, 0, 0},		       // ld nr
		{0x15, 0, 1, SYS_gettimeofday},
		{0x06, 0, 0, 0x00050000 | 1},	       // errno EPERM
		{0x15, 0, 1, SYS_getcpu},
		{0x06, 0, 0, 0x00030000},	       // trap
		{0x06, 0, 0, 0x7fff0000},	       // allow
	};
	struct sock_fprog prog = {sizeof(f) / sizeof(f[0]), f};
	long tv[2] = {0, 0}, t = 0;
	u32 cpu = 99;

	handle(SIGSYS, on_sigsys, 0);
	if (sys6(SYS_prctl, 38, 1, 0, 0, 0, 0) || sys3(SYS_seccomp, 1, 0, &prog)) {
		out("FAIL seccomp\n");
		leave(1);
	}
	out("vgettimeofday");
	kv("ret", vcall(0, (long)tv, 0));
	kv("sec", tv[0]);
	out("\n");
	out("gettimeofday");
	kv("ret", sys2(SYS_gettimeofday, tv, 0));
	out("\n");
	out("vtime");
	kv("ret", vcall(0x400, (long)&t, 0) > 1000000000);
	out("\n");
	long r = vcall(0x800, (long)&cpu, 0);
	out("vgetcpu");
	kv("ret", r);
	kv("cpu", cpu);
	out("\n");
}

// ---- pipe2 and fanotify_init: x86-64's open flags ----

#define X86_O_NONBLOCK 04000
#define X86_O_DIRECT 040000
#define X86_O_LARGEFILE 0100000
#define O_CLOEXEC 02000000

static void pipe2(void) {
	int fd[2] = {-1, -1};
	char b[16];
	long r = sys2(SYS_pipe2, fd, X86_O_DIRECT | X86_O_NONBLOCK | O_CLOEXEC);

	out("pipe2");
	kv("ret", r);
	if (!r) {
		long fl = sys2(SYS_fcntl, fd[1], 3 /* F_GETFL */);
		kx("flags", fl & (X86_O_DIRECT | X86_O_NONBLOCK | X86_O_LARGEFILE));
		kv("cloexec", sys2(SYS_fcntl, fd[0], 1 /* F_GETFD */));
		sys3(SYS_write, fd[1], "ab", 2);
		sys3(SYS_write, fd[1], "cd", 2);
		kv("read", sys3(SYS_read, fd[0], b, sizeof(b)));
	}
	out("\n");
}

static void fanotify(void) {
	char path[32] = "/proc/self/fdinfo/", b[512];
	long r;

	for (int flags = 0; flags <= X86_O_LARGEFILE; flags += X86_O_LARGEFILE) {
		r = sys2(SYS_fanotify_init, 0 /* FAN_CLASS_NOTIF */, flags);
		out("fanotify_init");
		kx("flags", flags);
		kv("ok", r >= 0);
		if (r >= 0) {
			int i = 18;
			path[i++] = '0' + r / 10;
			path[i++] = '0' + r % 10;
			path[i] = 0;
			if (path[18] == '0')
				path[18] = path[19], path[19] = 0;
			long fd = sys4(SYS_openat, -100, path, 0, 0);
			long n = fd < 0 ? 0 : sys3(SYS_read, fd, b, sizeof(b) - 1);
			b[n > 0 ? n : 0] = 0;
			for (char *p = b; *p; p++)
				if (p[0] == 'e' && p[1] == 'v' && p[2] == 'e') {
					char *e = p;
					while (*e && *e != '\n')
						e++;
					*e = 0;
					out(" ");
					out(p);
					break;
				}
			sys1(SYS_close, fd);
			sys1(SYS_close, r);
		}
		out("\n");
	}
}

// ---- syscall restart ----

static volatile int handled;
static void on_usr1(int sig, struct ksiginfo *si, void *uc) { handled++; }

// A child that blocks in read() on an empty pipe and says what it returned.
static long readchild(int *fd, u64 flags, int traced) {
	long pid = sys0(SYS_fork);
	if (pid == 0) {
		char c;
		handle(SIGUSR1, on_usr1, flags);
		if (traced) {
			sys4(SYS_ptrace, 0 /* PTRACE_TRACEME */, 0, 0, 0);
			sys2(SYS_kill, sys0(SYS_getpid), SIGSTOP);
		}
		long r = sys3(SYS_read, fd[0], &c, 1);
		out("child");
		kv("read", r);
		kv("handled", handled);
		out("\n");
		leave(3);
	}
	return pid;
}

void moved_c(long rax);
__asm__(".text\n.global moved\nmoved:\nmov %rax, %rdi\nand $-16, %rsp\ncall moved_c\nud2\n");
void moved(void);
__attribute__((used)) void moved_c(long rax) {
	out("moved");
	kv("rax", rax);
	kv("handled", handled);
	out("\n");
	leave(7);
}

struct user_regs {
	u64 r15, r14, r13, r12, bp, bx, r11, r10, r9, r8;
	u64 ax, cx, dx, si, di, orig_ax, ip, cs, flags, sp, ss;
	u64 fs_base, gs_base, ds, es, fs, gs;
};
#define PTRACE_PEEKTEXT 1
#define PTRACE_PEEKUSER 3
#define PTRACE_POKEUSER 6
#define PTRACE_CONT 7
#define PTRACE_GETREGS 12
#define PTRACE_SETREGS 13
#define PTRACE_GETREGSET 0x4204
#define PTRACE_SETREGSET 0x4205

static void restart(void) {
	int fd[2];
	long pid;
	int st;

	// With SA_RESTART the read goes on after the handler, and gets the byte.
	sys2(SYS_pipe2, fd, 0);
	pid = readchild(fd, SA_RESTART, 0);
	msleep(50);
	sys2(SYS_kill, pid, SIGUSR1);
	msleep(50);
	sys3(SYS_write, fd[1], "x", 1);
	st = waitstatus(pid);
	out("restart");
	kv("exit", (st >> 8) & 0xff);
	out("\n");
	sys1(SYS_close, fd[0]);
	sys1(SYS_close, fd[1]);

	// Without it the read returns EINTR.
	sys2(SYS_pipe2, fd, 0);
	pid = readchild(fd, 0, 0);
	msleep(50);
	sys2(SYS_kill, pid, SIGUSR1);
	st = waitstatus(pid);
	out("nointr");
	kv("exit", (st >> 8) & 0xff);
	out("\n");

	// A stop and a continue restart nanosleep through restart_syscall.
	pid = sys0(SYS_fork);
	if (pid == 0) {
		long ts[2] = {0, 300000000};
		long r = sys2(SYS_nanosleep, ts, 0);
		out("nanosleep");
		kv("ret", r);
		out("\n");
		leave(0);
	}
	msleep(50);
	sys2(SYS_kill, pid, SIGSTOP);
	msleep(20);
	sys2(SYS_kill, pid, SIGCONT);
	waitstatus(pid);

	// A tracer sees the read interrupted as x86-64 shows it, rip after the
	// syscall and -ERESTARTSYS, and moves rip: the handler runs, and
	// returns there with EINTR.
	pid = readchild(fd, 0, 1);
	st = waitstatus(pid); // its SIGSTOP
	sys4(SYS_ptrace, PTRACE_CONT, pid, 0, 0);
	msleep(50);
	sys2(SYS_kill, pid, SIGUSR1);
	st = waitstatus(pid);
	struct user_regs r;
	long word = 0;
	sys4(SYS_ptrace, PTRACE_GETREGS, pid, 0, &r);
	sys4(SYS_ptrace, PTRACE_PEEKTEXT, pid, r.ip - 2, &word);
	out("tracer");
	kv("stopsig", (st >> 8) & 0xff);
	kv("rax", r.ax);
	kv("orig_rax", r.orig_ax);
	kv("after_syscall", (word & 0xffff) == 0x050f);
	out("\n");
	r.ip = (u64)moved;
	sys4(SYS_ptrace, PTRACE_SETREGS, pid, 0, &r);
	sys4(SYS_ptrace, PTRACE_CONT, pid, 0, SIGUSR1);
	st = waitstatus(pid);
	out("traced");
	kv("exit", (st >> 8) & 0xff);
	out("\n");
}

// ---- ptrace's writes of the registers ----

static long stoppedchild(void (*fn)(void)) {
	long pid = sys0(SYS_fork);
	if (pid == 0) {
		sys4(SYS_ptrace, 0, 0, 0, 0);
		if (fn)
			fn();
		sys2(SYS_kill, sys0(SYS_getpid), SIGSTOP);
		leave(0);
	}
	waitstatus(pid);
	return pid;
}

static void regs(void) {
	long pid = stoppedchild(0);
	struct user_regs r0, r;
	long ret, v;

	sys4(SYS_ptrace, PTRACE_GETREGS, pid, 0, &r0);
	// CS of the GDT's fourth entry, which a process has not; DS of
	// privilege 2. Neither may be written, nor what comes with them.
	r = r0;
	r.ax = 0x1234;
	r.cs = 0x1b;
	ret = sys4(SYS_ptrace, PTRACE_SETREGS, pid, 0, &r);
	sys4(SYS_ptrace, PTRACE_GETREGS, pid, 0, &r);
	out("badcs");
	kv("ret", ret);
	kv("kept", r.ax == r0.ax && r.cs == r0.cs);
	out("\n");
	r = r0;
	r.ax = 0x1234;
	r.ds = 0x2a;
	ret = sys4(SYS_ptrace, PTRACE_SETREGS, pid, 0, &r);
	sys4(SYS_ptrace, PTRACE_GETREGS, pid, 0, &r);
	out("badds");
	kv("ret", ret);
	kv("kept", r.ax == r0.ax && r.ds == r0.ds);
	out("\n");
	ret = sys4(SYS_ptrace, PTRACE_POKEUSER, pid, 23 * 8 /* ds */, 0x2b);
	v = 0;
	sys4(SYS_ptrace, PTRACE_PEEKUSER, pid, 23 * 8, &v);
	out("pokeds");
	kv("ret", ret);
	kx("ds", v);
	out("\n");
	// struct user: error_code at 912 and fault_address at 920 read as 0,
	// and are not written; nor is DR4.
	for (long off = 904; off <= 928; off += 8) {
		v = -1;
		ret = sys4(SYS_ptrace, PTRACE_PEEKUSER, pid, off, &v);
		out("peek");
		kv("off", off);
		kv("ret", ret);
		kv("v", ret ? -1 : v);
		out("\n");
	}
	out("poke");
	kv("dr7", sys4(SYS_ptrace, PTRACE_POKEUSER, pid, 848 + 7 * 8, 0));
	kv("dr4", sys4(SYS_ptrace, PTRACE_POKEUSER, pid, 848 + 4 * 8, 0));
	kv("dr0", sys4(SYS_ptrace, PTRACE_POKEUSER, pid, 848, 0));
	kv("u912", sys4(SYS_ptrace, PTRACE_POKEUSER, pid, 912, 0));
	out("\n");
	sys2(SYS_kill, pid, SIGKILL);
	waitstatus(pid);
}

// ---- rt_sigreturn without FP state ----

static void on_usr1_nofp(int sig, struct ksiginfo *si, void *uc) {
	u32 mxcsr = 0x1fc0;
	// The handler's own state, which the return must not keep.
	__asm__ volatile("movq %0, %%xmm0\nldmxcsr %1" : : "r"(0x5555UL), "m"(mxcsr) : "xmm0");
	UC_FPSTATE(uc) = 0;
}

static void fpstate(void) {
	u64 xmm0 = 0;
	u32 mxcsr = 0x9f80, after = 0;
	long pid = sys0(SYS_getpid);

	handle(SIGUSR1, on_usr1_nofp, 0);
	__asm__ volatile("movq %2, %%xmm0\n"
			 "ldmxcsr %3\n"
			 "mov $62, %%eax\n"
			 "syscall\n"
			 "movq %%xmm0, %0\n"
			 "stmxcsr %1\n"
			 : "=m"(xmm0), "=m"(after)
			 : "r"(0x1111UL), "m"(mxcsr), "D"(pid), "S"((long)SIGUSR1)
			 : "rax", "rcx", "r11", "xmm0", "memory");
	out("fpstate");
	kx("xmm0", xmm0);
	kx("mxcsr", after);
	out("\n");
}

// ---- the XSAVE image of a signal frame ----

// What a handler makes of its frame's image, which begins with x87 and SSE
// (512 bytes) and a header (64), and has AVX and more behind them. The
// bytes from 464 say what the frame has: the magic number, the size with
// the second magic number behind the image, the features, and the size.
enum {
	FRAME_COMPACT,	// x87 and SSE alone, as a frame may be: the rest is initial
	FRAME_SHORT,	// AVX too, but no more bytes than for x87 and SSE
	FRAME_NOROOM,	// no room for the second magic number: x87 and SSE alone
};
static volatile int frame_kind;

static void on_usr1_frame(int sig, struct ksiginfo *si, void *uc) {
	u8 *fp = (u8 *)UC_FPSTATE(uc);
	u32 *extended = (u32 *)(fp + 468), *size = (u32 *)(fp + 480);
	u64 *features = (u64 *)(fp + 472);

	*size = 576;
	*extended = 576 + (frame_kind == FRAME_NOROOM ? 0 : 4);
	*features = frame_kind == FRAME_SHORT ? 7 : 3;
	*(u32 *)(fp + 576) = 0x46505845; // FP_XSTATE_MAGIC2
	__asm__ volatile("vzeroall" : : : "xmm0");
}

static void frame(void) {
	static const char *const names[] = {"compact", "short", "noroom"};
	for (int kind = FRAME_COMPACT; kind <= FRAME_NOROOM; kind++) {
		long pid = sys0(SYS_fork);
		if (pid == 0) {
			u64 ymm[4] = {0x1111, 0x2222, 0x3333, 0x4444};
			handle(SIGUSR1, on_usr1_frame, 0);
			frame_kind = kind;
			__asm__ volatile("vmovdqu %0, %%ymm0\n"
					 "mov $62, %%eax\n"
					 "syscall\n"
					 "vmovdqu %%ymm0, %0\n"
					 : "+m"(ymm)
					 : "D"(sys0(SYS_getpid)), "S"((long)SIGUSR1)
					 : "rax", "rcx", "r11", "xmm0", "memory");
			out("frame ");
			out(names[kind]);
			for (int i = 0; i < 4; i++)
				kx("ymm0", ymm[i]);
			out("\n");
			leave(0);
		}
		int status = waitstatus(pid);
		if (status) {
			out("frame ");
			out(names[kind]);
			kv("signal", status & 0x7f);
			out("\n");
		}
	}
}

// ---- NT_X86_XSTATE ----

static void xstate_child(void) {
	u32 mxcsr = 0x9f80;
	u16 cw = 0x027f;
	u64 xmm0 = 0;
	u16 cw2 = 0;
	u32 mxcsr2 = 0;
	long pid = sys0(SYS_getpid);
	__asm__ volatile("movq %3, %%xmm0\n"
			 "ldmxcsr %4\n"
			 "fldcw %5\n"
			 "mov $62, %%eax\n"
			 "syscall\n"
			 "movq %%xmm0, %0\n"
			 "fnstcw %1\n"
			 "stmxcsr %2\n"
			 : "=m"(xmm0), "=m"(cw2), "=m"(mxcsr2)
			 : "r"(0x1111UL), "m"(mxcsr), "m"(cw), "D"(pid), "S"((long)SIGSTOP)
			 : "rax", "rcx", "r11", "xmm0", "memory");
	out("xstate");
	kx("xmm0", xmm0);
	kx("fcw", cw2);
	kx("mxcsr", mxcsr2);
	out("\n");
	leave(0);
}

static u8 xbuf[4096] __attribute__((aligned(64)));

static void xstate(void) {
	long pid = sys0(SYS_fork);
	if (pid == 0) {
		sys4(SYS_ptrace, 0, 0, 0, 0);
		xstate_child();
	}
	waitstatus(pid);
	struct {
		void *base;
		u64 len;
	} iov = {xbuf, sizeof(xbuf)};
	long ret = sys4(SYS_ptrace, PTRACE_GETREGSET, pid, 0x202 /* NT_X86_XSTATE */, &iov);
	out("getxstate");
	kv("ret", ret);
	out("\n");
	if (ret == 0) {
		// x87, SSE and AVX left out of XSTATE_BV, with other values in
		// the image: they are initial, and MXCSR stays the task's.
		*(u64 *)(xbuf + 512) &= ~7UL;
		memset(xbuf + 160, 0xaa, 16);
		*(u16 *)xbuf = 0x0c7f;
		*(u32 *)(xbuf + 24) = 0x1f80;
		ret = sys4(SYS_ptrace, PTRACE_SETREGSET, pid, 0x202, &iov);
		out("setxstate");
		kv("ret", ret);
		out("\n");
	}
	sys4(SYS_ptrace, PTRACE_CONT, pid, 0, 0);
	waitstatus(pid);
}

// ---- the core dump ----

void crash_ud2(void);
static void crash(void) {
	__asm__ volatile("mov $0x1000, %r15\n"
			 "mov $0x1001, %r14\n"
			 "mov $0x1002, %r13\n"
			 "mov $0x1003, %r12\n"
			 "mov $0x1004, %rbp\n"
			 "mov $0x1005, %rbx\n"
			 "mov $0x1006, %r11\n"
			 "mov $0x1007, %r10\n"
			 "mov $0x1008, %r9\n"
			 "mov $0x1009, %r8\n"
			 "mov $0x100a, %rax\n"
			 "mov $0x100b, %rcx\n"
			 "mov $0x100c, %rdx\n"
			 "mov $0x100d, %rsi\n"
			 "mov $0x100e, %rdi\n"
			 ".global crash_ud2\n"
			 "crash_ud2:\n"
			 "ud2\n");
}

static u8 cbuf[65536];

static void core(const char *path) {
	long fd = sys4(SYS_openat, -100, path, 0, 0);
	u8 eh[64];
	if (fd < 0 || sys4(SYS_pread64, fd, eh, 64, 0) != 64) {
		out("FAIL core open\n");
		leave(1);
	}
	u64 phoff = *(u64 *)(eh + 32);
	u16 phnum = *(u16 *)(eh + 56);
	out("core");
	kv("machine", *(u16 *)(eh + 18));
	for (int i = 0; i < phnum; i++) {
		u8 ph[56];
		sys4(SYS_pread64, fd, ph, 56, phoff + i * 56);
		if (*(u32 *)ph != 4 /* PT_NOTE */)
			continue;
		u64 off = *(u64 *)(ph + 8), size = *(u64 *)(ph + 32);
		if (size > sizeof(cbuf))
			size = sizeof(cbuf);
		sys4(SYS_pread64, fd, cbuf, size, off);
		for (u64 p = 0; p + 12 <= size;) {
			u32 namesz = *(u32 *)(cbuf + p), descsz = *(u32 *)(cbuf + p + 4), type = *(u32 *)(cbuf + p + 8);
			u8 *desc = cbuf + p + 12 + ((namesz + 3) & ~3);
			if (type == 1 /* NT_PRSTATUS */) {
				u64 *reg = (u64 *)(desc + 112);
				int ok = 1;
				for (int j = 0; j < 15; j++)
					ok &= reg[j] == 0x1000 + j;
				kv("prstatus", descsz);
				kv("cursig", *(short *)(desc + 12));
				kv("regs", ok);
				kv("orig_rax", reg[15]);
				kv("rip", reg[16] == (u64)crash_ud2);
				kx("cs", reg[17]);
				kx("ss", reg[20]);
				kv("fpvalid", descsz >= 332 ? *(int *)(desc + 328) : -1);
			} else if (type == 2 /* NT_PRFPREG */) {
				kv("prfpreg", descsz);
			}
			p += 12 + ((namesz + 3) & ~3) + ((descsz + 3) & ~3);
		}
	}
	out("\n");
}

void start(long *sp) {
	int argc = sp[0];
	char **argv = (char **)(sp + 1);
	const char *cmd = argc > 1 ? argv[1] : "";

	if (streq(cmd, "vsyscall"))
		vsyscall();
	else if (streq(cmd, "vseccomp"))
		vseccomp();
	else if (streq(cmd, "pipe2"))
		pipe2();
	else if (streq(cmd, "fanotify"))
		fanotify();
	else if (streq(cmd, "restart"))
		restart();
	else if (streq(cmd, "regs"))
		regs();
	else if (streq(cmd, "fpstate"))
		fpstate();
	else if (streq(cmd, "frame"))
		frame();
	else if (streq(cmd, "xstate"))
		xstate();
	else if (streq(cmd, "crash"))
		crash();
	else if (streq(cmd, "core") && argc > 2)
		core(argv[2]);
	else {
		out("usage\n");
		leave(2);
	}
	leave(0);
}
