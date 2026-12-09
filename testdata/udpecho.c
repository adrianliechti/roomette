// A UDP service that answers each datagram to its sender with the same
// bytes, from a socket that is bound and never connected, as the sockets of
// most services are (a name server's). It is not nc -u -l, which takes its
// first peer for its only one: that socket is connected from then on, and
// its port is no longer one that takes datagrams from anyone.
//
//	udpecho PORT	at all addresses: a socket of IPv6 that takes IPv4 too
//	udpecho PORT 4	at 127.0.0.1 alone
//	udpecho PORT 6	at ::1 alone
//	udpecho PORT 4|6|any first	connect to the first peer, as nc -u -l does
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -o udpecho-arm64.elf udpecho.c

typedef unsigned int u32;
typedef unsigned char u8;

#if defined(__aarch64__)
#define SYS_exit 93
#define SYS_socket 198
#define SYS_bind 200
#define SYS_connect 203
#define SYS_sendto 206
#define SYS_recvfrom 207
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d, x4 __asm__("x4") = e, x5 __asm__("x5") = f;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}
__asm__(".text\n.global _start\n_start:\nmov x0, sp\nbl start\n");
#else
#define SYS_exit 60
#define SYS_socket 41
#define SYS_bind 49
#define SYS_connect 42
#define SYS_sendto 44
#define SYS_recvfrom 45
static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long r10 __asm__("r10") = d, r8 __asm__("r8") = e, r9 __asm__("r9") = f;
	long r;
	__asm__ volatile("syscall" : "=a"(r) : "a"(n), "D"(a), "S"(b), "d"(c), "r"(r10), "r"(r8), "r"(r9) : "rcx", "r11", "memory");
	return r;
}
__asm__(".text\n.global _start\n_start:\nmov %rsp, %rdi\nand $-16, %rsp\ncall start\n");
#endif

#define AF_INET 2
#define AF_INET6 10
#define SOCK_DGRAM 2

// A sockaddr_in6, which is longer than a sockaddr_in: the family, then the
// port with its higher byte first, and for IPv4 the address after it.
static u8 at[28], from[28], buf[65536];

void start(long *sp) {
	char family = sp[0] > 2 ? *(const char *)sp[3] : 0;
	long port = 0, v4 = family == '4', first = sp[0] > 3, fd, n;

	if (sp[0] < 2)
		syscall6(SYS_exit, 2, 0, 0, 0, 0, 0);
	for (const char *a = (const char *)sp[2]; *a; a++)
		port = port * 10 + (*a - '0');
	at[0] = v4 ? AF_INET : AF_INET6;
	at[2] = (u8)(port >> 8);
	at[3] = (u8)port;
	if (v4) {
		at[4] = 127;
		at[7] = 1;
	} else if (family == '6') {
		at[23] = 1;
	}
	fd = syscall6(SYS_socket, v4 ? AF_INET : AF_INET6, SOCK_DGRAM, 0, 0, 0, 0);
	if (fd < 0 || syscall6(SYS_bind, fd, (long)at, v4 ? 16 : 28, 0, 0, 0) < 0)
		syscall6(SYS_exit, 1, 0, 0, 0, 0, 0);
	for (;;) {
		u32 len = sizeof(from);

		n = syscall6(SYS_recvfrom, fd, (long)buf, sizeof(buf), 0, (long)from, (long)&len);
		if (n < 0)
			continue;
		if (first) {
			if (syscall6(SYS_connect, fd, (long)from, len, 0, 0, 0) < 0)
				syscall6(SYS_exit, 1, 0, 0, 0, 0, 0);
			first = 0;
		}
		syscall6(SYS_sendto, fd, (long)buf, n, 0, (long)from, len);
	}
}
