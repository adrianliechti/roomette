// Kernel memory that user space maps: a BPF array with BPF_F_MMAPABLE, the
// ring of an AF_PACKET socket and a BPF ring buffer, and /dev/mem, which
// maps physical memory.
//
// With a flat vmalloc (CONFIG_VMALLOC_FLAT) an mmapable BPF array was a
// kmalloc(): its pages had no reference count, the mapping's fault took one,
// and munmap() dropped it and freed the pages under the map. A packet ring
// that fell back to vzalloc() was a kmalloc() too, which vm_insert_page()
// refuses. A ring buffer warned in vmap(). /dev/mem mapped any address, and
// one past the guest's memory trapped the machine when the kernel read it.
//
// It needs no C library, and is for arm64:
//
//	clang -O2 -ffreestanding -fno-builtin -fno-stack-protector -nostdlib -static -fuse-ld=lld \
//	    --target=aarch64-linux-gnu -o usermap-arm64.elf usermap.c
//
//	usermap bpf       mmapable arrays, mapped, written, unmapped and closed
//	usermap packet    a packet ring whose blocks the free lists do not have
//	usermap ringbuf   a BPF ring buffer: not supported, and no warning
//	usermap devmem    /dev/mem maps the guest's memory and nothing else
//
// Each prints "<what> OK" or "FAIL ..." and exits 0 or 1.

typedef unsigned long u64;
typedef unsigned int u32;
typedef unsigned short u16;
typedef unsigned char u8;

#define SYS_mknodat 33
#define SYS_openat 56
#define SYS_close 57
#define SYS_lseek 62
#define SYS_read 63
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_socket 198
#define SYS_setsockopt 208
#define SYS_munmap 215
#define SYS_mmap 222
#define SYS_mlock 228
#define SYS_bpf 280

static long sys6(long n, long a, long b, long c, long d, long e, long f) {
	register long x8 __asm__("x8") = n, x0 __asm__("x0") = a, x1 __asm__("x1") = b, x2 __asm__("x2") = c,
		      x3 __asm__("x3") = d, x4 __asm__("x4") = e, x5 __asm__("x5") = f;
	__asm__ volatile("svc 0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}
#define sys3(n, a, b, c) sys6(n, (long)(a), (long)(b), (long)(c), 0, 0, 0)
__asm__(".text\n.global _start\n_start:\nmov x0, sp\nbl start\n");

#define PROT_READ 1
#define PROT_WRITE 2
#define MAP_SHARED 1
#define MAP_PRIVATE 2
#define MAP_ANONYMOUS 0x20
#define MAP_POPULATE 0x8000
#define O_RDONLY 0
#define O_WRONLY 1
#define O_RDWR 2
#define O_SYNC 04010000
#define AT_FDCWD -100
#define S_IFCHR 0020000
#define PAGE 4096UL

static int failed;

static long len(const char *s) {
	long n = 0;
	while (s[n])
		n++;
	return n;
}
static void print(const char *s) { sys3(SYS_write, 1, s, len(s)); }
static void printn(u64 v) {
	char b[24];
	int i = sizeof(b);
	b[--i] = 0;
	do
		b[--i] = '0' + v % 10;
	while (v /= 10);
	print(b + i);
}
static void fail(const char *what, long v) {
	print("FAIL ");
	print(what);
	print(" ");
	if (v < 0) {
		print("-");
		v = -v;
	}
	printn(v);
	print("\n");
	failed = 1;
}
static void leave(void) { sys3(SYS_exit_group, failed, 0, 0); }
static int is(const char *a, const char *b) {
	while (*a && *a == *b)
		a++, b++;
	return *a == *b;
}
static int mapped(long p) { return p >= 0 || p < -4095; }
static void *map(long length, int prot, int flags, int fd, long off) {
	return (void *)sys6(SYS_mmap, 0, length, prot, flags, fd, off);
}

// --- BPF ---------------------------------------------------------------

#define BPF_MAP_CREATE 0
#define BPF_MAP_LOOKUP_ELEM 1
#define BPF_MAP_UPDATE_ELEM 2
#define BPF_MAP_TYPE_ARRAY 2
#define BPF_MAP_TYPE_RINGBUF 27
#define BPF_F_MMAPABLE (1U << 10)

static long map_create(u32 type, u32 key, u32 value, u32 entries, u32 flags) {
	u32 attr[12] = {type, key, value, entries, flags};
	return sys3(SYS_bpf, BPF_MAP_CREATE, attr, sizeof(attr));
}
static long map_elem(int cmd, int fd, u32 key, u64 *value) {
	u64 attr[4] = {(u32)fd, (u64)&key, (u64)value, 0};
	return sys3(SYS_bpf, cmd, attr, sizeof(attr));
}

// One round: an array of n entries of 8 bytes is mapped twice and written
// through the mapping and the system call, each read through the other. It
// is unmapped, and anonymous memory takes pages the moment after: the map's
// pages, had the munmap() freed them. The map is written once more and read
// back, and the anonymous memory must still hold its own pattern.
static void bpf_round(u32 n, u64 round) {
	long fd = map_create(BPF_MAP_TYPE_ARRAY, 4, 8, n, BPF_F_MMAPABLE);
	if (fd < 0)
		return fail("map_create", fd);
	long size = n * 8, pages = size / PAGE;
	u64 *p = map(size, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
	u64 *q = map(size, PROT_READ, MAP_SHARED, fd, 0);
	if (!mapped((long)p) || !mapped((long)q))
		return fail("mmap", mapped((long)p) ? (long)q : (long)p);
	for (u32 i = 0; i < n; i++)
		p[i] = round << 32 | i;
	for (long pg = 0; pg < pages; pg++) {
		u32 k = pg * 512 + round % 512;
		u64 v = 0;
		long r = map_elem(BPF_MAP_LOOKUP_ELEM, fd, k, &v);
		if (r || v != (round << 32 | k))
			return fail("lookup after a store to the mapping", r ? r : (long)k);
		v = ~v;
		if ((r = map_elem(BPF_MAP_UPDATE_ELEM, fd, k, &v)) || q[k] != v)
			return fail("mapping after an update", r ? r : (long)k);
	}
	sys3(SYS_munmap, q, size, 0);
	sys3(SYS_munmap, p, size, 0);

	long asize = 2 * size;
	u64 *a = map(asize, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_POPULATE, -1, 0);
	if (!mapped((long)a))
		return fail("anonymous mmap", (long)a);
	for (long i = 0; i < asize / 8; i++)
		a[i] = 0x5a5a000000000000UL | i;
	for (long pg = 0; pg < pages; pg++) {
		for (u32 k = pg * 512; k < pg * 512 + 512; k += 37) {
			u64 v = 0xdead000000000000UL | k, w = 0;
			long r = map_elem(BPF_MAP_UPDATE_ELEM, fd, k, &v);
			if (!r)
				r = map_elem(BPF_MAP_LOOKUP_ELEM, fd, k, &w);
			if (r || w != v)
				return fail("update after munmap", r ? r : (long)k);
		}
	}
	for (long i = 0; i < asize / 8; i++)
		if (a[i] != (0x5a5a000000000000UL | i))
			return fail("anonymous memory written by the map at word", i);
	sys3(SYS_munmap, a, asize, 0);
	sys3(SYS_close, fd, 0, 0);
}

static void bpf(void) {
	// 4 KiB of values and a page of the array: 8 KiB, a slab object of a
	// kmalloc; 12 KiB, a large kmalloc; 68 KiB and 516 KiB, blocks that a
	// range may have been emptied for.
	static const u32 sizes[] = {512, 1024, 8192, 65536};
	for (u64 round = 0; round < 120 && !failed; round++)
		bpf_round(sizes[round % 4], round);
	if (!failed)
		print("bpf OK\n");
}

static void ringbuf(void) {
	long fd = map_create(BPF_MAP_TYPE_RINGBUF, 0, 0, 64 * 1024, 0);
	if (fd >= 0) {
		// A kernel that can alias pages: the ring must work.
		u8 *p = map(PAGE, PROT_READ | PROT_WRITE, MAP_SHARED, fd, 0);
		if (!mapped((long)p))
			return fail("ring buffer mmap", (long)p);
		print("ringbuf created\n");
	} else if (fd != -95)
		return fail("ring buffer: not EOPNOTSUPP but", fd);
	print("ringbuf OK\n");
}

// --- AF_PACKET ------------------------------------------------------------

#define AF_PACKET 17
#define SOCK_RAW 3
#define SOL_PACKET 263
#define PACKET_RX_RING 5

// A ring of more blocks of 4 MiB than the free lists have. Memory but a
// margin is filled with locked pages, which compaction leaves where they are
// (compact_unevictable_allowed is 0) and reclaim cannot take, and every other
// one is unlocked and freed: the margin's blocks are the free lists' last.
// The ring's next blocks come from its fallback, which a range that is
// emptied gives (alloc_contig_range() moves locked pages to the holes). The
// ring must map, and go away again.
static long free_kib(void) {
	static char b[4096];
	long fd = sys3(SYS_openat, AT_FDCWD, "/proc/meminfo", O_RDONLY), n;
	if (fd < 0)
		return fd;
	n = sys3(SYS_read, fd, b, sizeof(b) - 1);
	sys3(SYS_close, fd, 0, 0);
	if (n <= 0)
		return -1;
	b[n] = 0;
	for (char *s = b; *s; s++)
		if (s[0] == 'M' && s[1] == 'e' && s[2] == 'm' && s[3] == 'F' && s[4] == 'r') {
			long v = 0;
			while (*s && (*s < '0' || *s > '9'))
				s++;
			while (*s >= '0' && *s <= '9')
				v = v * 10 + *s++ - '0';
			return v;
		}
	return -1;
}

static void packet(void) {
	long fd = sys3(SYS_openat, AT_FDCWD, "/proc/sys/vm/compact_unevictable_allowed", O_WRONLY);
	if (fd < 0 || sys3(SYS_write, fd, "0\n", 2) != 2)
		return fail("compact_unevictable_allowed", fd);
	sys3(SYS_close, fd, 0, 0);

	long kib = free_kib(), margin = 40 * 1024;
	if (kib < margin + 64 * 1024)
		return fail("MemFree KiB", kib);
	long size = (kib - margin) * 1024;
	u8 *m = map(size, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS | MAP_POPULATE, -1, 0);
	if (!mapped((long)m))
		return fail("anonymous mmap", (long)m);
	long r = sys3(SYS_mlock, m, size, 0);
	if (r)
		return fail("mlock", r);
	for (long off = 0; off < size; off += 2 * PAGE)
		sys3(SYS_munmap, m + off, PAGE, 0);

	long s = sys3(SYS_socket, AF_PACKET, SOCK_RAW, 0);
	if (s < 0)
		return fail("socket", s);
	u32 block = 1024 * PAGE, blocks = margin / 4096 + 4;
	u32 req[4] = {block, blocks, 2048, blocks * (block / 2048)};
	if ((r = sys6(SYS_setsockopt, s, SOL_PACKET, PACKET_RX_RING, (long)req, sizeof(req), 0)))
		return fail("PACKET_RX_RING", r);
	long rsize = (long)blocks * block;
	volatile u64 *ring = map(rsize, PROT_READ | PROT_WRITE, MAP_SHARED, s, 0);
	if (!mapped((long)ring))
		return fail("ring mmap", (long)ring);
	for (long off = 0; off < rsize / 8; off += 2048 / 8)
		if (ring[off] != 0) // tp_status: TP_STATUS_KERNEL
			return fail("ring frame not zero at", off);
	sys3(SYS_munmap, ring, rsize, 0);
	sys3(SYS_close, s, 0, 0);
	print("packet OK\n");
}

// --- /dev/mem -------------------------------------------------------------

static void devmem(void) {
	long r = sys6(SYS_mknodat, AT_FDCWD, (long)"/devmem", S_IFCHR | 0600, 1 << 8 | 1, 0, 0);
	if (r && r != -17)
		return fail("mknod", r);
	long fd = sys3(SYS_openat, AT_FDCWD, "/devmem", O_RDWR | O_SYNC);
	if (fd < 0)
		return fail("open /devmem", fd);

	// The kernel's own memory begins at 64 KiB: that maps and reads.
	u8 *p = map(PAGE, PROT_READ, MAP_SHARED, fd, 0x10000);
	if (!mapped((long)p))
		return fail("mmap of the kernel's memory", (long)p);
	volatile u8 x = p[0];
	(void)x;
	sys3(SYS_munmap, p, PAGE, 0);

	// Below it, and past the guest's memory (the virtio-mmio registers at
	// 1 TiB, 64 GiB of a guest that has less), nothing maps.
	static const u64 refused[] = {0, 1UL << 40, 64UL << 30};
	for (int i = 0; i < 3; i++) {
		p = map(PAGE, PROT_READ | PROT_WRITE, MAP_SHARED, fd, refused[i]);
		if (mapped((long)p)) {
			fail("mmap of /dev/mem at", refused[i]);
			// The kernel reads it: past memory.size this traps.
			sys3(SYS_write, 1, p, 1);
			sys3(SYS_munmap, p, PAGE, 0);
			continue;
		}
		if ((long)p != -22)
			fail("mmap of /dev/mem, not EINVAL but", (long)p);
	}

	// read() takes the same bounds: nothing below 64 KiB.
	char b[16];
	if ((r = sys3(SYS_lseek, fd, 0, 0)) != 0)
		return fail("lseek", r);
	if ((r = sys3(SYS_read, fd, b, sizeof(b))) != -14)
		fail("read of /dev/mem at 0, not EFAULT but", r);
	sys3(SYS_close, fd, 0, 0);
	if (!failed)
		print("devmem OK\n");
}

void start(u64 *sp) {
	long argc = sp[0];
	char **argv = (char **)(sp + 1);

	if (argc != 2)
		fail("usage: usermap bpf|packet|ringbuf|devmem", argc);
	else if (is(argv[1], "bpf"))
		bpf();
	else if (is(argv[1], "packet"))
		packet();
	else if (is(argv[1], "ringbuf"))
		ringbuf();
	else if (is(argv[1], "devmem"))
		devmem();
	else
		fail("usage: usermap bpf|packet|ringbuf|devmem", 0);
	leave();
}
