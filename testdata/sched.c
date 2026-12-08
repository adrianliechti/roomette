// What busybox here lacks of taskset and chrt, for a guest with several
// CPUs. With it a program begins again and again while another changes the
// CPUs it may run on: a program that begins may give way to what else runs
// on its CPU, or leave for an idle one, and a change of its CPUs at that
// moment asks for a move too. A CPU's stopper must not be asked for both at
// once: a guest that gets it wrong hangs.
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -o sched-arm64.elf sched.c
//	... --target=x86_64-linux-gnu -o sched-amd64.elf sched.c
//
// What it does is its first argument, and the masks of CPUs are hexadecimal:
//
//	sched pin MASK PROG ARGS    runs PROG on the CPUs of MASK
//	sched fifo PRIO PROG ARGS   runs PROG with the policy SCHED_FIFO at PRIO
//	sched flip PID M1 M2        gives the process PID the CPUs of M1 and of
//	                            M2 in turn, until it is gone

typedef unsigned long u64;

#if defined(__aarch64__)
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_sched_setscheduler 119
#define SYS_sched_setaffinity 122
#define SYS_clone 220
#define SYS_execve 221
#define SYS_wait4 260
static long syscall4(long n, long a, long b, long c, long d) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3) : "memory");
	return x0;
}
__asm__(".text\n.global _start\n_start:\nmov x0, sp\nbl start\n");
#else
#define SYS_write 1
#define SYS_exit_group 231
#define SYS_sched_setscheduler 144
#define SYS_sched_setaffinity 203
#define SYS_clone 56
#define SYS_execve 59
#define SYS_wait4 61
static long syscall4(long n, long a, long b, long c, long d) {
	register long r10 __asm__("r10") = d;
	long r;
	__asm__ volatile("syscall" : "=a"(r) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10) : "rcx", "r11", "memory");
	return r;
}
__asm__(".text\n.global _start\n_start:\nmov %rsp, %rdi\nand $-16, %rsp\ncall start\n");
#endif

static void print(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	syscall4(SYS_write, 1, (long)s, n, 0);
}
static void leave(const char *why, int code) {
	if (why) {
		print("FAIL ");
		print(why);
		print("\n");
	}
	syscall4(SYS_exit_group, code, 0, 0, 0);
}
static int is(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}
static u64 number(const char *s, u64 base) {
	u64 v = 0;
	for (; *s; s++) {
		u64 d = *s >= 'a' ? *s - 'a' + 10 : *s - '0';
		if (d >= base)
			leave("not a number", 2);
		v = v * base + d;
	}
	return v;
}
static long affinity(long pid, u64 mask) { return syscall4(SYS_sched_setaffinity, pid, 8, (long)&mask, 0); }

void start(u64 *sp) {
	long argc = sp[0];
	char **argv = (char **)(sp + 1), **envp = argv + argc + 1;

	if (argc >= 4 && is(argv[1], "pin")) {
		if (affinity(0, number(argv[2], 16)))
			leave("sched_setaffinity", 1);
		syscall4(SYS_execve, (long)argv[3], (long)(argv + 3), (long)envp, 0);
		leave("execve", 127);
	}
	if (argc >= 4 && is(argv[1], "fifo")) {
		int prio = number(argv[2], 10);
		if (syscall4(SYS_sched_setscheduler, 0, 1, (long)&prio, 0)) // SCHED_FIFO
			leave("sched_setscheduler", 1);
		syscall4(SYS_execve, (long)argv[3], (long)(argv + 3), (long)envp, 0);
		leave("execve", 127);
	}
	if (argc == 5 && is(argv[1], "flip")) {
		long pid = number(argv[2], 10);
		u64 m1 = number(argv[3], 16), m2 = number(argv[4], 16), n = 0;
		// Until the process is gone, and with it the task of that number.
		// Not as fast as can be: a change that finds the last one not yet
		// followed finds less to race with.
		while (!affinity(pid, n & 1 ? m1 : m2)) {
			for (volatile int i = 0; i < 3000; i++)
				;
			n++;
		}
		if (!n)
			leave("sched_setaffinity", 1);
		leave(0, 0);
	}
	leave("usage: sched pin MASK PROG ARGS | fifo PRIO PROG ARGS | flip PID M1 M2", 2);
}
