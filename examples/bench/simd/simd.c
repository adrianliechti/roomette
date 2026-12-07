// Workloads that a compiler vectorizes, and the C library's string
// functions, which pick their code by the CPU's features: built for each
// level of an architecture by build.sh, and run by the bench (simd group).
//
//	simd WORKLOAD
//
// Each workload prints a checksum, so that nothing is left out.
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

#define N (1 << 16)

static float xs[N], ys[N];
static int32_t as[N], bs[N];
static uint8_t text[N + 64];

__attribute__((noinline)) static float dot(const float *x, const float *y, int n)
{
	float s = 0;
	for (int i = 0; i < n; i++)
		s += x[i] * y[i];
	return s;
}

__attribute__((noinline)) static void saxpy(float a, const float *x, float *y, int n)
{
	for (int i = 0; i < n; i++)
		y[i] = a * x[i] + y[i];
}

__attribute__((noinline)) static int64_t isum(const int32_t *a, const int32_t *b, int n)
{
	int64_t s = 0;
	for (int i = 0; i < n; i++)
		s += a[i] > b[i] ? a[i] - b[i] : b[i] - a[i];
	return s;
}

__attribute__((noinline)) static uint32_t histogram(const uint8_t *p, int n)
{
	uint32_t h[16] = {0};
	for (int i = 0; i < n; i++)
		h[p[i] & 15]++;
	return h[3] ^ h[7] ^ h[11];
}

#define M 192
static float ma[M][M], mb[M][M], mc[M][M];

__attribute__((noinline)) static void matmul(void)
{
	for (int i = 0; i < M; i++)
		for (int j = 0; j < M; j++)
			mc[i][j] = 0;
	for (int i = 0; i < M; i++)
		for (int k = 0; k < M; k++)
			for (int j = 0; j < M; j++)
				mc[i][j] += ma[i][k] * mb[k][j];
}

int main(int argc, char **argv)
{
	if (argc != 2) {
		fprintf(stderr, "usage: simd dot|saxpy|isum|histogram|matmul|memcpy|strlen|memchr\n");
		return 2;
	}
	for (int i = 0; i < N; i++) {
		xs[i] = (float)(i % 97) / 97;
		ys[i] = (float)(i % 89) / 89;
		as[i] = (int32_t)((int64_t)i * 7919 % 1000);
		bs[i] = (int32_t)((int64_t)i * 104729 % 1000);
		text[i] = 'a' + i % 26;
	}
	for (int i = 0; i < M; i++)
		for (int j = 0; j < M; j++) {
			ma[i][j] = (float)((i + j) % 13);
			mb[i][j] = (float)((i * j) % 7);
		}
	const char *w = argv[1];
	double check = 0;
	if (!strcmp(w, "dot")) {
		for (int r = 0; r < 4000; r++)
			check += dot(xs, ys, N - r % 7);
	} else if (!strcmp(w, "saxpy")) {
		for (int r = 0; r < 4000; r++)
			saxpy(0.999f, xs, ys, N);
		check = ys[N / 3];
	} else if (!strcmp(w, "isum")) {
		for (int r = 0; r < 4000; r++)
			check += isum(as, bs, N - r % 5);
	} else if (!strcmp(w, "histogram")) {
		for (int r = 0; r < 1000; r++)
			check += histogram(text + r % 64, N);
	} else if (!strcmp(w, "matmul")) {
		for (int r = 0; r < 8; r++)
			matmul();
		check = mc[M / 2][M / 3];
	} else if (!strcmp(w, "memcpy")) {
		static uint8_t dst[N + 64];
		for (int r = 0; r < 40000; r++) {
			memcpy(dst + r % 64, text + r % 61, N - r % 64);
			check += dst[r % N];
		}
	} else if (!strcmp(w, "strlen")) {
		text[N - 1] = 0;
		for (int r = 0; r < 40000; r++)
			check += strlen((const char *)text + r % 64);
	} else if (!strcmp(w, "memchr")) {
		for (int r = 0; r < 40000; r++) {
			const uint8_t *p = memchr(text + r % 64, '#', N - 64);
			check += p ? *p : r % 3;
		}
	} else {
		fprintf(stderr, "simd: no workload %s\n", w);
		return 2;
	}
	printf("%s %.6g\n", w, check);
	return 0;
}
