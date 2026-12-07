// v4 exercises what x86-64-v4 adds, AVX-512 F, DQ, CD, BW and VL, and
// prints one hash per area, as v3.c does for x86-64-v3. Build:
// x86_64-linux-gnu-gcc -O3 -march=x86-64-v4 -mprefer-vector-width=512 -static.
#define _GNU_SOURCE
#include <cpuid.h>
#include <immintrin.h>
#include <math.h>
#include <signal.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/auxv.h>
#include <sys/mman.h>
#include <sys/wait.h>
#include <ucontext.h>
#include <unistd.h>

static uint64_t h;
static void mix(const void *p, size_t n) {
	const unsigned char *b = p;
	for (size_t i = 0; i < n; i++) h = (h ^ b[i]) * 0x100000001b3ULL;
}
static void begin(void) { h = 0xcbf29ce484222325ULL; }
static void end(const char *name) { printf("%-10s %016llx\n", name, (unsigned long long)h); }

static uint64_t rng = 88172645463325252ULL;
static uint64_t next(void) { rng ^= rng << 13; rng ^= rng >> 7; rng ^= rng << 17; return rng; }

static float specialf(void) {
	static const float s[] = {0.0f, -0.0f, 1.0f, -1.0f, INFINITY, -INFINITY, NAN, 1e-40f, -1e-40f, 3.4e38f, 1e-7f, 65504.0f, 0.75f, 6e-8f, 0.5f, 2.5f};
	uint64_t r = next();
	if (r % 4 == 0) return s[r / 4 % 16];
	return (float)((int64_t)(r >> 11) % 2000000) / 997.0f;
}
static double speciald(void) {
	static const double s[] = {0.0, -0.0, 1.0, -1.0, INFINITY, -INFINITY, NAN, 1e-310, -1e-310, 1.7e308, 1e-17, 0.5, 2.5, -2.5, 1e16, 3.0};
	uint64_t r = next();
	if (r % 4 == 0) return s[r / 4 % 16];
	return (double)((int64_t)(r >> 11)) / 12345.678;
}

static void cpu(void) {
	unsigned a, b, c, d;
	begin();
	__cpuid_count(7, 0, a, b, c, d);
	unsigned v7 = b & (1u << 16 | 1u << 17 | 1u << 28 | 1u << 30 | 1u << 31);
	unsigned xcr0 = (unsigned)_xgetbv(0) & 0xff;
	printf("cpuid7.ebx %08x xcr0 %x\n", v7, xcr0);
	mix(&v7, 4), mix(&xcr0, 4);
	end("cpu");
}

// Loops that the compiler vectorizes with ZMM registers and opmasks for
// their remainders.
#define N 96
static float A[N][N], B[N][N], C[N][N];
static void autovec(void) {
	begin();
	for (int i = 0; i < N; i++)
		for (int j = 0; j < N; j++) A[i][j] = (float)(next() % 1000) / 37.0f, B[i][j] = (float)(next() % 1000) / 41.0f;
	for (int i = 0; i < N; i++)
		for (int j = 0; j < N; j++) C[i][j] = 0;
	for (int i = 0; i < N; i++)
		for (int k = 0; k < N; k++)
			for (int j = 0; j < N; j++) C[i][j] += A[i][k] * B[k][j];
	mix(C, sizeof C);
	static int64_t q[1003], r[1003];
	static double dq[1003];
	for (int i = 0; i < 1003; i++) q[i] = (int64_t)next(), r[i] = (int64_t)next() >> (next() % 60);
	for (int n = 990; n < 1003; n++) {
		int64_t s = 0;
		for (int i = 0; i < n; i++) {
			s += q[i] * r[i] + (q[i] > r[i] ? q[i] >> 3 : r[i] >> 5);
			dq[i] = (double)r[i] / 7.0 + (double)(uint64_t)q[i];
		}
		mix(&s, 8);
	}
	mix(dq, sizeof dq);
	end("autovec");
}

static void fp(void) {
	begin();
	for (int rep = 0; rep < 2000; rep++) {
		float af[16], bf[16], cf[16];
		double ad[8], bd[8], cd[8];
		for (int i = 0; i < 16; i++) af[i] = specialf(), bf[i] = specialf(), cf[i] = specialf();
		for (int i = 0; i < 8; i++) ad[i] = speciald(), bd[i] = speciald(), cd[i] = speciald();
		__mmask16 k = (__mmask16)next();
		__mmask8 kd = (__mmask8)next();
		__m512 a = _mm512_loadu_ps(af), b = _mm512_loadu_ps(bf), c = _mm512_loadu_ps(cf);
		__m512d e = _mm512_loadu_pd(ad), f = _mm512_loadu_pd(bd), g = _mm512_loadu_pd(cd);
		__m512 o[] = {_mm512_mask_fmadd_ps(a, k, b, c), _mm512_maskz_fmsub_ps(k, a, b, c), _mm512_fnmadd_round_ps(a, b, c, _MM_FROUND_TO_NEG_INF | _MM_FROUND_NO_EXC),
			_mm512_add_round_ps(a, b, _MM_FROUND_TO_POS_INF | _MM_FROUND_NO_EXC), _mm512_mask_mul_ps(c, k, a, b), _mm512_maskz_div_ps(k, a, b),
			_mm512_sqrt_round_ps(a, _MM_FROUND_TO_ZERO | _MM_FROUND_NO_EXC), _mm512_min_ps(a, b), _mm512_max_round_ps(a, b, _MM_FROUND_NO_EXC),
			_mm512_mul_ps(a, _mm512_set1_ps(af[3])), _mm512_roundscale_ps(a, 0x12), _mm512_roundscale_ps(a, 0x41), _mm512_getexp_ps(a),
			_mm512_getmant_ps(a, _MM_MANT_NORM_p5_1, _MM_MANT_SIGN_src), _mm512_getmant_ps(b, _MM_MANT_NORM_1_2, _MM_MANT_SIGN_zero),
			_mm512_scalef_ps(a, b), _mm512_reduce_ps(a, 0x23), _mm512_range_ps(a, b, 0x5), _mm512_range_ps(a, b, 0xe),
			_mm512_fixupimm_ps(a, b, _mm512_castps_si512(c), 0x11), _mm512_cvtepi32_ps(_mm512_cvttps_epi32(a)),
			_mm512_cvtepu32_ps(_mm512_cvt_roundps_epu32(a, _MM_FROUND_TO_NEAREST_INT | _MM_FROUND_NO_EXC)), _mm512_permutexvar_ps(_mm512_castps_si512(b), a),
			_mm512_permutex2var_ps(a, _mm512_castps_si512(c), b), _mm512_shuffle_f32x4(a, b, 0x9c), _mm512_mask_blend_ps(k, a, b),
			_mm512_maskz_compress_ps(k, a), _mm512_mask_expand_ps(b, k, a), _mm512_insertf32x8(a, _mm512_castps512_ps256(b), 1),
			_mm512_broadcast_f32x4(_mm512_castps512_ps128(b)), _mm512_and_ps(a, b), _mm512_xor_ps(a, c),
			_mm512_castps256_ps512(_mm512_cvtpd_ps(e)), _mm512_unpackhi_ps(a, b), _mm512_movehdup_ps(a)};
		__m512d p[] = {_mm512_fmaddsub_pd(e, f, g), _mm512_mask_fnmsub_pd(e, kd, f, g), _mm512_div_round_pd(e, f, _MM_FROUND_TO_NEAREST_INT | _MM_FROUND_NO_EXC),
			_mm512_sqrt_pd(e), _mm512_cvtepi64_pd(_mm512_cvttpd_epi64(e)), _mm512_cvtepu64_pd(_mm512_cvtpd_epu64(e)),
			_mm512_cvt_roundepi64_pd(_mm512_castpd_si512(f), _MM_FROUND_TO_ZERO | _MM_FROUND_NO_EXC), _mm512_range_pd(e, f, 0xa),
			_mm512_reduce_pd(e, 0x14), _mm512_getexp_pd(f), _mm512_scalef_pd(e, f), _mm512_fixupimm_pd(e, f, _mm512_castpd_si512(g), 0x6),
			_mm512_permutex_pd(e, 0x1b), _mm512_shuffle_f64x2(e, f, 0x4e), _mm512_cvtps_pd(_mm512_castps512_ps256(a)),
			_mm512_maskz_roundscale_pd(kd, e, 0x3), _mm512_permutexvar_pd(_mm512_castpd_si512(g), f)};
		__m128 s[] = {_mm_mask_add_ss(_mm512_castps512_ps128(c), k, _mm512_castps512_ps128(a), _mm512_castps512_ps128(b)),
			_mm_getmant_ss(_mm512_castps512_ps128(a), _mm512_castps512_ps128(b), _MM_MANT_NORM_1_2, _MM_MANT_SIGN_nan),
			_mm_scalef_round_ss(_mm512_castps512_ps128(a), _mm512_castps512_ps128(b), _MM_FROUND_TO_NEG_INF | _MM_FROUND_NO_EXC),
			_mm_fixupimm_ss(_mm512_castps512_ps128(a), _mm512_castps512_ps128(b), _mm512_castsi512_si128(_mm512_castps_si512(c)), 0x2),
			_mm_cvt_roundu64_ss(_mm512_castps512_ps128(a), (uint64_t)next(), _MM_FROUND_TO_POS_INF | _MM_FROUND_NO_EXC)};
		__m256 y[] = {_mm256_mask_fmadd_ps(_mm512_castps512_ps256(a), k, _mm512_castps512_ps256(b), _mm512_castps512_ps256(c)),
			_mm256_range_ps(_mm512_castps512_ps256(a), _mm512_castps512_ps256(b), 0x7), _mm256_rcp14_ps(_mm256_setzero_ps())};
		for (unsigned i = 0; i < sizeof o / sizeof o[0]; i++) {
			float v[16];
			_mm512_storeu_ps(v, o[i]);
			mix(v, sizeof v);
		}
		mix(p, sizeof p), mix(s, sizeof s), mix(y, sizeof y);
		__mmask16 m[] = {_mm512_cmp_ps_mask(a, b, _CMP_LT_OQ), _mm512_mask_cmp_ps_mask(k, a, b, _CMP_UNORD_Q), _mm512_cmp_round_ps_mask(a, b, _CMP_NGE_UQ, _MM_FROUND_NO_EXC),
			_mm512_fpclass_ps_mask(a, 0x99), _mm512_cmp_pd_mask(e, f, _CMP_GE_OS), _mm512_fpclass_pd_mask(e, 0x66), _mm_fpclass_ss_mask(_mm512_castps512_ps128(b), 0xff),
			_mm_cmp_round_sd_mask(_mm512_castpd512_pd128(e), _mm512_castpd512_pd128(f), _CMP_EQ_UQ, _MM_FROUND_NO_EXC)};
		mix(m, sizeof m);
		int cmp = _mm_comi_round_ss(_mm512_castps512_ps128(a), _mm512_castps512_ps128(b), _CMP_LT_OS, _MM_FROUND_NO_EXC);
		unsigned u = _mm_cvt_roundss_u32(_mm512_castps512_ps128(b), _MM_FROUND_TO_NEG_INF | _MM_FROUND_NO_EXC);
		uint64_t t = _mm_cvttsd_u64(_mm512_castpd512_pd128(f));
		mix(&cmp, 4), mix(&u, 4), mix(&t, 8);
	}
	mix((unsigned[]){_mm_getcsr() & 0x3f}, 4);
	end("fp");
}

static void integer(void) {
	begin();
	for (int rep = 0; rep < 3000; rep++) {
		uint64_t w[16];
		for (int i = 0; i < 16; i++) w[i] = next();
		__m512i a = _mm512_loadu_si512(w), b = _mm512_loadu_si512(w + 8);
		__mmask64 k = (__mmask64)next();
		__mmask16 kd = (__mmask16)next();
		__mmask8 kq = (__mmask8)next();
		__m512i o[] = {_mm512_mask_add_epi8(a, k, a, b), _mm512_maskz_adds_epi16(k, a, b), _mm512_subs_epu8(a, b), _mm512_mullo_epi64(a, b),
			_mm512_mask_mullo_epi32(b, kd, a, b), _mm512_mulhi_epu16(a, b), _mm512_mulhrs_epi16(a, b), _mm512_madd_epi16(a, b), _mm512_maddubs_epi16(a, b),
			_mm512_sad_epu8(a, b), _mm512_dbsad_epu8(a, b, 0x93), _mm512_shuffle_epi8(a, b), _mm512_permutexvar_epi16(a, b), _mm512_permutexvar_epi32(a, b),
			_mm512_permutex2var_epi16(a, b, a), _mm512_mask2_permutex2var_epi64(a, b, kq, b), _mm512_permutex_epi64(a, 0x39), _mm512_alignr_epi32(a, b, 5),
			_mm512_alignr_epi64(a, b, 3), _mm512_alignr_epi8(a, b, 11), _mm512_ternarylogic_epi32(a, b, _mm512_xor_si512(a, b), 0xca),
			_mm512_mask_ternarylogic_epi64(a, kq, b, a, 0x96), _mm512_rol_epi32(a, 7), _mm512_rorv_epi64(a, b), _mm512_srai_epi64(a, 13),
			_mm512_srav_epi64(a, b), _mm512_sllv_epi16(a, _mm512_and_si512(b, _mm512_set1_epi16(31))), _mm512_srlv_epi16(a, b),
			_mm512_srav_epi16(a, b), _mm512_sll_epi64(a, _mm512_castsi512_si128(b)), _mm512_bslli_epi128(a, 5), _mm512_abs_epi64(a), _mm512_abs_epi8(b),
			_mm512_max_epi64(a, b), _mm512_min_epu64(a, b), _mm512_mask_max_epu8(a, k, a, b), _mm512_conflict_epi32(_mm512_and_si512(a, _mm512_set1_epi32(7))),
			_mm512_conflict_epi64(_mm512_and_si512(b, _mm512_set1_epi64(3))), _mm512_lzcnt_epi32(a), _mm512_lzcnt_epi64(_mm512_srlv_epi64(b, a)),
			_mm512_broadcastmb_epi64(kq), _mm512_broadcastmw_epi32(kd), _mm512_movm_epi8(k), _mm512_movm_epi64(kq), _mm512_maskz_compress_epi32(kd, a),
			_mm512_mask_expand_epi64(b, kq, a), _mm512_packs_epi32(a, b), _mm512_packus_epi16(a, b), _mm512_unpackhi_epi8(a, b),
			_mm512_cvtepi8_epi16(_mm512_castsi512_si256(a)), _mm512_cvtepu16_epi64(_mm512_castsi512_si128(b)), _mm512_inserti64x4(a, _mm512_castsi512_si256(b), 1),
			_mm512_shuffle_i32x4(a, b, 0x1b), _mm512_shufflehi_epi16(a, 0x6c), _mm512_mask_blend_epi16((__mmask32)k, a, b), _mm512_avg_epu16(a, b),
			_mm512_broadcastw_epi16(_mm512_castsi512_si128(b)), _mm512_broadcast_i64x2(_mm512_castsi512_si128(a))};
		mix(o, sizeof o);
		__m256i n[] = {_mm512_cvtepi64_epi32(a), _mm512_cvtsepi64_epi32(b), _mm512_cvtusepi32_epi16(a), _mm512_cvtepi16_epi8(b), _mm512_cvtsepi16_epi8(a),
			_mm512_mask_cvtusepi16_epi8(_mm512_castsi512_si256(b), (__mmask32)k, a), _mm512_extracti64x4_epi64(a, 1),
			_mm256_mask_permutexvar_epi32(_mm512_castsi512_si256(a), (__mmask8)kd, _mm512_castsi512_si256(b), _mm512_castsi512_si256(a)),
			_mm256_ror_epi32(_mm512_castsi512_si256(b), 9), _mm256_mullo_epi64(_mm512_castsi512_si256(a), _mm512_castsi512_si256(b))};
		__m128i x[] = {_mm512_cvtepi64_epi8(a), _mm512_cvtusepi64_epi16(b), _mm512_cvtsepi32_epi8(a), _mm512_extracti32x4_epi32(b, 2),
			_mm_maskz_srai_epi64((__mmask8)kd, _mm512_castsi512_si128(a), 60), _mm_dbsad_epu8(_mm512_castsi512_si128(a), _mm512_castsi512_si128(b), 0x1b)};
		mix(n, sizeof n), mix(x, sizeof x);
		__mmask64 m[] = {_mm512_cmpgt_epi8_mask(a, b), _mm512_mask_cmple_epu16_mask((__mmask32)k, a, b), _mm512_cmp_epi32_mask(a, b, _MM_CMPINT_NE),
			_mm512_cmplt_epu64_mask(a, b), _mm512_test_epi8_mask(a, b), _mm512_testn_epi32_mask(a, b), _mm512_movepi8_mask(a), _mm512_movepi64_mask(b),
			_mm256_cmpeq_epi16_mask(_mm512_castsi512_si256(a), _mm512_castsi512_si256(b)), _mm_cmpge_epi64_mask(_mm512_castsi512_si128(a), _mm512_castsi512_si128(b))};
		mix(m, sizeof m);
	}
	end("integer");
}

// The opmask instructions, in registers and through memory.
static void opmask(void) {
	begin();
	for (int rep = 0; rep < 3000; rep++) {
		__mmask64 a = next(), b = next();
		__mmask32 c = (__mmask32)a, d = (__mmask32)b;
		__mmask16 e = (__mmask16)a, f = (__mmask16)b;
		__mmask8 g = (__mmask8)a, i = (__mmask8)b;
		uint64_t o[] = {_kand_mask64(a, b), _kandn_mask64(a, b), _kor_mask32(c, d), _kxnor_mask16(e, f), _kxor_mask8(g, i), _knot_mask64(a),
			_kadd_mask64(a, b), _kadd_mask8(g, i), _kadd_mask16(e, f), _kshiftli_mask64(a, 13), _kshiftri_mask32(c, 31), _kshiftli_mask16(e, 3),
			_kshiftri_mask8(g, 5), _mm512_kunpackb(e, f), _mm512_kunpackw(c, d), _mm512_kunpackd(a, b), _kortestz_mask64_u8(a, b), _kortestc_mask32_u8(c, ~0u),
			_ktestz_mask16_u8(e, f), _ktestc_mask8_u8(g, i), _kortestz_mask16_u8(e, 0), _cvtmask64_u64(_cvtu64_mask64(a))};
		mix(o, sizeof o);
		__mmask16 mem[2] = {e, 0};
		_store_mask16(&mem[1], _load_mask16(&mem[0]));
		mix(mem, sizeof mem);
	}
	end("opmask");
}

// Loads and stores with opmasks, compress and expand, gathers and scatters,
// and stores that narrow; in three pages between two that may not be read
// or written.
#define AREA (3 * 4096)
static void memory(void) {
	begin();
	char *base = mmap(0, AREA + 2 * 4096, PROT_NONE, MAP_PRIVATE | MAP_ANONYMOUS, -1, 0), *area = base + 4096;
	mprotect(area, AREA, PROT_READ | PROT_WRITE);
	for (size_t i = 0; i < AREA; i++) area[i] = (char)next();
	int32_t table[4096];
	for (int i = 0; i < 4096; i++) table[i] = (int32_t)next();
	for (int rep = 0; rep < 3000; rep++) {
		uint64_t w[16];
		for (int i = 0; i < 16; i++) w[i] = next();
		__m512i a = _mm512_loadu_si512(w), b = _mm512_loadu_si512(w + 8);
		__mmask64 k = next();
		__mmask16 kd = (__mmask16)next();
		__mmask8 kq = (__mmask8)next();
		char *p = area + 4096 + next() % 4000, *q = area + 4096 + next() % 4000;
		__m512i l[] = {_mm512_mask_loadu_epi8(b, k, p), _mm512_maskz_loadu_epi16((__mmask32)k, q), _mm512_maskz_loadu_epi32(kd, p + 3),
			_mm512_mask_loadu_epi64(a, kq, q + 5), _mm512_maskz_expandloadu_epi32(kd, p), _mm512_mask_expandloadu_epi64(b, kq, q),
			_mm512_i32gather_epi32(_mm512_and_si512(a, _mm512_set1_epi32(4095)), table, 4),
			_mm512_mask_i64gather_epi64(b, kq, _mm512_and_si512(b, _mm512_set1_epi64(2047)), table, 8),
			_mm512_castsi256_si512(_mm512_mask_i64gather_epi32(_mm512_castsi512_si256(a), kq, _mm512_and_si512(a, _mm512_set1_epi64(4095)), table, 4))};
		mix(l, sizeof l);
		_mm512_mask_storeu_epi8(p, k, a);
		_mm512_mask_storeu_epi32(q + 1, kd, b);
		_mm512_mask_compressstoreu_epi32(q + 64, kd, a);
		_mm512_mask_compressstoreu_epi64(p - 100, kq, b);
		_mm512_mask_cvtepi64_storeu_epi8(p + 7, kq, a);
		_mm512_mask_cvtsepi32_storeu_epi16(q - 9, kd, b);
		_mm512_mask_cvtusepi16_storeu_epi8(p + 300, (__mmask32)k, a);
		_mm512_mask_i32scatter_epi32(table, kd, _mm512_and_si512(b, _mm512_set1_epi32(4095)), a, 4);
		_mm512_mask_i64scatter_epi64(table, kq, _mm512_and_si512(a, _mm512_set1_epi64(2047)), b, 8);
		_mm256_mask_storeu_epi16(q + 200, (__mmask16)k, _mm512_castsi512_si256(b));
		_mm_mask_store_epi64((void *)(((uintptr_t)p + 600) & ~15ul), (__mmask8)k, _mm512_castsi512_si128(a));
		// Operands that reach into the pages either side: the opmask
		// leaves out the elements there, and those do not fault.
		int n = 1 + (int)(next() % 15);
		__mmask16 in = (__mmask16)((1u << n) - 1), up = (__mmask16)(in << (16 - n));
		__m512i edge[] = {_mm512_maskz_loadu_epi32(in, area + AREA - 4 * n), _mm512_mask_loadu_epi32(a, up, area - 64 + 4 * n),
			_mm512_maskz_expandloadu_epi32(in, area + AREA - 4 * n)};
		mix(edge, sizeof edge);
		_mm512_mask_storeu_epi32(area + AREA - 4 * n, in & kd, b);
		_mm512_mask_storeu_epi32(area - 64 + 4 * n, up & kd, a);
		_mm512_mask_compressstoreu_epi32(area + AREA - 4 * n, in, b);
	}
	mix(area, AREA), mix(table, sizeof table);
	end("memory");
}

// glibc's string functions, which take their EVEX forms where AVX512VL and
// AVX512BW are there.
static char buf1[1 << 16], buf2[1 << 16];
static void strings(void) {
	begin();
	for (size_t i = 0; i < sizeof buf1; i++) buf1[i] = "abcdefghij\0klmnopq"[next() % 18];
	for (int r = 0; r < 20000; r++) {
		size_t off = next() % 4096, off2 = next() % 4096, n = next() % 3000;
		memcpy(buf2 + off2, buf1 + off, n);
		memmove(buf2 + off2 + (next() % 64), buf2 + off2, n);
		memset(buf2 + (next() % 60000), (int)next(), next() % 2000);
		size_t res[] = {strlen(buf1 + off), strnlen(buf2 + off2, 500), (size_t)(strchr(buf1 + off, 'q') ? strchr(buf1 + off, 'q') - buf1 : 0),
			(size_t)(strrchr(buf1 + off, 'a') ? strrchr(buf1 + off, 'a') - buf1 : 0), (size_t)(memchr(buf1 + off, 'j', n) ? (char *)memchr(buf1 + off, 'j', n) - buf1 : 0),
			(size_t)(memrchr(buf1 + off, 'c', n) ? (char *)memrchr(buf1 + off, 'c', n) - buf1 : 0),
			(size_t)(memcmp(buf1 + off, buf2 + off2, n) > 0), (size_t)(strcmp(buf1 + off, buf1 + off2) > 0), (size_t)(strncmp(buf1 + off, buf2 + off2, 40) < 0),
			(size_t)(strstr(buf1 + off, "ab") ? strstr(buf1 + off, "ab") - buf1 : 0), strspn(buf1 + off, "abcde"), strcspn(buf1 + off, "jkq"),
			(size_t)(strcasecmp(buf1 + off, buf2 + off2) > 0), (size_t)(stpcpy(buf2 + 40000 + off2, buf1 + off) - buf2),
			(size_t)((char *)rawmemchr(buf1 + off, 0) - buf1)};
		mix(res, sizeof res);
	}
	mix(buf2, sizeof buf2);
	end("strings");
}

// A signal handler starts with ZMM16-31 and the opmask registers zeros, the
// frame has them where CPUID leaf 0xD says, and sigreturn takes them back
// from it, as the handler changed them; on an alternate stack, of which
// the frame takes no more than AT_MINSIGSTKSZ bytes. sigaltstack takes a
// stack of x86-64's MINSIGSTKSZ too, and sigreturn refuses a frame that
// XRSTOR does.
static uint32_t off_k, off_hi16;
static uint64_t seen[2];
static unsigned long minsig;
static char *alt_top;
static unsigned placed;
static void handler(int sig, siginfo_t *si, void *ctx) {
	(void)sig, (void)si;
	__asm__ volatile("kmovq %%k1, %0\n\tvmovq %%xmm17, %1" : "=m"(seen[0]), "=m"(seen[1]));
	ucontext_t *uc = ctx;
	// The frame starts with the handler's return address, below ctx.
	placed = (char *)ctx < alt_top && (char *)ctx - 8 >= alt_top - minsig;
	unsigned char *fp = (unsigned char *)uc->uc_mcontext.fpregs;
	uint32_t magic1, xstate_size;
	uint64_t xfeatures;
	memcpy(&magic1, fp + 464, 4);
	memcpy(&xfeatures, fp + 472, 8);
	memcpy(&xstate_size, fp + 480, 4);
	uint32_t magic2;
	memcpy(&magic2, fp + xstate_size, 4);
	unsigned ok = magic1 == 0x46505853 && magic2 == 0x46505845 && (xfeatures & 0xe7) == 0xe7 && (fp[512] & 0xa0) == 0xa0;
	mix(&ok, 4);
	mix(fp + off_k + 8, 8);            // k1 as it was
	mix(fp + off_hi16 + 64, 64);       // zmm17 as it was
	fp[off_k + 8] ^= 0xff;             // k1 after sigreturn
	memset(fp + off_hi16 + 64, 0x5a, 8); // zmm17's low quadword
}

// spoil makes the frame one that XRSTOR refuses, in one of three ways.
static int how;
static void spoil(int sig, siginfo_t *si, void *ctx) {
	(void)sig, (void)si;
	unsigned char *fp = (unsigned char *)((ucontext_t *)ctx)->uc_mcontext.fpregs;
	switch (how) {
	case 0: fp[519] |= 0x40; break; // XSTATE_BV's bit 62, which XCR0 never has
	case 1: fp[26] |= 1; break;     // MXCSR's bit 16, which is reserved
	case 2: fp[528] = 1; break;     // a reserved byte of the header
	}
}

static void signals(void) {
	begin();
	unsigned a, b, c, d;
	__cpuid_count(0xd, 5, a, b, c, d);
	off_k = b;
	__cpuid_count(0xd, 7, a, b, c, d);
	off_hi16 = b;
	// The frame holds the state that XCR0 enables, whose size is EBX of
	// CPUID leaf 0xD, and more.
	__cpuid_count(0xd, 0, a, b, c, d);
	minsig = getauxval(AT_MINSIGSTKSZ);
	unsigned enough = minsig > b;
	mix(&enough, 4);
	// A stack of 2048 bytes is one, though this frame would not fit. The
	// handler's has room for the handler below the frame.
	static char least[2048];
	stack_t ss = {.ss_sp = least, .ss_size = sizeof least};
	unsigned took = sigaltstack(&ss, 0) == 0;
	mix(&took, 4);
	ss.ss_size = minsig + 65536;
	ss.ss_sp = aligned_alloc(64, (ss.ss_size + 63) & ~63ul);
	alt_top = (char *)ss.ss_sp + ss.ss_size;
	took = sigaltstack(&ss, 0) == 0;
	mix(&took, 4);
	struct sigaction sa = {.sa_sigaction = handler, .sa_flags = SA_SIGINFO | SA_ONSTACK};
	sigaction(SIGUSR1, &sa, 0);
	static uint64_t in[9] __attribute__((aligned(64))), out[9] __attribute__((aligned(64)));
	for (int r = 0; r < 4; r++) {
		for (int i = 0; i < 9; i++) in[i] = next();
		long pid = getpid();
		// The registers, the signal and the registers again, in one
		// piece: the compiler may use ZMM16-31 and the opmask registers
		// anywhere else.
		__asm__ volatile(
			"vmovdqu64 %[in], %%zmm17\n\t"
			"kmovq %[k], %%k1\n\t"
			"mov $62, %%eax\n\t" // kill
			"mov %[pid], %%rdi\n\t"
			"mov $10, %%esi\n\t" // SIGUSR1
			"syscall\n\t"
			"vmovdqu64 %%zmm17, %[out]\n\t"
			"kmovq %%k1, %[ko]\n\t"
			: [out] "=m"(*(uint64_t(*)[8])out), [ko] "=m"(out[8])
			: [in] "m"(*(uint64_t(*)[8])in), [k] "m"(in[8]), [pid] "r"(pid)
			: "rax", "rdi", "rsi", "rcx", "r11", "xmm17", "k1", "memory");
		mix(out, sizeof out), mix(seen, sizeof seen), mix(&placed, 4);
	}
	// A frame that XRSTOR refuses ends the process that returns to it.
	for (how = 0; how < 3; how++) {
		pid_t child = fork();
		if (child == 0) {
			struct sigaction sb = {.sa_sigaction = spoil, .sa_flags = SA_SIGINFO};
			sigaction(SIGUSR2, &sb, 0);
			raise(SIGUSR2);
			_exit(0);
		}
		int status = 0;
		waitpid(child, &status, 0);
		unsigned died = WIFSIGNALED(status) && WTERMSIG(status) == SIGSEGV;
		mix(&died, 4);
	}
	end("signals");
}

// XSAVE of the opmask, ZMM_Hi256 and Hi16_ZMM components, where CPUID
// leaf 0xD puts them, and XRSTOR of them.
static void xsave(void) {
	begin();
	static unsigned char area[8192] __attribute__((aligned(64)));
	unsigned a, b, c, d, off[3];
	for (int i = 0; i < 3; i++) {
		__cpuid_count(0xd, 5 + i, a, b, c, d);
		off[i] = b;
		mix(&a, 4); // the sizes
	}
	static uint64_t pat[8] __attribute__((aligned(64)));
	for (int i = 0; i < 8; i++) pat[i] = next();
	memset(area, 0, sizeof area);
	__asm__ volatile("vmovdqu64 %0, %%zmm5\n\tvmovdqu64 %0, %%zmm30\n\tkmovq %1, %%k3" ::"m"(pat), "m"(pat[3]) : "xmm5", "xmm30", "k3");
	_xsave(area, 0xe7);
	mix(area + off[0] + 3 * 8, 8);   // k3
	mix(area + off[1] + 5 * 32, 32); // the upper half of zmm5
	mix(area + off[2] + 14 * 64, 64); // zmm30
	mix((unsigned char[]){area[512] & 0xe0}, 1);
	__asm__ volatile("vpxord %%zmm5, %%zmm5, %%zmm5\n\tvpxord %%zmm30, %%zmm30, %%zmm30\n\tkxorq %%k3, %%k3, %%k3" ::: "xmm5", "xmm30", "k3");
	_xrstor(area, 0xe7);
	uint64_t got[17];
	__asm__ volatile("vmovdqu64 %%zmm5, %0\n\tvmovdqu64 %%zmm30, %1\n\tkmovq %%k3, %2" : "=m"(*(uint64_t(*)[8])got), "=m"(*(uint64_t(*)[8])(got + 8)), "=m"(got[16]));
	mix(got, sizeof got);
	end("xsave");
}

int main(void) {
	cpu();
	autovec();
	fp();
	integer();
	opmask();
	memory();
	strings();
	signals();
	xsave();
	return 0;
}
