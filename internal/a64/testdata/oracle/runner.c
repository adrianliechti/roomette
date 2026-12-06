// SPDX-License-Identifier: MIT
//
// runner executes single AArch64 instruction words with a given register
// state and reports the state after each one. It is the reference side of
// TestOracle (oracle_test.go): it runs under qemu-aarch64, or directly on an
// AArch64 Linux machine.
//
// Every case is two words in an executable mapping: the word under test,
// then BRK #0. A signal handler does all the work. It saves the state the
// kernel hands it in the signal frame (the result of the previous case),
// writes the next case's input into the frame, and returns into the next
// case's word. So the word runs with exactly the input registers, SP, NZCV,
// FPCR and FPSR, and whatever it does to SP or to the flags is reported
// back. A word that is not allocated, or that faults, raises its signal
// before BRK does, and the handler records which.
//
// On a processor with SVE the runner asks for vectors of 128 bits, whose Z
// registers are the V registers, and sets and reports P0 to P15 and FFR
// through the SVE record of the frame. Without SVE they keep their input.
//
// Input on stdin: a header of two u32 (magic, case count), then the cases
// (struct in_rec). Output on stdout: one struct out_rec per case, each
// followed by the data window when the case asks for it.
//
// Build: clang --target=aarch64-linux-gnu -fuse-ld=lld -O2 -static
//        -nostdlib -ffreestanding -fno-stack-protector -mgeneral-regs-only
//        -s -Wl,--build-id=none -Wl,-z,max-page-size=4096
//        -Wl,--image-base=0x10000000000 -o runner runner.c
// The image is far from the addresses that the cases reach, where the
// interpreter has nothing.

typedef unsigned char u8;
typedef unsigned short u16;
typedef unsigned int u32;
typedef unsigned long u64;
typedef long i64;

#define MAGIC 0x6c636172u
#define CODE 0x30000000ul
#define DATA 0x20000000ul
#define DATA_SIZE 8192ul

struct in_rec {
	u32 word, flags;
	u64 seed;
	u64 x[31];
	u64 sp;
	u32 nzcv, fpcr, fpsr, pad;
	u8 v[32][16];
	u16 p[16], ffr, pad2[7];
};

struct out_rec {
	u32 sig, code;
	u64 addr;
	u64 pc;
	u64 x[31];
	u64 sp;
	u32 nzcv, fpcr, fpsr, pad;
	u8 v[32][16];
	u16 p[16], ffr, pad2[7];
	u64 pad3;
};

_Static_assert(sizeof(struct in_rec) == 848, "in_rec");
_Static_assert(sizeof(struct out_rec) == 864, "out_rec");

#define FLAG_MEMORY 1

static i64 sys6(i64 n, i64 a, i64 b, i64 c, i64 d, i64 e, i64 f)
{
	register i64 x8 __asm__("x8") = n;
	register i64 x0 __asm__("x0") = a;
	register i64 x1 __asm__("x1") = b;
	register i64 x2 __asm__("x2") = c;
	register i64 x3 __asm__("x3") = d;
	register i64 x4 __asm__("x4") = e;
	register i64 x5 __asm__("x5") = f;
	__asm__ volatile("svc #0" : "+r"(x0) : "r"(x8), "r"(x1), "r"(x2), "r"(x3), "r"(x4), "r"(x5) : "memory");
	return x0;
}

#define SYS_read 63
#define SYS_write 64
#define SYS_exit_group 94
#define SYS_sigaltstack 132
#define SYS_rt_sigaction 134
#define SYS_prctl 167
#define SYS_mmap 222
#define SYS_mprotect 226

#define PR_SVE_SET_VL 50

static void die(int code) { sys6(SYS_exit_group, code, 0, 0, 0, 0, 0); for (;;) ; }

static void *map(u64 at, u64 size, int prot)
{
	int flags = 0x22; // MAP_PRIVATE | MAP_ANONYMOUS
	if (at)
		flags |= 0x100000; // MAP_FIXED_NOREPLACE
	i64 p = sys6(SYS_mmap, (i64)at, (i64)size, prot, flags, -1, 0);
	if (p < 0 && p > -4096)
		die(10);
	return (void *)p;
}

static void copy(void *dst, const void *src, u64 n)
{
	u8 *d = dst;
	const u8 *s = src;
	while (n--)
		*d++ = *s++;
}

static void read_all(void *buf, u64 n)
{
	u8 *p = buf;
	while (n) {
		i64 got = sys6(SYS_read, 0, (i64)p, (i64)n, 0, 0, 0);
		if (got <= 0)
			die(11);
		p += got;
		n -= (u64)got;
	}
}

static void write_all(const void *buf, u64 n)
{
	const u8 *p = buf;
	while (n) {
		i64 put = sys6(SYS_write, 1, (i64)p, (i64)n, 0, 0, 0);
		if (put <= 0)
			die(12);
		p += put;
		n -= (u64)put;
	}
}

// fill gives the data window the same contents oracle_test.go gives it.
static void fill(u64 seed)
{
	u64 *w = (u64 *)DATA;
	for (u64 i = 0; i < DATA_SIZE / 8; i++) {
		seed += 0x9e3779b97f4a7c15ul;
		u64 z = seed;
		z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9ul;
		z = (z ^ (z >> 27)) * 0x94d049bb133111ebul;
		w[i] = z ^ (z >> 31);
	}
}

static struct in_rec *cases;
static u8 *out;
static u64 count, outsize;
static i64 cur = -1;
static int sve; // the processor has SVE, with vectors of 128 bits

static u64 out_size(const struct in_rec *c)
{
	return sizeof(struct out_rec) + ((c->flags & FLAG_MEMORY) ? DATA_SIZE : 0);
}

// Offsets in the arm64 struct ucontext of Linux.
#define UC_REGS 184
#define UC_SP 432
#define UC_PC 440
#define UC_PSTATE 448
#define UC_RESERVED 464
#define FPSIMD_MAGIC 0x46508001u
#define SVE_MAGIC 0x53564501u
// In the SVE record of 128-bit vectors: Z0 to Z31, P0 to P15, then FFR.
#define SVE_Z 16
#define SVE_P (SVE_Z + 32 * 16)
#define SVE_FFR (SVE_P + 16 * 2)
#define SVE_SIZE (SVE_FFR + 2)

// sve_record finds the SVE record with its registers in the records of the
// frame, or dies.
static u8 *sve_record(u8 *rec)
{
	for (;;) {
		u32 magic = *(u32 *)rec, size = *(u32 *)(rec + 4);
		if (magic == 0)
			die(18);
		if (magic == SVE_MAGIC) {
			if (size < SVE_SIZE || *(u16 *)(rec + 8) != 16)
				die(19);
			return rec;
		}
		rec += size;
	}
}

static void handler(int sig, void *info, void *ucv)
{
	u8 *uc = ucv;
	u8 *fp = uc + UC_RESERVED;
	if (*(u32 *)fp != FPSIMD_MAGIC)
		die(13);
	u8 *z = sve ? sve_record(fp) : 0;
	if (cur >= 0) {
		struct out_rec *o = (struct out_rec *)out;
		u64 pc = *(u64 *)(uc + UC_PC);
		o->pc = pc;
		if (!(sig == 5 && pc == CODE + 16 * (u64)cur + 4)) {
			o->sig = (u32)sig;
			o->code = *(u32 *)((u8 *)info + 8);
			o->addr = *(u64 *)((u8 *)info + 16);
		}
		copy(o->x, uc + UC_REGS, 31 * 8);
		o->sp = *(u64 *)(uc + UC_SP);
		o->nzcv = (u32)(*(u64 *)(uc + UC_PSTATE)) & 0xf0000000u;
		o->fpsr = *(u32 *)(fp + 8);
		o->fpcr = *(u32 *)(fp + 12);
		copy(o->v, fp + 16, 512);
		if (z) {
			copy(o->p, z + SVE_P, 32);
			copy(&o->ffr, z + SVE_FFR, 2);
		} else {
			copy(o->p, cases[cur].p, 32);
			o->ffr = cases[cur].ffr;
		}
		u64 n = sizeof(*o);
		if (cases[cur].flags & FLAG_MEMORY) {
			copy(out + n, (void *)DATA, DATA_SIZE);
			n += DATA_SIZE;
		}
		out += n;
	}
	cur++;
	if ((u64)cur == count) {
		write_all(out - outsize, outsize);
		die(0);
	}
	struct in_rec *c = &cases[cur];
	fill(c->seed);
	copy(uc + UC_REGS, c->x, 31 * 8);
	*(u64 *)(uc + UC_SP) = c->sp;
	u64 *pstate = (u64 *)(uc + UC_PSTATE);
	*pstate = (*pstate & 0x0ffffffful) | (c->nzcv & 0xf0000000u);
	*(u32 *)(fp + 8) = c->fpsr;
	*(u32 *)(fp + 12) = c->fpcr;
	copy(fp + 16, c->v, 512);
	if (z) {
		copy(z + SVE_Z, c->v, 512);
		copy(z + SVE_P, c->p, 32);
		copy(z + SVE_FFR, &c->ffr, 2);
	}
	*(u64 *)(uc + UC_PC) = CODE + 16 * (u64)cur;
}

void oracle_restorer(void);
__asm__(".text\n.global oracle_restorer\noracle_restorer:\n\tmov x8, #139\n\tsvc #0\n");

struct ksigaction {
	void *handler;
	u64 flags;
	void *restorer;
	u64 mask;
};

static void sync_code(u64 start, u64 end)
{
	for (u64 a = start & ~63ul; a < end; a += 64)
		__asm__ volatile("dc cvau, %0" ::"r"(a) : "memory");
	__asm__ volatile("dsb ish" ::: "memory");
	for (u64 a = start & ~63ul; a < end; a += 64)
		__asm__ volatile("ic ivau, %0" ::"r"(a) : "memory");
	__asm__ volatile("dsb ish\n\tisb" ::: "memory");
}

void _start(void)
{
	u32 head[2];
	sve = sys6(SYS_prctl, PR_SVE_SET_VL, 16, 0, 0, 0, 0) == 16;
	read_all(head, sizeof(head));
	if (head[0] != MAGIC)
		die(14);
	count = head[1];
	if (count == 0)
		die(0);
	u64 insize = count * sizeof(struct in_rec);
	cases = map(0, (insize + 4095) & ~4095ul, 3);
	read_all(cases, insize);
	for (u64 i = 0; i < count; i++)
		outsize += out_size(&cases[i]);
	out = map(0, (outsize + 4095) & ~4095ul, 3);

	// Each case has 16 bytes: the word, BRK #0 and two more BRK #1 in
	// case the word skips one instruction.
	u64 codesize = (16 * count + 4095) & ~4095ul;
	u32 *code = map(CODE, codesize, 7);
	for (u64 i = 0; i < count; i++) {
		code[4 * i] = cases[i].word;
		code[4 * i + 1] = 0xd4200000; // brk #0
		code[4 * i + 2] = 0xd4200020; // brk #1
		code[4 * i + 3] = 0xd4200020;
	}
	sync_code(CODE, CODE + 16 * count);
	if (sys6(SYS_mprotect, CODE, codesize, 5, 0, 0, 0) != 0) // as the interpreter has it
		die(20);
	map(DATA, DATA_SIZE, 3);

	u64 altsize = 1 << 16;
	struct {
		void *sp;
		int flags;
		u64 size;
	} alt = {map(0, altsize, 3), 0, altsize};
	if (sys6(SYS_sigaltstack, (i64)&alt, 0, 0, 0, 0, 0) != 0)
		die(15);
	struct ksigaction sa = {(void *)handler, 4 | 0x08000000 | 0x04000000, (void *)oracle_restorer, 0};
	int sigs[] = {4, 5, 7, 8, 11}; // SIGILL, SIGTRAP, SIGBUS, SIGFPE, SIGSEGV
	for (int i = 0; i < 5; i++)
		if (sys6(SYS_rt_sigaction, sigs[i], (i64)&sa, 0, 8, 0, 0) != 0)
			die(16);
	__asm__ volatile("brk #0");
	die(17);
}
