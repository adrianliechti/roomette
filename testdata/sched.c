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
//	sched wake N MASK MORE      wakes a task N times, from CPU 1, that was
//	                            on CPU 0 when it went to sleep and may run
//	                            on the CPUs of MASK, and prints how many
//	                            times it went on on CPU 0, and how many of
//	                            the last half. MORE is sleep, for a waker
//	                            that sleeps until the task answers, or
//	                            spin, for one that stays on its CPU
//	sched doze MS               has four tasks sleep, each of which another
//	                            wakes for MS ms and gives other CPUs right
//	                            after, as it goes back to sleep, and prints
//	                            how often, and how many of those four calls
//	                            of sched_setaffinity() did not return

typedef unsigned long u64;

#if defined(__aarch64__)
#define SYS_ioctl 29
#define SYS_pipe2 59
#define SYS_read 63
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_nanosleep 101
#define SYS_clock_gettime 113
#define SYS_sched_setscheduler 119
#define SYS_sched_setaffinity 122
#define SYS_getcpu 168
#define SYS_kill 129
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
#define SYS_read 0
#define SYS_write 1
#define SYS_ioctl 16
#define SYS_nanosleep 35
#define SYS_kill 62
#define SYS_clock_gettime 228
#define SYS_exit_group 231
#define SYS_pipe2 293
#define SYS_getcpu 309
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
static void print_number(u64 v) {
	char b[24];
	int i = sizeof b - 1;
	b[i] = 0;
	do
		b[--i] = '0' + v % 10;
	while (v /= 10);
	print(b + i);
}
static long affinity(long pid, u64 mask) { return syscall4(SYS_sched_setaffinity, pid, 8, (long)&mask, 0); }

static void pause_us(u64 us) {
	u64 t[2] = {0, us * 1000};
	syscall4(SYS_nanosleep, (long)t, 0, 0, 0);
}
static void wake(int n, u64 mask, int spin) {
	int go[2], back[2], behind = 0, last = 0;
	if (syscall4(SYS_pipe2, (long)go, 0, 0, 0) || syscall4(SYS_pipe2, (long)back, 0, 0, 0))
		leave("pipe2", 1);
	if (affinity(0, 1))
		leave("CPU 0", 1);
	long pid = syscall4(SYS_clone, 17, 0, 0, 0); // SIGCHLD: a fork
	if (pid < 0)
		leave("clone", 1);
	if (!pid) {
		// Each time it is awake it says on which CPU, from user mode.
		unsigned cpu;
		char c;
		for (int i = 0; i < n; i++) {
			if (syscall4(SYS_read, go[0], (long)&c, 1, 0) != 1)
				leave("the task's read", 1);
			syscall4(SYS_getcpu, (long)&cpu, 0, 0, 0);
			c = cpu;
			if (syscall4(SYS_write, back[1], (long)&c, 1, 0) != 1)
				leave("the task's write", 1);
		}
		leave(0, 0);
	}
	if (affinity(0, 2))
		leave("CPU 1", 1);
	pause_us(100000); // The task sleeps on CPU 0 by now.
	if (affinity(pid, mask))
		leave("the task's CPUs", 1);
	for (int i = 0; i < n; i++) {
		char c = 0;
		int ready = 0;
		if (syscall4(SYS_write, go[1], (long)&c, 1, 0) != 1)
			leave("write", 1);
		while (spin && !ready)
			syscall4(SYS_ioctl, back[0], 0x541b, (long)&ready, 0); // FIONREAD
		if (syscall4(SYS_read, back[0], (long)&c, 1, 0) != 1)
			leave("read", 1);
		behind += !c;
		last += !c && i >= n / 2;
		pause_us(2000);
	}
	syscall4(SYS_wait4, pid, 0, 0, 0);
	print("BEHIND ");
	print_number(behind);
	print(" ");
	print_number(last);
	print("\n");
	leave(0, 0);
}

static u64 now_ms(void) {
	u64 t[2];
	syscall4(SYS_clock_gettime, 1, (long)t, 0, 0); // CLOCK_MONOTONIC
	return t[0] * 1000 + t[1] / 1000000;
}

// A task that was let go of its CPU, to move, may be held there again before
// the CPU's stopper comes to move it. The change that asked for the move must
// not wait then: the task may sleep for good.
static void doze(u64 ms) {
	enum { PAIRS = 4 };
	long sleeper[PAIRS], waker[PAIRS];
	int done[2];
	u64 calls = 0, n, stuck = PAIRS;
	if (syscall4(SYS_pipe2, (long)done, 04000, 0, 0)) // O_NONBLOCK
		leave("pipe2", 1);
	for (int i = 0; i < PAIRS; i++) {
		int go[2];
		char c = 0;
		if (syscall4(SYS_pipe2, (long)go, 0, 0, 0))
			leave("pipe2", 1);
		sleeper[i] = syscall4(SYS_clone, 17, 0, 0, 0);
		if (!sleeper[i])
			for (;;)
				syscall4(SYS_read, go[0], (long)&c, 1, 0);
		waker[i] = syscall4(SYS_clone, 17, 0, 0, 0);
		if (sleeper[i] < 0 || waker[i] < 0)
			leave("clone", 1);
		if (waker[i])
			continue;
		u64 end = now_ms() + ms;
		unsigned r = i + 1;
		for (n = 0; now_ms() < end; n++) {
			r = r * 1103515245 + 12345;
			syscall4(SYS_write, go[1], (long)&c, 1, 0);
			for (volatile unsigned k = (r >> 8) % 3000; k; k--)
				;
			if (affinity(sleeper[i], 1ul << (r >> 16) % 4))
				leave("sched_setaffinity", 1);
		}
		syscall4(SYS_write, done[1], (long)&n, 8, 0);
		leave(0, 0);
	}
	// They end by themselves, and one whose call does not return never does.
	for (u64 end = now_ms() + ms + 3000; stuck && now_ms() < end;) {
		if (syscall4(SYS_read, done[0], (long)&n, 8, 0) == 8)
			calls += n, stuck--;
		else
			pause_us(10000);
	}
	for (int i = 0; i < PAIRS; i++) {
		syscall4(SYS_kill, sleeper[i], 9, 0, 0);
		syscall4(SYS_kill, waker[i], 9, 0, 0);
	}
	print("DOZE ");
	print_number(calls);
	print(" ");
	print_number(stuck);
	print("\n");
	leave(0, 0);
}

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
	if (argc == 5 && is(argv[1], "wake"))
		wake(number(argv[2], 10), number(argv[3], 16), is(argv[4], "spin"));
	if (argc == 3 && is(argv[1], "doze"))
		doze(number(argv[2], 10));
	leave("usage: sched pin MASK PROG ARGS | fifo PRIO PROG ARGS | flip PID M1 M2 | wake N MASK sleep|spin | doze MS", 2);
}
