/*
 * kwbox: the guest's small helper, /usr/bin/kwbox in the boot layer. It is
 * freestanding (system calls, no C library), so building it takes only
 * clang and ld.lld:
 *
 *   kwbox growfs DEV DIR  grow the ext4 file system on DEV, mounted at DIR,
 *                         to the size of DEV (EXT4_IOC_RESIZE_FS, online).
 *                         It prints a line when it grew the file system
 *                         and nothing when that already fills DEV. /init
 *                         runs it on /data, whose disk may have been made
 *                         larger since the last boot.
 *   kwbox tty ...         wait until a signal ends it. Roomette's console
 *                         takes no input, so there is no terminal to serve,
 *                         but the init of an image made for unkernel
 *                         respawns `kwbox tty login` and `kwbox tty serve`
 *                         when they exit.
 *
 * and the guest's end of the streams to the host (AF_VSOCK, which the host
 * has as roomette/vsock), for the programs that know files and TCP only:
 *
 *   kwbox vsock open FD[,FD...]=PORT... -- PROGRAM [ARGUMENT...]
 *                         run PROGRAM with each FD a stream to the host's
 *                         PORT: `kwbox vsock open 0=7000 1,2=7001 -- sh -c
 *                         ...` reads from one stream and writes to another.
 *                         The program has the sockets themselves: nothing
 *                         copies between it and the host.
 *   kwbox vsock listen [-d] PORT -- PROGRAM [ARGUMENT...]
 *                         serve PORT: run PROGRAM for each stream that the
 *                         host opens, with the stream as its input and its
 *                         output, as inetd does.
 *   kwbox vsock forward [-d] PORT
 *                         serve PORT as the way to the guest's TCP services:
 *                         a stream begins with a line that is a TCP port in
 *                         decimal, and goes on as a connection to that port
 *                         of 127.0.0.1, with each direction's end passed on.
 *                         A port that nothing listens on ends the stream.
 *
 * With -d the command returns once the port is open, and the service runs
 * on in the background: what follows it in a script may tell the host.
 *
 * and the guest's loopback, shared with the host's (loopback.c):
 *
 *   kwbox loopback        what the guest sends to 127.0.0.1 or ::1 at a port
 *                         that nothing in the guest takes goes to the host's
 *                         loopback, and the host has the ports that the
 *                         guest's programs take on its own. The boot layer's
 *                         rc runs it when the host asks for it
 *                         (kw.loopback on the kernel's command line).
 */

typedef unsigned char u8;
typedef unsigned int u32;
typedef unsigned long u64;
typedef long i64;

enum {
	SYS_dup3 = 24,
	SYS_ioctl = 29,
	SYS_openat = 56,
	SYS_close = 57,
	SYS_read = 63,
	SYS_write = 64,
	SYS_pread64 = 67,
	SYS_ppoll = 73,
	SYS_exit_group = 94,
	SYS_rt_sigaction = 134,
	SYS_setsid = 157,
	SYS_socket = 198,
	SYS_bind = 200,
	SYS_listen = 201,
	SYS_accept = 202,
	SYS_connect = 203,
	SYS_shutdown = 210,
	SYS_clone = 220,
	SYS_execve = 221,
};

#define AT_FDCWD (-100)
#define O_RDONLY 0
#define O_DIRECTORY 040000 /* AArch64's value */
#define O_CLOEXEC 02000000
#define BLKGETSIZE64 0x80081272u       /* _IOR(0x12, 114, u64) */
#define EXT4_IOC_RESIZE_FS 0x40086610u /* _IOW('f', 16, u64) */

static i64 sys(i64 n, i64 a, i64 b, i64 c, i64 d)
{
	register i64 x8 __asm__("x8") = n;
	register i64 x0 __asm__("x0") = a;
	register i64 x1 __asm__("x1") = b;
	register i64 x2 __asm__("x2") = c;
	register i64 x3 __asm__("x3") = d;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3) : "memory");
	return x0;
}

static i64 pread4(i64 fd, void *buf, u64 n, u64 off)
{
	register i64 x8 __asm__("x8") = SYS_pread64;
	register i64 x0 __asm__("x0") = fd;
	register i64 x1 __asm__("x1") = (i64)buf;
	register i64 x2 __asm__("x2") = (i64)n;
	register i64 x3 __asm__("x3") = (i64)off;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3) : "memory");
	return x0;
}

/* Output: a line built in a buffer, written at once. */
struct line {
	char b[256];
	u32 n;
};

static void put(struct line *l, const char *s)
{
	while (*s && l->n < sizeof(l->b) - 1)
		l->b[l->n++] = *s++;
}

static void putu(struct line *l, u64 v)
{
	char d[20];
	int i = 0;
	do
		d[i++] = (char)('0' + v % 10);
	while ((v /= 10) && i < 20);
	while (i && l->n < sizeof(l->b) - 1)
		l->b[l->n++] = d[--i];
}

static void emit(int fd, struct line *l)
{
	l->b[l->n++] = '\n';
	sys(SYS_write, fd, (i64)l->b, l->n, 0);
}

/* fail prints "COMMAND: WHAT: the error" on stderr and gives 1. */
static const char *command = "growfs";

static int fail(const char *what, i64 err)
{
	static const struct {
		int n;
		const char *s;
	} names[] = {
		{1, "operation not permitted"}, {2, "no such file or directory"}, {5, "I/O error"},
		{13, "permission denied"}, {16, "device or resource busy"}, {20, "not a directory"},
		{22, "invalid argument"}, {25, "inappropriate ioctl for device"}, {28, "no space left on device"},
		{30, "read-only file system"}, {95, "operation not supported"}, {97, "no sockets to the host"},
		{98, "address in use"}, {104, "connection reset"}, {110, "timed out"}, {111, "connection refused"},
	};
	struct line l;
	l.n = 0;
	put(&l, command);
	put(&l, ": ");
	put(&l, what);
	put(&l, ": ");
	if (err > 0) {
		put(&l, "not an ext4 file system");
	} else {
		u32 i;
		for (i = 0; i < sizeof(names) / sizeof(names[0]) && names[i].n != -err; i++)
			;
		if (i < sizeof(names) / sizeof(names[0])) {
			put(&l, names[i].s);
		} else {
			put(&l, "error ");
			putu(&l, (u64)-err);
		}
	}
	emit(2, &l);
	return 1;
}

static u64 le32(const u8 *p)
{
	return p[0] | p[1] << 8 | p[2] << 16 | (u64)p[3] << 24;
}

/* The superblock, 1024 bytes into DEV, gives the block size and count;
 * BLKGETSIZE64 gives the size of DEV. */
static int growfs(const char *dev, const char *dir)
{
	u8 sb[1024];
	u64 bytes, blocks, size, want;
	i64 fd, r;

	fd = sys(SYS_openat, AT_FDCWD, (i64)dev, O_RDONLY | O_CLOEXEC, 0);
	if (fd < 0)
		return fail(dev, fd);
	r = sys(SYS_ioctl, fd, BLKGETSIZE64, (i64)&bytes, 0);
	if (r == 0)
		r = pread4(fd, sb, sizeof(sb), 1024);
	sys(SYS_close, fd, 0, 0, 0);
	if (r < 0)
		return fail(dev, r);
	if (r != sizeof(sb) || sb[56] != 0x53 || sb[57] != 0xef || le32(sb + 24) > 6)
		return fail(dev, 1);
	size = 1024ul << le32(sb + 24);
	blocks = le32(sb + 4);
	if (le32(sb + 96) & 0x80) /* INCOMPAT_64BIT: the count's upper half */
		blocks |= le32(sb + 0x150) << 32;
	want = bytes / size;
	if (want <= blocks)
		return 0;
	fd = sys(SYS_openat, AT_FDCWD, (i64)dir, O_RDONLY | O_DIRECTORY | O_CLOEXEC, 0);
	if (fd < 0)
		return fail(dir, fd);
	r = sys(SYS_ioctl, fd, EXT4_IOC_RESIZE_FS, (i64)&want, 0);
	sys(SYS_close, fd, 0, 0, 0);
	if (r < 0)
		return fail(dir, r);
	struct line l;
	l.n = 0;
	put(&l, "grew ");
	put(&l, dir);
	put(&l, " from ");
	putu(&l, blocks * size >> 20);
	put(&l, " MiB to ");
	putu(&l, want * size >> 20);
	put(&l, " MiB");
	emit(1, &l);
	return 0;
}

static int same(const char *a, const char *b)
{
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}

/*
 * The streams to the host. The host is context 2 and a guest is 3; a port
 * has 32 bits.
 */
#define AF_INET 2
#define AF_VSOCK 40
#define SOCK_STREAM 1
#define SOCK_CLOEXEC 02000000
#define SHUT_WR 1
#define SIGCHLD 17
#define VMADDR_CID_ANY 0xffffffffu
#define VMADDR_CID_HOST 2

struct sockaddr_vm {
	unsigned short family, reserved;
	u32 port, cid;
	u8 flags, zero[3];
};

struct sockaddr_in {
	unsigned short family, port;
	u8 addr[4], zero[8];
};

static char **environment;

static i64 sys5(i64 n, i64 a, i64 b, i64 c, i64 d, i64 e)
{
	register i64 x8 __asm__("x8") = n;
	register i64 x0 __asm__("x0") = a;
	register i64 x1 __asm__("x1") = b;
	register i64 x2 __asm__("x2") = c;
	register i64 x3 __asm__("x3") = d;
	register i64 x4 __asm__("x4") = e;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4) : "memory");
	return x0;
}

/* number reads a decimal number of at most 32 bits, all of s up to end. */
static int number(const char *s, char end, u32 *v)
{
	u64 n = 0;

	if (*s < '0' || *s > '9')
		return 0;
	for (; *s >= '0' && *s <= '9'; s++)
		if ((n = n * 10 + (u64)(*s - '0')) > 0xffffffffu)
			return 0;
	*v = (u32)n;
	return *s == end;
}

static i64 child(void)
{
	return sys5(SYS_clone, SIGCHLD, 0, 0, 0, 0);
}

/*
 * reap has the children that end leave nothing to wait for, or not: a
 * program that kwbox runs waits for its own.
 */
static void reap(int on)
{
	struct {
		u64 handler, flags, restorer, mask;
	} act = {on ? 1 /* SIG_IGN */ : 0 /* SIG_DFL */, 0, 0, 0};

	sys(SYS_rt_sigaction, SIGCHLD, (i64)&act, 0, 8);
}

/* run is execvp: PROGRAM as it is if it names a directory, else from PATH. */
static i64 run(char **argv)
{
	const char *path = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", *p;
	char name[512];
	i64 r = -2, e;
	u32 n, i;

	for (p = argv[0]; *p && *p != '/'; p++)
		;
	if (*p)
		return sys(SYS_execve, (i64)argv[0], (i64)argv, (i64)environment, 0);
	for (i = 0; environment[i]; i++) {
		const char *v = environment[i];
		if (v[0] == 'P' && v[1] == 'A' && v[2] == 'T' && v[3] == 'H' && v[4] == '=')
			path = v + 5;
	}
	while (*path) {
		for (n = 0; *path && *path != ':' && n < sizeof(name) - 2; path++)
			name[n++] = *path;
		while (*path && *path != ':')
			path++;
		if (*path)
			path++;
		if (!n)
			name[n++] = '.';
		name[n++] = '/';
		for (p = argv[0]; *p && n < sizeof(name) - 1; p++)
			name[n++] = *p;
		name[n] = 0;
		if (*p)
			continue;
		e = sys(SYS_execve, (i64)name, (i64)argv, (i64)environment, 0);
		if (e != -2 && e != -20) /* found, and not to be run */
			r = e;
	}
	return r;
}

static i64 vsock_connect(u32 port)
{
	struct sockaddr_vm to = {AF_VSOCK, 0, port, VMADDR_CID_HOST, 0, {0}};
	i64 fd = sys(SYS_socket, AF_VSOCK, SOCK_STREAM, 0, 0), r;

	if (fd < 0)
		return fd;
	r = sys(SYS_connect, fd, (i64)&to, sizeof(to), 0);
	if (r < 0) {
		sys(SYS_close, fd, 0, 0, 0);
		return r;
	}
	return fd;
}

/* vsock open FD[,FD...]=PORT... -- PROGRAM [ARGUMENT...] */
static int vsock_open(char **argv)
{
	i64 fd, r;

	for (; *argv && !same(*argv, "--"); argv++) {
		const char *s = *argv, *eq;
		u32 port, to;

		for (eq = s; *eq && *eq != '='; eq++)
			;
		if (!*eq || !number(eq + 1, 0, &port))
			return fail(s, -22);
		fd = vsock_connect(port);
		if (fd < 0)
			return fail(s, fd);
		/* Above what the command names, so that no later FD is its copy. */
		r = sys(SYS_dup3, fd, 1000, 0, 0);
		sys(SYS_close, fd, 0, 0, 0);
		if (r < 0)
			return fail(s, r);
		while (s < eq) {
			const char *e = s;
			while (e < eq && *e != ',')
				e++;
			if (!number(s, *e, &to) || to >= 1000)
				return fail(*argv, -22);
			if ((r = sys(SYS_dup3, 1000, to, 0, 0)) < 0)
				return fail(*argv, r);
			s = e < eq ? e + 1 : e;
		}
		sys(SYS_close, 1000, 0, 0, 0);
	}
	if (!*argv || !argv[1])
		return fail("no program after --", -22);
	return fail(argv[1], run(argv + 1));
}

/* A port of the guest, open for the host. */
static i64 vsock_listen(u32 port)
{
	struct sockaddr_vm at = {AF_VSOCK, 0, port, VMADDR_CID_ANY, 0, {0}};
	i64 fd = sys(SYS_socket, AF_VSOCK, SOCK_STREAM | SOCK_CLOEXEC, 0, 0), r;

	if (fd < 0)
		return fd;
	r = sys(SYS_bind, fd, (i64)&at, sizeof(at), 0);
	if (r == 0)
		r = sys(SYS_listen, fd, 128, 0, 0);
	return r < 0 ? r : fd;
}

/* copy passes what one end sends on to the other, and then its end. */
static void copy(i64 from, i64 to)
{
	static char buf[65536];
	i64 n, w, done;

	while ((n = sys(SYS_read, from, (i64)buf, sizeof(buf), 0)) > 0)
		for (done = 0; done < n; done += w)
			if ((w = sys(SYS_write, to, (i64)(buf + done), n - done, 0)) <= 0)
				return;
	sys(SYS_shutdown, to, SHUT_WR, 0, 0);
}

/* A stream that the host opened to a TCP port of the guest's loopback. */
static void forward(i64 stream)
{
	struct sockaddr_in to = {AF_INET, 0, {127, 0, 0, 1}, {0}};
	char line[8];
	u32 n = 0, port;
	i64 tcp;

	/* The line is short, and the bytes after it are the service's. */
	do {
		if (n == sizeof(line) || sys(SYS_read, stream, (i64)(line + n), 1, 0) != 1)
			return;
	} while (line[n++] != '\n');
	if (!number(line, '\n', &port) || !port || port > 65535)
		return;
	to.port = (unsigned short)(port >> 8 | port << 8);
	tcp = sys(SYS_socket, AF_INET, SOCK_STREAM, 0, 0);
	if (tcp < 0 || sys(SYS_connect, tcp, (i64)&to, sizeof(to), 0) < 0)
		return;
	/* A process for each direction: neither waits for the other. */
	if (child() == 0) {
		copy(tcp, stream);
		return;
	}
	copy(stream, tcp);
}

/* vsock listen [-d] PORT -- PROGRAM..., and vsock forward [-d] PORT */
static int vsock_serve(char **argv, int tcp)
{
	int detach = 0;
	u32 port;
	i64 ln, fd, pid;

	if (*argv && same(*argv, "-d"))
		detach = 1, argv++;
	if (!*argv || !number(*argv, 0, &port))
		return fail("no port", -22);
	argv++;
	if (tcp ? *argv != 0 : !*argv || !same(*argv, "--") || !argv[1])
		return fail(tcp ? "too many arguments" : "no program after --", -22);
	ln = vsock_listen(port);
	if (ln < 0)
		return fail(argv[-1], ln);
	if (detach) {
		if ((pid = child()) < 0)
			return fail("fork", pid);
		if (pid)
			return 0;
		sys(SYS_setsid, 0, 0, 0, 0);
	}
	reap(1);
	for (;;) {
		fd = sys(SYS_accept, ln, 0, 0, 0);
		if (fd < 0) {
			if (fd == -4 || fd == -103) /* interrupted, or gone again */
				continue;
			return fail("accept", fd);
		}
		if (child() == 0) {
			sys(SYS_close, ln, 0, 0, 0);
			if (tcp) {
				forward(fd);
				return 0;
			}
			reap(0);
			sys(SYS_dup3, fd, 0, 0, 0);
			sys(SYS_dup3, fd, 1, 0, 0);
			if (fd > 1)
				sys(SYS_close, fd, 0, 0, 0);
			return fail(argv[1], run(argv + 1));
		}
		sys(SYS_close, fd, 0, 0, 0);
	}
}

#include "loopback.c"

static int vsock(int argc, char **argv)
{
	command = "vsock";
	if (argc >= 1 && same(argv[0], "open"))
		return vsock_open(argv + 1);
	if (argc >= 1 && same(argv[0], "listen"))
		return vsock_serve(argv + 1, 0);
	if (argc >= 1 && same(argv[0], "forward"))
		return vsock_serve(argv + 1, 1);
	return -1;
}

static int kwbox(int argc, char **argv)
{
	static const char *const usage[] = {
		"usage: kwbox growfs DEV DIR",
		"       kwbox vsock open FD[,FD...]=PORT... -- PROGRAM [ARGUMENT...]",
		"       kwbox vsock listen [-d] PORT -- PROGRAM [ARGUMENT...]",
		"       kwbox vsock forward [-d] PORT",
		"       kwbox loopback",
	};
	u32 i;
	int r;

	environment = argv + argc + 1;
	if (argc == 4 && same(argv[1], "growfs"))
		return growfs(argv[2], argv[3]);
	if (argc >= 2 && same(argv[1], "tty"))
		for (;;)
			sys(SYS_ppoll, 0, 0, 0, 0);
	if (argc >= 2 && same(argv[1], "vsock") && (r = vsock(argc - 2, argv + 2)) >= 0)
		return r;
	if (argc == 2 && same(argv[1], "loopback"))
		return loopback();
	for (i = 0; i < sizeof(usage) / sizeof(usage[0]); i++) {
		struct line l;
		l.n = 0;
		put(&l, usage[i]);
		emit(2, &l);
	}
	return 2;
}

/* The entry point: argc and then argv at the stack pointer. */
__attribute__((used)) static void start(u64 *sp)
{
	sys(SYS_exit_group, kwbox((int)sp[0], (char **)(sp + 1)), 0, 0, 0);
	__builtin_unreachable();
}

__asm__(".text\n"
	".global _start\n"
	"_start:\n"
	"	mov x0, sp\n"
	"	b start\n");
