// A seccomp filter for the system calls of one architecture: it lets the
// programs of that architecture make any, and kills a program of the other
// at its first. With it a program of the one runs a program of the other,
// which seccomp must see as such: its system calls have the other's numbers
// and the other's AUDIT_ARCH, and a filter that allows a number for one
// does not allow it for the other.
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -o seccomp-arm64.elf seccomp.c
//	... --target=x86_64-linux-gnu -o seccomp-amd64.elf seccomp.c
//
//	seccomp aarch64 PROG ARGS   runs PROG where only arm64 programs may make system calls
//	seccomp x86_64 PROG ARGS    runs PROG where only x86-64 programs may

typedef unsigned long u64;
typedef unsigned int u32;
typedef unsigned short u16;
typedef unsigned char u8;

#if defined(__aarch64__)
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_prctl 167
#define SYS_execve 221
#define SYS_seccomp 277
// prctl's PR_SET_NO_NEW_PRIVS wants its last three arguments 0: every call
// passes five.
static long syscall3(long n, long a, long b, long c) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = 0, x4 __asm__("x4") = 0;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4) : "memory");
	return x0;
}
__asm__(".text\n.global _start\n_start:\nmov x0, sp\nbl start\n");
#else
#define SYS_write 1
#define SYS_exit_group 231
#define SYS_prctl 157
#define SYS_execve 59
#define SYS_seccomp 317
static long syscall3(long n, long a, long b, long c) {
	register long r10 __asm__("r10") = 0, r8 __asm__("r8") = 0;
	long r;
	__asm__ volatile("syscall" : "=a"(r) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8) : "rcx", "r11", "memory");
	return r;
}
__asm__(".text\n.global _start\n_start:\nmov %rsp, %rdi\nand $-16, %rsp\ncall start\n");
#endif

#define PR_SET_NO_NEW_PRIVS 38
#define SECCOMP_SET_MODE_FILTER 1
#define AUDIT_ARCH_AARCH64 0xc00000b7
#define AUDIT_ARCH_X86_64 0xc000003e

struct sock_filter {
	u16 code;
	u8 jt, jf;
	u32 k;
};
struct sock_fprog {
	u16 len;
	struct sock_filter *filter;
};

static void print(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	syscall3(SYS_write, 1, (long)s, n);
}
static void leave(const char *why, int code) {
	if (why) {
		print("FAIL ");
		print(why);
		print("\n");
	}
	syscall3(SYS_exit_group, code, 0, 0);
}
static int is(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}

void start(u64 *sp) {
	long argc = sp[0];
	char **argv = (char **)(sp + 1), **envp = argv + argc + 1;
	u32 arch;

	if (argc < 3)
		leave("usage: seccomp aarch64|x86_64 PROG ARGS", 2);
	if (is(argv[1], "aarch64"))
		arch = AUDIT_ARCH_AARCH64;
	else if (is(argv[1], "x86_64"))
		arch = AUDIT_ARCH_X86_64;
	else
		leave("usage: seccomp aarch64|x86_64 PROG ARGS", 2);
	struct sock_filter filter[] = {
		{0x20, 0, 0, 4},          // A = seccomp_data.arch
		{0x15, 0, 1, arch},       // if A == arch
		{0x06, 0, 0, 0x7fff0000}, //	SECCOMP_RET_ALLOW
		{0x06, 0, 0, 0x80000000}, // else SECCOMP_RET_KILL_PROCESS
	};
	struct sock_fprog prog = {sizeof(filter) / sizeof(filter[0]), filter};
	if (syscall3(SYS_prctl, PR_SET_NO_NEW_PRIVS, 1, 0))
		leave("prctl", 1);
	if (syscall3(SYS_seccomp, SECCOMP_SET_MODE_FILTER, 0, (long)&prog))
		leave("seccomp", 1);
	syscall3(SYS_execve, (long)argv[2], (long)(argv + 2), (long)envp);
	leave("execve", 127);
}
