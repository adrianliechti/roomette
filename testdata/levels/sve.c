// sve checks the SVE of Roomette's guest, FEAT_SVE with 128-bit vectors and
// its BF16 forms, and Linux's interface to it. There was no SVE hardware at
// hand to record a reference on, so the program checks itself: what SVE
// computes against the same computation without SVE (scalar instructions,
// AdvSIMD, or the loop that GCC does not vectorize), FPSR's cumulative
// flags included, under three FPCR settings; and the interface against
// arm64's ABI: AT_HWCAP, /proc/cpuinfo, the ID registers, the PR_SVE_*
// prctls, the SVE record of a signal frame and its restoring, NT_ARM_SVE, a
// syscall's zeroing of P0..P15 and FFR, and first-fault loads at the end of
// what may be read. It prints one line per area, "ok" or the first
// difference. Build:
//   gcc -O2 -fno-tree-vectorize -march=armv8.3-a+sve+bf16 -static -s -o sve.elf sve.c -lm
#include <arm_neon.h>
#include <arm_sve.h>
#include <elf.h>
#include <errno.h>
#include <math.h>
#include <setjmp.h>
#include <signal.h>
#include <stdarg.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/auxv.h>
#include <sys/mman.h>
#include <sys/prctl.h>
#include <sys/ptrace.h>
#include <sys/uio.h>
#include <sys/wait.h>
#include <unistd.h>
#include <asm/ptrace.h>
#include <asm/sigcontext.h>

static char first[300];
static uint32_t fpcr_mode;

static void fail(const char *fmt, ...)
{
	if (first[0])
		return;
	va_list ap;
	va_start(ap, fmt);
	vsnprintf(first, sizeof first, fmt, ap);
	va_end(ap);
}

static void report(const char *area)
{
	printf("%-10s %s\n", area, first[0] ? first : "ok");
	first[0] = 0;
}

static uint64_t rng = 88172645463325252ULL;
static uint64_t next(void) { rng ^= rng << 13; rng ^= rng >> 7; rng ^= rng << 17; return rng; }

static float specialf(void)
{
	static const float s[] = {0.0f, -0.0f, 1.0f, -1.0f, INFINITY, -INFINITY, NAN, 1e-40f, -1e-40f, 3.4e38f, 1e-7f, 65504.0f, 65520.0f, 6e-8f, 0.5f, 2.5f};
	uint64_t r = next();
	if (r % 4 == 0)
		return s[r / 4 % 16];
	return (float)((int64_t)(r >> 11) % 2000000) / 997.0f;
}

static double speciald(void)
{
	static const double s[] = {0.0, -0.0, 1.0, -1.0, INFINITY, -INFINITY, NAN, 1e-310, 2147483647.5, 9.3e18, -9.3e18, 0.5, 2.5, -2.5, 4294967296.0, -2147483648.5};
	uint64_t r = next();
	if (r % 4 == 0)
		return s[r / 4 % 16];
	return (double)(int64_t)(r >> 11) / 12345.678;
}

// The element types of the tests, and what fills an array of each: special
// and ordinary values for the floating-point ones, now and then any bits.
typedef uint32_t h32_t;	// a half-precision value in the low half
typedef uint64_t s64_t;	// a single-precision value in the low half
#define N 37	// a vector of each element size, and a part of one

static void fill_bytes(void *p, size_t n)
{
	uint8_t *b = p;
	for (size_t i = 0; i < n; i++)
		b[i] = next() >> 32;
}
#define FILL_INT(T) static void fill_##T(T *p) { fill_bytes(p, N * sizeof(T)); }
FILL_INT(int8_t) FILL_INT(uint8_t) FILL_INT(int16_t) FILL_INT(uint16_t) FILL_INT(int32_t) FILL_INT(uint32_t)
FILL_INT(int64_t) FILL_INT(uint64_t)

static __fp16 specialh(void)
{
	uint64_t r = next();
	if (r % 4 == 0) {
		uint16_t b = r >> 16;
		__fp16 h;
		memcpy(&h, &b, 2);
		return h;
	}
	return (__fp16)(specialf() / (r % 3 ? 1 : 300));
}
static void fill___fp16(__fp16 *p) { for (int i = 0; i < N; i++) p[i] = specialh(); }
static void fill_float(float *p)
{
	for (int i = 0; i < N; i++) {
		uint32_t r = next() >> 20;
		if (r % 8 == 0)
			memcpy(&p[i], &r, 4);
		else
			p[i] = specialf();
	}
}
static void fill_double(double *p)
{
	for (int i = 0; i < N; i++) {
		uint64_t r = next();
		if (r % 8 == 0)
			memcpy(&p[i], &r, 8);
		else
			p[i] = speciald();
	}
}
static void fill_h32_t(h32_t *p)
{
	for (int i = 0; i < N; i++) {
		__fp16 h = specialh();
		uint16_t b;
		memcpy(&b, &h, 2);
		p[i] = (uint32_t)next() << 16 | b;
	}
}
static void fill_s64_t(s64_t *p)
{
	for (int i = 0; i < N; i++) {
		float f = specialf();
		uint32_t b;
		memcpy(&b, &f, 4);
		p[i] = next() << 32 | b;
	}
}

// FPCR is fpcr_mode and FPSR zero from begin_fp() on; mid_fp() and
// end_fp() return FPSR, and end_fp() leaves FPCR zero.
static void begin_fp(void) { __asm__ volatile("msr fpcr, %0\n\tmsr fpsr, xzr" :: "r"((uint64_t)fpcr_mode) : "memory"); }
static uint64_t mid_fp(void) { uint64_t r; __asm__ volatile("mrs %0, fpsr\n\tmsr fpsr, xzr" : "=r"(r) :: "memory"); return r; }
static uint64_t end_fp(void) { uint64_t r; __asm__ volatile("mrs %0, fpsr\n\tmsr fpcr, xzr" : "=r"(r) :: "memory"); return r; }

static void check(const char *name, const void *got, const void *want, size_t n, size_t esize, uint64_t fg, uint64_t fw)
{
	const uint8_t *g = got, *w = want;
	for (size_t i = 0; i < n; i++)
		if (g[i] != w[i]) {
			uint64_t x = 0, y = 0;
			i -= i % esize;
			memcpy(&x, g + i, esize);
			memcpy(&y, w + i, esize);
			fail("%s (FPCR %#x): element %zu is %#llx, not %#llx", name, fpcr_mode, i / esize,
			     (unsigned long long)x, (unsigned long long)y);
			return;
		}
	if (fg != fw)
		fail("%s (FPCR %#x): FPSR %#llx, not %#llx", name, fpcr_mode, (unsigned long long)fg, (unsigned long long)fw);
}

static void same(const char *name, const void *got, const void *want, size_t n)
{
	check(name, got, want, n, 1, 0, 0);
}

// An element-wise test: sv, of the vectors va, vb and vc and the predicate
// pg of a loop over a, b and c, against ref of their elements x, y and z.
// The results are of type TR, and FPSR's flags count if flags is set.
#define VTEST(name, T, W, TR, sv, ref, flags) do {                                     \
	static T a[N], b[N], c[N];                                                    \
	static TR got[N], want[N];                                                     \
	fill_##T(a), fill_##T(b), fill_##T(c);                                         \
	begin_fp();                                                                    \
	for (int i = 0; i < N; i += svcntb() / sizeof(T)) {                            \
		svbool_t pg = svwhilelt_##W(i, N);                                         \
		__auto_type va = svld1(pg, a + i);                                         \
		__auto_type vb = svld1(pg, b + i);                                         \
		__auto_type vc = svld1(pg, c + i);                                         \
		(void)va, (void)vb, (void)vc;                                              \
		svst1(pg, got + i, (sv));                                                  \
	}                                                                              \
	uint64_t fg = mid_fp();                                                        \
	for (int i = 0; i < N; i++) {                                                  \
		T x = a[i], y = b[i], z = c[i];                                            \
		(void)x, (void)y, (void)z;                                                 \
		want[i] = (ref);                                                           \
	}                                                                              \
	uint64_t fw = end_fp();                                                        \
	check(name, got, want, sizeof got, sizeof(TR), (flags) ? fg : 0, (flags) ? fw : 0); \
} while (0)

// The scalar instructions that are the references of floating point.
#define SC1(name, T, m, insn) static T name(T a) { T r; __asm__ volatile(insn " %" m "0, %" m "1" : "=w"(r) : "w"(a)); return r; }
#define SC2(name, T, m, insn) static T name(T a, T b) { T r; __asm__ volatile(insn " %" m "0, %" m "1, %" m "2" : "=w"(r) : "w"(a), "w"(b)); return r; }
#define SC3(name, T, m, insn) static T name(T a, T b, T c) { T r; __asm__ volatile(insn " %" m "0, %" m "1, %" m "2, %" m "3" : "=w"(r) : "w"(a), "w"(b), "w"(c)); return r; }
#define SCALAR(S, T, m)                                                         \
	SC2(S##_fadd, T, m, "fadd") SC2(S##_fsub, T, m, "fsub") SC2(S##_fmul, T, m, "fmul")   \
	SC2(S##_fdiv, T, m, "fdiv") SC2(S##_fmax, T, m, "fmax") SC2(S##_fmin, T, m, "fmin")   \
	SC2(S##_fmaxnm, T, m, "fmaxnm") SC2(S##_fminnm, T, m, "fminnm")                       \
	SC2(S##_fabd, T, m, "fabd") SC2(S##_fmulx, T, m, "fmulx")                             \
	SC2(S##_frecps, T, m, "frecps") SC2(S##_frsqrts, T, m, "frsqrts")                     \
	SC2(S##_fcmeq, T, m, "fcmeq") SC2(S##_fcmge, T, m, "fcmge") SC2(S##_fcmgt, T, m, "fcmgt") \
	SC2(S##_facge, T, m, "facge")                                                         \
	SC3(S##_fmadd, T, m, "fmadd") SC3(S##_fmsub, T, m, "fmsub")                           \
	SC3(S##_fnmadd, T, m, "fnmadd") SC3(S##_fnmsub, T, m, "fnmsub")                       \
	SC1(S##_fsqrt, T, m, "fsqrt") SC1(S##_fabs, T, m, "fabs") SC1(S##_fneg, T, m, "fneg")  \
	SC1(S##_frintn, T, m, "frintn") SC1(S##_frintm, T, m, "frintm") SC1(S##_frintp, T, m, "frintp") \
	SC1(S##_frintz, T, m, "frintz") SC1(S##_frinta, T, m, "frinta") SC1(S##_frintx, T, m, "frintx") \
	SC1(S##_frinti, T, m, "frinti") SC1(S##_frecpe, T, m, "frecpe") SC1(S##_frsqrte, T, m, "frsqrte") \
	SC1(S##_frecpx, T, m, "frecpx")
SCALAR(h, __fp16, "h")
SCALAR(s, float, "s")
SCALAR(d, double, "d")

// fcmXX of AdvSIMD's scalar forms: all ones or zero.
static int ones(uint64_t m) { return m != 0; }
#define MASK(T, f, x, y) ({ T r_ = f(x, y); uint64_t m_ = 0; memcpy(&m_, &r_, sizeof r_); ones(m_); })

#define CONV(name, TI, TO, m, insn) static TO name(TI a) { TO r; __asm__ volatile(insn : "=" m(r) : "w"(a)); return r; }
CONV(cvt_ws, float, int32_t, "r", "fcvtzs %w0, %s1")
CONV(cvt_wus, float, uint32_t, "r", "fcvtzu %w0, %s1")
CONV(cvt_xd, double, int64_t, "r", "fcvtzs %x0, %d1")
CONV(cvt_wd, double, int32_t, "r", "fcvtzs %w0, %d1")
CONV(cvt_wh, __fp16, int32_t, "r", "fcvtzs %w0, %h1")
CONV(cvt_hs, float, __fp16, "w", "fcvt %h0, %s1")
CONV(cvt_sh, __fp16, float, "w", "fcvt %s0, %h1")
CONV(cvt_ds, float, double, "w", "fcvt %d0, %s1")
CONV(cvt_sd, double, float, "w", "fcvt %s0, %d1")
#define ICONV(name, TI, TO, insn) static TO name(TI a) { TO r; __asm__ volatile(insn : "=w"(r) : "r"(a)); return r; }
ICONV(scvt_sw, int32_t, float, "scvtf %s0, %w1")
ICONV(ucvt_sw, uint32_t, float, "ucvtf %s0, %w1")
ICONV(scvt_dx, int64_t, double, "scvtf %d0, %x1")
ICONV(scvt_hw, int32_t, __fp16, "scvtf %h0, %w1")
ICONV(scvt_dw, int32_t, double, "scvtf %d0, %w1")

static __fp16 h_of(uint32_t x) { uint16_t b = x; __fp16 h; memcpy(&h, &b, 2); return h; }
static float s_of(uint64_t x) { uint32_t b = x; float f; memcpy(&f, &b, 4); return f; }
static uint32_t bits_h(__fp16 h) { uint16_t b; memcpy(&b, &h, 2); return b; }
static uint64_t bits_s(float f) { uint32_t b; memcpy(&b, &f, 4); return b; }

// --- The interface -------------------------------------------------------

static int set_vl(unsigned long arg) { return prctl(PR_SVE_SET_VL, arg, 0, 0, 0); }
static int get_vl(void) { return prctl(PR_SVE_GET_VL, 0, 0, 0, 0); }

// The vector length that a program exec'd with arg "vl" finds, as its exit status.
static int exec_vl(const char *self)
{
	int st;
	fflush(stdout);
	pid_t pid = fork();
	if (!pid) {
		execl(self, self, "vl", (char *)NULL);
		_exit(127);
	}
	waitpid(pid, &st, 0);
	return WIFEXITED(st) ? WEXITSTATUS(st) : -1;
}

static void abi(const char *self)
{
	unsigned long hw = getauxval(AT_HWCAP), hw2 = getauxval(AT_HWCAP2);
	if (!(hw & HWCAP_SVE) || !(hw2 & HWCAP2_SVEBF16))
		fail("AT_HWCAP %#lx, AT_HWCAP2 %#lx", hw, hw2);
	char line[4096];
	int words = 0;
	FILE *f = fopen("/proc/cpuinfo", "r");
	if (!f)
		fail("/proc/cpuinfo: %s", strerror(errno));
	while (f && fgets(line, sizeof line, f))
		if (!strncmp(line, "Features", 8) && strchr(line, ':'))
			for (char *w = strtok(strchr(line, ':') + 1, " \n"); w; w = strtok(NULL, " \n"))
				words |= !strcmp(w, "sve") | !strcmp(w, "svebf16") << 1;
	if (f)
		fclose(f);
	if (words != 3)
		fail("/proc/cpuinfo has %s", words == 1 ? "sve only" : words == 2 ? "svebf16 only" : "neither sve nor svebf16");
	uint64_t pfr0, zfr0;
	__asm__ volatile("mrs %0, id_aa64pfr0_el1" : "=r"(pfr0));
	__asm__ volatile("mrs %0, s3_0_c0_c4_4" : "=r"(zfr0));	// ID_AA64ZFR0_EL1
	if ((pfr0 >> 32 & 15) != 1 || zfr0 != 0x100000)	// SVE; and BF16 of SVE
		fail("ID_AA64PFR0_EL1 %#llx, ID_AA64ZFR0_EL1 %#llx", (unsigned long long)pfr0, (unsigned long long)zfr0);
	if (svcntb() != 16)
		fail("%llu bytes in a vector", (unsigned long long)svcntb());

	// Any valid length gives 16, with PR_SVE_VL_INHERIT as asked.
	int got[] = {get_vl(), set_vl(32), set_vl(8192), set_vl(16 | PR_SVE_VL_INHERIT), get_vl(),
		     set_vl(48 | PR_SVE_VL_INHERIT | PR_SVE_SET_VL_ONEXEC), get_vl(), exec_vl(self),
		     set_vl(16), get_vl(), exec_vl(self)};
	int want[] = {16, 16, 16, 16 | PR_SVE_VL_INHERIT, 16 | PR_SVE_VL_INHERIT, 16 | PR_SVE_VL_INHERIT,
		      16 | PR_SVE_VL_INHERIT, 1, 16, 16, 0};
	for (int i = 0; i < sizeof got / sizeof *got; i++)
		if (got[i] != want[i])
			fail("PR_SVE_* call %d returns %#x, not %#x", i, got[i], want[i]);
	static const unsigned long bad[] = {0, 15, 8208, 16 | 1 << 16, 16 | 1 << 19};
	for (int i = 0; i < sizeof bad / sizeof *bad; i++) {
		errno = 0;
		if (set_vl(bad[i]) != -1 || errno != EINVAL)
			fail("PR_SVE_SET_VL takes %#lx", bad[i]);
	}
}

// Z0..Z31, P0..P15 and FFR, loaded from zin and pin before an instruction
// and stored to zout and pout after it. FFR is pin[16] and pout[16].
static uint8_t zin[32][16], znew[32][16], zout[32][16];
static uint16_t pin[17], pnew[17], pout[17], pzero[17];

#define R16(M) M(0) M(1) M(2) M(3) M(4) M(5) M(6) M(7) M(8) M(9) M(10) M(11) M(12) M(13) M(14) M(15)
#define R32(M) R16(M) M(16) M(17) M(18) M(19) M(20) M(21) M(22) M(23) M(24) M(25) M(26) M(27) M(28) M(29) M(30) M(31)
#define LDZ(n) "ldr z" #n ", [%[zi], #" #n ", mul vl]\n\t"
#define STZ(n) "str z" #n ", [%[zo], #" #n ", mul vl]\n\t"
#define LDP(n) "ldr p" #n ", [%[pi], #" #n ", mul vl]\n\t"
#define STP(n) "str p" #n ", [%[po], #" #n ", mul vl]\n\t"
#define LOAD R32(LDZ) "ldr p0, [%[pi], #16, mul vl]\n\twrffr p0.b\n\t" R16(LDP)
#define STORE R16(STP) "rdffr p0.b\n\tstr p0, [%[po], #16, mul vl]\n\t" R32(STZ)
#define OPERANDS [zi] "r"(zin), [pi] "r"(pin), [zo] "r"(zout), [po] "r"(pout)
#define CLOBBERS "memory", "p0", "p1", "p2", "p3", "p4", "p5", "p6", "p7", "p8", "p9", "p10", "p11", "p12", \
	"p13", "p14", "p15", "ffr", "v0", "v1", "v2", "v3", "v4", "v5", "v6", "v7", "v8", "v9", "v10", "v11",   \
	"v12", "v13", "v14", "v15", "v16", "v17", "v18", "v19", "v20", "v21", "v22", "v23", "v24", "v25",      \
	"v26", "v27", "v28", "v29", "v30", "v31"

enum { BY_UDF, BY_SYSCALL, BY_BRK };

static void through(int how)
{
	memset(zout, 0x5a, sizeof zout);
	memset(pout, 0x5a, sizeof pout);
	switch (how) {
	case BY_UDF:
		__asm__ volatile(LOAD "udf #0\n\t" STORE :: OPERANDS : CLOBBERS);
		break;
	case BY_SYSCALL:	// getpid
		__asm__ volatile(LOAD "mov x8, #172\n\tsvc #0\n\t" STORE :: OPERANDS : CLOBBERS, "x0", "x8");
		break;
	case BY_BRK:
		__asm__ volatile(LOAD "brk #0\n\t" STORE :: OPERANDS : CLOBBERS);
		break;
	}
}

// What the SIGILL handler does with the frame: replaces V0..V31 with znew
// and, with 0, P0..P15 and FFR with pnew (and Z0..Z31 with what V0..V31
// replace), 1 leaves the SVE record only its header, 2 removes it, and 3
// makes it one of VL 32.
static int sigmode;
static uint8_t seen_z[32][16];
static uint16_t seen_p[17];
static char *alt_top;
static unsigned long minsig;

static void on_ill(int sig, siginfo_t *si, void *ctx)
{
	ucontext_t *uc = ctx;
	char *res = (char *)uc->uc_mcontext.__reserved;
	struct fpsimd_context *fp = (void *)res;
	struct sve_context *sve = (void *)(res + sizeof *fp);
	struct _aarch64_ctx *end = (void *)(res + sizeof *fp + 576);

	if ((char *)si < alt_top - minsig)	// the frame starts with siginfo
		fail("the frame is %ld bytes, more than AT_MINSIGSTKSZ", (long)(alt_top - (char *)si));
	if (fp->head.magic != FPSIMD_MAGIC || fp->head.size != sizeof *fp || sve->head.magic != SVE_MAGIC ||
	    sve->head.size != 576 || sve->vl != 16 || sve->flags || sve->__reserved[0] || sve->__reserved[1] ||
	    end->magic || end->size)
		fail("records %#x of %u bytes, %#x of %u bytes (VL %u, flags %#x), then %#x", fp->head.magic,
		     fp->head.size, sve->head.magic, sve->head.size, sve->vl, sve->flags, end->magic);
	for (int n = 0; n < 32; n++)
		memcpy(seen_z[n], (char *)sve + SVE_SIG_ZREG_OFFSET(1, n), 16);
	for (int n = 0; n < 16; n++)
		memcpy(&seen_p[n], (char *)sve + SVE_SIG_PREG_OFFSET(1, n), 2);
	memcpy(&seen_p[16], (char *)sve + SVE_SIG_FFR_OFFSET(1), 2);
	if (memcmp(fp->vregs, seen_z, sizeof seen_z))
		fail("V0..V31 of the FPSIMD record differ from Z0..Z31");
	memcpy(fp->vregs, znew, sizeof znew);
	switch (sigmode) {
	case 0:
		memset((char *)sve + SVE_SIG_ZREGS_OFFSET, 0xee, SVE_SIG_ZREGS_SIZE(1));
		for (int n = 0; n < 16; n++)
			memcpy((char *)sve + SVE_SIG_PREG_OFFSET(1, n), &pnew[n], 2);
		memcpy((char *)sve + SVE_SIG_FFR_OFFSET(1), &pnew[16], 2);
		break;
	case 1:
		sve->head.size = sizeof *sve;
		memset(sve + 1, 0, sizeof(struct _aarch64_ctx));
		break;
	case 2:
		memset(sve, 0, sizeof(struct _aarch64_ctx));
		break;
	case 3:
		sve->vl = 32;
		break;
	}
	uc->uc_mcontext.pc += 4;
}

static void sigframe(void)
{
	fill_bytes(zin, sizeof zin), fill_bytes(znew, sizeof znew);
	fill_bytes(pin, sizeof pin), fill_bytes(pnew, sizeof pnew);
	pin[16] = 0x0fff, pnew[16] = 0x00ff;	// FFRs that first faults leave
	minsig = getauxval(AT_MINSIGSTKSZ);
	if (!minsig)
		fail("no AT_MINSIGSTKSZ");
	static char alt[65536] __attribute__((aligned(16)));
	stack_t ss = {.ss_sp = alt, .ss_size = sizeof alt};
	sigaltstack(&ss, NULL);
	alt_top = alt + sizeof alt;
	struct sigaction sa = {.sa_sigaction = on_ill, .sa_flags = SA_SIGINFO | SA_ONSTACK};
	sigaction(SIGILL, &sa, NULL);

	sigmode = 0;
	through(BY_UDF);
	same("Z0..Z31 in the frame", seen_z, zin, sizeof zin);
	same("P0..P15 and FFR in the frame", seen_p, pin, sizeof pin);
	same("Z0..Z31 that the frame had", zout, znew, sizeof znew);
	same("P0..P15 and FFR that the frame had", pout, pnew, sizeof pnew);
	for (sigmode = 1; sigmode <= 2; sigmode++) {
		through(BY_UDF);
		same(sigmode == 1 ? "Z0..Z31 after an SVE record without registers" : "Z0..Z31 after no SVE record",
		     zout, znew, sizeof znew);
		same(sigmode == 1 ? "P0..P15 and FFR after an SVE record without registers" :
				    "P0..P15 and FFR after no SVE record", pout, pzero, sizeof pzero);
	}
	through(BY_SYSCALL);
	same("Z0..Z31 after a syscall", zout, zin, sizeof zin);
	same("P0..P15 and FFR after a syscall", pout, pzero, sizeof pzero);

	// rt_sigreturn refuses a record of another vector length.
	int st;
	fflush(stdout);
	pid_t pid = fork();
	if (!pid) {
		sigmode = 3;
		through(BY_UDF);
		_exit(0);
	}
	waitpid(pid, &st, 0);
	if (!WIFSIGNALED(st) || WTERMSIG(st) != SIGSEGV)
		fail("a record of VL 32 restored (status %#x)", st);
	signal(SIGILL, SIG_DFL);
	ss.ss_flags = SS_DISABLE;
	sigaltstack(&ss, NULL);
}

static int regset(int req, pid_t pid, int type, void *p, size_t *n)
{
	struct iovec iov = {p, *n};
	int r = ptrace(req, pid, (void *)(long)type, &iov);
	*n = iov.iov_len;
	return r;
}

// Moves a tracee stopped at its BRK on and waits for its next stop.
static int resume(pid_t pid)
{
	struct user_pt_regs r;
	size_t n = sizeof r;
	int st;
	if (regset(PTRACE_GETREGSET, pid, NT_PRSTATUS, &r, &n))
		return -1;
	r.pc += 4;
	if (regset(PTRACE_SETREGSET, pid, NT_PRSTATUS, &r, &n) || ptrace(PTRACE_CONT, pid, 0, 0))
		return -1;
	waitpid(pid, &st, 0);
	return st;
}

static void traced(void)
{
	int st;
	fflush(stdout);
	pid_t pid = fork();
	if (!pid) {
		ptrace(PTRACE_TRACEME, 0, 0, 0);
		through(BY_BRK);
		int bad = memcmp(zout, znew, sizeof zout) || memcmp(pout, pnew, sizeof pout);
		through(BY_BRK);
		bad |= (memcmp(zout, zin, sizeof zout) || memcmp(pout, pzero, sizeof pout)) << 1;
		_exit(bad);
	}
	waitpid(pid, &st, 0);
	if (!WIFSTOPPED(st) || WSTOPSIG(st) != SIGTRAP) {
		fail("the tracee: status %#x", st);
		kill(pid, SIGKILL);
		waitpid(pid, &st, 0);
		return;
	}
	static uint8_t buf[1024];
	struct user_sve_header *h = (void *)buf;
	struct user_fpsimd_state fps;
	size_t n = sizeof buf, nf = sizeof fps;
	if (regset(PTRACE_GETREGSET, pid, NT_ARM_SVE, buf, &n) || regset(PTRACE_GETREGSET, pid, NT_PRFPREG, &fps, &nf))
		fail("PTRACE_GETREGSET: %s", strerror(errno));
	else if (n != 592 || h->size != 592 || h->max_size != 592 || h->vl != 16 || h->max_vl != 16 ||
		 h->flags != SVE_PT_REGS_SVE || h->__reserved)
		fail("NT_ARM_SVE: %zu bytes, size %u of %u, VL %u of %u, flags %#x", n, h->size, h->max_size, h->vl,
		     h->max_vl, h->flags);
	for (int i = 0; i < 32; i++)
		same("Z0..Z31 of NT_ARM_SVE", buf + SVE_PT_SVE_ZREG_OFFSET(1, i), zin[i], 16);
	for (int i = 0; i < 16; i++)
		same("P0..P15 of NT_ARM_SVE", buf + SVE_PT_SVE_PREG_OFFSET(1, i), &pin[i], 2);
	same("FFR of NT_ARM_SVE", buf + SVE_PT_SVE_FFR_OFFSET(1), &pin[16], 2);
	same("V0..V31 of NT_PRFPREG", fps.vregs, zin, sizeof zin);
	same("FPSR and FPCR of NT_ARM_SVE", buf + SVE_PT_SVE_FPSR_OFFSET(1), &fps.fpsr, 8);

	// The registers in the SVE format.
	for (int i = 0; i < 32; i++)
		memcpy(buf + SVE_PT_SVE_ZREG_OFFSET(1, i), znew[i], 16);
	for (int i = 0; i < 16; i++)
		memcpy(buf + SVE_PT_SVE_PREG_OFFSET(1, i), &pnew[i], 2);
	memcpy(buf + SVE_PT_SVE_FFR_OFFSET(1), &pnew[16], 2);
	n = 592;
	if (regset(PTRACE_SETREGSET, pid, NT_ARM_SVE, buf, &n))
		fail("NT_ARM_SVE in the SVE format: %s", strerror(errno));
	st = resume(pid);
	if (!WIFSTOPPED(st) || WSTOPSIG(st) != SIGTRAP) {
		fail("the tracee: status %#x", st);
		kill(pid, SIGKILL);
		waitpid(pid, &st, 0);
		return;
	}
	// Registers in the SVE format of VL 32 do not fit.
	h->vl = 32;
	errno = 0;
	if (regset(PTRACE_SETREGSET, pid, NT_ARM_SVE, buf, &n) != -1 || errno != EIO)
		fail("NT_ARM_SVE of VL 32 written");
	// The registers in the FPSIMD format.
	struct user_fpsimd_state *f = (void *)(buf + SVE_PT_FPSIMD_OFFSET);
	h->vl = 16;
	h->flags = SVE_PT_REGS_FPSIMD;
	h->size = SVE_PT_FPSIMD_OFFSET + sizeof *f;
	memcpy(f->vregs, zin, sizeof zin);
	f->fpsr = fps.fpsr, f->fpcr = fps.fpcr;
	n = h->size;
	if (regset(PTRACE_SETREGSET, pid, NT_ARM_SVE, buf, &n))
		fail("NT_ARM_SVE in the FPSIMD format: %s", strerror(errno));
	st = resume(pid);
	if (!WIFEXITED(st) || WEXITSTATUS(st))
		fail("the tracee: status %#x (1: the SVE format, 2: the FPSIMD format)", st);
}

static sigjmp_buf jump;
static void *fault_at;
static uint8_t sink[256];

static void on_segv(int sig, siginfo_t *si, void *ctx)
{
	fault_at = si->si_addr;
	siglongjmp(jump, 1);
}

// stmt faults at the address at; stmt does not fault.
#define FAULTS(at, stmt) do {                                                         \
	fault_at = NULL;                                                              \
	if (!sigsetjmp(jump, 1)) {                                                    \
		stmt;                                                                 \
		fail("%s did not fault", #stmt);                                      \
	} else if (fault_at != (void *)(at)) {                                        \
		fail("%s faulted at %p, not %p", #stmt, fault_at, (void *)(at));      \
	}                                                                             \
} while (0)
#define NO_FAULT(stmt) do {                                                           \
	if (!sigsetjmp(jump, 1)) {                                                    \
		stmt;                                                                 \
	} else {                                                                      \
		fail("%s faulted at %p", #stmt, fault_at);                            \
	}                                                                             \
} while (0)

static size_t sve_strlen(const char *s)
{
	svbool_t all = svptrue_b8();
	for (size_t i = 0;;) {
		svsetffr();
		svuint8_t v = svldff1_u8(all, (const uint8_t *)s + i);
		svbool_t ok = svrdffr();
		svbool_t nul = svcmpeq_n_u8(ok, v, 0);
		if (svptest_any(ok, nul))
			return i + svcntp_b8(ok, svbrkb_b_z(ok, nul));
		i += svcntp_b8(all, ok);
	}
}

static void firstfault(void)
{
	uint8_t *m = mmap(NULL, 8192, PROT_READ | PROT_WRITE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0);
	mprotect(m + 4096, 4096, PROT_NONE);
	uint8_t *end = m + 4096, got[16];
	for (int i = 0; i < 4096; i++)
		m[i] = i * 7 + 1;
	struct sigaction sa = {.sa_sigaction = on_segv, .sa_flags = SA_SIGINFO};
	sigaction(SIGSEGV, &sa, NULL);
	svbool_t all = svptrue_b8(), all32 = svptrue_b32(), all64 = svptrue_b64();

	// LDFF1B to the end: the bytes that are there, and FFR for them.
	svsetffr();
	svuint8_t v = svldff1_u8(all, end - 5);
	svbool_t ffr = svrdffr();
	memset(got, 0, 16);
	svst1_u8(ffr, got, v);
	if (svcntp_b8(all, ffr) != 5 || memcmp(got, end - 5, 5))
		fail("ldff1b of 5 bytes and the page after: FFR has %llu", (unsigned long long)svcntp_b8(all, ffr));
	// LDNF1B of the page after: nothing.
	svsetffr();
	v = svldnf1_u8(all, end);
	if (svptest_any(all, svrdffr()))
		fail("ldnf1b of the page after: FFR is not empty");
	// LDNF1SB of .S elements, 3 of them there.
	svsetffr();
	svint32_t w = svldnf1sb_s32(all32, (int8_t *)end - 3);
	ffr = svrdffr();
	int32_t w3[4] = {0}, want3[4] = {(int8_t)end[-3], (int8_t)end[-2], (int8_t)end[-1], 0};
	svst1_s32(ffr, w3, w);
	if (svcntp_b32(all32, ffr) != 3 || memcmp(w3, want3, sizeof w3))
		fail("ldnf1sb of 3 bytes and the page after");
	// LDFF1D of a gather, the second element in the page after.
	uint64_t at[2] = {(uint64_t)(end - 8), (uint64_t)end}, g[2] = {0}, g0;
	svsetffr();
	svuint64_t gv = svldff1_gather_u64base_u64(all64, svld1_u64(all64, at));
	ffr = svrdffr();
	svst1_u64(ffr, g, gv);
	memcpy(&g0, end - 8, 8);
	if (svcntp_b64(all64, ffr) != 1 || g[0] != g0)
		fail("ldff1d of a gather into the page after");
	// The first active element faults.
	FAULTS(end, svsetffr(); svst1_u8(all, sink, svldff1_u8(all, end)));
	FAULTS(end, svsetffr(); svst1_u8(all, sink, svldff1_u8(svnot_b_z(all, svwhilelt_b8(0, 5)), end - 5)));
	at[0] = (uint64_t)end, at[1] = (uint64_t)(end - 8);
	FAULTS(end, svsetffr(); svst1_u64(all64, (uint64_t *)sink, svldff1_gather_u64base_u64(all64, svld1_u64(all64, at))));
	// Others fault at the first byte that may not be read or written.
	at[0] = (uint64_t)(end - 8), at[1] = (uint64_t)end;
	FAULTS(end, svst1_u8(all, sink, svld1_u8(all, end - 5)));
	FAULTS(end, svst1_u8(all, end - 5, v));
	FAULTS(end, svst1_u64(all64, (uint64_t *)sink, svld1_gather_u64base_u64(all64, svld1_u64(all64, at))));
	FAULTS(end, svst1_scatter_u64base_u64(all64, svld1_u64(all64, at), svdup_n_u64(0)));
	FAULTS(end, svst2_u8(all, sink, svld2_u8(all, end - 20)));
	// Inactive elements are not accessed.
	NO_FAULT(svst1_u8(all, sink, svld1_u8(svwhilelt_b8(0, 5), end - 5)));
	NO_FAULT(svst1_u8(svwhilelt_b8(0, 5), end - 5, v));
	NO_FAULT(svst1_u64(all64, (uint64_t *)sink, svld1_gather_u64base_u64(svwhilelt_b64(0, 1), svld1_u64(all64, at))));
	NO_FAULT(svst1_u8(all, sink, svld1_u8(svpfalse_b(), end)));
	// A strlen that reads with LDFF1B, of strings that end at the end.
	for (int len = 0; len < 40; len++) {
		char *s = (char *)end - len - 1;
		memset(s, 'a', len);
		s[len] = 0;
		size_t got = sve_strlen(s);
		if (got != len)
			fail("strlen with ldff1b: %zu, not %d", got, len);
	}
	signal(SIGSEGV, SIG_DFL);
	munmap(m, 8192);
}

// --- Integers --------------------------------------------------------------

static int32_t sat32(int64_t x) { return x > INT32_MAX ? INT32_MAX : x < INT32_MIN ? INT32_MIN : x; }
static uint32_t rbit32(uint32_t x) { uint32_t r = 0; for (int i = 0; i < 32; i++) r |= (x >> i & 1) << (31 - i); return r; }
static int cls32(int32_t x) { uint32_t u = x < 0 ? ~(uint32_t)x : (uint32_t)x; return (u ? __builtin_clz(u) : 32) - 1; }

static void integer(void)
{
	svbool_t odd32 = svdupq_n_b32(0, 1, 0, 1);
	VTEST("add", int32_t, b32, int32_t, svadd_s32_x(pg, va, vb), (int32_t)((uint32_t)x + y), 0);
	VTEST("sub", int32_t, b32, int32_t, svsub_s32_x(pg, va, vb), (int32_t)((uint32_t)x - y), 0);
	VTEST("subr", int32_t, b32, int32_t, svsubr_s32_x(pg, va, vb), (int32_t)((uint32_t)y - x), 0);
	VTEST("mul", int32_t, b32, int32_t, svmul_s32_x(pg, va, vb), (int32_t)((uint32_t)x * y), 0);
	VTEST("smulh", int32_t, b32, int32_t, svmulh_s32_x(pg, va, vb), (int32_t)((int64_t)x * y >> 32), 0);
	VTEST("umulh", uint64_t, b64, uint64_t, svmulh_u64_x(pg, va, vb), (uint64_t)((unsigned __int128)x * y >> 64), 0);
	VTEST("mla", int32_t, b32, int32_t, svmla_s32_x(pg, va, vb, vc), (int32_t)((uint32_t)x + (uint32_t)y * z), 0);
	VTEST("mls", int64_t, b64, int64_t, svmls_s64_x(pg, va, vb, vc), (int64_t)((uint64_t)x - (uint64_t)y * z), 0);
	VTEST("mad", int16_t, b16, int16_t, svmad_s16_x(pg, va, vb, vc), (int16_t)(x * y + z), 0);
	VTEST("smax", int32_t, b32, int32_t, svmax_s32_x(pg, va, vb), x > y ? x : y, 0);
	VTEST("umin", uint8_t, b8, uint8_t, svmin_u8_x(pg, va, vb), x < y ? x : y, 0);
	VTEST("sabd", int32_t, b32, int32_t, svabd_s32_x(pg, va, vb), (int32_t)(x > y ? (uint32_t)x - y : (uint32_t)y - x), 0);
	VTEST("sdiv", int32_t, b32, int32_t, svdiv_s32_x(pg, va, vb), !y ? 0 : x == INT32_MIN && y == -1 ? x : x / y, 0);
	VTEST("udiv", uint64_t, b64, uint64_t, svdiv_u64_x(pg, va, vb), y ? x / y : 0, 0);
	VTEST("sdivr", int64_t, b64, int64_t, svdivr_s64_x(pg, va, svasr_n_s64_x(pg, vb, 40)),
	      !x ? 0 : y >> 40 == INT64_MIN && x == -1 ? y >> 40 : (y >> 40) / x, 0);
	VTEST("and", uint32_t, b32, uint32_t, svand_u32_x(pg, va, vb), x & y, 0);
	VTEST("orr", uint16_t, b16, uint16_t, svorr_u16_x(pg, va, vb), x | y, 0);
	VTEST("eor", uint64_t, b64, uint64_t, sveor_u64_x(pg, va, vb), x ^ y, 0);
	VTEST("bic", uint8_t, b8, uint8_t, svbic_u8_x(pg, va, vb), x & ~y, 0);
	VTEST("sqadd", int32_t, b32, int32_t, svqadd_s32(va, vb), sat32((int64_t)x + y), 0);
	VTEST("uqsub", uint8_t, b8, uint8_t, svqsub_u8(va, vb), x > y ? x - y : 0, 0);
	VTEST("sqadd #imm", int16_t, b16, int16_t, svqadd_n_s16(va, 200), x + 200 > INT16_MAX ? INT16_MAX : x + 200, 0);
	VTEST("uqsub #imm", uint32_t, b32, uint32_t, svqsub_n_u32(va, 0xff00), x > 0xff00 ? x - 0xff00 : 0, 0);
	VTEST("asr", int32_t, b32, int32_t, svasr_s32_x(pg, va, svand_n_u32_x(pg, svreinterpret_u32_s32(vb), 63)),
	      x >> ((y & 63) > 31 ? 31 : (y & 63)), 0);
	VTEST("lsl", uint32_t, b32, uint32_t, svlsl_u32_x(pg, va, svand_n_u32_x(pg, vb, 63)), (y & 63) > 31 ? 0 : x << (y & 63), 0);
	VTEST("lsr", uint8_t, b8, uint8_t, svlsr_u8_x(pg, va, svand_n_u8_x(pg, vb, 15)), (y & 15) > 7 ? 0 : x >> (y & 15), 0);
	VTEST("lsl #imm", uint64_t, b64, uint64_t, svlsl_n_u64_x(pg, va, 13), x << 13, 0);
	VTEST("asrd", int32_t, b32, int32_t, svasrd_n_s32_x(pg, va, 3), (int32_t)(((int64_t)x + (x < 0 ? 7 : 0)) >> 3), 0);
	VTEST("lsr wide", uint32_t, b32, uint32_t, svlsr_wide_u32_x(pg, va, svdup_n_u64(19)), x >> 19, 0);
	VTEST("abs", int32_t, b32, int32_t, svabs_s32_x(pg, va), x < 0 ? (int32_t)-(uint32_t)x : x, 0);
	VTEST("neg", int8_t, b8, int8_t, svneg_s8_x(pg, va), (int8_t)-x, 0);
	VTEST("cnt", uint32_t, b32, uint32_t, svcnt_u32_x(pg, va), __builtin_popcount(x), 0);
	VTEST("clz", uint64_t, b64, uint64_t, svclz_u64_x(pg, va), x ? __builtin_clzll(x) : 64, 0);
	VTEST("cls", int32_t, b32, uint32_t, svcls_s32_x(pg, va), cls32(x), 0);
	VTEST("rbit", uint32_t, b32, uint32_t, svrbit_u32_x(pg, va), rbit32(x), 0);
	VTEST("revb", uint32_t, b32, uint32_t, svrevb_u32_x(pg, va), __builtin_bswap32(x), 0);
	VTEST("sxtb", int32_t, b32, int32_t, svextb_s32_x(pg, va), (int8_t)x, 0);
	VTEST("uxth", uint64_t, b64, uint64_t, svexth_u64_x(pg, va), (uint16_t)x, 0);
	VTEST("cnot", uint16_t, b16, uint16_t, svcnot_u16_x(pg, svand_n_u16_x(pg, va, 3)), (x & 3) == 0, 0);
	VTEST("add, merging", int32_t, b32, int32_t, svadd_s32_m(svand_b_z(pg, pg, odd32), va, vb), i % 2 ? (int32_t)((uint32_t)x + y) : x, 0);
	VTEST("mul, zeroing", int32_t, b32, int32_t, svmul_s32_z(svand_b_z(pg, pg, odd32), va, vb), i % 2 ? (int32_t)((uint32_t)x * y) : 0, 0);
	VTEST("cmplt", int32_t, b32, int32_t, svsel_s32(svcmplt_s32(pg, va, vb), svdup_n_s32(1), svdup_n_s32(0)), x < y, 0);
	VTEST("cmphi", uint16_t, b16, uint16_t, svsel_u16(svcmpgt_u16(pg, va, vb), svdup_n_u16(1), svdup_n_u16(0)), x > y, 0);
	VTEST("cmpeq #imm", int8_t, b8, int8_t, svsel_s8(svcmpeq_n_s8(pg, svand_n_s8_x(pg, va, 3), 2), svdup_n_s8(1), svdup_n_s8(0)), (x & 3) == 2, 0);
	VTEST("index", int32_t, b32, int32_t, svindex_s32(5 - 3 * i, -3), 5 - 3 * i, 0);
	VTEST("dup", int64_t, b64, int64_t, svdup_n_s64(-12345), -12345, 0);

	// The dot products, of four bytes each.
	int8_t a8[64], b8[64];
	int32_t acc[16], got[16], want[16];
	fill_bytes(a8, sizeof a8), fill_bytes(b8, sizeof b8), fill_bytes(acc, sizeof acc);
	for (int i = 0; i < 16; i += 4) {
		svbool_t all = svptrue_b8();
		svint8_t va = svld1_s8(all, a8 + 4 * i), vb = svld1_s8(all, b8 + 4 * i);
		svint32_t vacc = svld1_s32(svptrue_b32(), acc + i);
		svst1_s32(svptrue_b32(), got + i, svdot_s32(vacc, va, vb));
		for (int k = 0; k < 4; k++) {
			want[i + k] = acc[i + k];
			for (int j = 0; j < 4; j++)
				want[i + k] += a8[4 * (i + k) + j] * b8[4 * (i + k) + j];
		}
	}
	same("sdot", got, want, sizeof got);
	for (int i = 0; i < 16; i += 4) {
		svbool_t all = svptrue_b8();
		svuint8_t va = svld1_u8(all, (uint8_t *)a8 + 4 * i), vb = svld1_u8(all, (uint8_t *)b8 + 4 * i);
		svuint32_t vacc = svld1_u32(svptrue_b32(), (uint32_t *)acc + i);
		svst1_u32(svptrue_b32(), (uint32_t *)got + i, svdot_lane_u32(vacc, va, vb, 2));
		for (int k = 0; k < 4; k++) {
			uint32_t s = acc[i + k];
			for (int j = 0; j < 4; j++)
				s += (uint8_t)a8[4 * (i + k) + j] * (uint8_t)b8[4 * i + 8 + j];
			want[i + k] = s;
		}
	}
	same("udot (indexed)", got, want, sizeof got);

	// The reductions, of the whole array.
	int32_t a[N];
	uint8_t u[N];
	fill_int32_t(a), fill_uint8_t(u);
	int64_t sum = 0, wsum = 0;
	int32_t max = INT32_MIN, wmax = INT32_MIN;
	uint8_t min = 255, wmin = 255, and = 255, wand = 255;
	uint32_t eor = 0, weor = 0;
	uint64_t usum = 0, wusum = 0;
	for (int i = 0; i < N; i += 4) {
		svbool_t pg = svwhilelt_b32(i, N);
		svint32_t v = svld1_s32(pg, a + i);
		sum += svaddv_s32(pg, v);
		int32_t m = svmaxv_s32(pg, v);
		max = m > max ? m : max;
		eor ^= sveorv_u32(pg, svreinterpret_u32_s32(v));
	}
	for (int i = 0; i < N; i += 16) {
		svbool_t pg = svwhilelt_b8(i, N);
		svuint8_t v = svld1_u8(pg, u + i);
		usum += svaddv_u8(pg, v);
		uint8_t m = svminv_u8(pg, v);
		min = m < min ? m : min;
		and &= svandv_u8(pg, v);
	}
	for (int i = 0; i < N; i++) {
		wsum += a[i], wmax = a[i] > wmax ? a[i] : wmax, weor ^= a[i];
		wusum += u[i], wmin = u[i] < wmin ? u[i] : wmin, wand &= u[i];
	}
	if (sum != wsum || max != wmax || eor != weor || usum != wusum || min != wmin || and != wand)
		fail("reductions: saddv %lld/%lld smaxv %d/%d eorv %#x/%#x uaddv %llu/%llu uminv %u/%u andv %#x/%#x",
		     (long long)sum, (long long)wsum, max, wmax, eor, weor, (unsigned long long)usum,
		     (unsigned long long)wusum, min, wmin, and, wand);

	// The saturating increments by element counts.
	int32_t s32 = INT32_MAX - 20, inc[4] = {(int32_t)svqincw_n_s32(s32, 3), (int32_t)svqincw_pat_n_s32(s32, SV_VL3, 2),
						 (int32_t)svqdecd_n_s32(INT32_MIN + 3, 4), (int32_t)svqinch_n_u32(UINT32_MAX - 9, 2)};
	int32_t winc[4] = {INT32_MAX - 8, INT32_MAX - 14, INT32_MIN, -1};
	same("sqincw, sqdecd, uqinch", inc, winc, sizeof inc);
	int64_t cnt[3] = {svcntw_pat(SV_VL3), svcntd_pat(SV_VL4), svcnth_pat(SV_POW2)};
	int64_t wcnt[3] = {3, 0, 8};
	same("cntw, cntd, cnth with a pattern", cnt, wcnt, sizeof cnt);
}

// --- Permutes and predicates ------------------------------------------------

static uint16_t bits_of(svbool_t p)
{
	uint8_t t[16];
	uint16_t r = 0;
	svst1_u8(svptrue_b8(), t, svsel_u8(p, svdup_n_u8(1), svdup_n_u8(0)));
	for (int k = 0; k < 16; k++)
		r |= t[k] << k;
	return r;
}

static svbool_t pred_of(uint16_t bits)
{
	uint8_t t[16];
	for (int k = 0; k < 16; k++)
		t[k] = bits >> k & 1;
	return svcmpne_n_u8(svptrue_b8(), svld1_u8(svptrue_b8(), t), 0);
}

static void permute(void)
{
	for (int r = 0; r < 200; r++) {
		uint32_t a[4], b[4], idx[4], act[4], got[4], want[4];
		uint16_t h[8];
		fill_bytes(a, sizeof a), fill_bytes(b, sizeof b), fill_bytes(h, sizeof h);
		for (int k = 0; k < 4; k++)
			idx[k] = next() % 9, act[k] = next() & 1;
		svbool_t all = svptrue_b32(), pg = svcmpne_n_u32(all, svld1_u32(all, act), 0);
		svuint32_t va = svld1_u32(all, a), vb = svld1_u32(all, b);
		int firsta = -1, lasta = -1;
		for (int k = 0; k < 4; k++)
			if (act[k])
				lasta = k, firsta = firsta < 0 ? k : firsta;
#define PERM(name, expr, ref) do {                                    \
		svst1_u32(all, got, (expr));                          \
		for (int k = 0; k < 4; k++)                           \
			want[k] = (ref);                              \
		same(name, got, want, sizeof got);                    \
	} while (0)
		PERM("tbl", svtbl_u32(va, svld1_u32(all, idx)), idx[k] < 4 ? a[idx[k]] : 0);
		PERM("zip1", svzip1_u32(va, vb), k & 1 ? b[k / 2] : a[k / 2]);
		PERM("zip2", svzip2_u32(va, vb), k & 1 ? b[2 + k / 2] : a[2 + k / 2]);
		PERM("uzp1", svuzp1_u32(va, vb), k < 2 ? a[2 * k] : b[2 * k - 4]);
		PERM("uzp2", svuzp2_u32(va, vb), k < 2 ? a[2 * k + 1] : b[2 * k - 3]);
		PERM("trn1", svtrn1_u32(va, vb), k & 1 ? b[k - 1] : a[k]);
		PERM("trn2", svtrn2_u32(va, vb), k & 1 ? b[k] : a[k + 1]);
		PERM("rev", svrev_u32(va), a[3 - k]);
		PERM("ext", svext_u32(va, vb, 3), k < 1 ? a[k + 3] : b[k - 1]);
		PERM("dup (indexed)", svdup_lane_u32(va, idx[0]), idx[0] < 4 ? a[idx[0]] : 0);
		PERM("sel", svsel_u32(pg, va, vb), act[k] ? a[k] : b[k]);
		PERM("insr", svinsr_n_u32(va, b[0]), k ? a[k - 1] : b[0]);
		PERM("revh", svrevh_u32_x(all, va), a[k] << 16 | a[k] >> 16);
		uint32_t w[8];
		int n = 0;
		if (firsta >= 0)
			for (int k = firsta; k <= lasta; k++)
				w[n++] = a[k];
		for (int k = 0; n < 4; k++)
			w[n++] = b[k];
		PERM("splice", svsplice_u32(pg, va, vb), w[k]);
		n = 0;
		for (int k = 0; k < 4; k++)
			if (act[k])
				w[n++] = a[k];
		while (n < 4)
			w[n++] = 0;
		PERM("compact", svcompact_u32(pg, va), w[k]);
		uint32_t last[4] = {svlasta_u32(pg, va), svlastb_u32(pg, va), svclasta_n_u32(pg, b[1], va), svclastb_n_u32(pg, b[1], va)};
		uint32_t wlast[4] = {a[(lasta + 1) % 4], a[(lasta + 4) % 4], lasta < 0 ? b[1] : a[(lasta + 1) % 4], lasta < 0 ? b[1] : a[lasta]};
		same("lasta, lastb, clasta, clastb", last, wlast, sizeof last);
		svuint16_t vh = svld1_u16(svptrue_b16(), h);
		PERM("uunpklo", svunpklo_u32(vh), h[k]);
		PERM("uunpkhi", svunpkhi_u32(vh), h[4 + k]);
		PERM("uzp1 of .H", svreinterpret_u32_u16(svuzp1_u16(vh, vh)), (uint32_t)h[(4 * k + 2) % 8] << 16 | h[4 * k % 8]);
	}
}

static int last_active(uint16_t pg, uint16_t a)
{
	for (int k = 15; k >= 0; k--)
		if (pg >> k & 1)
			return a >> k & 1;
	return 0;
}

static void predicates(void)
{
	for (int r = 0; r < 300; r++) {
		uint16_t g = next(), a = next(), b = next(), got[24], want[24];
		if (r % 4 == 0)
			a &= next();
		svbool_t pg = pred_of(g), pa = pred_of(a), pb = pred_of(b);
		uint16_t brka = 0, brkb = 0, pnext = 0, pfirst = a;
		for (int k = 0, done = 0; k < 16 && !done; k++)
			if (g >> k & 1)
				brka |= 1 << k, brkb |= (a >> k & 1 ? 0 : 1) << k, done = a >> k & 1;
		uint16_t brkpa = 0, brkpb = 0;
		for (int k = 0, done = 0; k < 16 && !done; k++)
			if (g >> k & 1)
				brkpa |= 1 << k, brkpb |= (b >> k & 1 ? 0 : 1) << k, done = b >> k & 1;
		if (!last_active(g, a))
			brkpa = brkpb = 0;
		for (int k = 0; k < 16; k++)
			if (g >> k & 1) {
				pfirst |= 1 << k;
				break;
			}
		int top = a ? 31 - __builtin_clz(a) : -1;
		for (int k = top + 1; k < 16; k++)
			if (g >> k & 1) {
				pnext = 1 << k;
				break;
			}
		uint16_t zip1 = 0, uzp1 = 0, trn1 = 0, rev = 0, rev32 = 0;
		for (int k = 0; k < 16; k++) {
			zip1 |= ((k & 1 ? b : a) >> (k / 2) & 1) << k;
			uzp1 |= ((k < 8 ? a >> 2 * k : b >> (2 * k - 16)) & 1) << k;
			trn1 |= ((k & 1 ? b >> (k - 1) : a >> k) & 1) << k;
			rev |= (a >> (15 - k) & 1) << k;
			rev32 |= (a >> (4 * (3 - k / 4) + k % 4) & 1) << k;
		}
		int n = 0;
		got[n] = bits_of(svbrka_b_z(pg, pa)), want[n++] = brka;
		got[n] = bits_of(svbrkb_b_z(pg, pa)), want[n++] = brkb;
		got[n] = bits_of(svbrka_b_m(pb, pg, pa)), want[n++] = (brka & g) | (b & ~g);
		got[n] = bits_of(svbrkn_b_z(pg, pa, pb)), want[n++] = last_active(g, a) ? b : 0;
		got[n] = bits_of(svbrkpa_b_z(pg, pa, pb)), want[n++] = brkpa;
		got[n] = bits_of(svbrkpb_b_z(pg, pa, pb)), want[n++] = brkpb;
		got[n] = bits_of(svpfirst_b(pg, pa)), want[n++] = pfirst;
		got[n] = bits_of(svpnext_b8(pg, pa)), want[n++] = pnext;
		got[n] = svcntp_b8(pg, pa), want[n++] = __builtin_popcount(g & a);
		got[n] = svcntp_b32(pg, pa), want[n++] = __builtin_popcount(g & a & 0x1111);
		got[n] = svptest_any(pg, pa) | svptest_first(pg, pa) << 1 | svptest_last(pg, pa) << 2;
		want[n++] = !!(g & a) | (g ? a >> __builtin_ctz(g) & 1 : 0) << 1 | last_active(g, a) << 2;
		got[n] = bits_of(svand_b_z(pg, pa, pb)), want[n++] = g & a & b;
		got[n] = bits_of(svorr_b_z(pg, pa, pb)), want[n++] = g & (a | b);
		got[n] = bits_of(sveor_b_z(pg, pa, pb)), want[n++] = g & (a ^ b);
		got[n] = bits_of(svbic_b_z(pg, pa, pb)), want[n++] = g & a & ~b;
		got[n] = bits_of(svorn_b_z(pg, pa, pb)), want[n++] = g & (a | ~b);
		got[n] = bits_of(svnand_b_z(pg, pa, pb)), want[n++] = g & ~(a & b);
		got[n] = bits_of(svnor_b_z(pg, pa, pb)), want[n++] = g & ~(a | b);
		got[n] = bits_of(svsel_b(pg, pa, pb)), want[n++] = (g & a) | (~g & b);
		got[n] = bits_of(svzip1_b8(pa, pb)), want[n++] = zip1;
		got[n] = bits_of(svuzp1_b8(pa, pb)), want[n++] = uzp1;
		got[n] = bits_of(svtrn1_b8(pa, pb)), want[n++] = trn1;
		got[n] = bits_of(svrev_b8(pa)), want[n++] = rev;
		got[n] = bits_of(svrev_b32(pa)), want[n++] = rev32;
		same("brka, brkb, brkn, brkpa, brkpb, pfirst, pnext, cntp, ptest, and, ..., rev", got, want, sizeof got);
	}
	// WHILELT and the others, with their wrapping counters.
	static const int64_t from[] = {0, 5, -3, 14, INT32_MAX - 2, INT32_MIN, -1, 100};
	static const int64_t to[] = {0, 9, 2, 20, INT32_MAX, INT32_MAX, 3, 7};
	for (int t = 0; t < 8; t++) {
		int32_t i = from[t], j = to[t];
		uint16_t got[4], want[4] = {0, 0, 0, 0};
		got[0] = bits_of(svwhilelt_b8(i, j));
		got[1] = bits_of(svwhilele_b16(i, j));
		got[2] = bits_of(svwhilelt_b32((uint32_t)i, (uint32_t)j));
		got[3] = bits_of(svwhilele_b64((uint32_t)i, (uint32_t)j));
		for (int e = 0, l0 = 1, l1 = 1, l2 = 1, l3 = 1; e < 16; e++) {
			int32_t x = (int32_t)((uint32_t)i + e);
			l0 = l0 && x < j;
			want[0] |= l0 << e;
			if (e < 8)
				l1 = l1 && x <= j, want[1] |= l1 << 2 * e;
			if (e < 4)
				l2 = l2 && (uint32_t)x < (uint32_t)j, want[2] |= l2 << 4 * e;
			if (e < 2)
				l3 = l3 && (uint32_t)x <= (uint32_t)j, want[3] |= l3 << 8 * e;
		}
		same("whilelt, whilele, whilelo, whilels", got, want, sizeof got);
	}
	uint16_t pat[4] = {bits_of(svptrue_pat_b8(SV_VL7)), bits_of(svptrue_pat_b16(SV_POW2)), bits_of(svptrue_pat_b32(SV_MUL3)),
			   bits_of(svptrue_pat_b8(SV_VL32))};
	uint16_t wpat[4] = {0x7f, 0x5555, 0x111, 0};
	same("ptrue with a pattern", pat, wpat, sizeof pat);
}

// --- Floating point --------------------------------------------------------

#define BF16_DOT(name, sv, neon) do {                                                        \
	float acc[4], got[4], want[4], f[16];                                                \
	for (int k = 0; k < 4; k++) acc[k] = specialf();                                     \
	for (int k = 0; k < 16; k++) f[k] = specialf() * (next() % 3 ? 1.0f : 1e-38f);      \
	bfloat16x8_t x = vcvtq_high_bf16_f32(vcvtq_low_bf16_f32(vld1q_f32(f)), vld1q_f32(f + 4)); \
	bfloat16x8_t y = vcvtq_high_bf16_f32(vcvtq_low_bf16_f32(vld1q_f32(f + 8)), vld1q_f32(f + 12)); \
	bfloat16_t xb[8], yb[8];                                                             \
	vst1q_bf16(xb, x), vst1q_bf16(yb, y);                                                \
	begin_fp();                                                                          \
	svbfloat16_t sx = svld1_bf16(svptrue_b16(), xb), sy = svld1_bf16(svptrue_b16(), yb); \
	svfloat32_t sacc = svld1_f32(svptrue_b32(), acc);                                    \
	(void)sx, (void)sy, (void)sacc;                                                      \
	svst1_f32(svptrue_b32(), got, (sv));                                                 \
	uint64_t fg = mid_fp();                                                              \
	float32x4_t vacc = vld1q_f32(acc);                                                   \
	(void)vacc;                                                                          \
	vst1q_f32(want, (neon));                                                             \
	uint64_t fw = end_fp();                                                              \
	check(name, got, want, sizeof got, 4, fg, fw);                                       \
} while (0)

#define CPLX(name, sv, neon) do {                                                            \
	float a[4], b[4], c[4], got[4], want[4];                                             \
	for (int k = 0; k < 4; k++) a[k] = specialf(), b[k] = specialf(), c[k] = specialf(); \
	begin_fp();                                                                          \
	svbool_t all = svptrue_b32();                                                        \
	svfloat32_t sa = svld1_f32(all, a), sb = svld1_f32(all, b), sc = svld1_f32(all, c);  \
	(void)sc;                                                                            \
	svst1_f32(all, got, (sv));                                                           \
	uint64_t fg = mid_fp();                                                              \
	float32x4_t na = vld1q_f32(a), nb = vld1q_f32(b), nc = vld1q_f32(c);                 \
	(void)nc;                                                                            \
	vst1q_f32(want, (neon));                                                             \
	uint64_t fw = end_fp();                                                              \
	check(name, got, want, sizeof got, 4, fg, fw);                                       \
} while (0)

static void floating(void)
{
	// Single precision. The unpredicated instructions have 1.0 in the
	// elements past the end, which raises no exception.
	svfloat32_t one = svdup_n_f32(1);
	VTEST("fadd", float, b32, float, svadd_f32_x(pg, va, vb), s_fadd(x, y), 1);
	VTEST("fsub", float, b32, float, svsub_f32_x(pg, va, vb), s_fsub(x, y), 1);
	VTEST("fsubr", float, b32, float, svsubr_f32_x(pg, va, vb), s_fsub(y, x), 1);
	VTEST("fmul", float, b32, float, svmul_f32_x(pg, va, vb), s_fmul(x, y), 1);
	VTEST("fdiv", float, b32, float, svdiv_f32_x(pg, va, vb), s_fdiv(x, y), 1);
	VTEST("fdivr", float, b32, float, svdivr_f32_x(pg, va, vb), s_fdiv(y, x), 1);
	VTEST("fmax", float, b32, float, svmax_f32_x(pg, va, vb), s_fmax(x, y), 1);
	VTEST("fmin", float, b32, float, svmin_f32_x(pg, va, vb), s_fmin(x, y), 1);
	VTEST("fmaxnm", float, b32, float, svmaxnm_f32_x(pg, va, vb), s_fmaxnm(x, y), 1);
	VTEST("fminnm", float, b32, float, svminnm_f32_x(pg, va, vb), s_fminnm(x, y), 1);
	VTEST("fabd", float, b32, float, svabd_f32_x(pg, va, vb), s_fabd(x, y), 1);
	VTEST("fmulx", float, b32, float, svmulx_f32_x(pg, va, vb), s_fmulx(x, y), 1);
	VTEST("frecps", float, b32, float, svrecps_f32(svsel_f32(pg, va, one), svsel_f32(pg, vb, one)), s_frecps(x, y), 1);
	VTEST("frsqrts", float, b32, float, svrsqrts_f32(svsel_f32(pg, va, one), svsel_f32(pg, vb, one)), s_frsqrts(x, y), 1);
	VTEST("fmla", float, b32, float, svmla_f32_x(pg, va, vb, vc), s_fmadd(y, z, x), 1);
	VTEST("fmls", float, b32, float, svmls_f32_x(pg, va, vb, vc), s_fmsub(y, z, x), 1);
	VTEST("fnmla", float, b32, float, svnmla_f32_x(pg, va, vb, vc), s_fnmadd(y, z, x), 1);
	VTEST("fnmls", float, b32, float, svnmls_f32_x(pg, va, vb, vc), s_fnmsub(y, z, x), 1);
	VTEST("fmad", float, b32, float, svmad_f32_x(pg, va, vb, vc), s_fmadd(x, y, z), 1);
	VTEST("fmla (indexed)", float, b32, float, svmla_lane_f32(va, vb, vc, 1), s_fmadd(y, c[i / 4 * 4 + 1], x), 1);
	VTEST("fmul #imm", float, b32, float, svmul_n_f32_x(pg, va, 0.5f), s_fmul(x, 0.5f), 1);
	VTEST("fmaxnm #imm", float, b32, float, svmaxnm_n_f32_x(pg, va, 1.0f), s_fmaxnm(x, 1.0f), 1);
	VTEST("fsqrt", float, b32, float, svsqrt_f32_x(pg, va), s_fsqrt(x), 1);
	VTEST("fabs", float, b32, float, svabs_f32_x(pg, va), s_fabs(x), 1);
	VTEST("fneg", float, b32, float, svneg_f32_x(pg, va), s_fneg(x), 1);
	VTEST("frintn", float, b32, float, svrintn_f32_x(pg, va), s_frintn(x), 1);
	VTEST("frintm", float, b32, float, svrintm_f32_x(pg, va), s_frintm(x), 1);
	VTEST("frintp", float, b32, float, svrintp_f32_x(pg, va), s_frintp(x), 1);
	VTEST("frintz", float, b32, float, svrintz_f32_x(pg, va), s_frintz(x), 1);
	VTEST("frinta", float, b32, float, svrinta_f32_x(pg, va), s_frinta(x), 1);
	VTEST("frintx", float, b32, float, svrintx_f32_x(pg, va), s_frintx(x), 1);
	VTEST("frinti", float, b32, float, svrinti_f32_x(pg, va), s_frinti(x), 1);
	VTEST("frecpe", float, b32, float, svrecpe_f32(svsel_f32(pg, va, one)), s_frecpe(x), 1);
	VTEST("frsqrte", float, b32, float, svrsqrte_f32(svsel_f32(pg, va, one)), s_frsqrte(x), 1);
	VTEST("frecpx", float, b32, float, svrecpx_f32_x(pg, va), s_frecpx(x), 1);
	VTEST("fcmeq", float, b32, uint32_t, svsel_u32(svcmpeq_f32(pg, va, vb), svdup_n_u32(1), svdup_n_u32(0)), MASK(float, s_fcmeq, x, y), 1);
	VTEST("fcmge", float, b32, uint32_t, svsel_u32(svcmpge_f32(pg, va, vb), svdup_n_u32(1), svdup_n_u32(0)), MASK(float, s_fcmge, x, y), 1);
	VTEST("fcmgt", float, b32, uint32_t, svsel_u32(svcmpgt_f32(pg, va, vb), svdup_n_u32(1), svdup_n_u32(0)), MASK(float, s_fcmgt, x, y), 1);
	VTEST("fcmuo", float, b32, uint32_t, svsel_u32(svcmpuo_f32(pg, va, vb), svdup_n_u32(1), svdup_n_u32(0)), x != x || y != y, 0);
	VTEST("facge", float, b32, uint32_t, svsel_u32(svacge_f32(pg, va, vb), svdup_n_u32(1), svdup_n_u32(0)), MASK(float, s_facge, x, y), 1);
	VTEST("fcmlt #0", float, b32, uint32_t, svsel_u32(svcmplt_n_f32(pg, va, 0), svdup_n_u32(1), svdup_n_u32(0)), MASK(float, s_fcmgt, 0.0f, x), 1);
	VTEST("fcvtzs", float, b32, int32_t, svcvt_s32_f32_x(pg, va), cvt_ws(x), 1);
	VTEST("fcvtzu", float, b32, uint32_t, svcvt_u32_f32_x(pg, va), cvt_wus(x), 1);
	VTEST("scvtf", int32_t, b32, float, svcvt_f32_s32_x(pg, va), scvt_sw(x), 1);
	VTEST("ucvtf", uint32_t, b32, float, svcvt_f32_u32_x(pg, va), ucvt_sw(x), 1);

	// Half precision, and double.
	VTEST("fadd .H", __fp16, b16, __fp16, svadd_f16_x(pg, va, vb), h_fadd(x, y), 1);
	VTEST("fmul .H", __fp16, b16, __fp16, svmul_f16_x(pg, va, vb), h_fmul(x, y), 1);
	VTEST("fdiv .H", __fp16, b16, __fp16, svdiv_f16_x(pg, va, vb), h_fdiv(x, y), 1);
	VTEST("fmin .H", __fp16, b16, __fp16, svmin_f16_x(pg, va, vb), h_fmin(x, y), 1);
	VTEST("fmla .H", __fp16, b16, __fp16, svmla_f16_x(pg, va, vb, vc), h_fmadd(y, z, x), 1);
	VTEST("fsqrt .H", __fp16, b16, __fp16, svsqrt_f16_x(pg, va), h_fsqrt(x), 1);
	VTEST("frecpe .H", __fp16, b16, __fp16, svrecpe_f16(svsel_f16(pg, va, svdup_n_f16(1))), h_frecpe(x), 1);
	VTEST("frinta .H", __fp16, b16, __fp16, svrinta_f16_x(pg, va), h_frinta(x), 1);
	VTEST("fcvtzs .H", __fp16, b16, int16_t, svcvt_s16_f16_x(pg, va), (int16_t)(cvt_wh(x) > INT16_MAX ? INT16_MAX : cvt_wh(x) < INT16_MIN ? INT16_MIN : cvt_wh(x)), 0);
	VTEST("scvtf .H", int16_t, b16, __fp16, svcvt_f16_s16_x(pg, va), scvt_hw(x), 1);
	VTEST("fadd .D", double, b64, double, svadd_f64_x(pg, va, vb), d_fadd(x, y), 1);
	VTEST("fdiv .D", double, b64, double, svdiv_f64_x(pg, va, vb), d_fdiv(x, y), 1);
	VTEST("fmaxnm .D", double, b64, double, svmaxnm_f64_x(pg, va, vb), d_fmaxnm(x, y), 1);
	VTEST("fnmls .D", double, b64, double, svnmls_f64_x(pg, va, vb, vc), d_fnmsub(y, z, x), 1);
	VTEST("fsqrt .D", double, b64, double, svsqrt_f64_x(pg, va), d_fsqrt(x), 1);
	VTEST("frsqrte .D", double, b64, double, svrsqrte_f64(svsel_f64(pg, va, svdup_n_f64(1))), d_frsqrte(x), 1);
	VTEST("frintx .D", double, b64, double, svrintx_f64_x(pg, va), d_frintx(x), 1);
	VTEST("fcvtzs .D", double, b64, int64_t, svcvt_s64_f64_x(pg, va), cvt_xd(x), 1);
	VTEST("scvtf .D", int64_t, b64, double, svcvt_f64_s64_x(pg, va), scvt_dx(x), 1);

	// The conversions between element sizes, in the elements of the larger.
	VTEST("fcvt .H of .S", float, b32, uint32_t, svreinterpret_u32_f16(svcvt_f16_f32_x(pg, va)), bits_h(cvt_hs(x)), 1);
	VTEST("fcvt .S of .H", h32_t, b32, float, svcvt_f32_f16_x(pg, svreinterpret_f16_u32(va)), cvt_sh(h_of(x)), 1);
	VTEST("fcvt .D of .S", s64_t, b64, double, svcvt_f64_f32_x(pg, svreinterpret_f32_u64(va)), cvt_ds(s_of(x)), 1);
	VTEST("fcvt .S of .D", double, b64, uint64_t, svreinterpret_u64_f32(svcvt_f32_f64_x(pg, va)), bits_s(cvt_sd(x)), 1);
	VTEST("fcvtzs .S of .D", double, b64, int64_t, svreinterpret_s64_s32(svcvt_s32_f64_x(pg, va)), (int64_t)cvt_wd(x), 1);
	VTEST("scvtf .D of .S", int64_t, b64, double, svcvt_f64_s32_x(pg, svreinterpret_s32_s64(va)), scvt_dw((int32_t)x), 1);

	// The reductions: FADDV, FMAXV and the others as a tree, with the identity
	// in place of inactive elements; FADDA in order.
	for (int r = 0; r < 64; r++) {
		float a[4], init = specialf(), got[6], want[6];
		__fp16 h[8], hgot[2], hwant[2];
		uint32_t act[4];
		uint16_t hact[8];
		fill_float(a);
		fill___fp16(h);
		for (int k = 0; k < 4; k++)
			act[k] = next() & 1;
		for (int k = 0; k < 8; k++)
			hact[k] = next() & 1;
		begin_fp();
		svbool_t pg = svcmpne_n_u32(svptrue_b32(), svld1_u32(svptrue_b32(), act), 0);
		svbool_t hpg = svcmpne_n_u16(svptrue_b16(), svld1_u16(svptrue_b16(), hact), 0);
		svfloat32_t v = svld1_f32(svptrue_b32(), a);
		svfloat16_t hv = svld1_f16(svptrue_b16(), h);
		got[0] = svaddv_f32(pg, v), got[1] = svadda_f32(pg, init, v);
		got[2] = svmaxv_f32(pg, v), got[3] = svminv_f32(pg, v);
		got[4] = svmaxnmv_f32(pg, v), got[5] = svminnmv_f32(pg, v);
		hgot[0] = svaddv_f16(hpg, hv), hgot[1] = svadda_f16(hpg, h[0], hv);
		uint64_t fg = mid_fp();
		float e[4][4], acc = init, dn;
		uint32_t dnbits = fpcr_mode & 2 ? 0xffc00000 : 0x7fc00000;	// FPCR.AH is its sign
		memcpy(&dn, &dnbits, 4);
		const float id[4] = {0.0f, -INFINITY, INFINITY, dn};
		for (int t = 0; t < 4; t++)
			for (int k = 0; k < 4; k++)
				e[t][k] = act[k] ? a[k] : id[t];
		want[0] = s_fadd(s_fadd(e[0][0], e[0][1]), s_fadd(e[0][2], e[0][3]));
		for (int k = 0; k < 4; k++)
			if (act[k])
				acc = s_fadd(acc, a[k]);
		want[1] = acc;
		want[2] = s_fmax(s_fmax(e[1][0], e[1][1]), s_fmax(e[1][2], e[1][3]));
		want[3] = s_fmin(s_fmin(e[2][0], e[2][1]), s_fmin(e[2][2], e[2][3]));
		want[4] = s_fmaxnm(s_fmaxnm(e[3][0], e[3][1]), s_fmaxnm(e[3][2], e[3][3]));
		want[5] = s_fminnm(s_fminnm(e[3][0], e[3][1]), s_fminnm(e[3][2], e[3][3]));
		__fp16 he[8], hacc = h[0];
		for (int k = 0; k < 8; k++)
			he[k] = hact[k] ? h[k] : (__fp16)0.0f;
		hwant[0] = h_fadd(h_fadd(h_fadd(he[0], he[1]), h_fadd(he[2], he[3])), h_fadd(h_fadd(he[4], he[5]), h_fadd(he[6], he[7])));
		for (int k = 0; k < 8; k++)
			if (hact[k])
				hacc = h_fadd(hacc, h[k]);
		hwant[1] = hacc;
		uint64_t fw = end_fp();
		check("faddv, fadda, fmaxv, fminv, fmaxnmv, fminnmv", got, want, sizeof got, 4, fg, fw);
		check("faddv .H, fadda .H", hgot, hwant, sizeof hgot, 2, 0, 0);
	}

	// FCADD and FCMLA, and the BF16 forms, against AdvSIMD's.
	svbool_t all = svptrue_b32();
	CPLX("fcadd #90", svcadd_f32_x(all, sa, sb, 90), vcaddq_rot90_f32(na, nb));
	CPLX("fcadd #270", svcadd_f32_x(all, sa, sb, 270), vcaddq_rot270_f32(na, nb));
	CPLX("fcmla #0", svcmla_f32_x(all, sc, sa, sb, 0), vcmlaq_f32(nc, na, nb));
	CPLX("fcmla #90", svcmla_f32_x(all, sc, sa, sb, 90), vcmlaq_rot90_f32(nc, na, nb));
	CPLX("fcmla #180", svcmla_f32_x(all, sc, sa, sb, 180), vcmlaq_rot180_f32(nc, na, nb));
	CPLX("fcmla #270", svcmla_f32_x(all, sc, sa, sb, 270), vcmlaq_rot270_f32(nc, na, nb));
	CPLX("fcmla (indexed)", svcmla_lane_f32(sc, sa, sb, 1, 90), vcmlaq_rot90_laneq_f32(nc, na, nb, 1));
	for (int r = 0; r < 64; r++) {
		BF16_DOT("bfdot", svbfdot_f32(sacc, sx, sy), vbfdotq_f32(vacc, x, y));
		BF16_DOT("bfdot (indexed)", svbfdot_lane_f32(sacc, sx, sy, 2), vbfdotq_laneq_f32(vacc, x, y, 2));
		BF16_DOT("bfmmla", svbfmmla_f32(sacc, sx, sy), vbfmmlaq_f32(vacc, x, y));
		BF16_DOT("bfmlalb", svbfmlalb_f32(sacc, sx, sy), vbfmlalbq_f32(vacc, x, y));
		BF16_DOT("bfmlalt", svbfmlalt_f32(sacc, sx, sy), vbfmlaltq_f32(vacc, x, y));
		BF16_DOT("bfmlalt (indexed)", svbfmlalt_lane_f32(sacc, sx, sy, 5), vbfmlaltq_laneq_f32(vacc, x, y, 5));
	}
	VTEST("bfcvt", float, b32, uint32_t, svreinterpret_u32_bf16(svcvt_bf16_f32_x(pg, va)),
	      ({ bfloat16_t h_ = vcvth_bf16_f32(x); uint16_t b_; memcpy(&b_, &h_, 2); (uint32_t)b_; }), 1);
	VTEST("bfcvtnt", float, b32, uint32_t, svreinterpret_u32_bf16(svcvtnt_bf16_f32_m(svreinterpret_bf16_u32(svdup_n_u32(0x1234)), pg, va)),
	      ({ bfloat16_t h_ = vcvth_bf16_f32(x); uint16_t b_; memcpy(&b_, &h_, 2); (uint32_t)b_ << 16 | 0x1234; }), 1);
}

// --- Loads and stores -------------------------------------------------------

static void memory(void)
{
	static uint8_t src[1024] __attribute__((aligned(16))), got[1024], want[1024];
	fill_bytes(src, sizeof src);

	// LD3B into three registers, and the round trips of the others.
	memset(got, 0, sizeof got), memset(want, 0, sizeof want);
	for (int i = 0; i < 100; i += 16) {
		svbool_t pg = svwhilelt_b8(i, 100);
		svuint8x3_t t = svld3_u8(pg, src + 3 * i);
		svst1_u8(pg, got + i, svget3_u8(t, 0));
		svst1_u8(pg, got + 100 + i, svget3_u8(t, 1));
		svst1_u8(pg, got + 200 + i, svget3_u8(t, 2));
	}
	for (int i = 0; i < 100; i++)
		for (int j = 0; j < 3; j++)
			want[100 * j + i] = src[3 * i + j];
	same("ld3b", got, want, sizeof got);
#define ROUND_TRIP(T, W, K, n) do {                                                            \
	memset(got, 0, sizeof got), memset(want, 0, sizeof want);                              \
	for (int i = 0; i < (n); i += svcntb() / sizeof(T)) {                                  \
		svbool_t pg = svwhilelt_##W(i, (n));                                           \
		svst##K(pg, (T *)got + K * i, svld##K(pg, (T *)src + K * i));                  \
	}                                                                                      \
	memcpy(want, src, (n) * K * sizeof(T));                                                \
	same("ld" #K " and st" #K " of " #T, got, want, sizeof got);                          \
} while (0)
	ROUND_TRIP(uint16_t, b16, 2, 51);
	ROUND_TRIP(uint32_t, b32, 4, 23);
	ROUND_TRIP(uint64_t, b64, 3, 13);
	ROUND_TRIP(uint8_t, b8, 4, 61);

	// ST4W of four registers, interleaved.
	memset(got, 0, sizeof got), memset(want, 0, sizeof want);
	for (int i = 0; i < 10; i += 4) {
		svbool_t pg = svwhilelt_b32(i, 10);
		const uint32_t *s = (const uint32_t *)src;
		svst4_u32(pg, (uint32_t *)got + 4 * i,
			  svcreate4_u32(svld1_u32(pg, s + i), svld1_u32(pg, s + 16 + i), svld1_u32(pg, s + 32 + i), svld1_u32(pg, s + 48 + i)));
	}
	for (int i = 0; i < 10; i++)
		for (int j = 0; j < 4; j++)
			memcpy(want + 4 * (4 * i + j), src + 4 * (16 * j + i), 4);
	same("st4w", got, want, sizeof got);

	// Gathers, of each kind of address.
	uint8_t *mid = src + 512;
	int32_t idx[N];
	uint32_t uidx[N];
	int64_t idx64[N];
	uint64_t off64[N], base64[N];
	uint32_t base32[N];
	for (int i = 0; i < N; i++) {
		idx[i] = (int32_t)(next() % 120) - 60;
		uidx[i] = next() % 200;
		idx64[i] = (int64_t)(next() % 100) - 50;
		off64[i] = next() % 500;
		base64[i] = (uint64_t)(src + next() % 900);
		base32[i] = (uint32_t)(uintptr_t)(src + next() % 900);
	}
#define GATHER(name, T, W, sv, ref) do {                                                       \
	static T got[N], want[N];                                                              \
	for (int i = 0; i < N; i += svcntb() / sizeof(T)) {                                    \
		svbool_t pg = svwhilelt_##W(i, N);                                             \
		svst1(pg, got + i, (sv));                                                      \
	}                                                                                      \
	for (int i = 0; i < N; i++)                                                            \
		want[i] = (ref);                                                               \
	same(name, got, want, sizeof got);                                                     \
} while (0)
#define AT(T, p) ({ T v_; memcpy(&v_, (p), sizeof v_); v_; })
	GATHER("ld1w of a gather, sxtw #2", uint32_t, b32, svld1_gather_s32index_u32(pg, (uint32_t *)mid, svld1_s32(pg, idx + i)),
	       AT(uint32_t, mid + 4 * idx[i]));
	GATHER("ld1sb of a gather, sxtw", int32_t, b32, svld1sb_gather_s32offset_s32(pg, (int8_t *)mid, svld1_s32(pg, idx + i)),
	       (int8_t)mid[idx[i]]);
	GATHER("ld1h of a gather, uxtw #1", uint32_t, b32, svld1uh_gather_u32index_u32(pg, (uint16_t *)src, svld1_u32(pg, uidx + i)),
	       AT(uint16_t, src + 2 * uidx[i]));
	GATHER("ld1d of a gather, unscaled", uint64_t, b64, svld1_gather_u64offset_u64(pg, (uint64_t *)src, svld1_u64(pg, off64 + i)),
	       AT(uint64_t, src + off64[i]));
	GATHER("ld1sw of a gather, lsl #2", int64_t, b64, svld1sw_gather_s64index_s64(pg, (int32_t *)mid, svld1_s64(pg, idx64 + i)),
	       AT(int32_t, mid + 4 * idx64[i]));
	GATHER("ld1d of a gather of vector bases", uint64_t, b64, svld1_gather_u64base_offset_u64(pg, svld1_u64(pg, base64 + i), 16),
	       AT(uint64_t, (uint8_t *)base64[i] + 16));
	GATHER("ld1w of a gather of 32-bit vector bases", uint32_t, b32,
	       svld1_gather_u32base_offset_u32(pg, svld1_u32(pg, base32 + i), 4), AT(uint32_t, (uint8_t *)(uintptr_t)base32[i] + 4));
	GATHER("ld1sb", int16_t, b16, svld1sb_s16(pg, (int8_t *)src + i), (int8_t)src[i]);
	GATHER("ld1h", uint32_t, b32, svld1uh_u32(pg, (uint16_t *)src + i), AT(uint16_t, src + 2 * i));
	GATHER("ld1sw", int64_t, b64, svld1sw_s64(pg, (int32_t *)src + i), AT(int32_t, src + 4 * i));
	GATHER("ld1w, vnum", uint32_t, b32, svld1_vnum_u32(pg, (uint32_t *)src + i, 3), AT(uint32_t, src + 4 * (i + 12)));
	GATHER("ldnt1d", uint64_t, b64, svldnt1_u64(pg, (uint64_t *)src + i), AT(uint64_t, src + 8 * i));
	GATHER("ld1rqw", uint32_t, b32, svld1rq_u32(svwhilelt_b32(0, 3), (uint32_t *)src + 5), i % 4 < 3 ? AT(uint32_t, src + 20 + 4 * (i % 4)) : 0);
	uint32_t r32[4];
	uint64_t r64[2];
	svuint32_t z32;
	svuint64_t z64;
	__asm__("ld1rh {%0.s}, %1/z, [%2, #6]" : "=w"(z32) : "Upl"(svdupq_n_b32(1, 0, 1, 1)), "r"(src));
	svst1_u32(svptrue_b32(), r32, z32);
	uint32_t w32[4] = {AT(uint16_t, src + 6), 0, AT(uint16_t, src + 6), AT(uint16_t, src + 6)};
	same("ld1rh", r32, w32, sizeof r32);
	__asm__("ld1rsb {%0.d}, %1/z, [%2, #63]" : "=w"(z64) : "Upl"(svptrue_b64()), "r"(src));
	svst1_u64(svptrue_b64(), r64, z64);
	uint64_t w64[2] = {(uint64_t)(int8_t)src[63], (uint64_t)(int8_t)src[63]};
	same("ld1rsb", r64, w64, sizeof r64);
	svprfb(svptrue_b8(), src, SV_PLDL1KEEP);
	svprfd_gather_u64base(svptrue_b64(), svdup_n_u64(0), SV_PSTL2STRM);	// prefetches do not fault

	// Scatters and truncating stores, in element order where they meet.
	static uint8_t dst[1024], wdst[1024];
#define SCATTER(name, T, W, sv, ref) do {                                                      \
	static T val[N];                                                                       \
	fill_bytes(val, sizeof val);                                                           \
	memset(dst, 0, sizeof dst), memset(wdst, 0, sizeof wdst);                              \
	for (int i = 0; i < N; i += svcntb() / sizeof(T)) {                                    \
		svbool_t pg = svwhilelt_##W(i, N);                                             \
		sv;                                                                            \
	}                                                                                      \
	for (int i = 0; i < N; i++) {                                                          \
		ref;                                                                           \
	}                                                                                      \
	same(name, dst, wdst, sizeof dst);                                                     \
} while (0)
	for (int i = 0; i < N; i++)
		uidx[i] %= 40, off64[i] %= 30;
	SCATTER("st1w of a scatter, uxtw #2", uint32_t, b32, svst1_scatter_u32index_u32(pg, (uint32_t *)dst, svld1_u32(pg, uidx + i), svld1_u32(pg, val + i)),
		memcpy(wdst + 4 * uidx[i], &val[i], 4));
	SCATTER("st1b of a scatter, unscaled", uint64_t, b64, svst1b_scatter_u64offset_u64(pg, dst, svld1_u64(pg, off64 + i), svld1_u64(pg, val + i)),
		wdst[off64[i]] = val[i]);
	SCATTER("st1h of a scatter, lsl #1", int64_t, b64, svst1h_scatter_s64index_s64(pg, (int16_t *)(dst + 200), svld1_s64(pg, idx64 + i), svld1_s64(pg, val + i)),
		memcpy(wdst + 200 + 2 * idx64[i], &val[i], 2));
	SCATTER("st1b", int32_t, b32, svst1b_s32(pg, (int8_t *)dst + i, svld1_s32(pg, val + i)), wdst[i] = val[i]);
	SCATTER("st1h", uint64_t, b64, svst1h_u64(pg, (uint16_t *)dst + i, svld1_u64(pg, val + i)), memcpy(wdst + 2 * i, &val[i], 2));
}

// --- What GCC vectorizes ------------------------------------------------------

#define KERNELS(A, s)                                                                          \
A void saxpy##s(int n, float a, const float *x, float *y) { for (int i = 0; i < n; i++) y[i] += a * x[i]; } \
A double dot##s(int n, const double *x, const double *y) { double r = 0; for (int i = 0; i < n; i++) r += x[i] * y[i]; return r; } \
A int abssum##s(int n, const int8_t *x) { int r = 0; for (int i = 0; i < n; i++) r += x[i] > 0 ? x[i] : -x[i]; return r; } \
A void gray##s(int n, const uint8_t *rgb, uint8_t *g) { for (int i = 0; i < n; i++) g[i] = (rgb[3 * i] * 77 + rgb[3 * i + 1] * 150 + rgb[3 * i + 2] * 29) >> 8; } \
A void diff##s(int n, const int *x, const int *y, int *z) { for (int i = 0; i < n; i++) if (x[i] > y[i]) z[i] = x[i] - y[i]; } \
A int imax##s(int n, const int *x) { int r = INT32_MIN; for (int i = 0; i < n; i++) r = x[i] > r ? x[i] : r; return r; } \
A void tofloat##s(int n, const int16_t *x, float *y) { for (int i = 0; i < n; i++) y[i] = x[i] * 0.25f; } \
A void pairs##s(int n, const int *x, int *y) { for (int i = 0; i < n; i++) y[i] = x[2 * i] - x[2 * i + 1]; } \
A void popshift##s(int n, const uint32_t *x, uint32_t *y) { for (int i = 0; i < n; i++) y[i] = __builtin_popcount(x[i]) + (x[i] >> (x[i] & 31)); } \
A void roots##s(int n, const double *x, double *y) { for (int i = 0; i < n; i++) y[i] = sqrt(x[i]) / (x[i] + 1); } \
A void reverse##s(int n, const uint16_t *x, uint16_t *y) { for (int i = 0; i < n; i++) y[i] = x[n - 1 - i]; } \
A void halves##s(int n, const __fp16 *x, __fp16 *y) { for (int i = 0; i < n; i++) y[i] = (_Float16)y[i] + (_Float16)x[i] * (_Float16)x[i]; } \
A void lookup##s(int n, const int *idx, const float *t, float *y) { for (int i = 0; i < n; i++) y[i] = t[idx[i]]; }
#define VEC __attribute__((noinline, optimize("tree-vectorize")))
#define SCA __attribute__((noinline, optimize("no-tree-vectorize")))
KERNELS(VEC, _v)
KERNELS(SCA, _s)

#define M 1003
static void autovec(void)
{
	static float xf[M], yf[2][M], tf[M];
	static double xd[M], yd[M], rd[2][M];
	static int8_t x8[M];
	static uint8_t rgb[3 * M], g[2][M];
	static int xi[2 * M], yi[M], zi[2][M], idx[M];
	static int16_t x16[M];
	static uint32_t xu[M], yu[2][M];
	static uint16_t xh[M], yh[2][M];
	static __fp16 hx[M], hy[2][M];
	fill_bytes(x8, sizeof x8), fill_bytes(rgb, sizeof rgb), fill_bytes(xi, sizeof xi), fill_bytes(yi, sizeof yi);
	fill_bytes(x16, sizeof x16), fill_bytes(xu, sizeof xu), fill_bytes(xh, sizeof xh);
	for (int i = 0; i < M; i++) {
		xf[i] = specialf() / 7, yf[0][i] = yf[1][i] = specialf(), tf[i] = specialf();
		xd[i] = fabs(speciald()), yd[i] = speciald();
		hx[i] = (__fp16)(specialf() / 1000), hy[0][i] = hy[1][i] = (__fp16)(specialf() / 1000);
		zi[0][i] = zi[1][i] = i, idx[i] = next() % M;
	}
	uint64_t f[2];
	double dots[2];
	int sums[2], maxs[2];
	for (int k = 0; k < 2; k++) {
		begin_fp();
		if (k == 0) {
			saxpy_v(M, 1.5f, xf, yf[0]), dots[0] = dot_v(M, xd, yd), sums[0] = abssum_v(M, x8), gray_v(M, rgb, g[0]);
			diff_v(M, xi, yi, zi[0]), maxs[0] = imax_v(M, xi), tofloat_v(M, x16, tf), pairs_v(M, xi, zi[0]);
			popshift_v(M, xu, yu[0]), roots_v(M, xd, rd[0]), reverse_v(M, xh, yh[0]), halves_v(M, hx, hy[0]);
			lookup_v(M, idx, xf, yf[0]);
		} else {
			saxpy_s(M, 1.5f, xf, yf[1]), dots[1] = dot_s(M, xd, yd), sums[1] = abssum_s(M, x8), gray_s(M, rgb, g[1]);
			diff_s(M, xi, yi, zi[1]), maxs[1] = imax_s(M, xi), tofloat_s(M, x16, tf), pairs_s(M, xi, zi[1]);
			popshift_s(M, xu, yu[1]), roots_s(M, xd, rd[1]), reverse_s(M, xh, yh[1]), halves_s(M, hx, hy[1]);
			lookup_s(M, idx, xf, yf[1]);
		}
		f[k] = end_fp();
	}
	same("saxpy, lookup", yf[0], yf[1], sizeof yf[0]);
	same("dot", &dots[0], &dots[1], sizeof dots[0]);
	same("abs sum", &sums[0], &sums[1], sizeof sums[0]);
	same("gray", g[0], g[1], sizeof g[0]);
	same("diff, pairs", zi[0], zi[1], sizeof zi[0]);
	same("max", &maxs[0], &maxs[1], sizeof maxs[0]);
	same("popcount, shift", yu[0], yu[1], sizeof yu[0]);
	same("roots", rd[0], rd[1], sizeof rd[0]);
	same("reverse", yh[0], yh[1], sizeof yh[0]);
	same("halves", hy[0], hy[1], sizeof hy[0]);
	if (f[0] != f[1])
		fail("FPSR %#llx, not %#llx", (unsigned long long)f[0], (unsigned long long)f[1]);
}

int main(int argc, char **argv)
{
	if (argc > 1 && !strcmp(argv[1], "vl")) {
		int vl = get_vl();
		return vl == 16 ? 0 : vl == (16 | PR_SVE_VL_INHERIT) ? 1 : 2;
	}
	abi(argv[0]);
	report("abi");
	sigframe();
	report("sigframe");
	traced();
	report("ptrace");
	firstfault();
	report("firstfault");
	integer();
	report("int");
	permute();
	report("permute");
	predicates();
	report("predicate");
	// FPCR: 0; FZ, DN, FZ16 and round toward zero; AH, FIZ and NEP.
	static const uint32_t modes[] = {0, 1 << 24 | 1 << 25 | 1 << 19 | 3 << 22, 1 << 1 | 1 << 0 | 1 << 2};
	for (int i = 0; i < 3; i++) {
		fpcr_mode = modes[i];
		floating();
	}
	fpcr_mode = 0;
	report("fp");
	memory();
	report("memory");
	autovec();
	report("auto");
	return 0;
}
