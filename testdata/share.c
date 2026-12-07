// What a share does beyond reading and writing (TestGuestShareCalls), run
// in the share as the current directory: extended attributes, a program's
// capabilities among them; allocation and holes; copies of ranges, which
// the host makes; syncfs; files without a name (O_TMPFILE) that get one
// later; when a file was made; and what a program without privileges takes
// from a file that it writes, truncates or is given: set-user-ID,
// set-group-ID and capabilities. It prints "share ok", or what went wrong,
// and "birth" with what statx says of the host's "big".
//
// It needs no C library:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -mno-outline-atomics -o share-arm64.elf share.c

typedef unsigned long u64;
typedef unsigned int u32;

#define SYS_setxattr 5
#define SYS_lsetxattr 6
#define SYS_fsetxattr 7
#define SYS_getxattr 8
#define SYS_fgetxattr 10
#define SYS_flistxattr 13
#define SYS_fremovexattr 16
#define SYS_mkdirat 34
#define SYS_symlinkat 36
#define SYS_linkat 37
#define SYS_ftruncate 46
#define SYS_fallocate 47
#define SYS_fchmod 52
#define SYS_fchown 55
#define SYS_openat 56
#define SYS_close 57
#define SYS_lseek 62
#define SYS_write 64
#define SYS_pread64 67
#define SYS_pwrite64 68
#define SYS_fstat 80
#define SYS_exit_group 94
#define SYS_setresuid 147
#define SYS_setresgid 149
#define SYS_setgroups 159
#define SYS_syncfs 267
#define SYS_copy_file_range 285
#define SYS_statx 291

#define AT_FDCWD -100
#define O_RDONLY 0
#define O_WRONLY 1
#define O_RDWR 2
#define O_CREAT 0100
#define O_EXCL 0200
#define O_TRUNC 01000
#define O_TMPFILE 020040000
#define AT_SYMLINK_FOLLOW 0x400
#define AT_EMPTY_PATH 0x1000
#define STATX_BASIC_STATS 0x7ff
#define STATX_BTIME 0x800
#define XATTR_CREATE 1
#define XATTR_REPLACE 2
#define FALLOC_FL_KEEP_SIZE 1
#define FALLOC_FL_PUNCH_HOLE 2
#define SEEK_DATA 3
#define SEEK_HOLE 4

#define EPERM 1
#define ENOENT 2
#define ENXIO 6
#define EEXIST 17
#define ERANGE 34
#define ENODATA 61

static long syscall6(long n, long a, long b, long c, long d, long e, long f) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d, x4 __asm__("x4") = e, x5 __asm__("x5") = f;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}
__asm__(".text\n.global _start\n_start:\nbl start\n");

#define call(n, a, b, c, d, e, f) syscall6(n, (long)(a), (long)(b), (long)(c), (long)(d), (long)(e), (long)(f))

struct stat {
	u64 dev, ino;
	u32 mode, nlink, uid, gid;
	u64 rdev, pad1;
	long size;
	int blksize, pad2;
	long blocks;
	long times[6];
	u32 unused[2];
};

static long length(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	return n;
}
static void print(const char *s) { call(SYS_write, 1, s, length(s), 0, 0, 0); }
static void number(long v) {
	char b[24];
	int i = 23;
	unsigned long u = v < 0 ? -v : v;
	b[i] = 0;
	do
		b[--i] = '0' + u % 10;
	while (u /= 10);
	if (v < 0)
		b[--i] = '-';
	print(b + i);
}
__attribute__((noreturn)) static void fail(const char *what, long got, long want) {
	print("FAIL ");
	print(what);
	print(": ");
	number(got);
	print(", not ");
	number(want);
	print("\n");
	call(SYS_exit_group, 1, 0, 0, 0, 0, 0);
	__builtin_unreachable();
}
static void expect(const char *what, long got, long want) {
	if (got != want)
		fail(what, got, want);
}
static int same(const char *a, const char *b, long n) {
	for (long i = 0; i < n; i++)
		if (a[i] != b[i])
			return 0;
	return 1;
}
// listed says whether a list of names, as listxattr gives it, has name.
static int listed(const char *list, long n, const char *name) {
	for (long i = 0; i < n; i += length(list + i) + 1)
		if (length(list + i) == length(name) && same(list + i, name, length(name)))
			return 1;
	return 0;
}

static int open(const char *name, int flags, int mode) {
	long fd = call(SYS_openat, AT_FDCWD, name, flags, mode, 0, 0);
	if (fd < 0)
		fail(name, fd, 0);
	return fd;
}
static struct stat stat(int fd) {
	struct stat st;
	expect("fstat", call(SYS_fstat, fd, &st, 0, 0, 0, 0), 0);
	return st;
}

// A capability as setcap(8) gives it: revision 2, effective, CAP_NET_RAW.
static const u32 caps[5] = {0x02000001, 1 << 13, 0, 0, 0};

static char buf[1 << 16];

static void xattrs(void) {
	int fd = open("x", O_RDWR | O_CREAT | O_TRUNC, 0644);
	expect("set", call(SYS_fsetxattr, fd, "user.test", "hello", 5, 0, 0), 0);
	expect("size", call(SYS_fgetxattr, fd, "user.test", 0, 0, 0, 0), 5);
	expect("get", call(SYS_fgetxattr, fd, "user.test", buf, sizeof buf, 0, 0), 5);
	expect("value", same(buf, "hello", 5), 1);
	expect("short", call(SYS_fgetxattr, fd, "user.test", buf, 2, 0, 0), -ERANGE);
	expect("create", call(SYS_fsetxattr, fd, "user.test", "x", 1, XATTR_CREATE, 0), -EEXIST);
	expect("replace", call(SYS_fsetxattr, fd, "user.none", "x", 1, XATTR_REPLACE, 0), -ENODATA);
	expect("replaced", call(SYS_fsetxattr, fd, "user.test", "again", 5, XATTR_REPLACE, 0), 0);
	expect("none", call(SYS_fgetxattr, fd, "user.none", buf, sizeof buf, 0, 0), -ENODATA);
	// What the host keeps the guest's other namespaces under is not the
	// guest's to set.
	expect("reserved", call(SYS_fsetxattr, fd, "user.roomette.security.capability", caps, sizeof caps, 0, 0), -EPERM);
	expect("setcap", call(SYS_fsetxattr, fd, "security.capability", caps, sizeof caps, 0, 0), 0);
	expect("getcap", call(SYS_fgetxattr, fd, "security.capability", buf, sizeof buf, 0, 0), sizeof caps);
	expect("caps", same(buf, (const char *)caps, sizeof caps), 1);
	expect("trusted", call(SYS_fsetxattr, fd, "trusted.t", "1", 1, 0, 0), 0);
	long n = call(SYS_flistxattr, fd, buf, sizeof buf, 0, 0, 0);
	expect("listed", n > 0 && listed(buf, n, "user.test") && listed(buf, n, "security.capability") &&
				 listed(buf, n, "trusted.t") && !listed(buf, n, "user.roomette.security.capability"),
	       1);
	expect("list size", call(SYS_flistxattr, fd, 0, 0, 0, 0, 0), n);
	expect("remove", call(SYS_fremovexattr, fd, "user.test", 0, 0, 0, 0), 0);
	expect("removed", call(SYS_fgetxattr, fd, "user.test", buf, sizeof buf, 0, 0), -ENODATA);
	expect("remove again", call(SYS_fremovexattr, fd, "user.test", 0, 0, 0, 0), -ENODATA);
	call(SYS_close, fd, 0, 0, 0, 0, 0);

	expect("mkdir", call(SYS_mkdirat, AT_FDCWD, "xd", 0755, 0, 0, 0), 0);
	expect("dir", call(SYS_setxattr, "xd", "user.dir", "1", 1, 0, 0), 0);
	expect("dir get", call(SYS_getxattr, "xd", "user.dir", buf, sizeof buf, 0, 0), 1);
	// A link has none of the user namespace, as on a disk.
	expect("symlink", call(SYS_symlinkat, "x", AT_FDCWD, "xl", 0, 0, 0), 0);
	expect("link", call(SYS_lsetxattr, "xl", "user.link", "1", 1, 0, 0), -EPERM);
}

static void allocate(void) {
	int fd = open("a", O_RDWR | O_CREAT | O_TRUNC, 0644);
	expect("fallocate", call(SYS_fallocate, fd, 0, 0, 1 << 20, 0, 0), 0);
	struct stat st = stat(fd);
	expect("allocated", st.size, 1 << 20);
	expect("blocks", st.blocks >= (1 << 20) / 512, 1);
	expect("keep size", call(SYS_fallocate, fd, FALLOC_FL_KEEP_SIZE, 1 << 20, 1 << 20, 0, 0), 0);
	expect("kept", stat(fd).size, 1 << 20);
	for (int i = 0; i < 8192; i++)
		buf[i] = 'z';
	expect("pwrite", call(SYS_pwrite64, fd, buf, 8192, 0, 0, 0), 8192);
	expect("punch", call(SYS_fallocate, fd, FALLOC_FL_PUNCH_HOLE | FALLOC_FL_KEEP_SIZE, 0, 4096, 0, 0), 0);
	expect("pread", call(SYS_pread64, fd, buf, 8192, 0, 0, 0), 8192);
	expect("punched", buf[0] == 0 && buf[4095] == 0 && buf[4096] == 'z' && buf[8191] == 'z', 1);
	call(SYS_close, fd, 0, 0, 0, 0, 0);

	fd = open("h", O_RDWR | O_CREAT | O_TRUNC, 0644);
	expect("data 1", call(SYS_pwrite64, fd, buf, 4096, 0, 0, 0), 4096);
	expect("data 2", call(SYS_pwrite64, fd, buf, 4096, 1 << 20, 0, 0), 4096);
	expect("hole", call(SYS_lseek, fd, 0, SEEK_HOLE, 0, 0, 0), 4096);
	expect("data", call(SYS_lseek, fd, 4096, SEEK_DATA, 0, 0, 0), 1 << 20);
	expect("past", call(SYS_lseek, fd, (1 << 20) + 4096, SEEK_DATA, 0, 0, 0), -ENXIO);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
}

// copy copies the host's "big" to "copy", and says how much it copied.
static void copy(void) {
	int in = open("big", O_RDONLY, 0), out = open("copy", O_WRONLY | O_CREAT | O_TRUNC, 0644);
	long total = 0, calls = 0;
	for (;;) {
		long n = call(SYS_copy_file_range, in, 0, out, 0, 1L << 30, 0);
		if (n < 0)
			fail("copy_file_range", n, 0);
		if (n == 0)
			break;
		total += n;
		calls++;
	}
	expect("copied", total, stat(in).size);
	expect("syncfs", call(SYS_syncfs, out, 0, 0, 0, 0, 0), 0);
	print("copied ");
	number(total);
	print(" bytes in ");
	number(calls);
	print(" calls\n");
	call(SYS_close, in, 0, 0, 0, 0, 0);
	call(SYS_close, out, 0, 0, 0, 0, 0);
}

// births prints whether statx says when the host's "big" was made, and when:
// as the host says (TestGuestShareCalls).
static void births(void) {
	// struct statx, as words: the mask first, the birth's seconds at
	// byte 80.
	u64 sx[32];
	expect("statx", call(SYS_statx, AT_FDCWD, "big", 0, STATX_BASIC_STATS | STATX_BTIME, sx, 0), 0);
	print("birth ");
	number((sx[0] & STATX_BTIME) != 0);
	print(" ");
	number(sx[10]);
	print("\n");
	expect("basic", (sx[0] & STATX_BASIC_STATS) == STATX_BASIC_STATS, 1);
}

// procfd is the name of an open file in /proc.
static const char *procfd(int fd) {
	static char name[32] = "/proc/self/fd/";
	int at = 14;
	char digits[12];
	int n = 0;
	do
		digits[n++] = '0' + fd % 10;
	while (fd /= 10);
	while (n)
		name[at++] = digits[--n];
	name[at] = 0;
	return name;
}

static void tmpfiles(void) {
	int fd = open(".", O_TMPFILE | O_RDWR, 0640);
	expect("write", call(SYS_pwrite64, fd, "unnamed", 7, 0, 0, 0), 7);
	expect("nameless", stat(fd).nlink, 0);
	expect("named", call(SYS_linkat, fd, "", AT_FDCWD, "tmp-named", AT_EMPTY_PATH, 0), 0);
	expect("named again", call(SYS_linkat, fd, "", AT_FDCWD, "tmp-named", AT_EMPTY_PATH, 0), -EEXIST);
	int named = open("tmp-named", O_RDONLY, 0);
	expect("the same", stat(named).ino, stat(fd).ino);
	expect("one link", stat(fd).nlink, 1);
	expect("read", call(SYS_pread64, named, buf, sizeof buf, 0, 0, 0), 7);
	expect("what was written", same(buf, "unnamed", 7), 1);
	expect("mode", stat(named).mode & 07777, 0640);
	call(SYS_close, named, 0, 0, 0, 0, 0);
	call(SYS_close, fd, 0, 0, 0, 0, 0);

	// Made in one directory and named in another through /proc, as a
	// program without privileges names one.
	expect("mkdir", call(SYS_mkdirat, AT_FDCWD, "tmpd", 0755, 0, 0, 0), 0);
	fd = open("tmpd", O_TMPFILE | O_WRONLY, 0600);
	expect("write", call(SYS_pwrite64, fd, "proc", 4, 0, 0, 0), 4);
	expect("by /proc", call(SYS_linkat, AT_FDCWD, procfd(fd), AT_FDCWD, "xd/tmp-proc", AT_SYMLINK_FOLLOW, 0), 0);
	call(SYS_close, fd, 0, 0, 0, 0, 0);

	// One that is never to have a name.
	fd = open(".", O_TMPFILE | O_RDWR | O_EXCL, 0600);
	expect("exclusive", call(SYS_linkat, fd, "", AT_FDCWD, "tmp-excl", AT_EMPTY_PATH, 0), -ENOENT);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
}

// privileged makes a file of user 1000 that has set-user-ID and
// set-group-ID, or capabilities.
static void privileged(const char *name, int capable) {
	int fd = open(name, O_RDWR | O_CREAT | O_TRUNC, 0777);
	expect("pwrite", call(SYS_pwrite64, fd, "#!", 2, 0, 0, 0), 2);
	expect("fchown", call(SYS_fchown, fd, 1000, 1000, 0, 0, 0), 0);
	if (capable)
		expect("setcap", call(SYS_fsetxattr, fd, "security.capability", caps, sizeof caps, 0, 0), 0);
	else
		expect("fchmod", call(SYS_fchmod, fd, 06755, 0, 0, 0, 0), 0);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
}

static void kill(void) {
	// Given away, a file keeps neither.
	int fd = open("g", O_RDWR | O_CREAT | O_TRUNC, 0755);
	expect("fchmod", call(SYS_fchmod, fd, 06755, 0, 0, 0, 0), 0);
	expect("fchown", call(SYS_fchown, fd, 1000, 1000, 0, 0, 0), 0);
	expect("given", stat(fd).mode & 07777, 0755);
	// Root's write keeps them.
	expect("fchmod", call(SYS_fchmod, fd, 06755, 0, 0, 0, 0), 0);
	expect("root's write", call(SYS_pwrite64, fd, "x", 1, 0, 0, 0), 1);
	expect("root wrote", stat(fd).mode & 07777, 06755);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
	privileged("s", 0);
	privileged("t", 0);
	privileged("o", 0);
	privileged("c", 1);

	expect("setgroups", call(SYS_setgroups, 0, 0, 0, 0, 0, 0), 0);
	expect("setresgid", call(SYS_setresgid, 1000, 1000, 1000, 0, 0, 0), 0);
	expect("setresuid", call(SYS_setresuid, 1000, 1000, 1000, 0, 0, 0), 0);
	fd = open("s", O_WRONLY, 0);
	expect("write", call(SYS_pwrite64, fd, "x", 1, 0, 0, 0), 1);
	expect("written", stat(fd).mode & 07777, 0755);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
	fd = open("t", O_WRONLY, 0);
	expect("ftruncate", call(SYS_ftruncate, fd, 0, 0, 0, 0, 0), 0);
	expect("truncated", stat(fd).mode & 07777, 0755);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
	fd = open("o", O_WRONLY | O_TRUNC, 0);
	expect("opened", stat(fd).mode & 07777, 0755);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
	fd = open("c", O_WRONLY, 0);
	expect("capable", call(SYS_fgetxattr, fd, "security.capability", buf, sizeof buf, 0, 0), sizeof caps);
	expect("write", call(SYS_pwrite64, fd, "x", 1, 0, 0, 0), 1);
	expect("incapable", call(SYS_fgetxattr, fd, "security.capability", buf, sizeof buf, 0, 0), -ENODATA);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
	// Only a privileged program sees trusted. attributes.
	fd = open("x", O_RDONLY, 0);
	long n = call(SYS_flistxattr, fd, buf, sizeof buf, 0, 0, 0);
	expect("listed", n > 0 && listed(buf, n, "security.capability") && !listed(buf, n, "trusted.t"), 1);
	call(SYS_close, fd, 0, 0, 0, 0, 0);
}

void start(void) {
	xattrs();
	allocate();
	copy();
	births();
	tmpfiles();
	kill();
	print("share ok\n");
	call(SYS_exit_group, 0, 0, 0, 0, 0, 0);
}
